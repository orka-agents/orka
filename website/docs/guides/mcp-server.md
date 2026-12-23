---
slug: /mcp-server
description: "Let IDE agents such as Claude Code, Cursor, and VS Code delegate Tasks to Orka Agents over MCP."
---

# MCP server

Orka can serve a [Model Context Protocol](https://modelcontextprotocol.io) endpoint
so an agent in your editor can hand work to an Orka Agent, follow it, answer its
approval requests, and read its result. The agent in your editor plans; the Orka
Agent runs in the cluster with the cluster's credentials, workspaces, and policies.

The endpoint is a thin client of the public REST API. Each tool call replays the
equivalent REST request inside the API server with **your** credentials, so it can
never do more than you could do with `curl`. There is no separate MCP permission
model to configure.

## Enable the endpoint

The endpoint is off by default. Start the controller with:

```bash
--mcp-server-enabled
```

or set `ORKA_MCP_SERVER_ENABLED=true`. It is served at `POST /mcp` on the API port
(`8080`). `--mcp-max-concurrent` (default `16`) bounds concurrent MCP requests per API
replica. Long waits (`wait_for_task`, `tasks/result`) give up their request slot and
use a separate pool of half as many wait slots (at least one), so waits never block
approvals, cancellations, or other requests. Excess requests and waits receive HTTP 429
with `Retry-After`, or a busy error for a wait.

For Helm installs, set `controller.mcp.enabled=true` and optionally add
`--mcp-max-concurrent=<limit>` to `controller.extraArgs`.

A request body may be at most 1 MiB, measured after any `Content-Encoding` (`gzip`,
`deflate`, `br`, or `zstd`) is removed; a compressed body that expands past the limit
is refused with HTTP 413 without being expanded.

The endpoint is a stateless [Streamable HTTP](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports)
server. It answers every request with one JSON body, issues no `Mcp-Session-Id`, and
opens no server-sent event stream; `GET /mcp` returns 405. It supports protocol
versions `2025-06-18`, `2025-11-25`, and the sessionless `2026-07-28` revision
(`server/discover` and per-request `_meta`). It does not accept JSON-RPC batches, so
it does not negotiate `2025-03-26`, the one revision that requires them; `initialize`
with that version is answered with `2025-11-25`.

Mirrored headers are validated against the JSON-RPC body and never used for
authorization. A `2026-07-28` request must send `MCP-Protocol-Version` (equal to its
`_meta` version), `Mcp-Method`, and, for `tools/call`, `Mcp-Name` (plain or
`=?base64?…?=`); a missing or mismatched header is `400` with error `-32020`. A
client that declares the Tasks extension must also send `Mcp-Name` equal to
`params.taskId` on `tasks/get`, `tasks/update`, and `tasks/cancel`. An
unsupported version is `400` with `-32022` and the supported list, and a method the
server does not implement is `404` for a `2026-07-28` request. Any `Mcp-Session-Id`
is ignored. The in-process REST replay forwards only your credential headers
(`Authorization`, `x-api-key`, configured context-token headers) and request labels
(`Host`, `User-Agent`, trace context); no other header you send reaches the REST route.

## Authenticate

Use the same credentials as the REST API:

- a Kubernetes ServiceAccount token in `Authorization: Bearer <token>`;
- an OIDC token in `Authorization: Bearer <token>` when OIDC is configured; or
- a transaction token in `Txn-Token: <token>` (or the configured context-token header).

For a quick start, mint a short-lived token for the `orka-client` ServiceAccount and
port-forward the API:

```bash
export ORKA_TOKEN="$(kubectl -n orka-system create token orka-client --duration 8h)"
kubectl -n orka-system port-forward svc/orka 8080:8080
```

MCP clients that support [MCP authorization](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization)
can instead sign in through your OIDC provider; see [Sign in with OAuth](#sign-in-with-oauth).
Otherwise configure the header in your client. Browser clients on another origin need that origin in `ORKA_CORS_ALLOWED_ORIGINS`; the API
allows no cross-origin requests until it is set. With the endpoint enabled, the CORS allow-list also accepts
the `Mcp-Protocol-Version`, `Mcp-Method`, and `Mcp-Name` request headers.

## Sign in with OAuth

When OIDC is configured (`--oidc-issuer`, `--oidc-audience`), give the endpoint's
external URL and Orka tells MCP clients where to sign in:

```bash
--mcp-server-enabled
--mcp-resource-url=https://orka.example.com/mcp   # or ORKA_MCP_RESOURCE_URL
```

Orka then serves OAuth protected-resource metadata
([RFC 9728](https://www.rfc-editor.org/rfc/rfc9728)) at
`/.well-known/oauth-protected-resource/mcp`, naming `--oidc-issuer` as the
authorization server, and answers an unauthenticated `POST /mcp` with `401` and
`WWW-Authenticate: Bearer resource_metadata="…", scope="…"`. The client finds your
provider, signs you in with PKCE, and refreshes the token itself. Orka checks that token
like any other OIDC token: issuer, signature, the `--oidc-audience` audience and the
subject allow-list. Orka issues no tokens and registers no clients.

- The URL must be the exact canonical URL clients use, with `https`, the path `/mcp`,
  and no default port (`:443`). Loopback `http` (such as `http://localhost:8080/mcp`) is
  also accepted as a nonstandard local-development mode, though strict RFC 9728 clients
  require `https` and TLS certificate validation. Orka refuses to start if the URL is
  invalid, or set without `--mcp-server-enabled` and OIDC.
- `--oidc-scopes` (or `ORKA_OIDC_SCOPES`) sets the scopes clients request. The default is
  `openid profile email offline_access`; add `groups` if your provider needs it to
  include group claims. With Microsoft Entra ID, set `api.requestedAccessTokenVersion`
  to `2` on the API app, register the advertised MCP URL (such as
  `https://orka.example.com/mcp`) as its Application ID URI, add a delegated scope under
  that URI (such as `https://orka.example.com/mcp/user_impersonation`), and configure
  `--oidc-scopes="openid profile email offline_access https://orka.example.com/mcp/user_impersonation"`
  so Entra matches the MCP client's `resource` parameter while issuing v2 tokens whose
  `aud` is the API's client-ID GUID (`--oidc-audience`). When set, `orka auth login`
  requests the same scopes.
- The token's audience must be `--oidc-audience`. If your provider sets a token's
  audience to the client ID that requested it, as Dex does, MCP clients must use the
  installation's own public client, the one whose ID is `--oidc-audience`. Providers
  that can add an API audience to any client's tokens also work with the client's own
  registration.
- Most self-hosted providers don't offer dynamic client registration, so configure the
  client ID in the MCP client. In Claude Code:

  ```bash
  claude mcp add --transport http orka https://orka.example.com/mcp --client-id <oauth-client-id>
  claude mcp login orka
  ```

  Use `--oidc-audience` as `<oauth-client-id>` when your provider sets a token's audience
  to the requesting client ID (such as Dex), or the public MCP client app's ID when the
  client and API are registered separately (such as Microsoft Entra ID). Add
  `--callback-port <port>` when your provider only accepts registered redirect
  URIs. A Dex public client with no `redirectURIs` accepts `http://localhost` on any
  port, while listing any redirect URI replaces that rule with exact matches.

## Configure your client

### Claude Code

```bash
claude mcp add --transport http orka http://localhost:8080/mcp \
  --header "Authorization: Bearer $ORKA_TOKEN"
```

Or check a project-scoped `.mcp.json` into the repository and keep the token in
your environment:

```json
{
  "mcpServers": {
    "orka": {
      "type": "http",
      "url": "https://orka.example.com/mcp",
      "headers": { "Authorization": "Bearer ${ORKA_TOKEN}" }
    }
  }
}
```

### Cursor

In `~/.cursor/mcp.json` or the project's `.cursor/mcp.json`:

```json
{
  "mcpServers": {
    "orka": {
      "url": "https://orka.example.com/mcp",
      "headers": { "Authorization": "Bearer ${env:ORKA_TOKEN}" }
    }
  }
}
```

### VS Code (GitHub Copilot)

In `.vscode/mcp.json`. VS Code prompts for the token once and stores it securely:

```json
{
  "inputs": [
    { "type": "promptString", "id": "orka-token", "description": "Orka API token", "password": true }
  ],
  "servers": {
    "orka": {
      "type": "http",
      "url": "https://orka.example.com/mcp",
      "headers": { "Authorization": "Bearer ${input:orka-token}" }
    }
  }
}
```

To use a transaction token instead, send `"Txn-Token": "<token>"` in `headers` and
omit `Authorization`.

### Use your Orka sign-in

If you signed in with `orka auth login`, `orka auth token` prints your current token,
refreshing it first when it is near expiry; see the
[CLI reference](../reference/cli.md#sign-in-with-oidc). Claude Code can run it whenever it
connects, so the header doesn't go stale:

```json
{
  "mcpServers": {
    "orka": {
      "type": "http",
      "url": "https://orka.example.com/mcp",
      "headersHelper": "env -u ORKA_TOKEN orka auth token --server https://orka.example.com --format header-json"
    }
  }
}
```

Name the same server the client connects to with `--server`: a sign-in saved for any
other server is then refused, even after you later sign in elsewhere. Claude Code runs a
project's `headersHelper` only once you trust the workspace and times out the helper after
10 seconds, while Orka allows up to 30 seconds for an OIDC token refresh (including
config-lock waits). If a refresh exceeds Claude Code's timeout, refresh the saved token
outside Claude Code first and reconnect once it succeeds:

```bash
env -u ORKA_TOKEN orka auth token --server https://orka.example.com >/dev/null
```

For a client that reads the header from the environment, scope `ORKA_TOKEN` to that
client's invocation rather than leaving it exported in your shell:
`token="$(env -u ORKA_TOKEN orka auth token --server https://orka.example.com)" && ORKA_TOKEN="$token" <client>`.
That copy doesn't refresh, and if `ORKA_TOKEN` stays exported in the shell, `orka auth token` prints
it instead of your saved sign-in and bypasses its `--server` check; unset it before
switching servers or when it expires.

## Tools

Every tool takes an optional `namespace`. Namespace resolution, `--watch-namespace`,
and `--enforce-namespace-isolation` behave exactly as for the REST route.

| Tool | What it does | REST route it replays |
| --- | --- | --- |
| `list_agents` | List Agents (name, runtime, model, tools, readiness) | `GET /api/v1/agents` |
| `get_agent` | Describe one Agent | `GET /api/v1/agents/:name` |
| `create_task` | Run a prompt on an Agent, with an optional `workspace` and `session` | `POST /api/v1/tasks`; `GET /api/v1/agents/:name` only when `taskType` is omitted; `GET /api/v1/tasks/:id` only when it returns an MCP task |
| `get_task` | Status, pending approvals, plan progress, delivery and pull request | `GET /api/v1/tasks/:id`; `GET /api/v1/tasks/:id/approvals` while running |
| `list_tasks` | List Tasks, optionally by label selector | `GET /api/v1/tasks` |
| `wait_for_task` | Wait up to 50 seconds for a Task to finish or need a decision | `GET /api/v1/tasks/:id`, `GET /api/v1/tasks/:id/approvals` |
| `cancel_task` | Ask a Pending or Running Task to stop | `POST /api/v1/tasks/:id/cancel` |
| `list_pending_approvals` | Show a Task's approval requests | `GET /api/v1/tasks/:id/approvals` |
| `decide_approval` | Record a human's approve or decline decision | `POST /api/v1/tasks/:id/approvals/:approvalID/decision` |
| `get_task_result` | Read the result text in chunks | `GET /api/v1/tasks/:id/result` |
| `list_task_artifacts` | List uploaded artifacts | `GET /api/v1/tasks/:id/artifacts` |
| `get_task_artifact` | Read a text artifact in chunks | `GET /api/v1/tasks/:id/artifacts/:filename` |

`create_task` builds the same request as `POST /api/v1/tasks` with `type`,
`prompt`, `agentRef`, and the optional `timeout`, `workspace` (Task
`spec.workspace`), and `session` (`spec.sessionRef` with `append: true`, which
continues an existing Orka Session and records the Task's turns in it). Give `taskType` (`agent` for Agents with a CLI runtime, `ai` for
native Agents) to skip the Agent lookup; otherwise the caller also needs `get` on the
Agent. Omit `name` to generate one starting with `mcp-`.

`cancel_task` requests cancellation exactly like `POST /api/v1/tasks/:id/cancel`: the
controller then ends the Task as `Cancelled`, and its result and artifacts are kept.
The request returns before that, with the Task's current phase and whether this call
recorded the request.

### Approvals need a human

`decide_approval` records the decision under your identity, exactly like
`orka task approve`. It is annotated as destructive so clients ask before running it,
and its description tells the model to call it only after you have decided. Keep
tool confirmation on for it in your client. A model that may approve its own
delegated actions defeats the purpose of [human approval](human-approval-v2.md).

Clients that support the MCP Tasks extension can instead show the request to you
directly; see below.

## Long-running Tasks

`create_task` returns as soon as the Task exists. Use `wait_for_task` in a loop, or
use MCP Tasks if your client supports them. The server advertises both shapes:

- The **`io.modelcontextprotocol/tasks` extension.** When a request's `_meta`
  client capabilities declare the extension, `create_task` returns a task
  (`resultType: "task"`). `tasks/get` reports its status; once it completes it
  includes the `create_task` result. The extension reserves `failed` for JSON-RPC
  errors, so a failed Task is `completed` with an `isError: true` result, and a
  cancelled Task carries no result. While a human decision is pending the status is
  `input_required` and `inputRequests` holds one form elicitation per pending
  approval, keyed by approval ID, asking for `decision` (`approve` or `decline`)
  and an optional `reason`. Answer with `tasks/update`: `accept` records the chosen
  decision, `decline` declines the request, and `cancel` leaves it pending. Each
  answer is recorded through the REST decision route under your identity. An
  update that failed partway can be retried as sent: an answer matching a decision
  already recorded succeeds, and an update with any answer that contradicts one is
  refused before anything is recorded.
  `tasks/cancel` requests cancellation through `POST /api/v1/tasks/:id/cancel`.
- **2025-11-25 task-augmented calls.** A `tools/call` for `create_task` with
  `params.task` returns `{ "task": { ... } }`. `tasks/get` returns the task,
  `tasks/result` waits up to 50 seconds for the result and otherwise asks you to
  poll again, and `tasks/cancel` requests cancellation and returns the task with
  its current status. Answer approvals with
  `decide_approval`; the server sends no elicitation requests on this path. Only
  `create_task` supports task augmentation: `params.task` on any other tool is
  refused with `-32601` before the tool runs. A task-augmented `create_task` that
  creates no task answers with a JSON-RPC error, not a tool result. `params.task`
  is part of the 2025-11-25 revision only; a `2026-07-28` request that carries it is
  answered as if it did not.

In both shapes the task ID is returned only once `tasks/get` resolves it, so you can
poll at once. The server checks by reading the new Task under your identity; a
caller who may create Tasks but not read them still gets the ID. If the new Task
cannot be read within five seconds, the call returns an error that names the Task
instead of an ID (an error result under the extension, a JSON-RPC error for a
2025-11-25 call): read it with `get_task` rather than creating it again.

A result whose REST response is larger than 8 MiB cannot be read through MCP. A
finished task still reports the Task, with `resultUnavailable` naming the REST route
to read the result from, and `get_task_result` returns an error saying the same.

| Orka Task | MCP task status |
| --- | --- |
| `Pending`, `Scheduled`, `Running`, `Finalizing` | `working` |
| Running with a pending approval request | `input_required` |
| `Succeeded` | `completed` |
| `Failed` | `failed`; `completed` with an `isError` result under the extension |
| `Cancelled`, or being deleted | `cancelled` |

A task ID names the Task's namespace and name and pins its UID. A later Task created
with the same name is a different MCP task, and the old ID reports "task not found".
Cancellation is asynchronous: the task reports its current status until the
controller ends the Task as `Cancelled`.
Result reads, approval decisions, and cancellation carry the UID to the REST route, so
they never read, decide, or cancel a later Task that reuses the name.
MCP keeps no state of its own: every `tasks/*` call re-reads the Task with your
credentials, so a controller or API restart changes nothing. A finished task is never
reported without its output because a result read failed: `tasks/get` and
`tasks/result` return an error you can retry instead. `tasks/list` is not supported; use `list_tasks`.

## Output safety

Tool results are summaries, not raw API objects. Task summaries omit environment
variables, Secret references, transaction metadata, and runtime identifiers.
Prompts, status messages, approval details, results, and artifacts pass through the
same credential redaction Orka uses for durable memory, which removes bearer and
`Txn-Token` headers, JWTs, well-known API token shapes, credential assignments, and
signed URL parameters. Redaction is best-effort pattern matching, not a guarantee.

Results and artifacts are returned in chunks of at most 256 KiB (32 KiB by default).
The whole text is redacted before it is split, so a credential that crosses a chunk
boundary is still removed; `offset` and `nextOffset` refer to the redacted text.
Binary artifacts are refused; download them through the REST API. `list_agents` and
`list_tasks` return at most 50 items per page. `list_pending_approvals` and
`list_task_artifacts` are not paged and return at most 200 entries.

## Authorization

`POST /mcp` itself only authenticates. Each tool call is authorized by the route it
replays: the same SubjectAccessReviews for ServiceAccount callers, the same OIDC
subject and namespace policy, the same transaction-token scopes and `tctx`
constraints, the same Gateway and workspace-class checks, and the same refusal
before any effect. A denied call returns a tool error with the REST status, for
example `Orka API returned 403: ...`. See the
[authorization reference](../reference/api-authorization.md#mcp-tools) for the
permissions behind each tool.

Each replay is also recorded by the API's request logging and metrics under its REST
path, so audits see the same routes as for direct API use.

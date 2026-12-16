# 84. Let listed observer ServiceAccounts read across namespace isolation, and let RBAC decide

Date: 2026-12-10

## Status

Proposed. This record decides [#1655](https://github.com/orka-agents/orka/issues/1655): an operator-configured list of observer ServiceAccounts that may use a marked set of Orka's read routes in the watched namespace from their own namespace, with Kubernetes RBAC as the grant. The pull request that implements #1655 marks it Accepted.

- It refines API namespace isolation, which every installation has required since the static modes of [ADR 0018](0018-static-harness-modes-and-namespace-isolation.md) ([#306](https://github.com/orka-agents/orka/pull/306)). 0018 is superseded by [#568](https://github.com/orka-agents/orka/issues/568), but its namespace checks remain, and this record leaves 0018 unchanged.
- It supersedes three entries of [ADR 0065](0065-code-comment-decisions-api.md), for listed observers only:
  - **Namespace resolution precedence and isolation** (`api.Handlers.resolveNamespace`), which allows an authenticated caller only its own namespace. This record relaxes that on marked routes (sections 3 and 4).
  - **Everyone but verified ServiceAccounts is held to AHP privacy** (`api.ahpPerson`) and **AHP turn Tasks and Sessions are hidden from other people as 404** (`api.ahpTaskHidden`), which let every verified ServiceAccount keep the access RBAC grants it. This record holds observers to AHP privacy on every Orka route, and doesn't change what the same RBAC grants directly through the Kubernetes API (section 5).

  The rest of those entries, and every other 0065 entry, is unchanged. That includes **Namespace isolation refuses namespace-less identities** (`api.ResolveNamespace`), because no marked route uses `ResolveNamespace`. When this record is accepted, 0065's Status names the three entries and points here, and its index row reads "Accepted, partly superseded by 0084".
- It relies on [ADR 0043](0043-control-plane-mcp-server.md) (MCP tool calls replay REST routes) and [ADR 0044](0044-operator-workspace-access.md) (operator workspace access) as they are.
- It is off by default. With an empty list, the controller's behaviour and the rendered chart are unchanged. It adds no readiness gate, no runtime capability, no CRD and no storage `ContractRevision` change.

Line references are to `main` at `5ae82d4`.

## Context

### Isolation runs before RBAC

- Every controller requires a non-empty `--watch-namespace` and `--enforce-namespace-isolation=true` (`cmd/main.go:1061-1070`).
- Namespace resolution (`Handlers.resolveNamespace`, `internal/api/handlers.go:250-293`) allows only the watched namespace. Under isolation it also requires the caller's identity namespace to equal the resolved namespace, and returns 403 when they differ. `ResolveNamespace` (`internal/api/namespace.go:17-58`) applies the same rule for the chat and compatibility handlers.
- Route authorization (`checkExternalRoute`, `internal/api/external_authorization.go:352-387`) reads the route's policy from `externalAPIPolicies` (`:64`), resolves the namespace through `Handlers.resolveNamespace`, and only then submits one SubjectAccessReview per listed permission as the caller (`kubernetesResourceActionAllowed`, `internal/api/kubernetes_task_authorization.go:119`). Handlers, and the AHP privacy checks that wrap them, resolve the namespace again.
- So a ServiceAccount from another namespace gets 403 from isolation on every namespaced route, and a RoleBinding in the watched namespace that grants it `get tasks` is never consulted. Route authorization resolves no namespace for identity-only routes or the cluster-scoped GatewayClass routes. Identity-only handlers that read namespaced data, such as connections, resolve it themselves and keep isolation.

### Observers have no supported place to run

Audit collectors, oversight and policy monitors ([#1386](https://github.com/orka-agents/orka/issues/1386)), SIEM exporters and dashboard backends read Task evidence: the Task, its events, logs, trace and result. They write nothing, and they belong in their own namespace, apart from the agents they watch. Today's options are all worse than a grant:

- **Run the observer in the watched namespace.** It then shares the agents' namespace-wide grants and NetworkPolicies, and the agents can reach it.
- **Turn isolation off.** Static installations refuse to start that way, and it removes the protection for every caller.
- **Borrow a ServiceAccount in the watched namespace** by minting TokenRequest tokens for it. The observer then needs `create` on `serviceaccounts/token` there, a write-class grant, and Orka's logs record the borrowed identity instead of the observer's.

## Decision

### 1. Configuration

- A controller flag, `--namespace-isolation-observers`, takes comma-separated `<namespace>/<serviceaccount>` entries. It has no environment variable default, so only the controller's arguments set it. The matching Helm value is `controller.namespaceIsolation.observers`, a list that is empty by default. The chart renders the flag only when the list is non-empty.
- Each entry has exactly one `/`, a namespace that is a DNS-1123 label and a name that is a DNS-1123 subdomain. Startup fails on any of these, and never runs with part of the list:
  - an empty entry;
  - a wildcard character (`*`, `?`, `[`, `]`);
  - a missing part (`ns/`, `/name`);
  - a `:`, so a full `system:serviceaccount:` username and group names such as `system:serviceaccounts` or `system:authenticated` are refused;
  - surrounding whitespace;
  - a duplicate entry;
  - an entry in a namespace Orka itself uses: the watched namespace, the controller's own namespace, `--acp-runtime-namespace`, `--agent-host-namespace`, `--ahp-workspace-namespace`, `--acp-provider-proxy-namespace` when set, or `--task-webhook-signing-namespace` when a signing Secret is set.
- A ServiceAccount in the watched namespace already reaches every route, writes included, so listing it would suggest a read-only limit that doesn't exist. The other namespaces hold Orka's own components and credentials, or the workloads it runs for agents and people, and an observer exists to be separate from them. `validateTaskWebhookSigningNamespace` (`cmd/main.go:3040`) keeps the webhook signing namespace apart from Orka's namespaces in the same way.
- Entries name ServiceAccounts only: no users, groups, OIDC subjects or context-token principals.

### 2. Who is an observer

- An identity is an observer only when TokenReview authenticated it, its username parses as a ServiceAccount (the rule `verifiedServiceAccount` already applies, `internal/api/auth.go:113-128`), and the username equals `system:serviceaccount:<namespace>:<name>` for a listed entry, byte for byte.
- OIDC callers, GitHub sign-in sessions, context-token callers and TokenReview identities that aren't ServiceAccounts never match, whatever their names, groups or claims. Group membership never makes an identity an observer.

### 3. Which routes an observer may read

Observer reads are opt-in per route. Each policy in `externalAPIPolicies` carries an explicit observer-readable mark, and a route without it is never observer-readable. Nothing is derived from the method or the verbs alone.

- A route may carry the mark only when all of these hold:
  1. Its policy isn't `identityOnly` and lists at least one permission. It resolves one namespace from the request through `Handlers.resolveNamespace`, so it isn't cluster-scoped and isn't one of the multi-namespace usage routes.
  2. Its method is `GET`.
  3. Every permission's verb is `get`, `list` or `watch`.
  4. Its handler only reads. It reads Orka's stored records and Kubernetes objects, including Pod logs, through the Kubernetes API or Orka's stores. It starts no process, opens no connection or session into a workload, and writes no state, audit records included.
- `GET /api/v1/tasks/:id/files` fails condition 4. Its verbs are reads, but a copy out runs a helper process inside the live session workspace (ADR 0044), which is operator access, not observation.
- Two independent records pin the marked set, so a new mark needs a deliberate second change:
  - the hand-written authorization inventory (`externalAuthorizationInventory`), which 0065 keeps independent of the policy map;
  - the route table in `website/docs/reference/api-authorization.md`, which a test already checks against the map.

  A test fails when a marked route breaks conditions 1-3, when the marked set differs from either record, or when a route whose permissions name an operator workspace access subresource (`tasks/exec`, `tasks/files`) is marked. Condition 4 can't be tested from the table, so review has to check it whenever a route is marked or its handler changes.
- The first marked set is the Task record and its evidence: `GET /api/v1/tasks`, `GET /api/v1/tasks/:id`, and its `/events`, `/logs`, `/stream`, `/trace`, `/result`, `/artifacts`, `/artifacts/:filename`, `/plan` and `/approvals` routes. Their permissions are `get` and `list` on `tasks` in `core.orka.ai`.
- `GET /api/v1/tasks/:id/children` stays unmarked. It checks AHP privacy on the parent only, and `GetTaskChildren` filters the children it returns by context token and Gateway but not by `ahpTaskHidden`, so a readable parent could return another person's agent-host turn. An observer lists a Task's children through `GET /api/v1/tasks` with the `orka.ai/parent-task` label selector, which applies AHP privacy to each Task. Marking `/children` later needs its handler to apply `ahpTaskHidden` to every child in addition to its context-token and Gateway filters.
- Every other route stays unmarked. That includes Sessions, memories, Providers, Secrets, monitors, security scans, the Gateway routes, attention, the usage routes, chat and the compatibility routes. Marking another route later is an authorization change, with the same review, the same conditions and the same two records.

### 4. What is relaxed

- For an observer on a marked route, namespace resolution skips one comparison: the resolved namespace may differ from the identity's namespace. The rest of resolution still runs. The relaxation applies only when the resolved namespace is the watched namespace. An explicit other namespace still returns 403, and an omitted namespace still resolves to the watched one.
- The route authorization step decides once per request, from the route's mark and the authenticated identity, before any namespace is resolved. It records the decision in that request's own server-side state, which the authenticated identity doesn't share. The record never goes on the identity, which the TokenReview cache shares across requests with the same token. It never goes in a header or anything else the caller can set. The identity's namespace is never rewritten.
- The relaxation lives inside `Handlers.resolveNamespace` and depends only on that record. Route authorization, the AHP privacy checks (`ahpTaskCheck` and `ahpSessionCheck`, `internal/api/ahp_privacy.go:85-128`) and the handler therefore always get the same answer for the same request. No call site relaxes the comparison on its own.
- A request the step didn't mark never relaxes: internal `/internal/v1` routes, routes outside the table, unmarked routes, identity-only routes and the MCP endpoint itself. `ResolveNamespace` is unchanged.
- These checks don't change:
  - the internal caller namespace checks (`internalCallerAuthorizer.verifyNamespace`, `internal/api/internal_caller_authorization.go:50`);
  - approval decisions (`decideApproval` and `DecideTaskApprovalAs`, `internal/api/approval_handlers.go`);
  - the chat tool client's namespace check (`externalToolAuthorization.authorize`, `internal/api/external_tool_authorization.go:166`);
  - the compatibility router, which routes by the identity's namespace and refuses any other (`internal/api/compat_router.go:109-129`), so an observer calls the installation directly;
  - operator access caller rules, connection identity rules, Gateway-owned Task and session checks, and context-token scope checks.

### 5. RBAC decides

- `checkExternalRoute` submits the same SubjectAccessReviews as for any TokenReview caller: one per permission, in the watched namespace, with the observer's own username, UID, groups and extra. Whatever RBAC grants the observer in the watched namespace is the grant. That is usually a RoleBinding there, but any ClusterRoleBinding that applies to the observer counts too.
- A denied review, an error or an ambiguous result returns 403 before the handler runs. Orka doesn't cache review results, so a removed grant applies from the next request.
- Gateway-owned Task checks apply to an observer as to any caller, so reading a Gateway-owned Task also needs `get` on its Gateway (`internal/api/task_access.go:179`).
- An observer is held to AHP privacy on every Orka route: `ahpPerson` and `ahpTaskHidden` treat it like a person, not like a ServiceAccount in the watched namespace. It owns no agent-host turn and inherits no requester's or delegate's rights, so Orka's responses show it none. Each marked route applies that decision to every Task it returns, not only to the Task named in its path.
- **What Kubernetes grants directly.** The grant is ordinary RBAC, so it also works against the Kubernetes API, where none of Orka's checks run. `get` and `list` on `tasks` lets the observer read every Task object in the watched namespace directly, agent-host turns included: their spec, prompt included, and their status. So **observers are trusted for all Task CRD data in the watched namespace, and Orka additionally withholds agent-host turns on all of its own projections.** That grant gives nothing Orka keeps outside the Task object: events, results, artifacts and traces in Orka's stores, and workload logs. Those are reachable only through the marked routes, with AHP privacy applied. #1655 grants its observer `get tasks` with a RoleBinding, which already makes it such a trusted reader, so this record keeps the ordinary `get` and `list` grant on `tasks` rather than a permission the API server doesn't serve (Alternatives).
- Tests pin both paths. With the documented Role, an observer can read an agent-host turn Task through the Kubernetes API, while every marked per-Task route returns 404 for it and `GET /api/v1/tasks` leaves it out.
- MCP tool calls replay REST routes with the caller's credentials (ADR 0043). An observer's MCP tool gets what its replayed route gives. A tool that replays an unmarked namespaced route keeps today's isolation. `POST /mcp` itself is identity-only and resolves no namespace, so it admits an observer as it admits any authenticated caller, and only the replayed route decides each tool call. [#1655](https://github.com/orka-agents/orka/issues/1655) asks for 403 on `POST /mcp` with the watched namespace; because `POST /mcp` takes no namespace, that criterion applies to the replayed namespaced call: a tool that replays an unmarked namespaced route in the watched namespace returns 403 from isolation, and a read tool that replays a marked route behaves like its REST route. The implementation adds no MCP-specific rule.

### 6. Audit

- Each request the relaxation is applied to logs one structured Info line with a fixed message. The line carries the username, the identity namespace, the requested namespace and the route (method and registered path). It carries the route authorization decision (whether the route's SubjectAccessReviews allowed it) and the response status as separate fields, so a later handler denial, such as the Gateway `get` check or an AHP 404, is never recorded as a successful read. It is written when the response status is known, or when a stream opens, so refused attempts are counted too. It carries no token, query string or body.
- Requests isolation refuses keep today's denial log.

### 7. Failing closed

- A malformed list fails startup.
- An empty list makes no identity an observer, so every check runs as today.
- An unmarked route gets no namespace relaxation. A namespaced one keeps today's isolation. Identity-only routes such as `POST /mcp`, and the cluster-scoped routes, resolve no namespace and behave as they do today for every caller. A route without a policy is refused, as today.
- An identity that doesn't match an entry exactly gets isolation as today.
- A namespace other than the watched one returns 403.
- A SubjectAccessReview that fails or gives no usable answer returns 403.
- Every namespace resolution in a request gives the same answer, so a privacy check can't skip itself on a resolution error that the handler doesn't see.
- When TokenReview can't authenticate the caller, authentication fails as today and no observer decision is made.

### 8. Documentation

Under [ADR 0062](0062-code-carries-no-comments.md) the code carries no comments. The rule, the marked routes, their limits and the RBAC an operator adds are documented in `website/docs/reference/api-authorization.md`, the namespace isolation section of `website/docs/concepts/security.md`, `website/docs/reference/configuration.md` and the chart README source, `cmd/build/helmify/static/README.md`.

## Alternatives considered

- **Run the observer in the watched namespace, turn isolation off, or borrow a ServiceAccount there.** Rejected for the reasons in Context.
- **Let RBAC alone decide for every ServiceAccount.** Rejected. Isolation is a second fence that doesn't depend on the watched namespace's RBAC. A RoleBinding there to a broad group such as `system:serviceaccounts` or `system:authenticated` would open the namespace to every ServiceAccount in the cluster. The list keeps the decision of who may cross with whoever runs the controller.
- **Allow groups, wildcards or whole namespaces.** Rejected for the same reason, on a smaller scale.
- **Admit every `GET` route whose verbs are reads.** Rejected. That admits by default, so a future read-verb route that acts on something, as `GET /api/v1/tasks/:id/files` does, would open to observers with nothing to flag it. Opt-in marks keep each route a reviewed decision.
- **Exempt observers from AHP privacy, as ServiceAccounts in the watched namespace are.** Rejected for now. Agent-host turns belong to people, and a reader from outside the namespace shouldn't get more of them than the namespace's own people do. A later record can open them to observers if oversight needs them.
- **Grant observers through a CRD.** Rejected. It would need admission, status and its own RBAC to stop a tenant from listing itself. The list changes rarely and belongs to the installation, like `--outbound-access-trusted-gateway-services`.
- **Authorize the marked routes with a dedicated virtual permission, such as `get` on `tasks/observe`.** Deferred to a later record. The API server doesn't serve that subresource, so it grants no direct read, the pattern ADR 0044 uses for `tasks/exec` and `tasks/files`. It suits a reader that must not see raw Task data, which the observer here isn't, and it changes #1655's RoleBinding, acceptance criteria and security model. It works only as a distinct grant: the reader holds no raw Task permission, including any inherited through groups or ClusterRoleBindings, and the marked routes never fall back silently from it to raw `get` or `list` on `tasks`.
- **Allow an observer's writes when RBAC grants them.** Rejected. Writes aren't observation, so they keep isolation.
- **One controller serving many namespaces ([#630](https://github.com/orka-agents/orka/issues/630)).** Broader than this needs. This record neither depends on it nor rules it out.

## Consequences

- An observer runs in its own namespace, and Orka's logs name its own identity. The grant is ordinary RBAC that cluster tooling shows.
- A read grant gives more than the Kubernetes object. Through the marked routes, `get tasks` in the watched namespace also gives a Task's events, logs, stream, trace, result, artifacts, plan and approvals.
- SubjectAccessReview evaluates all of the observer's RBAC, including its groups and ClusterRoleBindings. A binding to `system:serviceaccounts`, `system:serviceaccounts:<observer namespace>` or `system:authenticated`, or a cluster-wide read ClusterRole held by the observer, also grants a listed observer the marked routes. Operators should check those bindings before listing one. ServiceAccounts that aren't listed are unaffected.
- Through Orka, an observer sees no agent-host turns. Through the Kubernetes API, its Task grant shows them, so listing an observer and granting it Task reads trusts it with every Task object in the watched namespace.
- Listing an observer also trusts everyone who can act as its ServiceAccount: whoever can create Pods that run as it, or mint or read tokens for it, in its namespace. That namespace should hold only the observer's own workloads.
- Audit log volume grows with observer traffic.
- Changing the list needs a controller restart. A removed grant applies from the next request, but long-lived reads already open keep running until they end: `/stream`, and `/logs` with `follow=true`. Both were authorized when they opened. When access must end at once, remove the grant or the list entry and then restart the controller, which closes every open stream; reconnects are then authorized afresh and refused.
- What has to stay true: every marked route meets section 3, its policy names the permissions the route always needs, and the two records in section 3 match the marks. Any further check its handler makes, such as `get` on the owning Gateway, is a SubjectAccessReview as the caller, never an identity-namespace comparison. Review checks condition 4 whenever a route is marked or its handler changes.

## Impact on existing installations

- Nothing changes until the list is set. With the default, the chart renders the same controller arguments, the controller behaves as before, and existing isolation tests pass unchanged.
- No CRD, storage, admission or controller RBAC change. The controller already creates SubjectAccessReviews.
- API: no new route, field or error shape. For a listed observer only, marked routes in the watched namespace answer from RBAC instead of isolation's 403. Every other caller and route is unchanged, `/children` included.
- Migration: none. Nothing is stored, so enabling or removing the list leaves no state behind.
- To opt in, check who can create Pods or tokens in the observer's namespace, then add the observer to `controller.namespaceIsolation.observers`. Then grant its ServiceAccount `get` and `list` on `tasks` in the watched namespace with a Role and a RoleBinding there, plus `get` on `gateways` in `gateway.orka.ai` if it must read Gateway-owned Tasks. The documentation's RoleBinding example carries this warning beside it:
  - The RoleBinding lets the observer read every Task spec and status in the watched namespace directly through the Kubernetes API, agent-host prompts included (section 5).
  - For the Tasks Orka shows it, the marked routes also expose evidence that isn't in the object, such as logs and artifacts.
  - Removing the observer from Orka's list doesn't revoke its Kubernetes grant.
- To opt out, remove the RoleBinding and any other binding that grants the observer Task reads (Consequences), then restart the controller to close `/stream` and `/logs` with `follow=true` reads already open. That ends both paths. Removing only the entry and restarting ends the observer's reads through Orka but leaves its direct Task reads in place.
- A Helm rollback moves the chart and the image together and drops the flag. Rolling back only the controller image needs the value removed first, because an older controller refuses to start with an unknown flag.

## Known limitations and open questions

- Only ServiceAccounts can be listed. An observer outside the cluster that signs in with OIDC can't be. A later record could add exact `issuer#subject` entries.
- Only Task routes are marked. Sessions, monitor records and security findings would need their own review, and so would `GET /api/v1/tasks/:id/children` once its handler filters each child (section 3).
- Through Orka, observers see no agent-host turns. Through the Kubernetes API, the Task grant this record uses shows them (section 5). A reader that must not see raw Task data can't be served by this record; it needs the deferred virtual-permission grant in Alternatives.
- Relaxed requests are visible in logs only, with no metric.
- Each controller watches one namespace, so an observer that reads several installations has to be listed in each.

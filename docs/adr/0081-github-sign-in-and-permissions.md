# 81. Sign in with GitHub and act with your GitHub permissions

Date: 2026-12-04

## Status

Proposed. Extends [ADR 0037](0037-github-sign-in.md) and takes up two items from its "Not in this record" list: dashboard sign-in through GitHub's web flow, and mapping GitHub teams to Orka roles. GitHub becomes the primary way people sign in to Orka. OIDC sign-in stays available for organizations that sign in through their own identity provider, and ServiceAccount tokens stay as they are.

## Context

- `orka login` runs GitHub's device flow against the operator's GitHub App (`StartDeviceFlow` and `PollDeviceFlow` in `internal/githubauth/githubauth.go`, used by `cmd/cli/login.go`). It sends the resulting tokens once to `POST /api/v1/auth/github`. There, `SignInWithGitHub` (`internal/api/github_signin.go`):
  - checks that the token belongs to Orka's own App;
  - rotates the refresh token once;
  - requires active membership of an allowed org or team (`githubauth.Client.RequireMember`);
  - links the GitHub account as a Connection;
  - issues an `orka_s_` session. The session is stored only as a hash and lasts `SessionTTL`, twelve hours.

  `RenewSession` refreshes the held GitHub token and checks membership again.
- A GitHub session reaches only the routes in `githubSessionRoutes` (`internal/api/external_authorization.go`): the caller's own links, agent host and AHP tokens. `checkExternalRoute` returns 403 for every other route, so a signed-in person can't list Tasks, start a Task or touch a RepositoryMonitor.
- `checkExternalRoute` runs SubjectAccessReviews only for TokenReview callers. OIDC callers skip them, so every allowed OIDC subject has the whole API in its namespace (#1037).
- The dashboard has only token paste (`ui/src/routes/login.tsx`), or a token handed over by `orka dashboard` in the URL fragment. The token is persisted in browser storage (`ui/src/stores/auth.ts`).
- Orka checks a person's GitHub repository permission in one place, for webhook senders: `repositoryMonitorCommandActorPermission` (`internal/api/github_monitor_commands.go`) reads `GET /repos/{owner}/{repo}/collaborators/{username}/permission` with the monitor's token.
- Membership is checked:
  - at sign-in;
  - at renewal;
  - by each agent host when its GitHub token is refreshed, which happens at most every eight hours (`AgentHostReconciler`, through `agentHostMembership` in `cmd/main.go`).

  Nothing reacts to a person leaving an org between those points.
- `/webhooks/github` (`HandleGitHubWebhook`) already verifies `X-Hub-Signature-256` with the webhook secret and handles pull request and comment events.

People who work on a repository already have a role for it on GitHub. Orka should let them act on that repository's monitors and Tasks with that role, rather than ask an operator to restate it in Kubernetes RBAC for every person.

## Decision

### 1. Browser sign-in through the App's web flow

The dashboard gets a "Sign in with GitHub" button. The API runs GitHub's web flow for the same GitHub App, as a confidential client.

1. `GET /api/v1/auth/github/web/start?return=<path>` is unauthenticated and shares the sign-in rate limit. It creates a sign-in attempt:
   - a 32-byte random `state`;
   - a PKCE `code_verifier` and its S256 `code_challenge`;
   - the return path, accepted only if it is a same-origin path, with the rules `takeLoginReturn` applies today;
   - a ten-minute expiry.

   The attempt is kept server-side, in a bounded in-memory map on the replica that started it, and addressed by a hash of `state`. A callback that reaches another replica fails with "sign-in expired, try again". With more than one API replica, the Ingress or Service must give the start and callback paths session affinity. Attempts last ten minutes and are single-use, so they don't need the session store. The browser gets only `state`, in a `__Host-orka_signin` cookie (`HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/`, ten-minute `Max-Age`). The response redirects to GitHub's `/login/oauth/authorize` with `client_id`, the configured `redirect_uri`, `state`, `code_challenge` and `code_challenge_method=S256`. A GitHub App takes no `scope` parameter.
2. `GET /api/v1/auth/github/web/callback` requires:
   - the `state` query value to equal the cookie;
   - an attempt to exist for it;
   - the attempt not to have expired or been used.

   It consumes the attempt, so a `state` works once, and clears the cookie. It then exchanges `code`, the client secret and the `code_verifier` with GitHub. Any mismatch or GitHub error ends the attempt and returns to the login page with a fixed message.
3. The exchanged tokens go through the same core as `POST /api/v1/auth/github`:
   - the App check;
   - membership;
   - linking the Connection;
   - the host rule from ADR 0037. The dashboard shows ADR 0036's disclosure, and a browser sign-in starts a host only when the person ticks it.

   The callback can't take a refresh token from a client, so it rotates the one GitHub returned and confirms the token's expiry as the CLI path does.
4. The session goes into a `__Host-orka_session` cookie (`HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/`, `Max-Age` equal to the session's remaining life). It is never placed in the URL, the page or browser storage. The callback then redirects to the return path.

**Renewal.** The dashboard calls `POST /api/v1/auth/session/renew` with the cookie before expiry. Renewal runs today's checks: refresh from custody, same account, membership. The response replaces the cookie, and a refused renewal clears it. `DELETE /api/v1/auth/session` revokes the session and clears the cookie.

**Cookie requests and CSRF.** The API accepts the session cookie only on `/api/v1` requests to the API's own origin. Every unsafe method (POST, PUT, PATCH, DELETE) authenticated by the cookie needs two things:
- an `Origin` header equal to the configured dashboard origin;
- the request header `X-Orka-Request: 1`. A cross-site form can't set it, and a cross-origin script can't send it without a CORS preflight, which the API doesn't grant.

`SameSite=Lax` keeps the cookie off cross-site subrequests. Bearer tokens in `Authorization` work as today, for the CLI and for pasted ServiceAccount tokens. A request that carries both is refused.

**Where each secret lives:**

| Secret | Where | Lifetime |
| --- | --- | --- |
| GitHub user access and refresh tokens | Sealed Connection custody (ADR 0033, 0037), never in the browser | Eight-hour access and six-month refresh tokens, as GitHub issues them |
| PKCE verifier and `state` | The sign-in attempt record; `state` also in the attempt cookie | Ten minutes, single use |
| Orka session | Hash in the session store; the raw value only in the `HttpOnly` cookie or the CLI's configuration file | Twelve hours, renewable |
| Installation tokens used for permission lookups (section 2) | Process memory for one lookup | Minted per lookup, never cached or logged |

The web flow needs the App's callback URL to be configured. Orka takes `controller.githubSignIn.redirectURL` and refuses to start the flow without it.

### 2. Authorization from GitHub

A GitHub session is authorized by the same SubjectAccessReview path that ServiceAccount callers use today. On top of that, a repository rule covers repository-scoped actions.

**A Kubernetes identity for each person.** For each request, Orka builds a subject for a GitHub session:
- user `github:<numeric user id>`;
- group `github:members` for an active member of an allowed org or team, which is the sign-in condition;
- group `github:team:<org>/<slug>` for each team in the role map (below) where the person is an active member.

Orka asks only about configured teams and never lists a person's teams. Membership is read through the App's installation token with `GET /orgs/{org}/teams/{slug}/memberships/{username}`. `{username}` is the current login for the session's numeric ID.

**Read.** The chart binds `github:members` to a Role in the sign-in namespace. The Role grants `get` and `list` on Tasks, RepositoryMonitors and their runs, items and events, Agents and Tools. Any active member can then see what Orka is doing. It doesn't grant Sessions. These keep their own owner rules:
- Connections, AHP tokens, agent hosts and approval decisions keep their owner checks.
- Exec, file access and other operator-access routes stay limited to whatever RBAC grants. Membership alone never grants them.

**Requester stamp.** A Task created by a GitHub session gets `spec.requestedBy` with issuer `https://github.com` and subject the numeric user ID. Today `requesterFromUserInfo` and `stampTaskRequesterFromUserInfo` in `internal/api/transaction_metadata.go` stamp only OIDC and context-token callers; this extends them to GitHub sessions. The person's identity is that pair, never the login.

**Sessions and their transcripts.** A Session holds a conversation, so membership doesn't open it. The rule covers every Session route:
- `GET /api/v1/sessions/:id`, which returns the transcript;
- the `events`, `stream` and `native` endpoints;
- cancel and delete;
- the `GET /api/v1/sessions` list.

A GitHub session may use a Session when one of these holds:
- **Requester:** a Task in the namespace whose `spec.sessionRef.name` names the Session has `spec.requestedBy` equal to the caller's issuer and subject.
- **Repository write:** such a Task has `spec.workspace.gitRepo`, and the caller has `write` or higher on that repository under the repository rule below.
- **RBAC:** a SubjectAccessReview as the caller's `github:` subject allows the route, for example through a mapped team's role.

Further rules:
- A Session that no Task with a repository references is open only to its requester, plus RBAC.
- A Session no stamped Task references, such as one created before this change, is open only through RBAC.
- The list returns only the Sessions the caller may read.
- Creating a Task with `spec.sessionRef` needs the same access to that Session, so continuing a Session can't be used to read it.
- ServiceAccount callers are unchanged. They still need RBAC on `sessions`.

**Act on a repository.** Some routes act on one repository's work. For those, a GitHub session is allowed when the person's GitHub permission on that repository meets the route's level, whether or not RBAC would allow it:

| Route permission | Target repository | Needs |
| --- | --- | --- |
| `create` `tasks` with `spec.workspace.gitRepo` set | that repository | `write` |
| `update` `tasks/cancel`, `delete` `tasks`, `update` `tasks/approvals` | the Task's `spec.workspace.gitRepo` | `write` |
| `create` `repositorymonitors/runs`, `create` `repositorymonitors/commands` | the monitor's `spec.repoURL` | `write` |
| `create`, `update`, `delete` `repositorymonitors` | the monitor's `spec.repoURL`, before and after an update | `maintain` |

`admin` meets every level. The permission comes from `GET /repos/{owner}/{repo}/collaborators/{username}/permission`, read with an installation token of the operator's App for that repository's owner. This is the call `repositoryMonitorCommandActorPermission` makes today, moved into `internal/githubauth`, and both paths use it. Lookups always go through the App's installation token, never through the person's own GitHub token. The App must therefore be installed on every org whose repositories people act on. Where it isn't, people there get no repository permission, only what RBAC grants.

Fail-closed rules for repository-scoped routes:
- A Task without a repository isn't repository-scoped. It needs RBAC.
- A repository outside github.com, or one the App isn't installed on, gives no repository permission.
- The Agent `use` check and the other checks handlers make still run, as the person's `github:` subject.

**Cluster-wide roles from teams.** The chart takes a role map:

```yaml
controller:
  githubSignIn:
    roles:
      - team: example-org/platform
        role: admin       # Agents, Providers, ExecutionWorkspaceClasses, Tools, all monitors
      - team: example-org/oncall
        role: operator    # Tasks and monitors in the namespace, whatever the repository
```

The chart renders each entry as a binding of `github:team:<org>/<slug>` to an Orka ClusterRole. It binds `admin` at cluster scope for cluster-scoped kinds and in the sign-in namespace for the rest. The map is the only way a GitHub session gets write access beyond the repository rule. A mapped team's role isn't limited by its members' repository permissions: an `operator` team can cancel a Task on a repository where a member has only `read`. Mapping a team is the operator's explicit choice to grant that. Operators who prefer it can bind `github:` users and groups in their own RBAC directly.

**Sign-in still gates everything.** Every request first needs a live session, and a session needs active membership of an allowed org or team. The `githubSessionRoutes` allow-list goes away, and SubjectAccessReview plus the repository rule replace it.

### 3. A short permission cache, and revocation from webhooks

Each API replica caches lookup results, never tokens:
- `(user id, team)` membership and `(user id, repository)` permission;
- positive results for five minutes;
- "no permission" and "not a member" for one minute;
- at most 10,000 entries, evicting the least recently used;
- errors are never cached.

A lookup that fails (network, 5xx, rate limit, an unparseable answer) denies the request with 503, as sign-in does. An unknown permission is never treated as `read`.

The App's webhook adds these events to `/webhooks/github`, with the same signature check:

| Event | Action |
| --- | --- |
| `organization` `member_removed`, `membership` `removed` | For an org or team in the sign-in allow-list: revoke every session of that GitHub user ID. Always: drop the user's cache entries. |
| `membership` `removed` for a mapped team, `team` `deleted` | Drop the matching team entries. |
| `member` `removed` or `edited`, `team` `removed_from_repository` | Drop permission entries for that repository (for the user, or all of them for a team change). |
| `installation` `deleted` or `suspend` | Drop all entries for that installation's owner. |

Session revocation goes through the session store, so it takes effect on every replica at the next request. Cache drops are local to the replica that received the event, and other replicas follow within the cache TTL. The guarantees, then:
- removal from an allowed org or team ends access at once;
- a lowered repository or team permission ends within five minutes;
- with no webhook, a lowered permission still ends within five minutes, and a removed membership ends within one session lifetime, as under ADR 0037.

Revoking by subject needs a new `AuthSessionStore` method, `RevokeAuthSessionsForSubject(ctx, issuer, subject, at)`. It is a mandatory obligation, so `storagev1.ContractRevision` goes up by one, with a `storagetest` case.

### 4. How it fits with ServiceAccounts and OIDC

- **ServiceAccount (TokenReview) callers:** unchanged. SubjectAccessReview as the ServiceAccount.
- **GitHub sessions:** SubjectAccessReview as the `github:` subject above, plus the repository rule.
- **OIDC callers:** unchanged by this record. They still skip SubjectAccessReview until #1037 lands. The authorizer added here takes any caller's Kubernetes subject, so #1037 only has to give OIDC callers a subject: their username and groups, with an issuer prefix from #1410. Its flag then turns the same path on for them. The `github:` prefix is reserved for GitHub sessions, and #1410's prefixes must not produce it.
- **Composition:** one request has one caller type. Orka never merges a GitHub session with an OIDC token or a ServiceAccount token, and a request that carries two credentials is refused.
- **Enterprises:** dex or another OIDC provider in front of GitHub still works through the OIDC path. It gets the GitHub repository rule only if it signs in natively instead.

## Consequences

- People can use Orka from the dashboard with only a GitHub account in an allowed org, and act on the repositories they already work on, with no per-person RBAC.
- Sessions become private to their requester and the repository's writers. Broader Session access for GitHub sessions comes only from RBAC, through a mapped team or an operator's own binding.
- A person can't do more through Orka on a repository than GitHub lets them do there. Through the role map, a team can do more than its members' repository permissions; that is the operator's choice.
- Each repository-scoped action can cost a GitHub API call per person and repository every five minutes, on the App installation's rate limit. A rate-limited lookup denies the action instead of guessing.
- The App must be installed on every org whose repositories people act on, with read access to members. Webhook-driven revocation needs the App's webhook pointed at `/webhooks/github`, with organization, membership, member, team and installation events.
- A new cookie-authenticated surface on the API, with an Origin check and a required request header for unsafe methods.
- The session store contract gains a mandatory method.

### Alternatives considered

- **Keep token paste and have the CLI mint dashboard sessions.** It's simple, but every person needs the CLI, and the token ends up in browser storage.
- **Store the session in browser storage instead of a cookie.** It needs no CSRF handling, but any script injected into the dashboard could read it. With an `HttpOnly` cookie and the request-header check, a stolen session can't be carried off by script.
- **Authorize from the person's own GitHub token.** It needs no App installation per org. But it puts every API request behind a refresh from custody, and it reads permissions through a token the person also hands to their agent host.
- **Express repository permission as Kubernetes RBAC.** A sync loop could write a RoleBinding per person and repository. That copies GitHub's state into the cluster, goes stale between syncs, and grows with people × repositories.
- **Keep the route allow-list and add routes to it.** Each addition would be a new hand-written rule with no SubjectAccessReview behind it. One SubjectAccessReview path for every caller type is easier to audit.
- **Device flow in the dashboard.** It works without a callback URL, but it asks people to copy a code in a browser that can simply redirect.

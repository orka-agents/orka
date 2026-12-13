# 90. Run agent Tasks as the signed-in GitHub user

Date: 2026-12-12

## Status

Proposed. Lets a person who signs in with `orka login` create and follow their own agent Tasks,
and lets those Tasks clone, push, open pull requests and work on pull requests as that person,
through two GitHub links instead of a Secret:

- a **reach** link, from an OAuth App, which acts wherever the person can, with no App
  installed on the target account. By default this is a shared public OAuth App that any
  installation can use; an operator can bring their own;
- an optional **badge** link, from a shared public GitHub App, which Orka prefers wherever it
  can see that App installed for the person, so GitHub shows the App's badge on their activity.

Neither token bounds what a Task does; Orka does. Every forge operation is checked in the
controller against the Task's repositories and pull request and against per-action autonomy
levels, is audited, and carries a disclosure line where it posts text.

It amends [ADR 0037](0037-github-sign-in.md) on who may sign in, which App a personal install
signs in with, who runs the device flow, whether sign-in needs agent hosts, and which routes a
session reaches. It amends [ADR 0033](0033-user-connectors.md) with public-client providers,
with one more consumer of a Connection (the credential broker, which forwards publisher
operations without releasing the token), and, for these Tasks only, with autonomy levels that
replace its default of asking before every write. Both records stay as written. Container
Tasks, RepositoryMonitors, the installation's operator App, agent hosts and model credentials
are unchanged.

## Context

- `orka login` already runs the device flow against the operator's GitHub App, issues a 12-hour
  Orka session, and links the person's expiring GitHub App user token as a sealed Connection
  (0037). Three gaps keep one person from running Orka for themselves:
  - Sign-in admits only active members of allowed orgs or teams, and the sign-in provider must
    serve agent hosts (`signInProvider` in `internal/api/github_signin.go`; the chart's
    `orka.githubSignInEnabled` helper requires `controller.agentHosts.github`).
  - A session reaches only the routes for its own links and agent host (`githubSessionRoutes` in
    `internal/api/external_authorization.go`). The API stamps `spec.requestedBy` only for OIDC
    and context-token callers, so no Task carries a GitHub identity.
  - A workspace credential reference can only name a Secret (`WorkspaceCredentialReference` in
    `api/v1alpha1/task_runtime_types.go`). The broker releases it to the publisher one operation
    at a time (`internal/api/acp_credential_broker.go`), frozen when the attempt is queued
    ([ADR 0089](0089-frozen-workspace-credential-authority.md)). Nothing ties it to the
    requester.
- The rest exists. The credential source (`internal/connectors/credential/source.go`) refreshes
  a Connection single-flight within one process and checks it against a frozen UID, generation
  and grant. The GitHub built-in tools already run in the controller under the requester's link
  (0033), and already hold a call to the Task's repositories
  (`internal/tools/github_helpers.go`). The controller already finds a requester's one Ready link
  to a provider and keeps a delegated child to its parent's repositories
  (`internal/controller/connection_freeze.go`).
- Paths around a narrow API exist today:
  - Callers other than TokenReview skip the SubjectAccessReviews in `checkExternalRoute` and
    `authorizeKubernetesTaskCreate`.
  - The delegation tool can name any Secret for a child, or pick one up by a well-known name
    (`internal/tools/delegate_task.go`, `secret_resolution.go`).
  - Any provider's link reaches a Pod or an arbitrary URL in three ways: through
    `--ahp-workspace-connector-provider`, which writes it into AHP workspaces; through connector
    tools with an HTTP source or `http.forward`; and through whichever provider declares the
    GitHub built-ins, for any caller who links it.
- GitHub has two kinds of user token, and neither is enough alone:
  - A GitHub App user token acts only where the App is installed, intersected with the person's
    access. GitHub shows the person's avatar with the App's badge, enforces the App's
    fine-grained permissions, and expires the token after eight hours. An outside contributor's
    upstream, `<upstream-org>`, may never install an App, so this token can't comment on, review
    or open a pull request there. Without the App's private key, the only way to see where it is
    installed is the person's own installation listing, which shows only accounts and
    repositories the person has explicit permission on: their own, their orgs' and their
    collaborations.
  - An OAuth App user token acts wherever the person can, within its scopes: `public_repo`
    reaches every public repository, `repo` every other one, and a push that adds or changes
    workflow files needs `workflow`. It carries no badge, so its activity looks like the person's
    own. An org with OAuth app access restrictions, which GitHub turns on by default for new
    orgs, keeps an unapproved OAuth App from its private resources and from writes to its public
    ones. An OAuth App can issue expiring tokens with refresh tokens, and a sign-in that requests
    `offline_access` gets one even when the App isn't configured for them
    ([GitHub docs](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/authorizing-oauth-apps)).
    GitHub keeps at most ten tokens per person, App and scope set, and an eleventh issuance
    revokes the oldest. It also creates at most ten tokens an hour per person, App and scope set,
    after which it shows a re-authorization prompt instead.
  - GitHub accepts at most 50 device-code submissions an hour per App, across everyone who uses
    that App's client ID.
  - Tokens of either kind from the device flow refresh without a client secret, and a refresh
    invalidates the old access and refresh tokens.
- An installation runs its own private operator App for bot work: installation tokens
  ([#1233](https://github.com/orka-agents/orka/pull/1233)), monitors and webhooks.
- An earlier draft, [#1535](https://github.com/orka-agents/orka/pull/1535), authorized sessions
  across the API by repository permission. Its review found Session-transcript and Secret
  exposure, and it closed unsettled. This record takes only a person's own Tasks.

## Decision

### 1. Sign-in for a personal install

- `--github-sign-in-allowed-users` (Helm `controller.githubSignIn.allowedUsers`) lists numeric
  GitHub user IDs. A sign-in, an invite, a renewal or an agent-host refresh (0036) passes when
  the token's account is listed, or when 0037's org or team rule passes. Logins aren't
  accepted, because they can be renamed and reused. A listed user needs no membership call.
- With all three lists empty, everyone is refused, and the controller and chart refuse that
  configuration, as today. A refusal tells the person their numeric ID so an operator can add it.
- The sign-in provider no longer has to serve agent hosts. A personal install signs in through
  its reach provider (section 3):
  - The CLI starts the sign-in at an unauthenticated route, rate-limited as 0037's is. Orka runs
    the device flow itself and returns the code, the URL and the installation's identity, which
    the CLI shows. The CLI then waits on the same route, with a one-time handle only it holds,
    for the outcome and the session token.
  - 0037's checks apply, except that Orka doesn't redeem the refresh token at sign-in: it
    received the pair from GitHub itself, so the redemption proves nothing and would spend one of
    GitHub's hourly token creations. Orka takes the identity from GitHub and applies the
    allow-lists. Where the provider has a client secret, the check-token API also confirms the
    token is that App's.
  - A person can list their sessions and revoke them all with `orka logout --all`.
  - When orgs or teams are configured, the sign-in also requests `read:org`, which an OAuth
    token needs to read membership.
- When `controller.agentHosts.github` is off, the chart renders that provider from
  `controller.githubSignIn.oauthApp`, with `--github-sign-in-create-hosts=false`. Its client ID
  defaults to the shared reach App's, and its client-secret Secret is optional. Installs that
  sign in through the agent-host provider today keep it, and their people add a reach link with
  `orka connect` (section 3).
- Removing an ID ends API access within one session lifetime, as leaving an org does.

### 2. A session creates and reads its own Tasks

- A GitHub session reaches these Task routes, in the sign-in namespace: create, list, get, logs,
  events, stream, result, artifacts, cancel, and listing and deciding approvals. It never
  reaches exec, files, fork, delete, Sessions, or any other route beyond 0037's. An open stream
  ends when the session expires or is revoked.
- Every authorization check the API makes for a session, at the route and inside handlers, is a
  SubjectAccessReview as user `github:<numeric id>` with no groups, not even
  `system:authenticated`. A session never takes the pass that non-TokenReview callers get today,
  and an unknown identity type is denied. On create, this includes the Agent, Provider and
  workspace-class `use` reviews, which run for sessions even when
  `--agent-use-authorization-enabled` and `--provider-use-authorization-enabled` are off. Any
  error denies.
- The subject is short so RoleBindings stay readable. Orka maps no other identity to `github:`;
  a cluster whose own authenticator issues `github:` usernames needs another prefix there. The
  controller refuses to start with an OIDC or context-token issuer of `https://github.com`, so
  only a GitHub session can produce that requester.
- When `controller.githubSignIn.taskAccess.agents` names Agents, the chart renders a Role in the
  watch namespace and binds it to each `allowedUsers` entry. The Role has the verbs these routes
  need and `use` on those Agents only. Otherwise the chart grants nothing, and an operator writes
  the bindings, as for org and team members. Nothing maps GitHub orgs or teams to groups.
- A session acts only on Tasks whose `spec.requestedBy` names its issuer and subject and whose
  sealed requester stamp verifies. Lists are filtered to those, and any other Task, including one
  whose stamp is still pending, is not found.
- On create, the API stamps `spec.requestedBy` with issuer `https://github.com`, the numeric ID
  as subject and the login as username. It sets the source annotation and seals the requester
  stamp, as it does for OIDC callers. If sealing fails, it deletes the Task and returns an
  error, so a session never owns a Task it can't see. Only the controller can compute that
  stamp, so ownership and link use don't rest on provenance admission, which is unchanged.
- Some rules bind every Task whose `spec.requestedBy` has issuer `https://github.com`, whether
  or not its stamp is sealed yet:
  - It must be an agent Task.
  - It must name no Secret anywhere: not `secretRef`, an env Secret reference, a workspace
    credential reference with source `Secret`, or commit signing.
  - It must set no `sessionRef`, `priorTaskRef` or `schedule`.
  - Its `agentRuntime` may only narrow the Agent's tools and Bash access, never widen them, so
    it can't reach a namespace Tool the Agent doesn't list. Its `forgeActions` may only lower
    the Agent's (section 7).
  - It can't delegate. Its agent gets no tool that creates Tasks, and a Task with a parent Task
    is refused.
  - Its agent gets no tool that reaches a forge with a workspace credential Secret. A tool that
    reads one, such as `merge_pull_request`, refuses a `RequesterConnection` reference, so every
    forge operation the Task makes goes through sections 5 to 7.
  - Only its verified requester decides its approvals, not only permission approvals. An
    operator can still cancel it.
- The API refuses a Task that breaks these rules at create, and the controller refuses to
  dispatch one and fails it closed. Delegation, including the delegation tool's Secret
  discovery, therefore can't add what the session couldn't.

### 3. Two GitHub links: reach and badge

`ConnectorProvider` gains `spec.github`, which declares the kind of token a GitHub provider
issues (`tokenKind: OAuthApp` or `GitHubApp`) and, on a reach provider, its badge provider
(`badgeProviderRef`). A provider with `spec.github` is a requester-link provider. `spec.github`
is set only when the provider is created and never changes, and each Connection records at link
time that it is a requester link, so a provider can neither shed these rules nor adopt links
made without them.

#### 3.1 Rules for every requester-link provider

- Admission refuses `agentHost`, any tool that isn't a GitHub built-in, and `http.forward` on
  it. The controller refuses to start when `--ahp-workspace-connector-provider` names one, and
  `ResolveGitHubPersonCredential` refuses a requester link at use. No reach or badge token
  enters a Pod or reaches a URL that section 5 doesn't allow.
- Only a GitHub session can link it, and only when the token's account is the session's own
  numeric ID. OIDC and context-token callers can't, until a later record gives their Tasks
  section 2's rules.
- The credential source checks the Connection's record and releases a requester link's token
  only to the GitHub built-in executor and the broker's forwarder, for a Task with a verified
  `https://github.com` requester and frozen links, under sections 5 to 7. The chat path's live
  reads (0033) never use one.
- Orka runs every device flow for it itself. The API returns the code and URL, polls GitHub with
  the client ID, and receives the token from GitHub directly; the CLI and the dashboard only
  show the code. Tokens go straight from GitHub to the installation that started the flow, and
  a shared App's owner never sees them.
- Orka checks the token's kind: an OAuth token (`gho_`) for `OAuthApp`, and for `GitHubApp` a
  user token (`ghu_`) that `GET /user/installations` accepts. Where the provider has a client
  secret, the check-token API also confirms the App.
- **Device-code phishing.** Anyone can start a device flow with a public client ID, so GitHub's
  consent screen shows the shared App's name even when someone else's server started the flow.
  People must enter only codes they started themselves. The CLI and the dashboard show the
  installation's identity, its configured display name and API address, beside every code, and
  the sign-in text and the docs say to enter only a code you started. An operator sets that
  name, so it helps a person recognise their own flow but authenticates nothing.
- **Device-flow quota.** GitHub's limit of 50 code submissions an hour applies to each App
  across every installation that uses its client ID, and anyone can spend it. Orka reports
  GitHub's rate-limit answer as its own sign-in error, `device_flow_rate_limited`. The shared
  Apps suit trials and personal installs; a team or production install brings its own reach
  App, whose quota is its own.

#### 3.2 The reach provider

- It names an OAuth App with `tokenKind: OAuthApp`. By default that is a shared public OAuth
  App: one client ID that any installation, self-hosted ones included, uses with the device
  flow, with no client secret and no callback (`oauth.clientAuthentication: None`, which admits
  no `clientSecretRef`). The client ID is a configurable default. An operator can bring their
  own OAuth App instead, optionally with its client secret. GitHub Enterprise Server needs its
  own App.
- Every link requests `public_repo`, so `orka login --read-write` flips the mode without new
  consent. The mode, not the scope, stops a `readOnly` link's writes.
- Two scope groups are opt-in, one at a time, each through a new consent:
  `orka login --private-repos` adds `repo`, and `--workflows` adds `workflow`. A Connection
  records the groups its person chose in `spec.scopeGroups`.
- Every sign-in also requests `offline_access`, and a link whose token comes without a refresh
  token is refused. A reach token therefore expires after eight hours and refreshes like a
  GitHub App user token.
- Orka records the scopes GitHub grants. A link whose token holds any scope Orka didn't request
  for that person is refused and its token discarded, so custody never holds more than the
  person opted into. Orka chooses tokens from the scopes GitHub granted, so a scope the person
  narrowed on GitHub stays narrowed.
- A personal install creates the link with `orka login` (section 1). Elsewhere, a signed-in
  person runs `orka connect <provider>`, which uses the same device flow.
- **Sign-out and revocation.** `orka logout` deletes the person's reach link and revokes only
  this installation's token. Where the provider has a client secret, Orka deletes that token with
  GitHub's app-authenticated token API (`DELETE /applications/{client_id}/token`), never the
  whole grant, which other installations of a brought App may share. Without a secret, it
  refreshes once and discards the result, which invalidates the stored refresh token and any
  copy of it. Revoking the OAuth App on the person's GitHub settings page revokes their tokens
  for every installation that uses the same App at once.
- **Ten tokens.** Someone signed in to more than ten installations of the same App with the same
  scopes loses the oldest one's token without notice. GitHub answers `401` on it, and Orka
  treats that as revocation (section 6) and asks the person to sign in again. It never falls
  back to another identity.
- **Incident response.** An operator can't revoke a shared App's tokens. To void stolen copies,
  they invalidate every link by refreshing it and discarding the result, which works for any
  copy a thief hasn't refreshed yet. Otherwise each person revokes the App on GitHub.

#### 3.3 The badge provider

- It names a shared public GitHub App by client ID and App ID, with `tokenKind: GitHubApp` and
  `oauth.clientAuthentication: None`.
- The App is registered once, and many installations use its public client ID with the device
  flow. It has no private key, no client secret and no webhook, so it holds no standing access
  anywhere, and no installation receives its install events.
- It asks for Contents, Pull requests and Issues read and write, and Checks, Statuses and
  Actions read. It never asks for Workflows or Administration.
- Any account that wants its people's Orka activity badged installs it. Orka can use it only
  where the person's own installation listing shows it (section 6), so an upstream's install
  badges its members and collaborators, not outside contributors.
- `orka login --badge`, or `orka connect` to that provider, links it. A badge link always has
  its reach link's mode.
- `orka logout` deletes the badge link after refreshing it once and discarding the result. The
  person can revoke the App on their Authorized GitHub Apps page, which revokes it for every
  installation at once.

#### 3.4 The operator App is never the badge App

Bot work stays on each installation's private operator App. Making that App public so that any
account could install it for the badge would:

- let its private key mint installation tokens on every account that installs it, strangers'
  included;
- deliver every stranger's install events and webhooks to the installation's production
  endpoint;
- make one key the blast radius for both bot work and people's sign-in.

A reach provider names its badge provider, so an operator, not a Task, picks the App whose badge
appears. The chart's reach provider declares the GitHub built-in tools only with
`builtinTools: true`; a badge provider never declares tools.

### 4. Workspace credentials from the requester's links

- `WorkspaceCredentialReference` gains `source` and `provider`:
  - `source: Secret` is the default and today's behaviour.
  - `source: RequesterConnection` names a reach provider in `provider` and no Secret.
  - `name` becomes optional (`omitempty`) and stays required for `Secret`. `key` is defaulted,
    so a link ignores it.
  - CEL rules on the Task spec admit a link only on agent Tasks, and never on
    `commitSigningCredentialRef`.
  - The `type` proposed in [#1233](https://github.com/orka-agents/orka/pull/1233) applies only
    to `Secret`.
- When an attempt is queued, the controller freezes each link reference into the PromptAttempt
  beside 0089's Secret bindings. A binding holds the Secret fields or the link fields, never
  both. The link fields cover the reach link and, when the person has one, the badge link of the
  reach provider's badge provider. For each: the Connection's name, UID, generation, grant
  sequence and granted scopes, plus the linked account's numeric ID and login, which the
  controller reads once with `GET /user`. It freezes only when all of these hold:
  - the sealed stamp verifies a requester with issuer `https://github.com`, and the Task carries
    no `spec.transaction`;
  - the requester has exactly one Ready reach link and at most one badge link, each one's consent
    matches its provider, and the account `GET /user` returns for each is the requester's own
    numeric ID;
  - each provider issues github.com tokens of its declared kind, and each link's token expires
    and can be refreshed;
  - every repository the reference serves is on github.com;
  - for `publicationCredentialRef` and `forgeCredentialRef`, the links are `readWrite`.
- A badge link that isn't Ready is left out of the binding, and the freeze record says so. A
  badge link created after the attempt was queued isn't used by it, so an attempt's choices come
  only from what was frozen.
- A transient GitHub or custody error while freezing requeues the attempt. Only a definite
  answer becomes one of the codes below.
- A publication through a link always runs with `denyRepositoryControlPaths`, so an agent's
  diff can't change workflow files under the person's name. The publisher also refuses a push
  through a link whose workflow-file changes aren't already on the base branch's head. Such a
  push, for example one that syncs a pull request with its base, needs `workflow`, so only a
  reach link with the `workflows` group can serve it.
- For a link, Task status, the publication record and the broker's response carry the frozen
  reach grant sequence where a Secret version would go, and the frozen reach Connection's name
  where a Secret name would. Neither is secret.
- A refresh keeps the grant, so rotation never fails a queued Task. Anything else fails closed,
  with a code beside 0089's:
  - `credential_link_missing`: no verified requester or Ready reach link, or a frozen link was
    deleted;
  - `credential_link_changed`: a frozen link was replaced or re-linked, or its mode, consent or
    scopes changed;
  - `credential_link_expired`: GitHub refused a refresh, answered `401`, or a grant was revoked;
  - `credential_link_refused`: any other freeze condition above failed;
  - `credential_link_unreachable`: no frozen link can serve an operation's target (section 6).
- Each path fails in its own way. A built-in tool call returns the code to the agent as its
  error. Clone and publication end `CredentialBlocked`. A refusal during pull request
  reconciliation ends `PublicationOutcomeUnknown`, as any failed reconcile does today. A
  transient refresh, lookup or GitHub failure returns `credential_broker_unavailable`, which the
  publisher retries.
- `orka login --read-write` makes both links `readWrite` through the existing mode update, and
  fails Tasks queued under the old mode with `credential_link_changed`.
- When a Task's publication credential is a link and it sets no `commitAuthorName` or
  `commitAuthorEmail`, its commit is authored as the frozen account: the login, with
  `<id>+<login>@users.noreply.github.com`.

### 5. The tokens stay in the controller

- The credential source resolves a reach or badge token from sealed custody for one operation
  at a time. Nothing caches it, writes it to a Secret, or records it in a Task, PromptAttempt,
  event or log. Neither token enters the ACP process tree or any Pod, the publisher's included.
- Refresh deduplicates only within one process today, and GitHub rotates a pair as soon as one
  process refreshes it, before that process commits. So a refresh of a requester link holds a
  per-Connection Kubernetes Lease and commits the new pair before releasing it. A process that
  finds the Lease held waits and reads custody again. An `invalid_grant` under the Lease, with
  the custody row unchanged, is a revocation. The Lease outlasts a refresh's timeout and commit.
  A holder whose Lease lapsed before it committed marks the refresh in doubt, and the next holder
  then reads custody again instead of treating an `invalid_grant` as revocation.
- A forge operation is either a GitHub built-in tool call, which already runs in the controller
  (0033), or a publisher operation: workspace preparation, preflight, prepare, publish, verify
  or pull request reconciliation.
- On every operation, the controller verifies the Task's sealed requester stamp again and loads
  each frozen Connection. It requires that the Connection's subject is that requester and that
  its UID, generation and grant are the frozen ones. A frozen link that was deleted, replaced or
  revoked fails the operation closed. Orka never drops it and carries on with the other link.
- For a publisher operation whose binding is a link, the broker runs its existing checks:
  publisher authentication, the Task and publication binding, the frozen role, and the
  operator-taint check on publish. It then returns no token, only an operation ticket: an HMAC,
  under a key derived from the snapshot key, over the Task UID, attempt, publication ID, role,
  operation, target repository, branch, pull request and expected commits, with an expiry at
  that operation's timeout. Nothing about it is stored.
- The publisher sends that operation's Git and GitHub API requests to the broker's forwarder,
  with both its own publisher authentication and the ticket. The forwarder runs on a
  cluster-internal listener that the Ingress never routes, with streaming limits of its own,
  because the `/internal/v2/acp/` limits don't fit Git. On each request it:
  - verifies both credentials and repeats the link checks above;
  - admits only the requests that operation makes. Reads get `git-upload-pack` on the frozen
    repository. A push gets `git-receive-pack` on the publication repository, and only when its
    command list updates the ticket's branch alone, from the ticket's expected commit. For an
    existing pull request, the forwarder also requires that commit to be the pull request's
    head as GitHub reports it at push time, and refuses otherwise. Pull request reconciliation
    gets the pull request calls it makes on the Task's repository, for the Task's own branch;
  - admits each mutating request once per ticket, remembered in memory until the ticket expires.
    On another replica a replay adds no effect: a push is a compare-and-swap, GitHub opens one
    pull request per head, and reconciliation finds Orka's marker before writing its body or
    comment;
  - drops any `Authorization` the publisher sent, injects the token section 6 selects, sends the
    request only to `github.com` or `https://api.github.com`, and follows no redirect.
- The publisher declares, in a header older brokers ignore, that it forwards. An older
  publisher never gets a link operation; the broker refuses it, which fails closed.

### 6. Choosing the token for each operation

After the link checks, the controller picks one token for each operation, in this order:

1. The badge link, when it was frozen, its mode allows the operation, the operation needs no
   permission the App lacks (such as Workflows), and the person's own `GET /user/installations`
   and installation repository listing show the App installed with access to the target
   repository and the permission the operation needs. Orka caches a successful answer for at
   most five minutes per grant.
2. Otherwise the reach link, when its mode allows the operation and the scopes GitHub granted
   cover the target: `public_repo` for a public repository, `repo` for any other.
3. Otherwise the operation is refused with `credential_link_unreachable`.

- An error while listing installations or reading a repository's visibility returns
  `credential_broker_unavailable` and is retried. It never falls through to the next link, and
  it is never cached.
- The choice and its reason go into the operation's audit record.
- An operation runs with the one token chosen. If GitHub refuses it, the operation fails, and
  Orka doesn't retry it with the other link. The next operation chooses again.
- On a `401`, Orka refreshes the same link under its Lease and retries once. The link counts as
  revoked only when that refresh returns `invalid_grant`. Then the operation fails closed with
  `credential_link_expired` (section 4), and the person is asked to sign in again.
- Orka never falls back to a Secret, the operator App, an installation token or an anonymous
  request for an operation that a link was meant to serve.

### 7. Purview, autonomy levels, disclosure and audit

These rules apply to every forge operation through a requester link.

- **Purview.** A Task's purview is its source repository, its publication repository and one
  pull request: `spec.workspace.pullRequest`, a new pull request number on the source
  repository, for a Task that works on an existing pull request, or else the one pull request
  the Task opens from its publication branch.
  - Reads stay within the purview's repositories. Writes stay within its pull request: a
    built-in's issue or pull request number must be the purview's.
  - A push goes only to the publication branch. For an existing pull request, it goes only when
    GitHub reports that pull request open with that branch as its head, read live at each push.
- **Autonomy levels.** Each operation has one action class, and each class has one level:
  `Allow`, `Ask` (a pending approval that only the requester decides) or `Refuse`.

  | Class | Operations | Default | Highest |
  | --- | --- | --- | --- |
  | read | clone, fetch, preflight, verify; `check_pull_request_ci`, `get_issue`, `list_issues`, `list_pull_requests`, `review_pull_request` | Allow | Allow |
  | comment | `comment_on_issue` on the pull request; `post_review_comment` with `COMMENT` | Allow | Allow |
  | reply | reply in a review thread (new built-in) | Allow | Allow |
  | push | a fast-forward push to the publication branch, or any push to a branch this Task created (its first push created it), never the repository's default branch | Allow | Allow |
  | open | `create_pull_request` from the publication branch; publisher reconciliation | Allow | Allow |
  | resolve | resolve or unresolve a review thread (new built-in) | Allow | Allow |
  | rewrite | any other non-fast-forward push, including to the head of the pull request `spec.workspace.pullRequest` names | Ask | Ask |
  | close | close or reopen the pull request | Ask | Ask |
  | label | add or remove labels, request reviewers, assign | Ask | Ask |
  | review | `post_review_comment` with `APPROVE` or `REQUEST_CHANGES` | Refuse | Ask |
  | merge | merge, or turn on auto-merge | Refuse | Ask |

  - No tool can use a link to close, label or merge today. Those classes set the policy for
    tools that later do.
  - An Agent's `spec.forgeActions` sets a class's level up to its highest; a Task's may only
    lower its Agent's. A tool the Agent lists in `approvalRequiredTools` is `Ask` at most. An
    operation with no class is refused.
  - For these Tasks the level replaces 0033's default of asking before every write tool: an
    `Allow` class runs without an approval.
  - A push to the head of a pull request whose head repository the requester doesn't own is
    `Ask` at most, because it changes someone else's branch.
  - `Ask` on push, rewrite or open asks once, before publication starts. The publisher declares
    whether a push is a fast-forward.
  - A refused tool call returns `forge_action_refused` to the agent. A refused publisher
    operation ends the delivery `CredentialBlocked` with that code.
- **Limits on posted text.** Text the agent reads can steer what it posts, so:
  - In every comment, reply and review body, and every `create_pull_request` title and body,
    Orka neutralises `@` mentions of people and teams, references to other repositories, and
    `#N` references to any issue or pull request but the purview's, so they don't notify, link
    or add a cross-reference, unless the person approves that post.
  - Commit messages, and the title and body the publisher gives a pull request, come from the
    Task's spec or Orka's defaults, never from the agent.
  - Comment, reply and review writes have a cap per Task, which the Agent sets and which
    defaults to 20. Past it, those classes are `Ask`.
- **Disclosure.** A reach token carries no badge, so every comment, reply, review body and pull
  request body Orka posts as a person ends with a line that starts with a fixed prefix saying an
  AI agent wrote it through Orka for that person. The controller appends it to built-in calls,
  and the forwarder refuses a request body without it. An operator can add wording after the
  prefix, not change or drop it. The agent can't remove it.
- **Audit.** Every operation writes an audit record of safe metadata and digests only: the Task
  and attempt, the requester's subject, the link chosen and why, the class, level and decision
  and who decided, the target repository and pull request, a keyed digest of the request body,
  and GitHub's status and the ID of what it created. A write is also an `ExternalEffect` (0033).
  No token, header or body text is recorded.

## Consequences

- One person can run Orka with one allow-list entry and `orka login --read-write`. Their Tasks
  push, open pull requests, comment, reply and resolve threads as them, on repositories they can
  act on, with no App on the target account and no token Secret.
- **Reach.** The reach token is as broad as the person within the scopes they chose: with
  `public_repo`, every public repository they can write to, including ones they administer, and
  with `repo`, every other one too. GitHub doesn't narrow it per Task; the purview and the
  autonomy levels do, in the controller. A bug in those checks is a bug with the person's whole
  reach, so they fail closed and are tested as a security boundary.
- **Who can read what a Task read.** What a Task reads with a link, such as private code in its
  transcript, result and artifacts, is readable by anyone the namespace lets read that Task.
  That includes every OIDC caller in the namespace, since those callers skip SubjectAccessReviews
  today. `--private-repos` raises the stakes. A personal install keeps the namespace to that
  person.
- **The badge only where Orka can see it.** Orka sees the badge App only where the person has
  explicit permission, so outside contributors get the reach token on an upstream even when the
  upstream installed the App. One Task can carry the badge on the person's fork and not on the
  upstream. The disclosure line marks both. Uninstalling the App removes the badge, not the
  person's reach.
- **Org restrictions.** An org with OAuth app access restrictions, the default for new orgs, must
  approve the reach App before Tasks can write there or read its private repositories. Until it
  does, GitHub refuses those operations and Orka reports them; it doesn't route around the
  org's choice.
- **Device-code phishing.** Anyone can run either shared App's device flow with its public
  client ID. Someone who gets a person to enter their code keeps a token for that App: for the
  badge App, a refreshable token with its permissions wherever it is installed; for the reach
  App, any scopes they asked for, such as `repo`, `workflow` or `delete_repo`, and a token that
  never expires if they left out `offline_access`. An org's approval of the shared reach App
  covers such tokens too. The install and approval guidance says so, and the code is shown only
  beside the installation's identity.
- **A phished sign-in code gives a session.** Someone who starts `orka login` against a person's
  installation and gets them to enter the code receives an Orka session as that person. It can
  create Tasks under the person's existing links, including `readWrite` and `--private-repos`
  ones. Its own sign-in can add scope groups, which GitHub's consent screen shows, and it can
  flip a `readOnly` link to `readWrite` with `--read-write`, which needs no consent and shows no
  screen at all. 0037 had the same exposure, but this record widens what such a session can do.
  The person can list and revoke their sessions (`orka logout --all`).
- **Shared quota.** Every installation that uses a shared App shares its 50 device-code
  submissions an hour, and anyone can spend them. Sign-in through the default App is therefore
  shared-fate and can be denied by a stranger; a team or production install brings its own App.
- **Trust in the shared Apps.** The shared Apps' owner never sees a token, but controls the name
  GitHub shows on their consent screens and can revoke every user token of either App, for
  every installation, at once. One abusive installation could get a shared App suspended, and
  every installation would lose that App together. Installing the badge App trusts its owner as
  any App install does: an owner who later generated a private key could act as the App, with
  the permissions installers approved, on every account that installed it. Orka needs no key
  for it. An installation that doesn't want that trust brings its own reach App and leaves the
  badge off.
- **One revocation, every installation.** Revoking either shared App on GitHub revokes the
  person's tokens for every installation that uses it. `orka logout` revokes or invalidates only
  that installation's link.
- **Everything appears as the person.** Pushes, pull requests, comments and tool writes carry
  their account. Orka keeps its markers, the publisher's reconciliation marker and default body,
  and adds the disclosure line. Only the person decides an `Ask`.
- **Text Orka reads can steer it.** The agent reads threads others wrote. Such text can push it
  to comment, push or resolve as the person, within the purview, the `Allow` classes and the cap.
  Mentions and references to other issues, pull requests or repositories don't notify or
  cross-reference without the person's approval, and it can't merge, approve, force-push a named
  pull request or write to another pull request without asking.
- **Custody holds more.** A breach of sealed custody together with the snapshot key yields
  refresh tokens for people's reach and badge links. A thief can keep one alive by refreshing
  it, which invalidates Orka's copy and fails that link with `credential_link_expired`.
  Signing out invalidates every copy. With its own reach App, an operator can revoke every
  token from the App's GitHub settings; with the shared Apps, section 3.2's incident response
  applies.
- **The publisher holds no person's token,** only a ticket for one operation on one target until
  that operation's timeout, usable only with the publisher's own authentication. That narrows
  the earlier draft's exception to 0033's rule that only the controller holds user tokens.
- **Offboarding.** Removing someone from the allow-list ends their API access, but not Tasks
  they already queued. `orka logout`, deleting their Connections, or their revoking either App
  on GitHub fails those at the next operation.
- **Hosts never take these links.** Agent hosts keep their own provider (0036). A dedicated
  reach provider also means a tool call's refresh no longer cuts off a host's token.

## Impact

- **API and CRDs.**
  - Task: `WorkspaceCredentialReference` gains `source` and `provider`, and `name` becomes
    `omitempty`, with the CEL rules above. `workspace.pullRequest` and `forgeActions` are new
    and optional.
  - Agent: `spec.forgeActions` and the posted-text cap are new and optional.
  - ConnectorProvider: `spec.github` (`tokenKind`, the badge App's `appID`, `badgeProviderRef`),
    `oauth.clientAuthentication: None` with no `clientSecretRef`, and named opt-in scope groups.
    Admission refuses `agentHost`, non-built-in tools and `http.forward` on a `spec.github`
    provider, and a CEL rule on the spec keeps `spec.github` present or absent, and unchanged, as
    at creation.
  - Connection: `spec.scopeGroups`, and a record that it is a requester link, held by a CEL rule
    of the same kind.
  - PromptAttempt: `credentialBindings[]` gains optional link fields for both links, and its
    Secret fields become optional, with a CEL rule that a binding is either a Secret or a link.
  - Existing objects keep their meaning. There's no SQLite DDL: bindings live in the
    PromptAttempt, tickets are stateless, the refresh lock is a Kubernetes Lease, and audit uses
    the existing records.
  - Task routes accept GitHub sessions (section 2). New routes run the device flow for sign-in
    and for a session's links, and list and revoke a person's sessions. A cluster-internal
    listener serves the forwarder.
- **Flags and Helm values.**
  - New: `--github-sign-in-allowed-users`; `orka login --read-write`, `--private-repos`,
    `--workflows` and `--badge`; `controller.githubSignIn.allowedUsers`, `.taskAccess.agents`,
    `.builtinTools` (default false) and `.displayName`; `.oauthApp.clientID`, which defaults to
    the shared reach App's, and an optional `.oauthApp.clientSecret`; `.badgeApp.clientID` and
    `.appID`.
  - The chart's check moves from "orgs or teams, and agent hosts" to "any allow-list, and an
    OAuth App".
  - No new flag gates the rest. Task routes need a binding that names `github:<id>`.
    Requester-link credentials need a Task that asks for them, connectors enabled, and a
    verified requester.
- **Upgrade.** Additive. Existing values render the same manifests. Existing Tasks, Secrets,
  sessions and Connections behave as before, and nothing needs migrating. Apply the CRDs before
  the controller, as for any new field.
- **Rollback.** An older controller ignores `spec.github`, so it would treat the requester-link
  providers under 0033's rules alone. Before rolling back, an operator:
  1. removes the `github:` bindings (or `taskAccess.agents`), so no new session Tasks arrive;
  2. sets `builtinTools: false` and deletes the requester-link providers' Connections, so no
     other path can use their tokens;
  3. finishes or cancels every Task whose requester issuer is `https://github.com`. An older
     controller doesn't enforce sections 2 and 7 for them, and an older API won't let the person
     cancel them.

  An older controller reads a link reference as an omitted credential: reads go anonymous, which
  fails for private repositories, and publication and pull requests fail closed. No token is
  used. An older publisher never forwards, and is refused. People sign in again after upgrading
  back.
- **Security.** Sealed custody is unchanged, and no reach or badge token leaves the controller.
  Sessions get SubjectAccessReview-checked access to their own agent Tasks, which name no
  Secret. Every forge operation is checked against the purview and the autonomy levels,
  disclosed and audited. `use` on an Agent still hands those Tasks that Agent's own Tools,
  credentials and `forgeActions`, so `taskAccess.agents` is a real grant. Every check fails
  closed. As today, connectors need their persistent store and snapshot key.
- **Org approval is per App.** An org with OAuth app access restrictions approves the shared
  reach App once, and that approval covers every installation that uses it. It also trusts
  every operator of every such installation, self-hosted ones included, whom the org can't list:
  its audit log shows only the App. It ties those installations to one fate, since a suspended
  or bulk-revoked App cuts all of them off at once. An org that wants control per operator
  approves only brought Apps, and an installation that brings its own App needs its own
  approval from each such org.
- **Operations.**
  - There are six new failure codes, and the sign-in error `device_flow_rate_limited`. Each
    queued attempt costs one `GET /user` per link, and badge selection one cached installation
    lookup per account. Each refresh of a requester link takes its Lease.
  - Sign-in, `orka logout` and a `401`'s refresh each create a token, and GitHub creates at most
    ten an hour per person, App and scope set.
  - A brought reach App needs the device flow; it may keep its client secret in Orka for
    check-token and revocation.
  - The badge App needs expiring user tokens and the device flow, the permissions in section 3.3,
    and no private key, client secret or webhook.
  - Only one provider in a namespace may declare the GitHub built-in tools, or they become
    ambiguous.
  - A recipe document covers a personal install, and an outside contributor working on
    `<upstream-org>`, end to end.

## Alternatives considered

- **A GitHub App user token only (the earlier draft).** It carries the badge and expires, but it
  acts only where the App is installed. An upstream that never installs one leaves its outside
  contributors unable to comment, review or open pull requests through Orka, which is the case
  this record exists for. Rejected for reach; kept as the badge.
- **A reach token only.** It covers every case, but nothing on GitHub tells Orka's activity from
  the person's own, and no fine-grained permission backs Orka's checks anywhere. Preferring the
  badge where Orka can see it costs one cached lookup.
- **The operator App as the badge App.** Rejected for the three reasons in section 3.4.
- **Each installation's own public badge App.** It works, but an upstream would install one App
  per installation its contributors use, each a separate trust decision. A shared App needs one.
- **Only each installation's own reach OAuth App.** An operator could verify and revoke tokens
  with their own client secret, and would have a device-flow quota of their own. But every
  operator would register an App before anyone could sign in, and every org with restrictions
  would approve each installation's App separately. It stays as the override, recommended for
  teams and production, and is required for GitHub Enterprise Server.
- **Admitting the person's existing CLI OAuth token.** It would reach orgs that approved that
  CLI's App but not the reach App; orgs that approved neither block both. But Orka can't tell
  which App issued it, it usually holds broad scopes (`repo`, `read:org`, `workflow`, `gist`)
  beyond what the person chose, it often never expires, Orka can't revoke it without signing
  the person's CLI out, and it would route around an org's decision not to approve the reach
  App. Left out of this record (see open questions).
- **Releasing the token to the publisher per operation (the earlier draft).** An eight-hour App
  token bounded what a compromised publisher could keep. A reach token reaches every repository
  the person can write to, so the forwarder keeps it in the controller, and lets Orka check the
  pushed ref as well as the request.
- **Narrowing each token with GitHub's scoped user-token API.** It needs the App's client
  secret, which the shared Apps don't have, and the controller's checks bound every operation
  anyway.
- **Personal access tokens.** They have no device flow and no provenance Orka can check, and are
  often broad and long-lived. Rejected.
- **A Secret written from the link for each Task.** It would also serve container Tasks and
  monitors, but it puts a person's token in a namespace Secret, which 0033 rejected. It stays an
  open question for those, bound under 0089.
- **GitHub App installation tokens (#1233).** They act as the App, not the person. They suit
  team automation and complement this record.
- **Authorizing sessions by repository permission (#1535).** It would cover more, but its open
  findings are why this record stops at a person's own Tasks.
- **Letting the allow-list grant Task access without RBAC.** It's simplest for one person, but
  the allow-list admits sign-in. Granting Tasks and Agents should be an RBAC binding the operator
  can see.
- **Letting a session's Tasks delegate.** Children would need their own `use` reviews, and link
  roles, repositories and levels held to their parent's, or a prompt could make a read-only Task
  push as the person. That waits for a later record.

## Known limitations

- `denyRepositoryControlPaths` is enforced in the runtime Pod, not again by the publisher. The
  publisher's own check covers only `.github/workflows` (section 4), so `.github/actions/` and
  scripts a push-triggered workflow runs can still run with the repository's secrets on a branch
  pushed as the person.
- The forwarder checks which ref a push updates and from which commit, not what the pushed
  commits contain or whether the push is a fast-forward. Content checks and that declaration
  stay the publisher's.
- The publisher writes each operation's credential header to its scratch directory, which is
  disk-backed today. For a link that header holds an operation ticket, which is useless without
  the publisher's own authentication; the publisher keeps it in a memory-backed directory.
- If the API stops between creating a session's Task and sealing its stamp, nothing deletes the
  Task. It runs under section 2's rules with no link, and the person can't see it. Failing such a
  Task after the stamp's grace period is a follow-up.
- Orka learns that an org's OAuth app access restrictions refused an operation only from
  GitHub's answer, after the operation was chosen.
- The badge appears on an upstream only for its members and collaborators (section 6).

## Open questions and future work

- Against a phished sign-in code: a new session, and any flip to `readWrite`, keeping a
  person's links `readOnly` until they confirm it from a session or the dashboard they already
  hold.
- Admitting a person's existing CLI OAuth token as an explicitly chosen source, for orgs that
  approved that CLI's App but not the reach App, with its scopes checked against a ceiling and
  its own label in audit.
- A purview that also names an issue, so a Task can comment on the issue it implements.
- A per-user model entitlement, with one sign-in feeding both GitHub and the model proxy. Until
  then, the person signs in to the model proxy separately.
- A Task-owned Secret, written from the link and bound under 0089, for container Tasks and
  RepositoryMonitors.
- A definite reason for a refused pull request instead of `PublicationOutcomeUnknown`.
- Delegation, Sessions, continuation, schedules and deleting their own Tasks for session
  callers. Listing the Agents a session may use.
- Requester links for OIDC callers who linked GitHub with `orka connect`, and for context-token
  callers behind a connector write scope. Both need section 2's rules first.
- Mapping GitHub orgs and teams to RBAC groups, and dashboard sign-in through the web flow.
- Rechecking the allow-list at each operation, so offboarding also stops queued Tasks.
- Commit signing for Tasks that publish through a requester link.
- GitHub Enterprise Server, with an installation's own Apps.

## Slices

Each slice needs a new issue. The first two don't depend on the rest. The built-in path (slice 5)
can ship before the forwarder (slice 6); until the forwarder lands, publisher operations refuse
link bindings.

- [ ] Allow-listed sign-in through an OAuth App that Orka runs the device flow for, without agent
      hosts, showing the installation's identity beside the code, with
      `device_flow_rate_limited`, and listing and revoking sessions (section 1).
- [ ] Session Task routes, SubjectAccessReviews as `github:<id>`, and the rules for
      GitHub-requester Tasks, including refusing Secret-reading forge tools (section 2).
- [ ] Requester-link providers (section 3): `spec.github`, immutable, and the requester-link
      record on each Connection; the admission and startup refusals for `agentHost`, other
      tools, `http.forward` and the AHP flag, and the use-time refusal in
      `ResolveGitHubPersonCredential`; GitHub-session-only linking with the account and
      token-kind checks; release only to the built-in executor and the forwarder; public clients
      with the shared reach App as the default and a brought App as the override; scope groups,
      `offline_access` and refusal of unrequested scopes; the badge device flow; sign-out
      revocation and invalidation; device-code and quota guidance.
- [ ] Link references, freezing both links, the per-Connection refresh Lease, the `401` refresh
      and retry, and the new codes (sections 4 to 6).
- [ ] Token choice, purview, autonomy levels, mention and reference neutralising, the
      posted-text cap, disclosure and audit for the GitHub built-ins, with new reply and
      resolve-thread built-ins (sections 6 and 7). Audit records feed
      [#1162](https://github.com/orka-agents/orka/issues/1162).
- [ ] The broker's operation tickets and cluster-internal forwarder, and the publisher's
      forwarding mode, with purview, autonomy levels, the workflow-file check, disclosure and
      audit for publisher operations (sections 4 to 7).
- [ ] The recipe for a personal install and for an outside contributor.

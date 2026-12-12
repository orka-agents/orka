# 90. Run agent Tasks as the signed-in GitHub user

Date: 2026-12-12

## Status

Proposed. Lets a person who signs in with `orka login` create and follow their own agent Tasks,
and lets those Tasks clone, push and open pull requests with that person's GitHub link instead of
a Secret. It amends [ADR 0037](0037-github-sign-in.md) on who may sign in, whether sign-in needs
agent hosts, and which routes a session reaches. It amends [ADR 0033](0033-user-connectors.md)
by adding one consumer of a Connection: the clean-room publisher, through the credential broker.
Both records stay as written. Container Tasks, RepositoryMonitors and model credentials are
unchanged.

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
  a Connection single-flight and checks it against a frozen UID, generation and grant. The
  GitHub built-in tools already run in the controller under the requester's link (0033). The
  controller already finds a requester's one Ready link to a provider and keeps a delegated child
  to its parent's repositories (`internal/controller/connection_freeze.go`).
- Two paths around a narrow API exist today. Callers other than TokenReview skip the
  SubjectAccessReviews in `checkExternalRoute` and `authorizeKubernetesTaskCreate`. The
  delegation tool can name any Secret for a child, or pick one up by a well-known name
  (`internal/tools/delegate_task.go`, `secret_resolution.go`).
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
- The sign-in provider no longer has to serve agent hosts. A provider without `spec.agentHost`
  links each sign-in without a host, as `--no-host` does. When `controller.agentHosts.github` is
  off, the chart renders that provider from `controller.githubSignIn`'s own App client ID and
  client-secret Secret, with `--github-sign-in-create-hosts=false`. Installs that sign in
  through the agent-host provider today keep it.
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
    it can't reach a namespace Tool the Agent doesn't list.
  - It can't delegate. Its agent gets no tool that creates Tasks, and a Task with a parent Task
    is refused.
  - Only its verified requester decides its approvals, not only permission approvals. An
    operator can still cancel it.
- The API refuses a Task that breaks these rules at create, and the controller refuses to
  dispatch one and fails it closed. Delegation, including the delegation tool's Secret
  discovery, therefore can't add what the session couldn't.

### 3. Workspace credentials from the requester's link

- `WorkspaceCredentialReference` gains `source` and `provider`:
  - `source: Secret` is the default and today's behaviour.
  - `source: RequesterConnection` names a ConnectorProvider in `provider` and no Secret.
  - `name` becomes optional (`omitempty`) and stays required for `Secret`. `key` is defaulted,
    so a link ignores it.
  - CEL rules on the Task spec admit a link only on agent Tasks, and never on
    `commitSigningCredentialRef`.
  - The `type` proposed in [#1233](https://github.com/orka-agents/orka/pull/1233) applies only
    to `Secret`.
- When an attempt is queued, the controller freezes each link reference into the PromptAttempt
  beside 0089's Secret bindings. A binding holds the Secret fields or the link fields, never
  both. The link fields are the Connection's name, UID, generation and grant sequence, plus the
  linked account's numeric ID and login, which the controller reads once with `GET /user`. It
  freezes only when all of these hold:
  - the sealed stamp verifies a requester with issuer `https://github.com`, and the Task carries
    no `spec.transaction`;
  - the requester has exactly one Ready link to that provider, its consent matches the provider,
    and the account `GET /user` returns is the requester's own numeric ID;
  - the provider issues github.com credentials, and the link's token expires and can be
    refreshed, as a GitHub App user token does; a token that never expires, such as an OAuth
    App's, is refused;
  - every repository the reference serves is on github.com;
  - for `publicationCredentialRef` and `forgeCredentialRef`, the link is `readWrite`.
- A transient GitHub or custody error while freezing requeues the attempt. Only a definite
  answer becomes one of the codes below.
- A publication through a link always runs with `denyRepositoryControlPaths`, so an agent's
  diff can't change workflow files under the person's name. The App should not have the
  Workflows permission, so GitHub refuses such a push too.
- For a link, Task status, the publication record and the broker's response carry the frozen
  grant sequence where a Secret version would go, and the frozen Connection's name where a
  Secret name would. Neither is secret.
- For each publisher operation, the broker runs its existing checks: publisher authentication,
  the Task and publication binding, the frozen role, and the operator-taint check on publish. It
  then verifies the Task's sealed requester stamp again and loads the live Connection. It
  requires that the Connection's subject is that requester and that its UID, generation and
  grant are the frozen ones, then resolves the access token through the credential source. Every
  link release uses one fixed horizon: the longest publisher operation timeout plus the longest
  refresh-ahead any other holder of a link uses (15 minutes for 0036's hosts, 45 for AHP
  workspaces). If the token would expire within it, the broker refreshes first, so no holder's
  planned refresh lands inside an operation. The token serves that one operation. Nothing is
  cached in the broker, written to a Secret, or recorded in a Task, PromptAttempt, event or log.
- The broker marks link material in its response, and releases it only to a publisher whose
  request declares, in a header older brokers ignore, that it honours the mark. An older
  publisher never receives it, and a newer publisher still works with an older broker. The
  publisher sends marked material only to github.com and to `https://api.github.com`, and
  refuses it on every operation when its own GitHub API base is anything else. The token never
  goes to another host.
- Only the clean-room publisher receives the token. The agent's processes never do; its GitHub
  built-ins keep running in the controller under the same link (0033).
- A refresh keeps the grant, so rotation never fails a queued Task. Anything else fails closed,
  with a code beside 0089's:
  - `credential_link_missing`: no verified requester or Ready link, or the link was deleted;
  - `credential_link_changed`: the link was replaced or re-linked, or its mode or consent
    changed;
  - `credential_link_expired`: GitHub refused the refresh, or the grant was revoked;
  - `credential_link_refused`: any other freeze condition above failed.
- Clone and publication end `CredentialBlocked`. A refusal during pull request reconciliation
  ends `PublicationOutcomeUnknown`, as any failed reconcile does today. A transient refresh or
  GitHub failure returns `credential_broker_unavailable`, which the publisher retries.
- Sign-in links `readOnly`, as today. `orka login --read-write` makes the link `readWrite`
  through the existing mode update, which needs no new consent because a GitHub App provider
  declares no scopes. That also lets the person's Tasks use GitHub write tools, each still behind
  its approval, and fails Tasks queued under the old mode with `credential_link_changed`.
- When a Task's publication credential is a link and it sets no `commitAuthorName` or
  `commitAuthorEmail`, its commit is authored as the frozen account: the login, with
  `<id>+<login>@users.noreply.github.com`.

## Consequences

- One person can run Orka with one allow-list entry and `orka login --read-write`. Their Tasks
  push and open pull requests as them, with no token Secret.
- **Reach.** A GitHub App user token reaches only repositories where the App is installed and
  the person has access. It isn't narrowed per Task. In a fork flow, pushing to the person's
  fork works once the App is installed on their account. A pull request into an upstream that
  hasn't installed the App is refused by GitHub after the branch is pushed and verified, and the
  delivery ends `PublicationOutcomeUnknown`. The person opens the pull request from the pushed
  branch, or the upstream installs the App. Orka never falls back to another credential. What a
  Task reads with the link, such as private code in its transcript, result and artifacts, is
  readable by anyone the namespace lets read that Task. That includes every OIDC caller in the
  namespace, since those callers skip SubjectAccessReviews today. A personal install keeps the
  namespace to that person.
- **Hosts share the App.** When one App serves both sign-in and agent hosts, the Contents and
  Pull requests write this record needs also reaches code on every host (0037). A separate
  provider for hosts, as 0036 suggests, avoids that.
- **Everything appears as the person.** Pushes, pull requests and tool writes carry their
  account. Orka keeps its markers: the publisher's reconciliation marker and default body on
  each pull request it opens. Write tools keep their approval gate (0033), and only the person
  decides it. This record adds no way to drop either.
- **A refresh invalidates the previous token for every holder.** Hosts get 0036's rotation
  notice, and the fixed horizon keeps every holder's planned refresh out of an operation. An
  unplanned refresh during an operation fails that operation, as a revoked token would. It can
  come from a new sign-in, a re-link, or a tool call whose own horizon is longer. Operations take
  seconds, so this is rare. A dedicated provider for hosts avoids sharing (0036).
- **Offboarding.** Removing someone from the allow-list ends their API access, but not Tasks
  they already queued. Deleting their Connection, or their revoking the App on GitHub, fails
  those at the next operation.
- The publisher Pod now holds a person's access token for one operation. That is another
  exception to 0033's rule that only the controller holds user tokens, beside 0036's hosts and
  AHP workspaces. A compromised publisher could use a released token within its reach until it
  expires, at most eight hours, as it could a Secret token today.

## Impact

- **API and CRDs.**
  - Task: `WorkspaceCredentialReference` gains `source` and `provider`, `name` becomes
    `omitempty`, and the CEL rules above apply.
  - PromptAttempt: `credentialBindings[]` gains optional link fields, and its Secret fields
    become optional, with a CEL rule that a binding is either a Secret or a link.
  - Existing objects keep their meaning. There's no SQLite DDL, because credential bindings live
    in the PromptAttempt object, not in the store's tables.
  - Task routes accept GitHub sessions as in section 2.
- **Flags and Helm values.**
  - New: `--github-sign-in-allowed-users`, `orka login --read-write`,
    `controller.githubSignIn.allowedUsers`, `controller.githubSignIn.taskAccess.agents`,
    `controller.githubSignIn.builtinTools` (default false), and the sign-in App's `clientID` and
    `clientSecret`, which are used when `controller.agentHosts.github` is off.
  - The chart's check moves from "orgs or teams, and agent hosts" to "any allow-list, and an
    App".
  - No new flag gates the rest. Task routes need a binding that names `github:<id>`.
    Requester-link credentials need a Task that asks for them, connectors enabled, and a
    verified requester.
- **Upgrade.** Additive. Existing values render the same manifests. Existing Tasks, Secrets,
  sessions and Connections behave as before, and nothing needs migrating. Apply the CRDs before
  the controller, as for any new field.
- **Rollback.** Before rolling back, an operator removes the `github:` bindings (or
  `taskAccess.agents`), so no new session Tasks arrive. They then finish or cancel every Task
  whose requester issuer is `https://github.com`. An older controller doesn't enforce section 2's
  rules for them, and an older API won't let the person cancel them. An older controller reads a
  link reference as an omitted credential: reads go anonymous, which fails for private
  repositories, and publication and pull requests fail closed. No token is used. An older
  publisher reports the new codes as a generic rejection, which also fails closed. Rolling back
  the chart removes the new flag along with the controller.
- **Security.** Sealed custody is unchanged: refresh tokens never leave it. Access tokens reach
  only the authenticated publisher, one operation at a time, and never a spec, status, event or
  log. Sessions get SubjectAccessReview-checked access to their own agent Tasks, which name no
  Secret. `use` on an Agent still hands those Tasks that Agent's own Tools and credentials, so
  `taskAccess.agents` is a real grant. Every check fails closed. As today, connectors need their
  persistent store and snapshot key.
- **Operations.**
  - There are four new failure codes, and one `GET /user` for each queued attempt that uses a
    link; refresh works as today.
  - The App needs expiring user tokens and the device flow. On the repositories people use, it
    needs Contents and Pull requests read and write, and not Workflows.
  - Only one provider in a namespace may declare the GitHub built-in tools, or they become
    ambiguous. The chart's sign-in provider declares them only with `builtinTools: true`.
  - A recipe document covers a personal install end to end.

## Alternatives considered

- **A Secret written from the link for each Task.** It would also serve container Tasks and
  monitors, but it puts a person's token in a namespace Secret, which 0033 rejected. It stays an
  open question for those, bound under 0089.
- **OAuth App tokens or personal access tokens.** They reach every repository the person can,
  upstreams included. They don't expire and they carry broad scopes, which 0036 rejected; the
  freeze refuses them.
- **GitHub App installation tokens (#1233).** They act as the App, not the person. They suit
  team automation and complement this record.
- **Authorizing sessions by repository permission (#1535).** It would cover more, but its open
  findings are why this record stops at a person's own Tasks.
- **Letting the allow-list grant Task access without RBAC.** It's simplest for one person, but
  the allow-list admits sign-in. Granting Tasks and Agents should be an RBAC binding the operator
  can see.
- **Letting a session's Tasks delegate.** Children would need their own `use` reviews, and link
  roles and repositories held to their parent's, or a prompt could make a read-only Task push as
  the person. That waits for a later record.

## Known limitations

- `denyRepositoryControlPaths` is enforced in the runtime Pod, not again by the publisher, and
  its list doesn't cover `.github/actions/` or scripts a push-triggered workflow runs. Those can
  still run with the repository's secrets on a branch pushed as the person.
- The publisher writes each operation's credential header to its scratch directory, which is
  disk-backed today. It does the same for Secret tokens.
- If the API stops between creating a session's Task and sealing its stamp, nothing deletes the
  Task. It runs under section 2's rules with no link, and the person can't see it. Failing such a
  Task after the stamp's grace period is a follow-up.

## Open questions and future work

- A per-user model entitlement, with one sign-in feeding both GitHub and the model proxy. Until
  then, the person signs in to the model proxy separately.
- A Task-owned Secret, written from the link and bound under 0089, for container Tasks and
  RepositoryMonitors.
- Narrowing each release to the Task's repository and role with GitHub's scoped user-token
  API.
- A definite reason for a refused pull request instead of `PublicationOutcomeUnknown`, and a
  retry with a newly released token after a concurrent refresh.
- Delegation, Sessions, continuation, schedules and deleting their own Tasks for session
  callers. Listing the Agents a session may use.
- Requester links for OIDC callers who linked GitHub with `orka connect`, and for context-token
  callers behind a connector write scope. Both need section 2's rules first.
- Mapping GitHub orgs and teams to RBAC groups, and dashboard sign-in through the web flow.
- Rechecking the allow-list at release, so offboarding also stops queued Tasks.
- Commit signing for Tasks that publish through a requester link.

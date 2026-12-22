# 93. Run agent Tasks as the signed-in GitHub user

Date: 2026-12-12

## Status

Proposed. A person who signs in with `orka login` can create and follow their own agent Tasks.
Where the operator turns writes on, those Tasks push, open a pull request and comment on GitHub
as that person, with no token Secret.

It changes parts of three records. If this one is accepted, each gets a pointer here in its
Status:

- [ADR 0037](0037-github-sign-in.md), itself still Proposed: who may sign in, which App a
  personal install signs in with, who runs the device flow, and which routes a session reaches.
- [ADR 0033](0033-user-connectors.md): providers without a client secret, and the publisher's
  forwarder as one more consumer of a Connection. For these Tasks only, the fixed rules in
  section 6 replace its default of asking before every write.
- [ADR 0065](0065-code-comment-decisions-api.md), for GitHub sessions on Task routes only: "GitHub
  sign-in sessions reach only opted-in routes" and "Only TokenReview identities get
  SubjectAccessReview checks".

Container Tasks, RepositoryMonitors, the operator's own GitHub App, agent hosts and model
credentials don't change.

## Context

- `orka login` already gives a person a 12-hour Orka session and a sealed, refreshed GitHub
  Connection (0037). Nothing can use that link to clone, push or open a pull request, because:
  - sign-in admits only members of allowed orgs or teams, and needs agent hosts;
  - a session reaches only its own links and agent host (`githubSessionRoutes`), so it can't
    create a Task;
  - a workspace credential reference names only a Secret, frozen under
    [ADR 0089](0089-frozen-workspace-credential-authority.md).
- GitHub has two kinds of user token, and neither is enough alone:
  - A **GitHub App** user token shows the App's badge beside the person and has fine-grained
    permissions, but acts only where the App is installed. An outside contributor's upstream may
    never install it.
  - An **OAuth App** token acts wherever the person can, within broad scopes: `public_repo` for
    every public repository, `repo` for every other one too. Its activity looks like the person's
    own. Requesting `offline_access` makes it expire after eight hours and come with a refresh token
    ([GitHub docs](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/authorizing-oauth-apps)).
- Both kinds come from the device flow without a client secret, and a refresh invalidates the old
  pair. So one public App can serve many installations.
- An earlier draft, [#1535](https://github.com/orka-agents/orka/pull/1535), authorized sessions
  across the whole API by repository permission. Its review found Session-transcript and Secret
  exposure. This record covers only a person's own Tasks.

## Decision

### 1. Four separate permissions

| To do this | A person needs | Who grants it |
| --- | --- | --- |
| Sign in | An allow-list entry, or 0037's org or team rule | Operator |
| Create and read their own Tasks | RBAC for `github:<numeric id>` | Operator |
| Read GitHub as themselves from a Task | A link, and a Task that asks for it | The person |
| Write to GitHub as themselves from a Task | Writes enabled, a `readWrite` link, and a Task that names the repository | Operator and the person |

None implies the next. An existing installation that upgrades grants none of the last three until
someone configures them.

### 2. Signing in

- `--github-sign-in-allowed-users` lists numeric GitHub user IDs. An account passes when it is
  listed, or when an org or team rule admits it. Logins aren't accepted, because they can be
  renamed and reused. With every list empty, everyone is refused, as today. A refusal shows the
  person their numeric ID.
- Removing an ID ends API access within one session lifetime, but only if no org or team rule
  still admits the person. It doesn't stop Tasks already queued. Deleting their links does.
- A personal install signs in through its reach provider (section 4) and needs no agent hosts. The
  CLI asks Orka to start, and Orka runs the device flow. The CLI shows the code, the URL and the
  installation's name and address, then waits with a one-time handle that only it holds. Orka takes
  the identity from GitHub and applies the lists. `read:org` is requested only when orgs or teams
  are configured. The same sign-in creates the reach link. Signing in again keeps a link that GitHub
  still accepts, so it doesn't fail queued Tasks. An installation that signs in through its
  agent-host App keeps doing so, and its people add a reach link with `orka connect`.
- `orka logout --all` revokes every session the person has.
- **What a session proves.** Orka issues one only after someone completes GitHub's device flow in a
  browser, which an installation or Actions token can't do. With the issuer and numeric ID, that is
  the personal sign-in evidence [ADR 0091](0091-teammates.md) asks for. GitHub doesn't tell machine
  accounts from people, so it can't give the personal-only guarantee 0091 expects from an issuer.
  For this issuer, the operator's enrolment stands in: listing a numeric ID vouches that the account
  is personal. Org or team admission doesn't qualify.

### 3. A session's own Tasks

**Routes and RBAC.** A session can create, list, get and cancel Tasks, read their logs, events,
stream, result and artifacts, and list and decide their approvals. It reaches no other new route.
Every authorization check is a SubjectAccessReview as user `github:<numeric id>` with no groups,
including the `use` reviews for the Agent, Provider and workspace class, whatever the general flags
say. An error denies. When `controller.githubSignIn.taskAccess.agents` names Agents, the chart binds
each allowed user to a Role for these routes and those Agents. Otherwise the operator writes the
bindings.

**Ownership isn't the RBAC name.** `github:<id>` only selects RoleBindings. A Task's owner is the
issuer `https://github.com`, the numeric ID and the authentication source, a new `github-session`
value of `orka.ai/requested-by-source`. The API stamps all three. Today's sealed requester stamp
covers only the first two, so these Tasks get a new stamp version that covers the source too. A
Kubernetes, OIDC or context-token caller with the same name, issuer or subject isn't the owner. A
cluster whose authenticator can issue `github:` names must not use these bindings, because they
would also give that caller the Role's direct Kubernetes access, which Orka can't filter.

**Nothing runs before the stamp is sealed.** If the API can't seal the stamp, it deletes the Task
and returns an error. If the API stops in between, the controller doesn't dispatch the Task, and
fails it as `RequesterUnverified` after the existing two-minute grace.

**Only the owner sees it.** Every Orka route and MCP tool that returns or acts on a Task treats
these Tasks as private to their owner. That covers lists, children, attention, audit and approvals,
and includes [ADR 0084](0084-namespace-isolation-observers.md)'s observers. Others get 404. Orka
already does this for agent-host turns (`ahpTaskHidden`), and 0091 needs it for Teammate turns, so
all three share one check. Here it has no ServiceAccount exemption, though internal worker routes
keep their own checks. It can't cover direct access: whoever can read Tasks, Pod logs or
`ExternalEffect` records through Kubernetes, or Orka's store, sees what they hold. An effect's
stored answer holds only identifiers, such as GitHub's ID and URL for a comment, never what was
posted. An operator stops someone's Task by deleting it through Kubernetes.

**Limits.** The API refuses a Task that breaks these rules, and the controller won't dispatch one:

- It is an agent Task with no parent, `sessionRef`, `priorTaskRef`, `schedule`, webhook or
  `publication.comment`.
- It names no Secret: no `secretRef`, Secret-backed env, credential reference with source `Secret`,
  or commit signing.
- It may narrow its Agent's tools and Bash access, never widen them.
- Its agent gets no tool that creates Tasks, proposes memories, or reaches a forge with a workspace
  Secret.
- Only its owner decides its approvals.

### 4. Links: reach, and an optional badge

A person has a **reach** link and, optionally, a **badge** link. Both are Connections to a
`ConnectorProvider` with the new `spec.github`, which is set at creation and never changes. It
gives the token kind (`OAuthApp` or `GitHubApp`) and, on a reach provider, its badge provider.

**Rules for both:**

- Today a provider must declare a tool or serve agent hosts, in the CRD rule and in
  `validateTools`. Both gain one exception: a provider with `spec.github` may do neither. Every
  other provider without them is still refused.
- Such a provider can't serve agent hosts, declare HTTP tools, use `http.forward`, or be the AHP
  workspace provider. No link token enters a Pod.
- Only a GitHub session can create or change a link, and only for its own numeric ID. Only a Task
  whose sealed source is `github-session` can use one. Every other path refuses it, including chat,
  agent-host turns, and Tasks from another source with the same issuer and subject.
- Orka runs the device flow and receives the token from GitHub in answer to its own request. No
  route accepts a token from a caller. That exchange, not the token's prefix, shows which App
  issued it. Orka refuses a token of the wrong kind, one that can't be refreshed, and one with any
  scope it didn't request.

**Reach** uses an OAuth App. The default is a shared public App with no client secret, meant for
trials and personal installs. A team brings its own App. A link asks for `public_repo` and
`offline_access`, and starts `readOnly`. `orka login --private-repos` adds `repo` through a new
consent. `orka login --read-write` changes the mode, which needs no new consent.
`orka login --badge` adds the badge link.

**Badge** uses a shared public GitHub App with no private key, client secret or webhook. It asks for
Contents, Pull requests and Issues read and write, and Checks, Statuses and Actions read. The
operator's own App never serves as the badge: making it public would let its private key mint
installation tokens on every account that installed it.

**Choosing for each operation.** Orka uses the badge link when the person's own installation listing
shows the App on the target repository with the permission needed. Otherwise it uses the reach link,
when its scopes cover the repository. Otherwise it refuses with `credential_link_unreachable`. If
GitHub refuses the chosen token, the operation fails. Orka never tries the other link, a Secret,
the operator's App or an anonymous request instead.

**Signing out.** `orka logout` deletes both links and ends this installation's tokens: through
GitHub's token API where the provider has a client secret, otherwise by refreshing once and
discarding the result. That also invalidates copies, except one that someone has already refreshed.
Only revoking the App on GitHub ends that one, for every installation at once.

### 5. Tokens stay in the controller

**Freezing.** A workspace credential reference gains `source: RequesterConnection` and `provider`.
`source: Secret` stays the default. When the attempt is queued, the controller freezes the UID,
generation and grant of the owner's reach link, and of the badge link when it is Ready, beside
0089's Secret bindings. GitHub built-ins that the reach provider declares use the same frozen links.
At every operation the controller verifies the stamp and the frozen links again. A refresh keeps the
grant, so rotation doesn't fail a queued Task. Anything else fails closed:

| Code | Means |
| --- | --- |
| `credential_link_missing` | No Ready reach link of the owner's fits the Task, or a frozen link was deleted |
| `credential_link_changed` | A frozen link was replaced, or its mode, scopes or consent changed |
| `credential_link_expired` | GitHub no longer accepts the link, and the person must sign in again |
| `credential_link_unreachable` | No frozen link can act on the target |

Transient errors while checking a link are retried, and never select another link.

**Refreshing.** A refresh holds a per-Connection Kubernetes Lease. The holder rechecks the Lease
just before it redeems the refresh token, and stores the new pair with a compare-and-swap on the
custody row. A Lease isn't a fence, so in rare cases a paused holder overlaps the next one. At worst
that ends the link, which fails closed. If GitHub answers `bad_refresh_token`, the link ends as
`credential_link_expired`. The cause may be a revocation, such an overlap, or a crash before Orka
stored the new pair. Orka can't tell which, and its message says so. A `401` also triggers one
refresh.

**The publisher gets a ticket, not a token.** For an operation that uses a link, the credential
broker runs its existing checks, then returns a short-lived signed ticket naming the operation, its
repository, branch, pull request, and old and new commits. The publisher sends its Git and API
requests with that ticket to a forwarder in the controller, on a listener the Ingress never routes.
The forwarder:

- repeats the link checks and the rules in section 6;
- admits only the requests that operation makes. For a push it terminates `git-receive-pack`: it
  parses the ref updates before forwarding anything, and refuses unless there is exactly one, moving
  the ticket's branch from its old commit to its new one;
- replaces the `Authorization` header, sends only to `https://github.com` or
  `https://api.github.com`, and follows no redirect.

A publisher that doesn't declare forwarding is refused.

**A write is never repeated blindly.** The ticket isn't a receipt. Before Orka sends a write, it
claims an `ExternalEffect` for it with a conditional write. The claim is bound to the Task, the
target and a digest of the payload, not to the call. So two replicas can't both send it, and an
agent that repeats a call finds the first claim. This is the run-once mode that forwarding Tools
already use, and needs no new schema. GitHub's answer is the receipt. While Orka holds the claim,
only a definite refusal lets it send again. For the tools, that is any `4xx` except `408`, so a rate
limit counts. For a new pull request, `409`, `422`, `429` and `5xx` don't count, because the
publisher treats them as possibly applied. Without a receipt, as after a timeout or crash, Orka
never sends again:

- For a push, the publisher's existing verification reads the branch. The new commit, or a later one
  that descends from it, completes the claim. Anything else ends `DeliveryConflict` or
  `PublicationOutcomeUnknown`.
- For a new pull request, finding the one with Orka's marker completes the claim. Otherwise it ends
  `PublicationOutcomeUnknown`.
- For a comment, the agent gets `tool_outcome_unknown`, which tells it not to repeat the call.

### 6. What a Task may do on GitHub

Writes need `controller.githubSignIn.writes.enabled`, which is off by default. Turning it off stops
writes at each Task's next operation.

**Scope.** A Task reads its source and publication repositories. It writes to one pull request:
either the one `spec.workspace.pullRequest` names on its source repository, or the one it opens from
its publication branch.

| Operation | Rule |
| --- | --- |
| Clone, fetch and the GitHub read tools, in the Task's repositories | Allowed |
| `comment_on_issue`, and `post_review_comment` with `COMMENT`, on the named pull request | Allowed |
| A fast-forward push to the publication branch, and opening its pull request | Allowed, but never a push to the repository's default branch or the pull request's base |
| Force-push, close or reopen, label, assign, request reviewers | Not in this record. Any later tool must ask the owner each time |
| Approve, request changes, merge, auto-merge, and anything not listed | Refused |

- "Allowed" means it runs without an approval. An Agent can be stricter: a tool in its
  `approvalRequiredTools` still waits for the owner, and is withheld from a runtime that hasn't
  negotiated approvals. That is settled when the attempt is queued. No tool changes from allowed to
  held during a run.
- `create_pull_request` isn't offered. The branch doesn't exist until the publisher pushes it, so
  the publisher opens the pull request. Its title and body, and the commit messages, come from the
  Task's spec or Orka's defaults, never from the agent.
- A refusal returns `forge_action_refused`.

**Pushes.** The publisher already proves that a push is a fast-forward and sends it as a
compare-and-swap. For an existing pull request, the forwarder also reads GitHub at push time and
requires that it is open and that its head is the ticket's repository, branch and old commit. If
anything moved, the push fails, and a new one needs a new Task. Commits carry the person's login and
GitHub noreply address unless the Task sets an author.

**Where a push may go.** A push can start repository automation that runs scripts the agent changed,
with that repository's secrets. These publications always set `denyRepositoryControlPaths`, but that
covers workflow files, not the scripts and actions they call, so it isn't the protection. Instead,
the target is a separate decision:

- By default a Task pushes only to a repository the owner's own account owns, such as their fork.
  Whatever automation and secrets that repository has are the owner's own risk.
- `controller.githubSignIn.writes.pushRepositories` lists others. Listing one means the operator
  trusts its automation with agent-written changes.

**Posted text.** The agent reads text that others wrote, and it can steer what the agent posts. In
comments and reviews, Orka always neutralises `@` mentions, references to other repositories, `#N`
for any other issue or pull request, and lines that start with `/`, which many bots treat as
commands. A Task can post 20 of them. Each claims the first free of 20 numbered slots, and creating
a claim is atomic, so the limit is exact across replicas and restarts. With none free, the post is
refused.

**Disclosure and audit.** Every comment, review and pull request body ends with a line saying an AI
agent wrote it through Orka for that person. An operator can add to it, not remove it. Each
operation records the Task, owner, link, target, decision, a keyed digest of the body and GitHub's
answer. It records no token or text.

## Consequences

- One person can run Orka with one allow-list entry. Their Tasks can work on their own repositories,
  and from their fork on any upstream, with no App installed there.
- **Orka is the boundary, not the token.** A reach token can do whatever its scopes let the person
  do. A bug in section 6's checks has that reach, so they are tested as a security boundary.
- **The badge appears only where Orka can see the App.** The installation listing covers accounts
  the person belongs to, so an outside contributor's upstream activity carries only the disclosure
  line.
- **Phished device codes.** Anyone can start a device flow with a public client ID.
  - Someone who gets a person to enter their code holds a token for that App, with whatever scopes
    they asked for. The CLI and dashboard show the installation's name and address beside each code,
    and the docs say to enter only a code you started. That helps people. It doesn't authenticate.
  - Someone who starts a sign-in to a person's own installation gets a session as that person. It
    can create Tasks with their links, and can switch a `readOnly` link to `readWrite` without a
    consent screen. `writes.enabled` and `pushRepositories` still bound it (see Later).
- **Shared Apps share fate.** GitHub allows 50 device-code submissions an hour for each App, so a
  stranger can use them up (`device_flow_rate_limited`). It keeps ten tokens for each person, App
  and scope set, and an eleventh revokes the oldest. An org that approves the shared reach App
  approves every installation that uses it. The App's owner never sees a token, but can revoke all
  of them. A team's own App avoids all of this.
- **Org restrictions hold.** An org that restricts OAuth Apps must approve the reach App first.
  Until then GitHub refuses, and Orka reports that instead of working around it.
- **A stale fork can refuse a push.** GitHub wants the `workflow` scope when a branch has workflow
  files the fork doesn't have yet. Orka reports that refusal, and syncing the fork fixes it.
- **Custody is worth more to steal.** Someone with sealed custody and the snapshot key gets refresh
  tokens for people's links. Refreshing one breaks Orka's copy, which shows up as
  `credential_link_expired`.
- **Neutralising isn't complete.** It covers GitHub's own syntax and `/` commands. A bot that acts
  on other text can still react to a comment made as the person.

## Impact

- **API and CRDs.** All optional:
  - `WorkspaceCredentialReference` gains `source` and `provider`, and `name` becomes optional except
    for a Secret. `spec.workspace` gains `pullRequest`.
  - `ConnectorProvider` gains `spec.github` and a client-authentication mode without a secret. A
    Connection records that it is one of these links and which scopes its person chose.
  - PromptAttempt credential bindings gain link fields. There is no storage schema change.
- **Flags and values.** `--github-sign-in-allowed-users`, `--github-requester-writes`,
  `--github-requester-push-repositories`; `controller.githubSignIn.allowedUsers`,
  `.taskAccess.agents`, `.displayName`, `.builtinTools`, `.oauthApp`, `.badgeApp`,
  `.writes.enabled` and `.writes.pushRepositories`; `orka login --read-write`, `--private-repos` and
  `--badge`; `orka logout --all`.
- **Upgrade.** Apply the CRDs first, and grant section 1's permissions only once every replica runs
  the new version, because an older one doesn't hide these Tasks. Existing values render the same
  manifests, and existing sign-in, OIDC and context-token configurations start and behave as before.
  A requester stamped by another source is never treated as a GitHub session's.
- **Rollback.** An older controller doesn't know these rules, so first:
  1. turn writes off and remove the `github:` bindings, so no new Task starts, then let requests in
     flight finish;
  2. delete the reach and badge Connections;
  3. delete every Task with source `github-session`, finished ones too, since an older API would
     show it to others. That also deletes its result and artifacts.

  An older controller refuses a write Task whose reference names no Secret, and reads without a
  credential. It never uses a link's token for either.
- **Operations.** The forwarder's listener needs its own Service and a rule in the publisher's
  egress policy. Only one provider in a namespace may declare the GitHub built-ins. Links need the
  persistent store and the snapshot key, as connectors do today.

## Alternatives considered

- **Only a GitHub App token.** Rejected: outside contributors couldn't act upstream, which is the
  main case.
- **Only a reach token.** Simpler, but nothing on GitHub would set Orka's activity apart. The badge
  costs one cached lookup.
- **A person's existing CLI token.** Rejected: Orka can't tell which App issued it, it is usually
  broad and long-lived, and it would route around an org's decision about the reach App.
- **Give the publisher the token for each operation.** Rejected: a compromised publisher could keep
  a token that reaches every repository the person can write to.
- **Require a namespace with one person in it, instead of owner-only reads.** Rejected: Orka can't
  check it, and one extra OIDC caller would expose private code.
- **Push anywhere the person can.** Rejected as the default, because of repository automation.
- **Per-Agent autonomy levels**, as in an earlier draft. Fixed rules cover every operation that
  exists today, with no new API.
- **Installation tokens ([#1233](https://github.com/orka-agents/orka/pull/1233)).** They act as the
  App, which suits team automation.

## Later

Each needs its own decision:

- Confirming a change to `readWrite`, or a new sign-in, from a session the person already holds.
- Tools that force-push, close, label, or reply to and resolve review threads. Thread tools should
  follow the contract proposed in [#1794](https://github.com/orka-agents/orka/pull/1794).
- The `workflow` scope. While section 6 blocks workflow edits, only a stale fork needs it.
- Commenting on the issue a Task implements, Sessions, schedules, delegation and commit signing.
- The same links for OIDC and context-token callers, container Tasks and RepositoryMonitors.
- GitHub Enterprise Server, and one sign-in for both GitHub and model access.

## Slices

In this order:

- [ ] **Providers and custody:** `spec.github` in both validators, providers without a client
      secret, device flow in the controller, scope checks, the refresh Lease and sign-out. Tests:
      default chart values render a valid provider, an ordinary provider with no tools is still
      refused, and a crash between rotation and storage asks for a new sign-in.
- [ ] **Sign-in:** the user allow-list and sign-in without agent hosts.
- [ ] **Own Tasks:** routes, RBAC, the sealed source, owner-only reads and the Task limits. Every
      check that compares the source with `api` handles `github-session` too. Tests: a Kubernetes,
      OIDC and context-token caller with the same name or subject gets 404 on every route, an
      unsealed Task never runs, and an owner can decide their own approval.
- [ ] **Reads:** link references, freezing, the ticket and forwarder for clone and fetch, and the
      GitHub read tools.
- [ ] **Writes:** comments, pushes and pull requests with section 6's rules. Tests: fail over
      between a successful send and its receipt, two replicas racing on one request, a moved branch,
      the default branch as a target, racing calls for the last comment slot, and turning writes off
      midway.
- [ ] **Badge:** the badge provider and the choice of link for each operation.
- [ ] A recipe for a personal install and for an outside contributor.

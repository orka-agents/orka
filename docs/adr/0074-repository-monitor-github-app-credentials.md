# 74. Mint RepositoryMonitor GitHub tokens from a GitHub App, per operation

Date: 2026-12-04

## Status

Proposed. Lets a RepositoryMonitor reference a GitHub App instead of stored tokens, and has
Orka mint an installation token for each operation. Reuses the GitHub App workspace
credential and minter from #1232 and PR #1233 rather than adding a second mechanism.
RepositoryScan credentials are left unchanged.

## Context

Every RepositoryMonitor credential is a static token in a Secret. `gitSecretRef`,
`readCredentialRef`, `publicationReadCredentialRef`, `publicationCredentialRef` and
`forgeCredentialRef` are `corev1.LocalObjectReference`s
(`api/v1alpha1/repositorymonitor_types.go`). Three places turn them into tokens:

- The controller. `repositoryMonitorGitHubToken` returns the forge token if one is set,
  else the read token. `repositoryMonitorForgeToken` is for mutations. Both read the Secret
  through `repositoryMonitorCredentialToken` (`repositorymonitor_credentials.go`).
- The API server's webhook commands: `repositoryMonitorGitHubToken` in
  `internal/api/github_monitor_commands.go`, used for collaborator permission lookups and
  for removing trigger labels.
- The credential broker's monitor-owned rebase publication: `issueBranchRebaseCredential`
  in `internal/api/acp_credential_broker.go`.

Write workflows need four distinct Secrets (`repositoryMonitorCredentialRefsForWrite`).
Review, repair and implementation Tasks receive the same Secrets by name through
`workspaceCredentialReference` (`task_workspace_credentials.go`).

Orka never mints these tokens. An operator using a GitHub App has to run a separate minter
that rewrites every Secret at least hourly, for each repository and each role. That
rewriting collides with the ACP dispatcher's resourceVersion freeze
(`freezeWorkspaceCredentialVersions` in `acp_credentials.go`): a token rotated between
reservation and push ends the Task as `CredentialBlocked`. The repository monitor guide
documents the current workaround, which is to retry publication after a 401 until the
token is refreshed outside Orka.

PR #1233 adds `type: GitHubApp` to `WorkspaceCredentialReference`. For that type the broker
mints a token for each publisher operation, limited to the Task's repository and the role's
permission, from a Secret of type `orka.ai/github-app` that holds `appId` and a PEM private
key. Its minter lives in `internal/api`, where the controller can't use it. PR #1233 also
refuses App Secrets on non-agent Tasks, on `commitSigningCredentialRef`, and in the monitor
rebase broker path.

Two facts shape the API:

- The five monitor fields are read throughout the controller, the API server and their
  tests. Changing their type from `LocalObjectReference` touches every reader at once, far
  more than one bounded change can carry, and it can't be split without leaving the build
  broken in between.
- With a minted token the operation decides the permission, not the Secret. The rule that
  the four roles name four distinct Secrets exists so that a read token is never a write
  token. One App key minted per operation already gives that separation.

## Decision

### API

- Add `spec.githubAppCredentialRef` of type `GitHubAppCredentialReference` with `name`, and
  `key` defaulting to `privateKey`. The Secret has the shape PR #1233 defines: type
  `orka.ai/github-app`, the App ID or Client ID under `appId`, and a PEM private key under
  `key`.
- A CEL rule makes it exclusive with `gitSecretRef`, `readCredentialRef`,
  `publicationReadCredentialRef`, `publicationCredentialRef` and `forgeCredentialRef`.
  Existing monitors are unaffected. Moving a monitor to an App removes its token fields in
  the same update.
- `spec.commit.signingCredentialRef` stays separate and must name a different Secret from
  the App Secret.
- The distinct-Secrets rule in `repositoryMonitorCredentialRefsForWrite` applies only to
  token references. An App reference satisfies every role that write workflows, label
  triggers and review publishing require.
- App references are accepted only for `github.com` repositories, the same limit as
  PR #1233.

### One credential contract

- A provider-neutral package, `internal/forgecredential`, defines `Access`, a set of
  Orka-level operations, and a `Source` interface:
  `Token(ctx, Request{Owner, Repository, Access}) (string, error)`.
- `StaticSource` returns the stored token, as today, and ignores `Access`. A stored token's
  reach is whatever the operator gave it.
- The GitHub App source lives in `internal/githubapp`, which becomes the shared home of the
  minter from PR #1233. It maps `Access` to GitHub permissions and mints for exactly one
  repository:

  | Access | Used for | GitHub permissions requested |
  | --- | --- | --- |
  | repository read | inventory, CI checks, usage, contains-base checks, collaborator permission lookups | contents, pull_requests, checks, statuses: read |
  | issue read | issue inventory | issues: read |
  | Actions read | CI job logs, only when `repair.ciEvidence.jobLogs` is on | actions: read |
  | pull request write | publishing reviews, resolving review threads, replying to review comments, opening implementation pull requests | pull_requests: write, contents: read |
  | issue write | issue status comments, removing trigger labels | issues: write |
  | branch write | update-branch repairs, monitor-owned rebase publication | contents: write, pull_requests: write |
  | status write | readiness commit statuses | statuses: write |

  GitHub refuses a mint that asks for more than the installation grants, so each operation
  asks only for what it uses. An App without `actions: read` keeps working until job logs
  are turned on.
- Every controller and API call site names the access it needs.
  `repositoryMonitorGitHubToken` and `repositoryMonitorForgeToken` take an `Access`
  argument. A mutation such as review thread resolution, which today calls
  `repositoryMonitorGitHubToken`, asks for write access explicitly instead of relying on
  that function returning the forge token.

### Minting

- One mint per controller operation: one inventory run, one publish, one mutation. The
  token lives in a local variable for that operation and isn't cached across operations. A
  401 during the operation triggers one re-mint.
- The private key is read from the Secret for the mint and isn't retained. The throttle and
  rate-limit state from PR #1233 stays in memory per process.
- A minted token never enters a Secret, Task spec, status, condition, event, log line or
  error string. Failures surface as fixed codes (`github_app_installation_missing`,
  `github_app_permission_refused`, `github_app_secret_invalid`, `github_app_unavailable`)
  on the monitor's existing `GitSecretInvalid` condition reason and on run records.
- The minter uses the same GitHub API base URL as the controller's other GitHub calls.
- A call about another repository, such as a fork's head in
  `repositoryMonitorRepoHeadContainsBase`, uses the token minted for the monitor's
  repository. Public forks stay readable. Private forks are out of scope, as they are for a
  repository-scoped token today.

### Tasks

- Review, repair and implementation agent Tasks get the App reference on each workspace
  credential field (`type: GitHubApp`, `key` copied). The broker from PR #1233 mints per
  publisher operation, and the attempt freeze covers the App Secret, which changes only
  when its key rotates.
- The patch-to-PR container Task (`createRepositoryMonitorIssueMutationTask`) can't carry
  an App reference. When a monitor uses an App and an implementation reaches that path, the
  implementation job is blocked with `github_app_container_publication_unsupported` and no
  container Task is created. Agent implementations that publish through the broker aren't
  affected.
- The monitor-owned rebase publication (`issueBranchRebaseCredential`) mints branch-write
  access for the monitor's repository when the monitor uses an App. Commit signing stays
  token-only.

### Validation

- The controller (`validateRepositoryMonitorCredentialRefs`) and the API
  (`validateRepositoryMonitorCredentialSecrets`) accept the App Secret shape: the Secret
  type, a canonical `appId`, and a parseable RSA key under `key`. Validation makes no GitHub
  call. Installation problems surface on the first operation.
- The API requires the caller to be allowed to `get` the App Secret, as it does for token
  Secrets, in the same change that adds the field.

### Alternatives not taken

- **`key` and `type` on each existing field.** It mirrors the Task API and would allow a
  token in one role and an App in another. It needs the type change described above, and an
  App monitor would repeat the same Secret name in four fields. Nothing needs the mixed
  case. Per-role App references can be added later without breaking this field.
- **Infer App mode from the Secret's type.** No API change, but behavior would depend on a
  property of another object that the monitor doesn't show. PR #1233 chose an explicit
  `type` on the reference for the same reason.
- **Cache minted tokens until near expiry.** Fewer GitHub calls, at the cost of a
  long-lived in-memory credential store that has to be invalidated on key rotation. PR #1233
  doesn't cache either. Two mint calls per operation is small next to an inventory run.
- **Mint in the controller and hand the token to the Task.** That puts a minted token in a
  Secret or Task spec, which this record forbids.

## Consequences

- Operators no longer need an external token minter or four role Secrets per monitor.
  Rotating the App key still ends queued Tasks as `CredentialBlocked`, as rotating a token
  does.
- A monitor uses either stored tokens or an App, not both.
- An App Secret reaches every repository the App is installed on. Anyone who can create or
  update a monitor that names it can point that monitor at any of those repositories. That
  is the reach of an org-wide token today, and the same scope PR #1233 has for Tasks. Give
  each monitor its own App, separate from the App used for sign-in
  ([ADR 0037](0037-github-sign-in.md)), and install it only on the repositories that
  monitor should act on. The `use` permission proposed in #1220 is where this can be
  narrowed further.
- Each operation costs two GitHub calls to mint: the installation lookup and the token.
- An implementation that would fall back to the container patch-to-PR path stops instead of
  publishing.
- RepositoryScan keeps token-only credential fields until it gets the same treatment.

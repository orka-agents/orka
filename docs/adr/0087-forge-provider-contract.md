# 87. Put forges behind one provider contract, so each forge can live out of tree

Date: 2026-12-11

## Status

Proposed. This record defines the forge-provider contract. A forge is a Git hosting service with pull or merge requests: GitHub and GitHub Enterprise Server, Azure DevOps Services and Server, GitLab, Bitbucket Cloud and Data Center, Gitea and Forgejo, and Gerrit. The record covers the forge-neutral model Orka works in, the operations it needs from a forge, how a provider built and released outside this repository plugs in and is admitted, how credentials and Orka's comments reach it, what every provider must pass, and how today's GitHub code moves behind the same contract. The work is tracked in #1721.

- Azure DevOps is the first forge built against the contract, out of tree from its first release. GitHub stays in tree and keeps working as it does today. It moves behind the contract in stages (section 13) and leaves the tree only under a later record.
- The model comes from how all of these forges work (section 2), not from GitHub outward. A provider declares what its forge can do, and core either degrades a feature in a named, reported way or refuses it (4.2). It never degrades silently.
- Core describes what Orka says as structured documents, each provider renders them in its forge's markup (section 5), and core sanitises all model-written text before a provider sees it (section 6).
- It is opt-in, with one exception. Nothing changes for an installation that doesn't set `--enable-forge-providers` and register a `ForgeProvider`, except that, from GitHub's first migration stage, model-written text in comments is rendered within a fixed Markdown subset (section 6). Links, embeds and raw HTML in it show as text whatever any setting says. A flag can relax references and Markdown structure, for one release.
- The two core changes for read-only Azure DevOps workspaces stand as they are: #1718 (repository identity) and #1719 (read credentials minted per operation from a workload identity). Sections 8 and 11 say how they meet the contract.
- It adds no readiness gate and no storage `ContractRevision` change.
- It supersedes section 10 of [ADR 0082](0082-owned-pull-request-loop.md) and amends three catalog entries of [ADR 0064](0064-code-comment-decisions-controller.md) and one of [ADR 0068](0068-code-comment-decisions-platform-packages.md) (section 14). On acceptance, their Status lines and index rows record that.

Line references are to `main` at `23a820c5b`. #1717, which restyles the monitor's comments, was open when this was written; references to its code name functions, not lines.

## Context

### Orka talks only to GitHub

| Area | Where | Today |
| --- | --- | --- |
| RepositoryMonitor | `api/v1alpha1/repositorymonitor_types.go:17-27` | `provider` is an enum with one value, `github`, and a pattern pins `repoURL` to github.com. The controller never reads `provider`; the API server refuses any other value (`internal/api/monitor_handlers.go:123`). |
| Monitor forge calls | `internal/controller/repositorymonitor_*.go` | Inline REST and GraphQL calls to `https://api.github.com` (`repositorymonitor_inventory.go:40`). They cover pull request and issue inventory, checks and statuses, compare, reviews and review threads, collaborator permission, code owners and teams, commit status, update-branch, issue comments, and the pull requests that issue implementation opens (`repositorymonitor_issue_actions.go:2532`). No interface sits between them and GitHub. |
| Monitor comments | `repositorymonitor_publish.go`, `repositorymonitor_issue_actions.go`, `repositorymonitor_finding_threads.go` | The controller renders GitHub Markdown itself, with hidden HTML-comment markers (`orka:repo-monitor`, `orka:issue-status` and others) that it parses back for dedupe, adoption and verdict import. #1717 restyles these comments with GitHub alerts, badges and `<details>` blocks. |
| Events | `internal/api/server.go:413` | `POST /webhooks/github` verifies `X-Hub-Signature-256` and parses GitHub's payloads for label and comment commands. |
| RepositoryScan | `api/v1alpha1/repositoryscan_types.go:73-77`, `internal/security/security.go:665-673` | The same one-value enum. `ValidateRepositoryScanSource` refuses any URL that `ParseGitHubRepositoryURL` doesn't accept. Patch evidence reads GitHub directly (`repositoryscan_patch_evidence.go`). |
| Task workspaces | `internal/controller/acp_workspace.go:418-431` | Cloning is host-neutral and takes any credential-free HTTPS URL. The identity isn't: it is labelled `github` whatever the host, and any other `sourceRepository.provider` is refused. #1718 adds `azuredevops` for `dev.azure.com`. |
| Publisher | `internal/publisher/types.go:205-207`, `internal/publisher/service/types.go:302-304` | `PullRequestReconciler` and `PRReconcilerFactory` are provider-shaped. Their one implementation refuses any provider but `github` (`internal/publisher/service/github_pr.go:320-322`), and the controller reads the receipt's forge ID only in its `github:` form (`internal/controller/acp_publication.go:587-594`). |
| Credentials | `internal/publisher/service/types.go:85-94`, `internal/api/acp_credential_broker.go` | The broker releases one credential per publisher operation, by role (`SourceRead`, `TargetRead`, `TargetWrite`, `Forge`, `CommitSign`), after checking the Task, the operation and the attempt's frozen binding. A bare token becomes GitHub's `x-access-token` Basic header (`:419`). Monitors and scans read their Secrets directly. #1233 adds GitHub App tokens minted per operation, and #1719 adds Entra tokens minted per operation from a workload identity. |
| Storage | `pkg/storage/v1/monitor_types.go` | Monitor records name their forge fields after GitHub (`GitHubMutationRecord`, `GitHubReviewID`, `GitHubUpdatedAt`), but the fields hold opaque strings, numbers and times. |

Some GitHub-only surfaces act for a person or an agent, not for a monitored repository: sign-in ([ADR 0037](0037-github-sign-in.md)), agent hosts and Connections ([ADR 0035](0035-agent-hosts.md), [ADR 0036](0036-agent-hosts-from-connections.md)), the linked-account built-in tools ([ADR 0033](0033-user-connectors.md)) and the agents' GitHub tools. This record leaves them alone (section 12).

### Forges differ in shape, not in kind

Each forge hosts Git, identifies a proposed change, shows its diff at exact commits, takes comments and verdicts, reports statuses and tells integrations when something happened. How each does it differs more than a GitHub-shaped design would allow. These differences, from each forge's own documentation, shape section 2:

- **Revisions.** Azure DevOps records each push to a pull request as a numbered [iteration](https://learn.microsoft.com/en-us/rest/api/azure/devops/git/pull-request-iterations/list?view=azure-devops-rest-7.1), GitLab keeps [diff versions](https://docs.gitlab.com/api/merge_requests/) of a merge request, and a Gerrit change is a series of [patch sets](https://gerrit-review.googlesource.com/Documentation/concept-patch-sets.html) of one commit. GitHub, Bitbucket and Gitea have only the head commit of a branch.
- **Verdicts.** GitHub reviews approve, request changes or comment. Azure DevOps [votes](https://learn.microsoft.com/en-us/rest/api/azure/devops/git/pull-request-reviewers/create-pull-request-reviewer?view=azure-devops-rest-7.1) are 10, 5, 0, -5 or -10. Bitbucket Data Center has `NEEDS_WORK`. Gerrit has administrator-defined [labels](https://gerrit-review.googlesource.com/Documentation/config-labels.html) such as `Code-Review` from -2 to +2, and submit requirements decide whether a change may merge.
- **Comment anchors and threads.** A GitHub [review comment](https://docs.github.com/en/rest/pulls/comments) names a commit, a side and a line. Azure DevOps [threads](https://learn.microsoft.com/en-us/rest/api/azure/devops/git/pull-request-threads/create?view=azure-devops-rest-7.1) name a pair of iterations and line and offset spans, and have seven statuses. GitLab [positions](https://docs.gitlab.com/api/discussions/) carry three diff commits. Gerrit comments belong to a patch set and carry an `unresolved` flag.
- **Statuses.** GitHub has [commit statuses](https://docs.github.com/en/rest/commits/statuses) and [check runs](https://docs.github.com/en/rest/checks/runs). Azure DevOps branch policies read [statuses on the pull request](https://learn.microsoft.com/en-us/rest/api/azure/devops/git/pull-request-statuses/create?view=azure-devops-rest-7.1), optionally per iteration. Gerrit's `Verified` is a label vote.
- **Events.** GitHub signs webhooks with HMAC-SHA256. Azure DevOps [service hooks](https://learn.microsoft.com/en-us/azure/devops/service-hooks/services/webhooks?view=azure-devops) use basic authentication or custom headers. GitLab sends a [token or a signature](https://docs.gitlab.com/user/project/integrations/webhooks/). Gerrit's core event source is [`stream-events`](https://gerrit-review.googlesource.com/Documentation/cmd-stream-events.html) over SSH.
- **Markup, triggers, ownership and identity** differ too: Markdown dialects and mention syntax, labels against tags and hashtags, `CODEOWNERS` against path-based required-reviewer policies and Gerrit's `OWNERS`, and stable account IDs against display names. Self-hosted products such as GitHub Enterprise Server, Azure DevOps Server and Bitbucket Data Center lag their cloud counterparts, so the same forge offers different features by version.

Teaching the controller each of these would turn every monitor feature into a branch per forge, and every new forge into a change to core.

### How Orka already admits components built elsewhere

| Precedent | What it shows |
| --- | --- |
| Storage adapters (#512, `pkg/storage`) | A nested Go module holds the protobuf contract, the gRPC wire library (`pkg/storage/v1/wire`, with `adapterkit` for servers) and the conformance suite (`storagetest`). In its in-cluster mode, the controller dials a Service over TLS 1.3 with a projected ServiceAccount token whose audience names the adapter (`orka.ai/storage/<adapter>`, `internal/storageconfig/config.go:82-84`), and the adapter checks the token with a TokenReview. A `Describe` handshake returns the contract version, a `ContractRevision` that counts mandatory obligations (`pkg/storage/v1/provider.go:9-10`), and the families the adapter serves. The controller refuses an older adapter with one precise reason (`internal/storageclient/remote/remote.go:278-332`). Optional families are tied to the feature flags that need them, and optional capabilities never raise the revision (ADR 0067, "Contract revisions gate mandatory obligations"). |
| Execution workspace providers (ADRs [0015](0015-provider-versioning-draining-pools-and-services.md), [0021](0021-execution-workspace-domain-and-ownership.md) and [0022](0022-workspace-crd-control-plane-and-agent-data-plane.md); [orka-workspace](https://github.com/orka-agents/orka-workspace)) | An operator-owned registration has a `lifecycleState` of `Active`, `Draining` or `Disabled`. Core alone decides `Ready`, from a fresh observation at the current generation, the contract and the lifecycle state (`internal/controller/execution_workspace_provider_controller.go:96-116`). Consumers check that one condition plus a subset of required features, and fail closed with a typed reason. |
| Gateway adapters (ADRs [0012](0012-gateway-inbox-outbox-semantics.md), [0013](0013-stage-gateway-resource-rollout.md) and [0032](0032-gateway-interim-delivery.md); `docs/development/gateway-protocol-v1.md`) | "Provider SDKs, raw provider payloads, and provider credentials stay at the adapter edge." Orka probes an adapter's capabilities and admits each binding against them; an optional delivery kind needs its capability. |
| ACP runtimes (`GET /v2/capabilities`) | Features are admitted by advertised capability, not by runtime name. |

The proposed ADR 0085 (#1707) gives environments the same shape: kinds and an adapter SDK in a nested module, conformance suites, and no readiness gate.

### What already points this way

ADR 0082 §10 puts the owned-pull-request loop's forge calls behind one interface with GitHub as its only implementation, and lists the operations the loop needs. #1474 reconciles abandoned GitHub mutations. Any forge raises the same question: a mutation whose outcome is unknown must be found again by its key. #1425 and #1490 are credential-role failures. In the first, a reply falls back to the read token. In the second, a thread stays open because the credential may not resolve it.

## Decision

### Engineering principles

The sections below apply six principles. A slice that can't meet one changes this record first.

- **One contract, two real implementations.** GitHub and Azure DevOps are both first-class providers of the same contract, and both prove it from its first revision, so the contract can't quietly take GitHub's shape. Core's consumers (monitors, scans, Task workspaces and the publisher) call `forge.Provider` and read capabilities. They never branch on a provider's kind or a forge's host, and never import a provider's code; an import guard enforces the second. Everything specific to a forge lives in its provider: API shapes, markup, event verification and the mapping of permissions and owners. Three transitional exceptions are named here, and none may grow:
  - the in-tree GitHub implementation until stage 3. Through stage 1 it moves behind `forge.Provider`, and from the end of stage 1 it answers `Describe` in process and is admitted by the same checks as any provider, apart from those that need a `ForgeProvider` object and 9.3's readability check, which section 8 keeps off `provider: github` objects (section 13);
  - resolving `provider: github` to that implementation without a `ForgeProvider` object, also until stage 3;
  - the repository identity rules core applies to Task workspaces without a provider (`github.com`, and `dev.azure.com` from #1718). For a Task with a provider, they only cross-check the identity the provider returns (section 11).
- **Shared, tested semantics.** One conformance suite, `forgetest`, defines what the contract means, and it runs unchanged against every provider: against an in-memory fake, against fixtures recorded from each forge, and against a live forge before each release (section 10). Every optional behaviour is a declared capability that core admits, runs in a named degraded form, or refuses (4.2). Nothing falls back silently, to GitHub or to anything else.
- **Hygiene, defined once.**
  - Contract types are versioned: generated from protobuf in a package named for the contract version, with a revision for mandatory obligations (section 3).
  - Errors are typed, and every path that can't decide fails closed (4.3).
  - Every mutation is idempotent by key, by nature or by compare-and-swap (4.3).
  - Retry, pagination and rate-limit behaviour is defined in the contract and implemented once in the common library, not in each provider (section 3).
  - Logs are structured and never carry a credential, a request or response body, or repository content (4.3).
- **The conservative choice wherever security is at stake.** Each call carries the least credential its operation needs, and the roles each operation permits are fixed. The controller's own reads use an identity that never reaches a Task (section 8). A capability that is missing, unknown or withdrawn stops the feature that needs it unless 9.3 names a degraded form. Model-written text is sanitised once, in core (section 6). A mutation never runs without a key, a forge credential and the forge's own compare-and-swap where it has one (4.3). Only an operator can admit a provider (section 9). Wherever core can check something itself instead of trusting a provider, it does:
  - the role of every credential;
  - the sanitised form of every text field;
  - every byte a provider renders, before it is posted (5.2);
  - the repository and change named in every result, and every URL before a credential goes to it (4.3).
- **No copy-paste between providers.** A helper that more than one provider needs goes into `pkg/forge`, the common library every Go provider imports (section 3). A helper that fits only one forge stays in that provider.
- **Incremental migration.** GitHub moves behind the contract one area at a time, in the order the spike found (section 13). The same suite proves each step, together with GitHub's existing tests and the live end-to-end tests. A step that changes behaviour is a defect, apart from the rendering subset of section 6. Nothing lands as one rewrite.

### 1. What core keeps and what a provider owns

| Core | Provider |
| --- | --- |
| Monitors, scans, Task workspaces, the publisher and the store, and deciding what to read and write, and when | Speaking one forge's API: endpoints, pagination, conditional reads, rate limits, payload shapes and API versions |
| Which credential an operation uses, its role, and every check before the credential is released | Using the credential it is handed, for that one call only |
| Normalised events: dedupe, matching them to monitors, and authorizing commands by reading the forge again | Receiving the forge's webhooks, service hooks or event stream, verifying them the way that forge requires, and normalising them |
| What Orka says, as structured documents; which findings appear and in what order; sanitising all model-written text | How it looks in the forge: markup, wording, badges and collapsible blocks; encoding and decoding Orka's marks; fitting the forge's limits |
| The readiness outcome | Publishing it as the forge's status, where the forge has one |
| Dedupe, adoption and verdict-import rules | Reading back what it published, including every earlier format, as structured marks |

Code specific to a forge stays out of core once that forge has a provider, apart from the three transitional exceptions the principles name.

### 2. The forge-neutral model

Core works only in these nouns. Each provider maps its forge onto them and keeps the native value next to the neutral one wherever the mapping loses detail.

| Noun | Meaning in the contract | How forges differ |
| --- | --- | --- |
| Change | A request to merge a source into a target branch. It has an opaque native ID and a display number. | Pull request (GitHub, Azure DevOps, Bitbucket, Gitea and Forgejo), merge request with `id` and `iid` (GitLab), change named by project, branch and Change-Id, with no source branch (Gerrit) |
| Revision | One state of a change under review: an ID, its head and base commits, and when it appeared. | Native on Azure DevOps (iterations, which a retarget also creates with the same head), GitLab (diff versions) and Gerrit (patch sets). The provider synthesises it from the head commit where the forge has none. |
| Review | One actor's verdict, with the revision and time it was given where the forge records them: `none`, `comment`, `approve`, `approve-with-suggestions`, `changes-requested` or `reject`, plus the native value | GitHub review events, Azure DevOps votes (which record no revision), GitLab approvals and requested changes, Bitbucket participant states, Gerrit label votes |
| Mergeability | Whether the forge itself would let the change merge now: `clean`, `behind`, `conflicted`, `blocked` or `unknown`, plus the native value | The forge evaluates it: GitHub's mergeable state, Azure DevOps branch policies, GitLab's merge status, Gerrit's submit requirements. Core never recomputes it from reviews. |
| Thread | A conversation on a change, anchored or not, with replies, a `resolved` flag and the native state | Resolve and unresolve (GitHub, GitLab), seven statuses (Azure DevOps), comment states and tasks (Bitbucket Data Center), an `unresolved` flag (Gerrit) |
| Anchor | Where a thread points: the revision it was made on, the old and new paths, the old or new side, and a line range | Commit and side (GitHub), iteration pair and line and offset spans (Azure DevOps), three diff commits and both paths (GitLab), patch set and range (Gerrit). Keeping an anchor in place on later revisions is the forge's business. |
| Status | A named result on a change, Orka's own or a check's: state, description and link | Attached to a commit (GitHub, GitLab, Bitbucket, Gitea), or to the change and optionally a revision (Azure DevOps). The provider declares the scope. Gerrit has no named statuses: its `Verified` is a label vote, one per account, so a Gerrit provider doesn't advertise `statuses.write`. |
| Label | A name people attach to a change or an issue to signal something | Labels, tags or hashtags, as the forge has them. Some record who applied them and when; Azure DevOps pull request tags, as its REST API returns them, don't. |
| Event | A hint that something changed | Signed webhooks, webhooks with a shared token, service hooks with basic authentication, or an event stream. The provider hides the source. |
| Actor | An account: a stable ID, a login, and its kind (`user`, `bot` or `application`) | Logins and display names change or repeat; stable IDs don't |
| Permission | An account's ability on a repository, as one of six levels defined by what the account can do (4.3) | Each forge's roles, groups and policies, mapped by the provider |
| Owner | An account or team that owns paths, as the forge defines owners | `CODEOWNERS` (GitHub, GitLab, Bitbucket Cloud, Gitea), required-reviewer policies with path filters (Azure DevOps), `OWNERS` files (Gerrit's code-owners plugin) |

Three rules follow:

- **Core keys its work by head commit, as today.** A review, a repair and a readiness outcome belong to a head commit. A head's revision is the latest revision with that head, and its ID travels with the head, so anchors and statuses can name the revision natively, and a forge that keeps old revisions can still show them. When a change's current revision changes and its head doesn't, as after an Azure DevOps retarget, core publishes its readiness status again for the new revision.
- **A review counts at a head only when the forge says so.** A review whose revision the forge doesn't record isn't at any head, so anything that waits for reviews at the current head, such as settling, doesn't take it as one.
- **Nothing is inferred from a forge's name or version.** A provider declares its nouns' native vocabularies, its capabilities and its limits for the forge version it is connected to, and declares them again on every handshake. A self-hosted upgrade then shows up as a capability change, and a cloud product and its server edition can be registered as separate providers.

### 3. The contract: module, wire and versions

- **Module: the common library.** `pkg/forge` (`github.com/orka-agents/orka/pkg/forge`) is a nested Go module, as `pkg/storage` is. Core builds against it in the same tree, and every Go provider imports a tagged release. Its packages:
  - `v1`: the protobuf service definitions and the Go types generated from them for the model of section 2 and the documents of section 5, the `forge.Provider` interface, the capability strings, the typed errors and the contract constants;
  - `v1/wire`: the gRPC client core uses, and the server kit providers use. The kit handles TLS, caller authentication and the binding of callers to repository prefixes, health, metrics and structured logging, as `adapterkit` does, and checks untrusted text and unknown request fields (section 6);
  - `v1/forgehttp`: the client a provider uses toward its forge. Responses are bounded and a credential is never sent along a redirect. Reads are retried with backoff within the call's deadline, and mutations never are: core retries them after looking up an `Unknown` outcome. The client paces on the forge's rate-limit signals, answers `RateLimited` with a retry time when the wait would pass the deadline, and pages through link headers, continuation tokens and page numbers. Its conditional-read cache is keyed by the calling installation and the credential's identity as well as the request, and serves a cached body only after the forge answers "not modified" to the current call's own credential. A provider supplies only its forge's parsers: how it signals a rate limit and where the next page is;
  - `v1/render`: the neutraliser of section 6, and a plain CommonMark renderer for the documents, which a provider may use as it is or extend;
  - `v1/forgetest` and `v1/forgefake`: the conformance suite with its fixture recorder, and an in-memory provider (section 10).

  It imports neither the root module nor `internal/`, and a test enforces that, as `pkg/storage/v1/imports_test.go` does.
- **Library versions.** Releases tag `pkg/forge/vX.Y.Z`, as `pkg/storage` releases tag `pkg/storage/vX.Y.Z`. The contract version is the package path: `orka.forge.v1` is `pkg/forge/v1`, and a later contract version is a new package beside it in the same module, so a provider can serve both while core speaks both. Each release fixes two numbers, and the server kit reports both from the release the provider was built with, so a provider can't claim obligations its library and suite don't define:
  - `ContractRevision` counts mandatory obligations. `Describe` reports it, and admission checks it against core's minimum (9.2). A release that raises it is a minor release.
  - The protocol revision counts changes to the wire schema. It travels on every call and decides which request fields core may set. It can rise without a new obligation.

  Patch releases fix the library without changing either. A provider not written in Go builds on the protobuf definitions alone and must keep every rule the server kit enforces for Go providers, which the suite checks against it:
  - the TokenReview audience and the allowlist of controller ServiceAccounts;
  - the binding of callers to repository prefixes;
  - refusing a credential whose role doesn't match the operation;
  - refusing unknown request fields, `SanitizedText` that the neutraliser would change, and rendered parts whose digest doesn't match;
  - structured logs without secrets or content;
  - retry, pagination and rate-limit behaviour.
- **Wire.** gRPC over TLS 1.3, with one service per family (section 4). Core is always the client: the controller dials the provider, and nothing dials core. Messages are bounded at 16 MiB, as on the storage wire. Lists are paged with opaque cursors, and a provider refuses a response that would exceed the bound instead of cutting it. Each call carries a protocol revision. Core never sets a request field that the provider's revision doesn't know, and the server kit refuses a request with a field it doesn't know, so a new filter or compare-and-swap field is never silently dropped (ADR 0067, "Newer request parameters are refused, not silently dropped").
- **Contract identity.** `ContractVersion = "orka.forge.v1"`, with an integer `ContractRevision` that starts at 1.
  - A new revision adds mandatory obligations only, so revision N meets every earlier one, and the conformance suite at revision N defines it.
  - Core requires a minimum revision and refuses a provider below it with one reason.
  - An optional operation is a capability (4.2) and never raises the revision.
  - A breaking change gets a new contract version, which core speaks beside the old one for at least one release.
- **Handshake.** `Forge/Describe` returns `ProviderInfo`:
  - the contract version, the contract revision and the protocol revision;
  - the provider's `kind`, a DNS label of at most 32 characters such as `azuredevops`, which becomes `publisher.Repository.provider`, and the forge instance it serves, as a canonical base URL. Core refuses two providers of one kind that serve different instances, so stable IDs, status IDs and forge IDs qualified by kind never collide; a second instance of a forge product registers under a kind of its own, such as `gitlab-example`;
  - the adapter's name and version, and the forge product and version it is connected to;
  - the families it serves, its capabilities and its limits (4.3);
  - the scope of its statuses: a commit, or a change and its revision. A provider whose forge has native revisions, which can change without a new head, must declare the change-and-revision scope, and core refuses commit scope from it, so a success never carries over to a new revision of the same head;
  - the Markdown dialect its renderer targets, which must be one that `pkg/forge` can parse, and the presentation constructs it uses from the fixed set in 5.2;
  - how a bare Git token is presented to the forge's Git endpoint: `bearer`, or `basic` with the user name the forge expects. Core refuses a user name that contains `:` or a control character. A forge whose Git password is bound to an account, such as Gerrit's HTTP password, uses a reference that holds the whole header (section 8).

  `Forge/HealthCheck` is cheap and needs no forge credential. Every other call carries the contract version and revision in its headers, and the server refuses a call without them, as the storage wire does.

### 4. Operations

#### 4.1 Families

Every call that reaches the forge about a repository carries its stable ID (4.3), apart from `GetRepository`, which takes the canonical URL that `ResolveRepository` returned and returns the stable ID every later call carries. Every call carries a deadline, and at most one credential with its role (section 8). It carries none only for a repository the provider reports as public, as monitors read public GitHub repositories today without a token. A mutation always carries a credential, and is idempotent by one of the three means in 4.3. In the role column, a *content read* returns something that can reach a Task, a prompt or a record, and a *decision read* returns a fact core uses only to authorize or route work. Section 8 says which credential each one carries.

| Family | Operations | Required or capability | Credential role |
| --- | --- | --- | --- |
| Repository | `ResolveRepository`, `GetRepository`, `WhoAmI` | required | none for `ResolveRepository`; content read for `GetRepository`; `WhoAmI` carries the credential it describes |
| Changes | `ListChanges`, `GetChange`, `ListRevisions` | required | content read |
| Content | `ListChangeFiles`, `Compare`, `GetCommit`, `GetFile`, `GetBranch` | required | content read |
| Reviews and comments by others | `ListReviews`, `ListComments`, `GetComment` | `reviews.read`, `comments.read` | content read |
| Checks | `ListChecks`; annotations and bounded logs for one check | `checks.read`; `checks.evidence` | content read |
| Events | `WatchEvents` (section 7) | `events` | none; the stream carries no forge credential |
| Orka's documents | `Render`, `ResolveAnchors`, `PublishReview`, `UpsertIssueStatus`, `PostReply`, `MarkFindingFixed`, `ListMarks` (section 5) | `Render` is required; `reviews.write`; `reviews.inline`, which also covers `ResolveAnchors` and `MarkFindingFixed`; `issues.status`; `replies.write`; `threads.resolve` | none for `Render`, which calls nothing; content read for `ResolveAnchors`; write for the rest. `ListMarks` and key lookups serve the mutation they precede or recover, and carry its forge credential |
| Status | `SetStatus` on a change's head and revision | `statuses.write` | write |
| People | an account's permission level | `permissions.read` | decision read |
| Label history | who applied a label to a change or an issue, and when | `labels.history` | decision read |
| Owners | owner entries at a commit, as the forge defines owners; a team's visibility and permission on the repository; whether an account is an active member of a team | `owners.read` | content read for owner entries; decision read for teams |
| Labels | remove a label | `labels.write` | write |
| Branches | update a source branch from its target, compare-and-swap on the head; read the target's rules (must be up to date, merge queue); accept a Git push to a change's source as an update to that change | `branches.update`; `branches.rules`; `source.push` | write to update; decision read for rules; `source.push` is a declaration, not a call |
| Change writes | `ReconcileChange` | `changes.write` | write |
| Forks | whether maintainers may push to a change's source in another repository | `forks.edit` | decision read |
| Issues | list open issues by label, author or mark, and read them; create an issue from a document | `issues.read`; `issues.write` | content read, or write to create |

What the main operations return:

- `ResolveRepository` turns a URL into the repository's canonical credential-free HTTPS URL and clone URL, or refuses a URL form the forge doesn't serve. It calls nothing and takes no credential. `GetRepository` returns the stable ID, the default branch and whether the repository is public.
- `GetChange` returns the change's native ID and number, link, title, body, author, source and target branches, repositories and commits, the current revision, draft state, state, whether it merged and its merge commit, mergeability, labels, requested reviewers, the review decision, how many files it changes, and when it was created, last pushed, merged or closed. `ListChanges` filters open changes by target branch, author or source-branch prefix. `ListRevisions` lists a change's revisions.
- `ListChangeFiles` answers for the head commit core names, and refuses if the head has moved. For each file it gives the path, previous path, status, old and new modes, whether it is binary, additions, deletions and the patch, plus a truncation flag. `Compare` gives the same for two commits, with ahead and behind counts and the commits between them. `GetCommit` gives a commit's parents and changed files. `GetFile` returns a file at a commit, or proof that the path doesn't exist there.
- `ListReviews` returns reviews and votes with author, verdict, and the revision and time where the forge records them (section 2). `ListComments` and `GetComment` return comments and threads on a change or issue, with author, anchor, state, replies, when each was created and last updated, and whether it was edited.
- `ListChecks` takes a change's head or a commit, and returns CI results only: build and pipeline runs, and statuses other systems posted. It never returns a merge-rule evaluation, such as a required-reviewer, comment-resolution or work-item policy, nor any evaluation that derives from a status Orka wrote, so a forge's merge rules never become Orka gates and Orka never waits on itself. Each check has an ID, name, source, link, the commit it ran on, and a state: `pending`, `waiting` (needs someone's approval to run), `success`, `failure`, `neutral`, `skipped` or `cancelled`, plus the native value. Core passes the IDs of the statuses it wrote and persisted, which are left out. The result says whether the list is complete.
- `ReconcileChange` opens a change from a source branch and repository to a target branch and repository, or finds the one this key opened. It also updates the title and body of a change Orka opened, from a change description document (5.1), only when the current title and body still have the digests the request names, and otherwise answers `Conflict`, as scan decoration does today (ADR 0064, "PR decoration is optional and idempotent"). It sets a change's target only when the current target is the one the request names, which also links stacked changes.

These families cover every forge call that the controller, the API server and the publisher make today for monitors, scans and Task workspaces. The surfaces section 12 leaves out are not covered. They cover the reads and most of the writes of ADR 0082 §10's table, but not all of them. The rest need documents and a `threads.open` capability that its slices add as optional capabilities (Known limitations):

- the per-head summary on an owned change, edited in place;
- a thread opened at a line to ask a person a question;
- replies on Orka's own finding threads;
- resolving the threads of findings that stop blocking without a fix;
- dismissal notes.

#### 4.2 Capability negotiation: degrade explicitly or refuse

- A capability is a fixed string defined in `pkg/forge`. When a provider lists a string core doesn't know, core records it and ignores it.
- `pkg/forge` classifies every field of the monitor and scan specs, and every Task workspace field: either it needs no capability, or it needs the capabilities in 9.3's table. A test walks the spec types and fails on a field with no class. On `external`, a field with no class is refused. Another test checks that every optional capability serves a feature, or is reserved for one a proposed record names.
- For each feature, 9.3's table says what happens without its capabilities. Either the consumer isn't admitted, or the feature runs in a **named degraded form**, such as findings that stay in the summary when inline comments aren't available. A degraded form is listed in the consumer's `ForgeDegraded` condition with the capability and the effect, and in the monitor's events, every time it applies. Nothing else degrades: core never emulates a missing capability with other calls, and never quietly runs a feature with less.

#### 4.3 Rules every provider keeps

A provider is part of the trusted base for the repositories it serves. It holds every credential core hands it for the length of a call, and its answers to permission, owner and team reads authorize commands that run agents. Registering a provider grants it that much, and only an operator can (9.1). The rules below keep an honest provider correct, and keep a bug in core or in the provider from widening what either may do. The conformance suite checks every rule, with two limits. It checks a permission mapping against the fixtures' permission matrix, not against every configuration a forge allows. Of credential hygiene, it checks only what leaves the provider. A provider documents the rest of both.

- **Exact commits.** Commits are Git object IDs. A content operation answers for exactly the commits it was asked about, or refuses. It never substitutes a newer head. A check names the commit it ran on, and core verifies it: the change's current head, or a merge commit whose two parents are exactly that head and the base commit of the head's current revision, which core confirms with `GetCommit`. Core counts any other check as pending and the list as incomplete, so stale CI never turns readiness green. That includes a status left over from an earlier Azure DevOps iteration, and a merge from before a retarget or a new revision. A check on the head itself, like one on the revision's merge, stays valid when the target branch moves without a new revision, as it does on GitHub today. Requiring a change to be up to date with its target is the forge's merge rule (`branches.rules`), not an Orka gate.
- **Completeness is explicit.** A truncated diff or check list says so; core never infers truncation from a count. Core treats an incomplete check list as pending and a truncated diff as a reason for a full review, as it already does for GitHub (ADR 0064, "Incomplete CI results retry the run" and "Rebased or truncated deltas get a full review").
- **Two repository identities.** Core derives a repository's identity from the canonical URL a provider returns, in its path form, as `canonicalWorkspaceRepositoryURL` already does for any HTTPS host: `github.com/<owner>/<repo>`, or #1718's `dev.azure.com/<org>/<project>/_git/<repo>`. Task and Session identities and the repository fields of records use it, as they do today, so a rename changes them as it does today. The stable ID from `GetRepository` survives a rename or a move, and keys what must not move with one: command IDs (section 7), the exclusion of Orka's own statuses (section 12) and forge IDs (section 11). It uses only `[A-Za-z0-9._-]` and at most 64 characters. Monitors and scans record it when they are admitted, and core refuses to go on when the same URL later has another stable ID, so a deleted and recreated repository is never taken for the old one.
- **Results are checked.** Core checks what a provider returns against what it asked for, and doesn't take the provider's word for it:
  - Every URL a provider returns, such as a clone URL, a change's source repository or a publication target, must be credential-free canonical HTTPS. Core sends a credential, of any role, only for a URL within the provider's `repositories`. A fork outside them can still be cloned without one, as fork reviews are today (`repositorymonitor_inventory.go:833-843`), and anything else is refused, so a provider bug can't steer a credential to another repository.
  - Every object returned names the repository's stable ID and the change or issue it was asked about. A `ReconcileChange` receipt names the requested repositories, branches and head commit.
  - A result that fails either check is treated as a failed call (`Invalid`). Core acts on none of it, records the mismatch in the consumer's condition, and treats a mutation's outcome as `Unknown`.
- **Stable object identities.** Change and revision IDs, comment, thread and check IDs, and account IDs stay the same for the object's life. Status IDs are also unique within the repository: a forge that numbers statuses per change, as Azure DevOps does, has the provider qualify them, for example `<change>/<id>`. Logins can change, so permission checks name accounts by ID, and the provider maps an ID to whatever its forge's API takes.
- **Permissions are defined by ability, and fail closed.** The six levels mean what the account can do on this repository, whatever the forge calls its roles:
  - `none`: nothing below;
  - `read`: clone, and read changes and comments;
  - `triage`: also manage labels and other metadata, without pushing;
  - `write`: also push to the repository's unprotected branches;
  - `maintain`: also manage repository settings, short of permissions;
  - `admin`: also manage permissions.

  A provider maps by ability, not by role name. An account that may create, comment on and vote on changes but not push is at most `read`. The provider documents its mapping, and the conformance fixtures include a permission matrix for its forge. A level it can't establish is `none`.
- **Idempotent mutations.** Every mutation is idempotent by one of three means, fixed per operation in `pkg/forge`:
  - **By key**: Orka's documents, change writes and new issues, including the replace edits of 5.2: for the issue status and the summary the latest write under the key wins, and a change description is also compare-and-swap. Each carries a key derived from Orka's mutation record. The provider stores the key with the object wherever the forge allows hidden data, such as a marker or a property, and a lookup by key finds the object again. A lookup carries the forge credential and returns, for each match, the author's stable account ID and a digest of the object's current text in `pkg/forge`'s canonical encoding; core accepts a match only when that ID equals the `WhoAmI` account of the same credential, the key names this monitor or publication intent, and, for a change, its repositories, branches and head commit match the request. A key that anyone else planted never matches, as #1474 requires for comments today. A provider that can't store a key for one of these operations doesn't advertise the capability that needs it.
  - **By nature**: removing a label, where `NotFound` counts as `Applied`, and setting a status, where the latest write wins. An uncertain status write recovers by publishing pending, as today (ADR 0064, "Uncertain readiness POSTs recover through pending").
  - **By compare-and-swap**: updating a branch on its expected head, changing a change's target from its expected target, and updating a title and body from their expected digests. A lost race answers `Conflict`.

  The result of a mutation is one of three:
  - `Applied`;
  - `NotApplied`: nothing changed, so it is safe to retry;
  - `Unknown`: the outcome is uncertain, so core looks it up, or re-reads the compare-and-swap precondition, before retrying.

  The monitor already records mutations this way (#1474; ADR 0064, "Attempted but unrecorded summary updates are ambiguous"). The contract applies it to every forge.
- **Limits are advertised.** `ProviderInfo` gives the provider's maximum lengths for a change's title and body and its maximum number of inline comments. When a Task's attempt is reserved, core renders its change description with `Render`, which calls nothing, and refuses the Task when the rendered title or body is over the limit, so a Task never runs only to fail at publication. A provider refuses text over its limits; neither side cuts it. Documents are fitted by the rule in 5.2.
- **Paging, pacing and retries are defined once.** On the wire, lists are paged with opaque cursors (section 3). Toward the forge, conditional reads such as ETags, pagination and pacing by the forge's rate-limit signals happen inside the provider, through `forgehttp`, which retries reads within the call's deadline and never retries a mutation. Core sees `RateLimited` with a retry time, and retries only across calls: after `Unavailable` with backoff, after `RateLimited` at the time given, and after `Unknown` only once a lookup or a re-read precondition shows the mutation didn't apply.
- **Typed errors.** `Unavailable` and `RateLimited` (each with a retry time), `Unauthenticated`, `PermissionDenied`, `NotFound`, `Conflict` (a lost compare-and-swap or a changed precondition), `Invalid` and `Unsupported`. Core classifies failures only by type, never by message text.
- **Credential hygiene.** A call's credential is used for that call's forge requests and nothing else: it is never cached, logged, stored or reused for another call. It is never sent along a redirect, and responses are bounded. ADR 0063 records the same rules for the GitHub reconciler ("Strict GitHub REST client").
- **Structured logs, with no secrets and no content.** The server kit logs one structured record per call: the operation, the repository's stable ID, the outcome, the error type, the duration and the number of forge requests. No log line, metric label or error message carries a credential, a request or response body, or repository content.

### 5. Documents: core says what, the provider renders how

#### 5.1 What core sends

Core describes everything Orka writes to a forge as a document of structured fields. Every string field in a document is `SanitizedText` (section 6), apart from validated identifiers: IDs, commit hashes, numbers and enumeration values. Finding titles, commands and evidence are model-written, so they are `SanitizedText` too, and so is every file path as rendered. A finding's path becomes an identifier only when core matches it exactly against a path `ListChangeFiles` returned for that head; it then travels raw in the anchor fields alone, and a path that matches nothing is never an inline candidate.

| Document | Fields |
| --- | --- |
| Review result | verdict, head commit, revision and confidence; the summary; findings in core's order, each with its ID, priority, title, body, suggested fix, file and line, its group (`to-fix`, `fixed-at-this-head` or `outside-changes`), the head it has been open since, and what already raised it; validation status, image, command and evidence; and the findings core proposes as inline comments |
| Issue status | the stage track (Plan, Build, Pull request and Merge, each `done`, `next`, `queued`, `working`, `in-review`, `paused`, `needs-you` or `failed`), the phase, the block reason as a code, the next step as an Orka command where there is one, the summary, plan steps, acceptance criteria, check commands, and the linked change |
| Finding fixed | the finding's ID and the commit that fixed it |
| Reply | to another account's thread: whether Orka changed something, the pushed commit, and a note; or an answer to an `ask` command, with its target commit and whether it was cut |
| Issue | a follow-up issue's title and body |
| Change description | the title and body of a change Orka opens or decorates: a Task's own `prTitle` and `prBody`, the default title derived from its prompt, an issue implementation's proposed title and the issue it implements, or a scan's remediation notes |

Each document carries a **mark**: the structured form of what today's hidden markers hold. That is its identity (namespace, monitor, item number, head, run, review, publish, finding and repair job IDs, as each kind needs), the verdict, and the dedupe keys.

Core keeps the policy. It decides which findings appear and in which group, from the blocking priority, the blocking categories and whether security-sensitive findings may be posted. It orders them, and picks the inline candidates by `publish.inline.minPriority` and `maxComments`. A document never needs the monitor's spec to be rendered.

#### 5.2 Render, check, then write

Every write that carries text takes two calls, so that core checks the exact bytes before anything reaches the forge. That covers Orka's documents, a change's title and body, a new issue and a status description.

1. **The provider renders.** `Render` takes a document and returns a rendered object, and calls nothing. The rendered object lists every part that will go to the forge: a summary body, each inline comment with its native anchor, a reply, a title, a body, a status description, or a hidden property. Each part has its exact bytes, the spans that hold the mark, and the spans where each `SanitizedText` field of the document was rendered. The object also reports how many findings were shortened or left out, and carries a digest over all the parts in a canonical encoding that `pkg/forge` defines. Rendering is deterministic: the same document and provider release give the same bytes. An edit is one of two kinds, fixed per operation in `pkg/forge`:
   - **Replace**, for an object Orka owns, found by key with an author equal to the `WhoAmI` account: the issue status comment (`UpsertIssueStatus`), a summary rewritten under `review.publish.sameHeadPolicy: update`, and a change description. The rendered part is the whole new text. For the issue status and the summary, the latest write wins, as they overwrite in place today (`repositorymonitor_issue_actions.go:2678-2690`, `repositorymonitor_publish_update.go`). A change description keeps `ReconcileChange`'s compare-and-swap on the title and body digests and answers `Conflict` when a person has changed them (4.1).
   - **Extend**, for text that others may have edited, such as a fixed note before an inline comment's text. The render produces only the new part, so text already on the forge never passes through `Render`.
2. **Core checks every part, with its own code from `pkg/forge`:**
   - each part is within the provider's advertised limits, and inline comments are within `maxComments`;
   - each part parses in the declared dialect, and every construct is either in section 6's subset or in this closed presentation set:
     - headings, tables, thematic breaks, line breaks (including `<br>`) and `<sub>`;
     - collapsible blocks (`<details>`, with no attribute but a bare `open`, and `<summary>`, with none);
     - the forge's alert or callout syntax;
     - images, in Markdown or as `<img>` with only `src`, `alt`, `width` and `height`, optionally inside `<picture>` with `<source>` carrying only `media` and `srcset`, where every image URL is under an asset prefix the operator configured: the trusted provider Service entry's (9.1), or, for the in-process GitHub implementation, #1717's `--repository-monitor-comment-asset-base-url`;
     - links, in Markdown, as `<a>` with only `href`, as autolinks or as bare URLs, to the repository's canonical URL or a path below it, to Orka's configured UI URL or below it, or under a link prefix configured with the asset prefixes, which for the in-process GitHub implementation is the project home page #1717 links;
     - references to the change or issue the object is posted on, and to the ones the document links: the issue status's linked change, and the issue an implementation's change closes (`Closes #N` on GitHub). A link the forge renders as a reference, such as an ask reply's bare link to the comment it answers, counts as a reference. Core supplies those numbers and checks every reference in the output against them;
   - URLs are compared after parsing and normalising: same scheme and host, and a path under the prefix at a segment boundary, with no `..` segment left. So `https://assets.example.com` never matches `https://assets.example.com.example.net`;
   - no other mention or reference form of the dialect appears anywhere;
   - core's secret detector finds nothing in any part;
   - the mark appears only in the spans the provider declares for that kind of object, each at its declared position, such as #1717's verdict line first and its `orka:repo-monitor` marker last. The spans hold only the mark's character set and together decode to the document's mark, and the container's syntax appears nowhere else;
   - every `SanitizedText` field the fitting rule kept has at least one declared span, and the text content of each span, as the dialect parses it, equals the field's text content. A kept field without such a span refuses the write, so a provider can't leave model-written text unmapped;
   - no link, image, reference, autolink, bare URL or raw HTML node of the parse overlaps a span where a `SanitizedText` field was rendered, so the allowances above cover only the provider's own presentation, never model-written text. The conformance suite also renders canary values in every field;
   - every inline anchor is one that `ResolveAnchors` returned.

   A part that fails any check stops the write. The consumer's condition gets `RenderRejected`, naming the check, and core doesn't fall back to a plainer rendering.
3. **The provider writes exactly those bytes.** The write call carries the rendered object and its digest. The server kit recomputes the digest and refuses a mismatch, and the provider posts the parts byte for byte, adding nothing and re-rendering nothing. A replace writes the checked part as the whole text. An extend also carries the digest of the text it extends. Core gets that text from a lookup by key, which for an extend also returns the object's current text; core treats it as untrusted data that it never renders or puts in a prompt. The provider writes the checked part followed by that text unchanged, and answers `Conflict` when the text has changed. Core reads the result back, through a lookup by key, or `GetChange` for a change description, and checks that the returned digest is the digest of the bytes the edit should produce, which it computes itself from the checked part and the text it read; a mismatch is reported like a failed check, and the mutation's outcome is `Unknown`.

Forge writes that carry no text, such as resolving a thread, setting a thread's status or removing a label, have nothing to render. None of the surveyed forges composes Orka's text on the server from a template: each takes the comment, description or message as written. A forge may transform text after receiving it, such as normalising line endings or rendering Markdown for display, but what Orka sends is still the checked bytes. A provider that can't post exactly the parts it rendered doesn't advertise the write capability. No degraded form skips the checks. The GitHub implementation's golden corpus (13.1) must pass them, so the checks are proven against everything Orka renders on GitHub today, #1717's restyle included.

Within that flow, the provider:

- **Owns the presentation:** on GitHub, the alerts, badges and `<details>` blocks of #1717; on another forge, whatever its dialect and the fixed set allow. Wording, such as the headline for each stage, is presentation too.
- **Encodes the mark** in its forge's container, at a fixed position, and **decodes it on reads** only from that position, never by searching the text, including every format it has published before. `ListMarks` reads only objects written as these documents, never a change description or an issue body. It returns, for each object: its kind and keys, the verdict, the finding ID, the finding's normalised title, the commit a fixed note names, the author's stable account ID, and a digest of its current text in `pkg/forge`'s canonical encoding. Core applies its dedupe, adoption and verdict-import rules to these fields, matching on some keys or all of them as the rule needs. A mark alone never proves Orka wrote something: core adopts an object, or imports its verdict, only when its author's ID equals the `WhoAmI` account of the credential Orka writes with, which core compares itself, as GraphQL's `viewerDidAuthor` establishes today (`repositorymonitor_mutation_reconcile.go`).
- **Fits the document to the forge's limits** by one rule. Findings keep core's order. Each is shown in full, then by title only, then left out, and the verdict, the head, the counts and the validation status are never left out. The review says that Orka's record keeps them all, as it does today.
- **Says which lines can carry a comment.** Before core builds a review document, `ResolveAnchors` takes the inline candidates, each with a path core matched against the head's changed files (5.1), and returns those its forge can anchor on the revision, with their native anchors. Core puts only those in the document, and the rest stay in the summary.
- **Returns what it wrote**: the object's ID and link. Core keeps a digest of the document itself, not of the rendered body, so a provider upgrade that changes presentation changes no record.
- **Treats `MarkFindingFixed` as one mutation** with one key, however many forge writes it takes: on GitHub, a note on the inline comment and a resolved thread; on Azure DevOps, a thread status. The edit carries the digest of the text it extends and answers `Conflict` if that text changed. The result says whether the thread was resolved, so a resolve that the credential may not make is reported (#1490), not hidden.

### 6. Untrusted text: core sanitises, the provider renders a fixed subset

- **A provider never receives model-written or third-party text that core hasn't sanitised.** All such text travels as `SanitizedText`, including a change's title and body. Core's sanitisers come first: the review-text sanitiser (`sanitizeRepositoryMonitorReviewText`) and, for scan text, `neutralizePublishedText` (`internal/security/security.go:998`). They replace a value that looks like a secret with `[REDACTED]` and bound the text, and their callers collapse one-line fields. Then the neutraliser in `pkg/forge` escapes everything outside a fixed Markdown subset of paragraphs, emphasis, inline code, fenced code blocks, lists and block quotes.
  - Raw HTML of any kind, including comments and the `<details>` and `<summary>` tags that #1717 already neutralises, images, links, autolinks and bare URLs, mentions, issue and change references such as `#123` or `!123`, and lines that start with `/` all show as text.
  - HTML comment delimiters, every mark and key encoding any provider uses, mentions and line-leading `/` are escaped everywhere, inside code spans and fenced blocks too, so a mark can never appear in Orka's own comment by way of a quoted code block.
  - Priorities, verdicts and other enumerations are validated values, not text.
- **The provider renders `SanitizedText` within that subset.** It may escape more for its own markup, such as another forge's mention syntax, and never unescapes, strips or reinterprets the escaping. Core checks the rendered bytes before they are posted (5.2), so a renderer bug is caught at runtime, not only by the suite.
- **Fail closed.** The neutraliser is idempotent, and `pkg/forge` fuzzes that. Core's wire client checks every `SanitizedText` field with it before sending and refuses to send a document that neutralising would change. The server kit checks again on receipt and refuses the document (`Invalid`) instead of rewriting it, so neither side relies on the other. Secret redaction can't be repeated outside core, so core never sends text its sanitisers couldn't process. The conformance suite renders an adversarial corpus through the provider: hidden comments, marks inside code fences, nested collapsible blocks, images, links, bare URLs, mentions, references, command lines, secret-shaped values, and bidirectional and invisible characters. It parses the output in the dialect the provider declares, checks the raw output for marks and mentions, and fails on any construct outside the subset.
- **GitHub too.** In GitHub's stage 1 the GitHub renderer adopts the whole subset. Links and embeds in model-written text show as text, and no setting changes that. Raw HTML, references and Markdown structure outside the subset show as text too. `--monitor-comment-markdown-subset` is on by default in that release, and applies only to the in-process GitHub implementation. Setting it to `false`, for one release, lets `#N` references and the Markdown constructs of 5.2's presentation set (headings, tables and thematic breaks) through in model-written text. The neutraliser still escapes everything else outside the subset: other reference forms, links, embeds, autolinks, bare URLs, raw HTML, mentions, marks and line-leading `/`. 5.2 then skips only its check of reference numbers for the GitHub implementation's output; the check of reference forms and every other check still apply. That is the one deliberate rendering change in stage 1. A Task's own `prTitle` and `prBody` on GitHub keep today's checks (`ValidatePullRequestText`) until GitHub moves to a provider.
- **Text coming back stays untrusted.** What a provider returns from the forge, such as comments, check logs and diffs, is data. A provider withholds what its forge marks as secret, such as GitHub Actions' `::add-mask::` lines (ADR 0064, "Lines with ::add-mask:: are withheld"). Core still redacts it, as today, before any of it reaches a prompt or a record.

### 7. Events

- With `events`, `WatchEvents` is a server stream that the controller's leader opens to the provider. Each event carries:
  - a cursor and the forge's delivery ID;
  - the repository's stable ID;
  - a type from a closed set: `change.opened`, `change.updated`, `change.closed`, `change.labeled`, `change.unlabeled`, `comment.created`, `review.submitted`, `thread.comment.created`, `check.completed`, `issue.opened`, `issue.labeled` and `issue.comment.created`;
  - the change or issue number, the head commit and the revision;
  - the actor's account ID and kind;
  - for a label event, the label name and the forge's stable, unique ID for that label application. A label application without one is never a command, and a forge whose label history has no such IDs doesn't advertise `labels.history`;
  - for a comment, its ID and a digest of its text as it was created.

  It carries no body text.
- The provider receives the forge's webhooks, service hooks or event stream itself, verifies them as that forge requires, and buffers the events. Exposing that endpoint and holding its secret are the provider's installation concern, and nothing about them enters core.
- **Scope.** `WatchEvents` names the repositories this registration serves. The server kit binds each caller's ServiceAccount to repository prefixes configured on the provider's side and refuses a request, for events or anything else, that names a repository outside them, so installations sharing a provider can't read each other's events. Core drops an event for any other repository, and wakes only the monitors that reference that provider and watch that repository.
- **Events are hints.** Core reads again, through the read operations, everything it acts on:
  - a label's actor, through `labels.history`, and that actor's permission, through `permissions.read`;
  - a command comment's text and author, through `comments.read`. The comment counts only if its text matches the digest from the event and it was never edited, so a person who may edit someone else's comment can't turn it into another command. Today's rule is the same: only newly created comments are commands (`api/v1alpha1/repositorymonitor_types.go:250-253`).
  - Core refuses a command whose author is a `bot` or an `application`, or the `WhoAmI` account of any credential the monitor holds, as GitHub intake does today (`githubCommentFromBot` and the monitor-identity check in `internal/api/github_comment_commands.go`).
  - When the provider can't say whether a comment was edited, who wrote it or who applied a label, the command is refused.
- **No replays.** An event never authorizes anything by itself, and a replayed one can't repeat a command. Core derives command IDs from the monitor, the provider, the repository's stable ID and the comment ID or label event identity, as it derives them from the monitor and the GitHub comment ID today (`internal/api/github_comment_commands.go:340-342`), and stores them as monitor command records already are. Delivery IDs are deduplicated in memory only, as a first filter. Core also drops comment and label events created before the monitor was admitted, by the time read back from the forge, so a monitor created or recreated later never runs an old command.
- **Cursors.** Core keeps one cursor per provider, in the `ForgeProvider`'s status. An empty cursor means "from now". Core advances the stored cursor past an event only after the event has a durable outcome for every monitor it matches: a stored command record, a recorded refusal, or a drop that needs no record. After a restart, core resumes from the stored cursor and handles any event after it again; command IDs make that safe, because a command already recorded isn't recorded twice. When the provider no longer has a cursor, it answers `CursorExpired`. Core then starts from the provider's oldest event and sets an `EventsGap` condition, with an event naming the window, on every monitor that takes commands, because a command in the gap is lost. The next inventory poll covers everything else.
- Without `events`, monitors poll as they do today. Comment commands and label commands, which today arrive only through webhooks, aren't admitted (9.3). Label-gated reviews and review requesters keep working by polling, as ADR 0071 describes.

### 8. Credentials and roles

- **Core chooses and checks; the provider only uses.** Core resolves each call's credential by its role, with every check that applies today. For a Task, those are the broker's checks of the Task, the operation and the frozen binding; for a monitor or a scan, its own references. Core sends the resolved credential with that call and nowhere else. In this version a provider holds no standing forge identity for Orka's calls. The secret that authenticates the forge's webhooks to the provider is not a forge credential.
- **Keyless, per operation.** The credential comes from whatever type the reference names: a Secret holding a token, a GitHub App installation token minted per operation (#1233), or an Entra token minted per operation from a federated workload identity (#1719). A read-only Task that reaches Azure DevOps with #1719's tokens has no long-lived forge secret anywhere; #1719 refuses its type for write, forge and publication roles. Monitors get the same once their references accept that type (Slices). Minting that works for any forge stays in core. Minting that only one forge can do, such as #1233's GitHub App tokens, is part of that forge's in-tree code until the forge migrates (open questions).
- **Roles.** The existing five roles, each with one meaning on the wire, and one new role for the controller's own reads:

  | Role | Used for |
  | --- | --- |
  | `SourceRead` | Git clones of the source repository, by the publisher and by Tasks; every content read the controller makes for a monitor, a scan or a Task workspace, apart from reads of a publication target, with that object's own read credential; and the readability check of 9.3 |
  | `ControllerRead` | every decision read the controller makes for a monitor or a scan: permission levels, label history, team facts, branch rules and fork settings |
  | `TargetRead` | reads of a publication target, by the publisher and by the controller, such as a scan's verification of the commit and diff it published (with `publicationReadCredentialRef`) and whether its change has merged; and Git preflight and verify |
  | `TargetWrite` | Git push. Pushing to a branch needs no capability; repair, which updates a change by pushing to its source, needs `source.push` |
  | `Forge` | every mutation through the forge's API: Orka's documents, statuses, labels, branch updates, and change and issue writes; and the reads that serve those mutations, which are key lookups and `ListMarks`, never content reads |
  | `CommitSign` | never sent to a provider |

  Each operation has a fixed set of permitted roles. Content reads take `SourceRead`, or `TargetRead` when they read a publication target. Decision reads take `ControllerRead`. Mutations, and the key lookups and `ListMarks` that serve them, take `Forge`. `WhoAmI` takes the role of the credential it describes, and core sends it only with a credential it holds for that consumer.
- **Content reads use the object's own credential.** Anything that can reach a Task, a prompt or a record is read with the credential the object's namespace gave it: changes, diffs, files, comments, reviews, issues, owner entries, check states and check logs. So the controller never reads content for a namespace that couldn't read it itself, and a review Task's prompt holds nothing its own credential couldn't have fetched.
- **Decision reads use the controller's own identity, which never reaches a Task.** A decision read returns a fact core uses only to authorize or route work: an account's permission level, who applied a label, a team's membership, a branch's rules. A `ControllerRead` credential is configured per trusted provider Service, through Helm (9.1). The entry names exactly one source:
  - minting per operation from the controller's own workload identity, with #1719's type;
  - a GitHub App whose key the chart mounts into the controller (#1233);
  - a Secret the chart mounts into the controller.

  A `ControllerRead` identity is defined only in a trusted provider Service entry, with that role alone. The controller refuses to start when an entry's identity, such as an Entra tenant and client ID, a GitHub App or a Secret, also appears in #1719's `controller.workspaceCredentialIdentities` or anywhere else a reference in a namespace can name, and the broker refuses to mint a `ControllerRead` identity for any role. Core checks both itself, since both are controller configuration. There is no fallback between sources, or to any other credential. When the configured source can't produce a credential, as when minting fails, the read fails with `Unauthenticated` and the consumer's condition says `ControllerCredentialUnavailable`. The credential is never a Kubernetes object in the watched namespace, so no Task, monitor or scan can name it. The controller refuses to start when it would be, because Task workloads there can read Secrets. The broker has no endpoint that releases it, and it is never mounted into a Task, a runtime or the publisher. So the rights these reads need, such as reading other accounts' permissions or team membership, never widen the credential a review Task clones with. A ForgeProvider's `repositories` bound every repository it can be used for, and a monitor or scan is admitted only while its own read credential can read the repository (9.3).
- **Least privilege per call.** Each operation's permitted roles are fixed in `pkg/forge`, by the table above and 4.1. Core's wire client refuses to send a credential with any other role, and the server kit refuses one too, so neither side relies on the other.
  - A read the forge refuses fails with `PermissionDenied`, and the feature that needed it stops. Core never retries a read with another credential, so a write identity never stands in for a read identity that lacks a permission.
  - A mutation carries the forge credential and fails when there is none. Core never retries a mutation with a read credential (#1425), so a bug in core can't turn a read identity into a writer.
  - A monitor that only reads holds no write credential at all. A refused thread resolve is reported, not retried with another credential (#1490).
  - `provider: github` monitors and scans keep today's top-level references and their meaning until GitHub moves behind a `ForgeProvider` (section 13): monitors' API reads use the forge credential when one is set (`repositorymonitor_inventory.go:1511-1516`), and a scan's `readCredentialRef` stays resolved only by the clean-room workspace boundary (`api/v1alpha1/repositoryscan_types.go:109-113`). 9.3's readability check doesn't apply to them. The in-process implementation tags each read with the role of the credential it actually carries, `Forge` included, so the role check still holds, and the conformance case that refuses a read sent with `Forge` applies to it only for `external` objects. The rule follows the references the spec uses, not the forge: on `external`, every rule above applies.
- **Git transport.** Git over HTTPS stays in the publisher, which asks the broker for a credential per operation as it does today. For a repository on a provider, the broker presents a bare token in the scheme the provider advertises instead of GitHub's `x-access-token` form, and the scheme is frozen into the attempt binding with the provider. A reference that holds a whole `Authorization` header, or a type that mints one (#1719 mints `Bearer`), passes through unchanged.

### 9. Registration and admission

#### 9.1 `ForgeProvider`

`ForgeProvider` is a namespaced kind in `core.orka.ai/v1alpha1`, created in the watched namespace. Workspace providers, and the providers of the proposed ADR 0085, are cluster-scoped because one adapter installation serves many namespaces. A `ForgeProvider` is instead this installation's record of one provider, and its status, cursor and conditions have one writer, the controller that watches this namespace. Several installations can each register the same provider Service. It ships with admin and viewer roles and stays out of `api-editor-role`, so a caller who can create Tasks can't redirect forge traffic. The provider never reads it: it is core's record of where the provider is and what it reported.

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: ForgeProvider
metadata:
  name: azuredevops
spec:
  kind: azuredevops                   # immutable; must equal ProviderInfo.kind
  endpoint:
    serviceRef: {namespace: orka-forge, name: forge-azuredevops, port: 8443}
  repositories:                       # required: URL prefixes this provider may serve
  - https://dev.azure.com/contoso/example/
  lifecycleState: Active              # Active | Draining | Disabled (ADR 0015)
status:                               # written by core only
  observedGeneration: 3
  adapter: {name: forge-azuredevops, version: v0.1.0}
  forge: {product: azure-devops-services}
  contract: {version: orka.forge.v1, revision: 1}
  capabilities: [checks.read, comments.read, events, reviews.read]
  limits: {...}
  statusScope: change
  gitAuthorization: {scheme: bearer}
  functionalHash: sha256:...          # kind, endpoint, repositories, forge instance, status scope, Git authorization
  eventCursor: ...
  lastHandshakeTime: ...
  conditions: [Ready]
```

- The endpoint must be an in-cluster Service, because the controller's ServiceAccount token goes only to a Service, as for storage adapters. Every provider Service must be an entry of the controller's trusted provider Services, set through Helm: its exact `namespace/name:port`, with no wildcards, like ADR 0011's trusted Services, and the CA that signs its certificate. A Service in the watched namespace is refused even when listed: Task workloads there can read Secrets, so a provider's TLS key there would let them intercept every credential sent to it. For the same reason, the CA is mounted into the controller from the chart, never read from a Secret in the watched namespace.
- Core authenticates to the provider with a projected token for its own ServiceAccount, one per trusted Service, mounted by the chart as storage adapter tokens are. The token's audience is derived from the entry, not configured: `orka.ai/forge/<namespace>/<name>`. A token sent to one provider can't be replayed to another or to a storage adapter. The provider checks the token with a TokenReview that names its own audience, and an allowlist of controller ServiceAccounts, as `adapterkit` does. Core checks that the provider's certificate is signed by the entry's CA and names the Service's DNS name.
- `repositories` limits what a consumer can route through the provider. Each entry matches the canonical URL at a path-segment boundary.
- Each trusted provider Service entry also carries what only an operator may set:
  - the controller's `ControllerRead` identity for that provider (section 8);
  - the asset and link URL prefixes that rendered images and links may use (5.2), such as the badge base URL of #1717.

  Neither is in the watched namespace.

#### 9.2 Ready: one admission condition, decided by core

Core calls `Describe` when the object is created, on every generation change, and at least every five minutes, and calls `HealthCheck` every 30 seconds. `Ready` is true only when every check below passes. When one fails, the reason names the first failing check:

| Check | Reason when it fails |
| --- | --- |
| `lifecycleState` is `Active` | `ProviderDraining`, `ProviderDisabled` |
| The endpoint is a listed Service outside the watched namespace | `EndpointNotTrusted` |
| TLS and authentication succeed | `TLSFailed`, `AuthRefused` |
| The contract version is `orka.forge.v1`, at core's minimum revision or later | `IncompatibleContract` |
| `ProviderInfo` lists every required family | `RequiredOperationsMissing` |
| `ProviderInfo.kind` equals `spec.kind` | `KindMismatch` |
| The Git authorization scheme is valid | `GitAuthorizationInvalid` |
| The last handshake and health check succeeded, are fresh, and were made at the current generation | `ProviderUnavailable` |

That one condition is the provider admission condition. Every consumer reads it at the current generation before it starts new work, and no consumer probes a provider itself.

- **Work already bound** to a provider, such as a Task attempt or a monitor's publication of a review that has already run, checks less: the provider isn't `Disabled`, its UID and `functionalHash` are the ones bound, and its last handshake is fresh, met core's minimum contract revision, and still lists every capability the bound work needs. A provider that fails any of these stops its bound work too. So a `Draining` provider stops new work and lets bound work finish, as ADR 0015 defines for workspace providers, and `Disabled` stops everything.
- **Withdrawing readiness.** When a provider drains or a monitor stops being admitted, core may still set Orka's own readiness statuses to pending or failure, so a stale success doesn't stay on a change for the forge to merge on. That needs the provider to be reachable, not `Disabled`, and still advertising `statuses.write`. When it isn't, and Orka's success statuses remain on open changes, the monitor reports them in a `ReadinessStale` condition so a person can clear them. Operators drain a provider before disabling it. A published success always names one head, and, where statuses attach to a change, its revision, so a push or a new revision never inherits it. While a provider is unreachable, core can't change a status it published, and none of the surveyed forges expires a status by itself. So a success on an unchanged head stays until the provider is back, as one does today when Orka's controller is down (Known limitations).
- **Changes are re-checked.** Every change to a `ForgeProvider`'s capabilities, limits, families, repositories or conditions re-admits its consumers, so a capability or repository it stops advertising stops or degrades the features that need it. Cursor and time fields don't trigger this. A call answered with `Unsupported` mid-run is treated the same way.
- **Transient failures retry.** When a call gets `Unavailable` mid-run, that call retries with backoff; `Ready` changes only when the health check fails.
- **Deletion waits.** A finalizer keeps a provider from being deleted while a monitor, a scan or a Task that hasn't finished still references it (reason `ReferencesRemain`).

#### 9.3 Admitting consumers

| Consumer | Admitted when | Otherwise |
| --- | --- | --- |
| RepositoryMonitor, RepositoryScan | The provider is `Ready`, and the repository is within its `repositories`. The object's own read credential can read the repository, checked with `GetRepository` when the object is admitted and whenever that reference changes; every later content read uses the same credential (section 8). A content read that fails with `Unauthenticated` or `PermissionDenied` withdraws admission with `RepositoryNotReadable` until `GetRepository` with that credential succeeds again, so revoking a credential without changing its reference also stops the object. The provider advertises every capability the spec needs, or the table below allows the feature's degraded form. | The object's `Ready` condition is false with `ForgeProviderNotReady`, `RepositoryNotServed`, `RepositoryNotReadable` or `ForgeCapabilityMissing`, naming the capability. No inventory, review, repair or scan Task starts, and nothing falls back to GitHub. |
| Task with `workspace.forgeProviderRef` | The same checks, made when the attempt is reserved. The provider's UID, kind, `functionalHash` and Git authorization scheme are frozen into the attempt binding, as a workspace class binding is (ADR 0015). A change of `lifecycleState` alone doesn't change the hash. | A missing capability or an unserved repository fails the Task before its prompt. A provider that isn't `Ready` keeps the Task waiting within its existing pending bounds. A provider replaced under a bound attempt, with another UID or hash, fails that attempt. |

What each feature needs, beyond the required families, and what happens without it:

| Feature | Capabilities | Without them |
| --- | --- | --- |
| A monitor review stored only in Orka (`review.publish.enabled: false`) | none | — |
| `review.requireGreenCI` | `checks.read` | not admitted |
| `review.publish` | `reviews.write` | not admitted |
| `summary_with_inline_findings` | `reviews.inline` | degraded: findings stay in the summary |
| Resolving fixed findings' threads | `threads.resolve` | degraded: findings are marked fixed and their threads stay open |
| Readiness, published whenever `review.publish` is on | `statuses.write` and `checks.read`, because the outcome always reads CI | not admitted, so a forge without statuses can't serve a monitor that publishes reviews |
| Settling a head before review or repair (`spec.repair.settle`) | `reviews.read` and `comments.read` | not admitted |
| `targets.pullRequests.includeLabels`, and pause labels found by polling | none: these match label names only. Where anyone who can read may label a change, anyone who can read can start or pause a review | — |
| `repair.includeLabels`, `repair.ciOnlyLabels` and `policy.allowedRepositoryPermissions` | `labels.history` and `permissions.read`, because they check who applied the label | not admitted. Azure DevOps pull request tags, as its REST API returns them, record no actor, so label-gated repair isn't admitted there |
| Label commands, and pause labels taken in from webhooks | `events`, `labels.history` and `permissions.read`, and `labels.write` to consume command labels | not admitted |
| `review.exactEventEnabled` | `events` | degraded: heads are reviewed on the next poll |
| Comment commands | `events`, `comments.read` and `permissions.read`; on issues, also `issues.read`; for `ask`, also `replies.write` | not admitted |
| `review.requesters` ([ADR 0071](0071-repository-monitor-review-requesters.md)) | `owners.read`, `permissions.read` and `labels.history` | not admitted |
| Repair | `source.push`; `branches.update` for `updateBranchStrategy: merge`; `checks.read` for CI evidence | not admitted, so a forge without a source branch, such as Gerrit, has no repair |
| CI log evidence in repairs | `checks.evidence` | degraded: repairs get check names and states without logs |
| `repair.externalComments` | `comments.read` and `replies.write`; `permissions.read` for `requireAuthorPermission`; `threads.resolve` for `resolveOnFix` or `resolveBots` | not admitted |
| `repair.allowForkPullRequests` | `forks.edit` | not admitted |
| Issue workflows (`targets.issues`): triage, research and plan | `issues.read` and `issues.status` | not admitted |
| Issue implementation | `issues.read`, `issues.status` and `changes.write` | not admitted |
| A Task with `createPR`, and a scan's remediation pull requests | `changes.write` | not admitted |
| ADR 0082's later steps: syncing with the base, follow-up issues, stacks | `branches.rules`, `issues.write`, `changes.write` | reserved for those features |

### 10. Conformance: what every provider passes

`forgetest` in `pkg/forge` is the contract's executable form. The same suite runs unchanged against every provider, at the revision the provider declares, in three ways:

- **Against `forgefake`**, the in-memory provider in `pkg/forge`. This tests the suite itself, and core's own tests use `forgefake` to test consumers without any forge.
- **Against recorded fixtures**, in each provider's CI: HTTP exchanges recorded against a test organisation on the real forge and replayed. Before it saves a recording, the recorder:
  - removes authorization headers and tokens;
  - rewrites every organisation, project, repository, account and team name to made-up names such as `contoso` and `example`;
  - rewrites every GUID, numeric ID, identity descriptor and email address to synthetic values;
  - refuses to save the recording when it still holds a credential-shaped value or any identifier on the recording organisation's denylist, which the provider's CI keeps outside the repository.

  The in-tree GitHub implementation also runs against `test/fixtures/fakeforge`.
- **Against a live forge** before each provider release: every forge product and version the provider claims, which its release notes name. Live runs authenticate with keyless CI identities where the forge has them.

Core raises its minimum revision only when both the GitHub implementation and the Azure DevOps provider pass the suite at it. Core doesn't run the suite at runtime, as it doesn't for storage adapters; the handshake, the server kit's checks and the conformance record together are what admit a provider. The suite covers:

- **Model:** change and revision IDs that stay stable across pushes and force-pushes; revisions synthesised from the head where the forge has none; a new revision with the same head, as after a retarget; reviews without a revision; native values kept beside every neutral verdict, thread state and check state; mergeability as the forge reports it; and the permission matrix, which maps the forge's roles, groups and policies to the six levels by ability.
- **Content:** exact commits, a head that moved, truncation flags, renames, file modes and binary files, including a change that only flips a mode.
- **Checks:** a check from an earlier revision, which core must count as pending; a check on the current revision's merge commit, and one on a merge with another base, which core must count as pending; merge-rule evaluations and a status policy on Orka's own status, neither of which may appear; and two changes on one head.
- **Identity and URLs:** stable repository IDs within their character set and length, a URL resolving to a different stable ID, and returned URLs outside `repositories`.
- **Mutations:** keys, and lookups that return a planted key's real author so core rejects it; label removal that finds the label already gone; compare-and-swap writes that lose the race; the three mutation outcomes; and status IDs that stay unique with two changes on one head.
- **Documents:** the fitting rule, `ResolveAnchors`, deterministic rendering, a write that posts the rendered parts byte for byte (compared with the recorded request), a write whose digest doesn't match, `MarkFindingFixed` with and without resolve permission, marks read only from their position, and, for the GitHub implementation, the golden corpus of section 13.1. Core's own tests run 5.2's checks against a deliberately hostile renderer in `forgefake`.
- **Untrusted text:** the adversarial corpus of section 6, rendered and parsed in the declared dialect.
- **Events:** each event type, an edited comment, a bot or self-authored command, a label event without a forge ID, which must never become a command, a restart between handling an event for one of two matching monitors and storing the cursor, events before admission, `CursorExpired`, and a caller asking for a repository outside its prefixes.
- **Credentials and errors:** a mutation sent with a read role, a read sent with the `Forge` role, a token for another audience, a ServiceAccount not on the allowlist, public repositories without a credential, each typed error, and `RateLimited` with a retry time.
- **Library behaviour:** lists in each pagination style the forge uses, a rate-limit answer, a lost response to a mutation (which must come back `Unknown` and never be retried by the provider), two installations and two credentials reading the same object through the cache, an unknown request field, a `SanitizedText` field that the neutraliser would change, and a canary credential and canary repository content that must not appear in any log line, metric or error message.
- **Versions:** capabilities declared for the connected forge version, and a request field newer than the provider's protocol revision.

What the suite can't see from outside is whether a provider keeps a credential after its call ends. A provider states how it meets that part of credential hygiene.

### 11. Consumers

- **RepositoryMonitor and RepositoryScan.** `provider` gains the value `external`, which requires `forgeProviderRef: {name}`. `github` stays the default and keeps today's behaviour. The github.com pattern on the monitor's `repoURL` moves into a CEL rule that applies when `provider` is `github`, and `repoURL` gets a maximum length of 2,048 characters, as a Task's `gitRepo` has, to keep the rule within the CEL cost budget. Existing objects validate as before unless their URL is longer than that. With `external`:
  - `forgeProviderRef` and the monitor's `repoURL` are immutable, so mutation records, keys and status IDs never cross forges; a scan's `repoURL` is immutable already. `provider` becomes immutable on every monitor and scan, which changes nothing while `github` is its only value today;
  - credential references move under `spec.forge` (`readCredentialRef`, `publicationReadCredentialRef`, `publicationCredentialRef` and `forgeCredentialRef`), and the top-level ones, `gitSecretRef` included, are refused, so a controller that predates providers finds no credential for such an object;
  - the controller's content reads use `readCredentialRef`, apart from reads of a publication target, which use `publicationReadCredentialRef`; `readCredentialRef` also serves the object's Tasks and the readability check of 9.3; its decision reads use the provider's `ControllerRead` identity; and mutations and the reads that serve them use the forge credential (section 8);
  - `spec.triggers.forge` carries the same fields as `spec.triggers.github`, and `spec.triggers.github` is refused;
  - the GitHub API base URL, the comment badge base URL and the `GITHUB_TOKEN` fallbacks don't apply;
  - stored records keep their current fields (section 12).
- **The built-in GitHub webhook** (`/webhooks/github`) skips monitors whose `provider` isn't `github`, for comments, labels and review events alike. Today it matches monitors by `repoURL` alone (`internal/api/github_comment_commands.go`), so an `external` monitor on github.com would otherwise take each command twice, once without the provider's admission.
- **Tasks that monitors and scans create** inherit the `forgeProviderRef`. Their `gitRepo`, fork and publication repositories come from the URLs that `ResolveRepository` and `GetChange` return, instead of from github.com URLs core builds today (`repositoryMonitorHTTPSCloneURL`).
- **Task workspaces.** `spec.workspace.forgeProviderRef: {name}` is optional. With it, the dispatcher asks the provider to resolve `gitRepo`, derives the identity from the returned URL, and records it with the provider's kind. A `sourceRepository`, when set, must equal them. For hosts where core also derives an identity itself (`github.com`, and `dev.azure.com` after #1718), the provider's kind must equal core's label for that host (`github`, or `azuredevops`), and the dispatcher refuses an identity that differs from core's own, so a Task's recorded identity doesn't change when the Task moves onto a provider. #1718 refuses `azuredevops` with write intent or a publication target. With `forgeProviderRef`, Git push needs no capability, and `createPR` needs `changes.write`. Without `forgeProviderRef` nothing changes, including #1718's read-only identities.
- **Publisher.** For a repository on a provider, the publisher doesn't call the forge, and the broker refuses to release the `Forge` credential to it for `pull-request.reconcile`.
  - A provider-backed `PRReconcilerFactory` sends the `PullRequestIntent` to a new broker endpoint for forge operations. The controller checks the request as it checks credential requests for that operation today. It also checks the intent against the publication frozen in the attempt: repository, base, head branch and `ExpectedHeadOID`. The title and body come from the Task's frozen `prTitle` and `prBody`, or the default title, never from the intent. Then the controller resolves the `Forge` credential, calls `ReconcileChange` with both repositories, and returns the receipt.
  - The forge ID takes the form `<kind>:<stable ID>:<number>` for every provider, bounded at 128 bytes as today. The parts fit: a kind of at most 32 characters, a stable ID of at most 64, a decimal number of at most 20 digits and two separators make at most 118. GitHub's stable ID is its numeric repository ID, so GitHub receipts keep today's form (`github_pr.go:521-523`). The controller parses that form instead of only `github:` (`acp_publication.go:587-594`), and checks that the kind equals the attempt's frozen kind.
  - The publisher advertises the new endpoint through its existing `/v1/capabilities?features=` probe, and the controller refuses `createPR` on a provider until the publisher advertises it.
- **Issue implementation.** Its pull requests also go through `ReconcileChange`, with a change description document; today they bypass the publisher (`repositorymonitor_issue_actions.go:2532`). Today's lookup finds an existing one among open pull requests by head branch only (`findIssueImplementationPullRequest`). Pull requests opened before GitHub's stage 1 carry no key, and the GitHub implementation keeps finding them that way.
- **Egress.** A provider calls its forge's API from its own Pods, under its own egress policy. The SCM egress proxy keeps governing the publisher's Git traffic. Its host list must include the provider's Git hosts, and the operator sets that list, as today (`cmd/orka-scm-egress-proxy/config.go:23-24`).

### 12. Storage, readiness, and what stays GitHub-only

- **Storage: no `ContractRevision` change.** Records keep their GitHub-named fields, which hold the provider's IDs, URLs and times for any forge (`GitHubMutationRecord`, `GitHubReviewID`, `GitHubUpdatedAt`). For provider-backed monitors, a readiness status's `ExternalID` is stored as `<kind>:<stable ID>:<status ID>`; a bare ID is the built-in GitHub's. Three consumers parse these fields as base-10 integers today and skip a record they can't parse: `repositorymonitor_publish_update.go:44`, `repositorymonitor_finding_threads.go:142` and `repositorymonitor_readiness.go:98`. Before a provider-backed monitor is admitted, they treat these fields as opaque strings, and a provider-backed record that core can't interpret stops the operation that needs it instead of being skipped. `ReviewPublishRecord.BodyDigest` holds the document's digest; today it is written and never compared. Renaming fields waits for a revision that has another reason.
- **Readiness: no new gate.** `repositoryMonitorReadyOutcome` (`internal/controller/repositorymonitor_readiness.go:172`) stays the fixed sequence it is, and it stays forge-neutral. It reads checks through `checks.read` and publishes through `statuses.write`, under the same name, `orka/<namespace>/<monitor>/ready`, in the provider's status scope. Core still leaves out of CI only the status IDs it persisted, across all monitors and namespaces so that two monitors never wait on each other's statuses (ADR 0064, "Only persisted status IDs are excluded from CI evaluation"). For provider-backed monitors it matches the stored `<kind>:<stable ID>:<status ID>` form, so a mirrored repository with the same commits on another forge can't hide a status (today's lookup keys only on the commit, `repositorymonitor_readiness.go:92-98`). The forge keeps owning approval and merge. A forge's own merge rules, such as branch policies, never become Orka gates.
- **Out of scope.** Sign-in, agent hosts, Connections and the linked-account tools, the agents' GitHub tools and GitHub Skill sources act for a person or an agent, and keep their GitHub-only code. The agents' GitHub tools already refuse repositories outside github.com (`parseGitHubRepo`, `internal/tools/create_pull_request.go:94`). Moving any of these behind this contract needs a record of its own.

### 13. How GitHub moves

The GitHub implementation keeps every behaviour that the catalog ADRs record for it. It moves in three stages. Each stage is done only when the conformance suite, the existing GitHub tests and the live end-to-end tests pass unchanged.

1. **Behind the interface, in process.** The monitor, scan, webhook and publisher code calls GitHub only through `forge.Provider`. Today's GitHub code implements it in process. `provider: github` uses this implementation without a `ForgeProvider` object, with the credentials it uses today. Until the last step, monitors and scans on `provider: github` keep today's admission, and code that hasn't moved yet still calls GitHub directly. After the last step, the implementation answers `Describe` in process with every required family, and `provider: github` objects are admitted by the checks of 9.2 and 9.3, apart from those that need a `ForgeProvider` object (endpoint, TLS, lifecycle and `repositories`) and 9.3's readability check, which section 8 keeps off `provider: github` objects, with the outcome on each object's own `Ready` condition. The code moves in five steps, ordered by what the spike (13.2) found fits the contract as it is and what needed the contract to change:
   1. One setting for GitHub's API base URL, and the operations that fit by delegation: repository resolution and `GetRepository`, `WhoAmI`, listing and reading pull requests, revisions, changed files, commits, files and branches, permissions, owners and teams, label history, issue reads, branch updates, label removal and statuses. RepositoryScan's reads move here too.
   2. The reads whose shape changed: compare with an explicit truncation flag; checks with `waiting`, check IDs, commits and core-passed exclusions, without a token of their own, and CI logs; the reads that settling needs; and conditional-read caching inside the implementation.
   3. Document builders in core for reviews and issue status, then the renderers, including #1717's restyle and its badge setting, behind `Render`, `PublishReview` and `UpsertIssueStatus`. This step brings 5.2's render-check-write flow, the fitting rule, document digests, the rendering subset and its flag, and the golden corpus (13.1).
   4. `ListMarks`, `MarkFindingFixed`, replies and inline anchoring, replacing the text parsing behind dedupe, adoption and fixed notes.
   5. Issue implementation, the publisher's reconciler and RepositoryScan's decoration and verification through `ReconcileChange`. This replaces ADR 0082 §10's interface: the owned-pull-request loop calls `forge.Provider`.

   Each step is its own change. It passes the `forgetest` cases for the operations it moves, against recorded fixtures and `test/fixtures/fakeforge` (extended to the API subset), plus GitHub's existing tests and the live end-to-end tests, and changes no behaviour apart from the rendering subset in step 3. Through stages 1 and 2, the built-in path keeps verifying GitHub's signed webhooks itself and keeps parsing commands from the signed payload, as today. For `provider: github` objects, the in-process implementation meets `events` through that built-in webhook: 9.3's event rows are satisfied by it, and `WatchEvents`, cursors and `EventsGap` don't apply to them. They move to section 7's model, with the digest check, in stage 3.
2. **Servable over the wire.** The same implementation is also built as a standalone provider with the `pkg/forge` server kit, and a `ForgeProvider` of kind `github` can point at it. Both paths run side by side, the live end-to-end tests cover both, and both must produce the same repository identities (`github.com/<owner>/<repo>`), records and comments.
3. **Out of tree.** The GitHub provider moves to its own repository, `provider: github` resolves to a configured `ForgeProvider`, and the GitHub webhook route moves into the provider. The built-in path stays for one release behind a flag and is then removed. This stage needs its own record: it changes the default installation, moves the Secrets that monitors use today, and supersedes the catalog entries that describe the in-tree GitHub code.

#### 13.1 Comments already on GitHub

Pull requests and issues carry comments that today's code, and #1717's, have posted. They keep working through every stage:

- The GitHub implementation's decoder reads every format Orka has published, from the position Orka writes it in:
  - the monitor's markers `orka:issue-status`, `orka:repo-monitor`, `orka:repo-monitor-inline`, `orka:repo-monitor-reply` and `orka-monitor-ask:`, and #1717's `orka:review-verdict`, with `orka:repo-monitor` matched on some of its keys, as the same-head lookup matches its prefix today (`repositoryMonitorReviewMarkerPrefix`);
  - the publisher's change-body markers `orka.publisher.pr-intent.v1` and `orka.publisher.pr-session.v1` (`internal/publisher/service/github_pr.go:38-39`);
  - the verdict from the hidden `orka:review-verdict` line first, and from the earlier `**Verdict:**` line only where #1717 still accepts it, directly after the review's heading;
  - fixed notes in all three forms: `✅ Addressed in`, the badge form and `**Fixed** in` (`repositoryMonitorAddressedPrefix` today, `repositoryMonitorAddressedNote` in #1717);
  - inline finding titles in both the `**P1: title**` form and the badge form.
- A golden corpus of comments, as each Orka release rendered them, is part of the GitHub implementation's conformance. So adopting owned comments, importing a same-head verdict and detecting fixed notes behave the same before and after each stage.
- No stage changes the marker formats. A new format is a provider change that keeps decoding the old ones.

#### 13.2 What a spike found

A throwaway spike sketched the provider interface against the monitor's publish, inventory, comment and readiness code at `main`, with #1717 applied, and wrapped today's functions in a GitHub adapter. Reads and plain writes fit by delegation: listing and reading pull requests, changed files, updating a branch, setting a status and reading a permission. The rest needed the contract to change, and it did:

- **Renderers read policy and store records** (`renderRepositoryMonitorReviewBody` reads the monitor's spec; the issue status renderer derives its stage track and headline together). Hence documents that carry core's selection, groups and stage track (section 5).
- **Fitting the size limit mixes order and bytes** (`repositoryMonitorReviewFindingsBudgetBytes`). Hence core's order and the provider's fitting rule (5.2).
- **Dedupe parses rendered text and matches marker prefixes.** Hence `ListMarks` and position-only decoding (5.2).
- **Marking a finding fixed is two GitHub writes** that can half-succeed (#1490). Hence one mutation that reports both (5.2).
- **CI merges three GitHub sources and reads its own token** (`repositoryMonitorCheckCI`). Hence `waiting`, check IDs and core-passed status IDs (4.1).
- **Settling reads push times, comments and reviews.** Hence the push time on changes and the `reviews.read` and `comments.read` families.
- **Polling relies on ETags and rate-limit headers** (`repositorymonitor_poll_cache.go:247`), **compare truncation is inferred from 300 files**, and **inline anchors follow GitHub's patch rules**. Hence provider-side caching, explicit truncation flags and provider-side anchoring (4.3, 5.2).
- **The GitHub API base URL is set in four places.** It becomes one setting of the GitHub implementation.

### 14. What this supersedes and amends

- **ADR 0082 §10, "The forge boundary"** (proposed) is superseded. Its interface is `forge.Provider`. Its operations are rows of 4.1's families, apart from the documents and `threads.open` capability that 4.1 lists as added with its slices. Its rule that nothing forge-specific enters a Task spec, a Session or the storage contract stays.
- **ADR 0068, "Unclonable scan sources never admit Tasks"**, is amended. Its rule stands, but "GitHub is the only supported provider" holds only for `provider: github`. On `external`, `ResolveRepository` checks a scan's source.
- **ADR 0064, "Readiness is a commit status; GitHub owns approval and merge"**, is amended to hold for any forge: readiness is published through the provider's status capability, in its status scope, and the forge owns approval and merge.
- **ADR 0064, "Only persisted status IDs are excluded from CI evaluation"**, is amended: for provider-backed monitors the persisted ID is qualified by provider kind and repository stable ID (section 12). It still spans all monitors and namespaces.
- **ADR 0064, "Forge token never leaves the controller"**, is amended. For a scan on `external`, the forge token also goes to the provider, for each forge call the scan makes with it: decorating the remediation pull request, and the key lookups that serve it. Verifying the commit and diff it published, and checking whether that pull request merged, are reads of the publication target, with `TargetRead`. The token is still never persisted, logged or passed to workers.
- Other catalog entries about GitHub keep governing the GitHub implementation. Examples are ADR 0063's "GitHub reconciler tokens are per operation" and "Strict GitHub REST client", ADR 0064's entries on monitor publishing, threads and CI evidence, and ADR 0068's entries on the GitHub tools. Where one of them records a forge-neutral rule, sections 4 to 7 make that rule every provider's obligation.
- Not amended:
  - ADR 0011: forge credentials are released by the existing publisher broker and resolved by core, and providers mint nothing.
  - ADR 0037 and the other person-facing GitHub records (section 12).
  - ADR 0071: its rules stay as they are for GitHub, including owner teams that are visible and have write access, and no matching of owners to paths. `owners.read` returns the owner entries and team facts that those rules need, and the rules stay in core. On another forge, the provider maps its own idea of owners onto the same answers and documents the mapping. Without `owners.read`, `review.requesters` isn't admitted.
  - ADR 0067: storage doesn't change.

## Alternatives considered

- **Code for each forge in core, one package per forge.** Every monitor feature would become a branch per forge, every new forge a core release, and every forge's SDK part of core's dependency graph. Storage and workspaces already went the other way.
- **A GitHub-shaped contract**, with pull requests, review events and commit statuses as the model. Azure DevOps, GitLab and Gerrit would each need a translation that loses revisions, votes, thread states and status scopes, and the losses would surface as silent behaviour differences. Section 2's model keeps the native value wherever it is coarser.
- **An in-process plugin interface only**, through Go plugins or build tags. Providers would build with core's module graph and release with core. Go plugins are fragile, and build tags mean one image per set of forges.
- **HTTP and JSON, like the gateway and runtime protocols.** That would work too. gRPC reuses the storage wire's proven pieces: revision-gated RPCs, TokenReview authentication in the server kit, and proto schemas for providers not written in Go. Diffs and pages are large and typed.
- **The contract in its own repository, as `orka-workspace` is.** While the contract is young, most slices change its types and core's consumers together, and a nested module keeps that to one pull request. This is the reasoning of the proposed ADR 0085 (its option E). The module can move later without changing the contract.
- **Core renders Markdown and providers post it.** Core would have to know each forge's Markdown dialect, alerts, mention syntax and limits, which is the forge-specific code this record moves out. Comments would also look the same on every forge, even where a forge has better ways to show them.
- **Each provider brings its own HTTP client, retries and paging.** Providers would drift in how they retry, page and log, a fix would land once per provider, and a provider that retried a mutation could post it twice. The contract defines the behaviour, `forgehttp` implements it, and the suite checks it.
- **Providers sanitise model text themselves.** Each provider would need core's secret detection and would get it wrong in its own way. One sanitiser in core, a checked wire type and an adversarial conformance corpus leave one place to fix.
- **One call that renders and posts.** Core would never see what a provider posts, and the conformance corpus would be the only check on it. Two calls cost one extra round trip per write, and buy a runtime check of every byte against the sanitisation boundary, the secret detector and the limits.
- **One read credential for the controller and its Tasks.** Whatever the controller must read, such as permissions, owners and check logs, would widen the credential every review Task clones with. Keeping the controller's reads on an identity that no Task can reach costs one Helm setting per provider.
- **Degrade any missing capability.** Features would run with less on some forges and nobody would know which. Only the degraded forms 9.3 names exist, and each is reported.
- **Providers hold the forge identity and mint their own tokens.** That would put a standing identity in each provider, along with the choice of which identity serves which call, outside the broker's checks of the Task, the operation and the frozen binding. It would also repeat for each forge the keyless setup core already has (#1719). The open questions keep it for forges whose tokens only the provider can mint.
- **Providers push events to an Orka endpoint.** That needs an inbound route and authentication in a second direction. A stream that the controller opens keeps core the only client.
- **Trust event payloads.** A forged or stale payload could then authorize a command. Events only wake work, and the forge is read again.
- **Rename the GitHub-specific fields now** (`triggers.github`, the storage fields). That changes every existing object and the storage contract with no change in behaviour. `triggers.forge` serves new providers, and renames can wait for versions that need changing anyway.
- **Generalise the GitHub code first and add providers later.** That would hold every other forge back behind the extraction, which is most of the work. A provider with no legacy proves the contract first.

## Consequences

- A new forge is a separate repository with its own releases, built on `pkg/forge` and proven by `forgetest`. Core changes only when the contract does.
- What Orka does on a forge is bounded by that provider's capabilities. A monitor names a missing capability, or the degraded form it runs in, instead of half-working.
- Each forge shows Orka's comments in its own idiom. A presentation change is a provider release, not a core release.
- Core keeps every credential decision and every sanitising step, and checks every rendered byte before it is posted. A provider sees one credential per call and never sees unsanitised model text, and a bug can't turn a read credential into a writer. The controller's reads never widen what a Task holds. A provider is still trusted with the credentials it is handed and with the permission and owner answers that authorize commands (4.3), so registering one is an operator's decision.
- Every write that carries text costs one more call to the provider, which makes no forge request.
- Each forge adds a network hop and a component to run. A provider outage stops that forge's monitors and Tasks, and never makes them fall back.
- Model-written links, embeds, raw HTML and references in Orka's comments show as text on every forge, on GitHub from stage 1.
- New surfaces to maintain:
  - the `pkg/forge` module and its releases, including the model and document types, the neutraliser, the reference renderer and `forgetest`;
  - `ForgeProvider`, its conditions, the `--enable-forge-providers` flag and the trusted provider Services setting;
  - `provider: external`, `forgeProviderRef`, `spec.forge` and `triggers.forge` on monitors and scans, `workspace.forgeProviderRef` on Tasks, and the `ForgeDegraded`, `EventsGap`, `ReadinessStale`, `RepositoryNotReadable`, `ControllerCredentialUnavailable` and `RenderRejected` conditions and reasons, and the `labels.history` and `source.push` capabilities;
  - the `ControllerRead` role, its identity and the asset prefixes in each trusted provider Service entry, and `pkg/forge`'s dialect parsers and render checks;
  - the broker's endpoint for forge operations and the `<kind>:` forge ID form;
  - the `--monitor-comment-markdown-subset` flag, for one release;
  - the GitHub implementation's decoder for every comment format, and its golden corpus.
- Until stage 3, GitHub has two paths to maintain behind one interface.

## Impact on existing installations

- **Nothing changes by default for provider features.** `ForgeProvider` is a new kind, every new field is optional, and `--enable-forge-providers` is off. With the flag off, a monitor or scan with `provider: external` gets a false `Ready` condition, and a Task with `workspace.forgeProviderRef` fails before its prompt. None of them is served.
- **Rendering on GitHub.** From stage 1, model-written text is rendered within section 6's Markdown subset. Links and embeds in it show as text, and so do raw HTML, references and Markdown structure outside the subset. `--monitor-comment-markdown-subset=false` relaxes `#N` references and Markdown structure for one release. It never re-enables links, embeds or raw HTML. Nothing else about GitHub comments changes.
- **CRDs.** Apply them before upgrading the controller, as for any new field. The monitor's `repoURL` pattern becomes a CEL rule for `provider: github`. It accepts the same values, up to 2,048 characters.
- **GitHub monitors, scans and Tasks** behave as before through stages 1 and 2, apart from the rendering subset. Stage 1 is a refactor gated on the existing tests, the live end-to-end tests and the comment corpus, and stage 2 adds an optional path. Comments already on GitHub keep being adopted, imported and marked (13.1). Stage 3 has its own record and its own upgrade notes.
- **Storage.** No `ContractRevision` change and no migration.
- **Install.** The controller gets RBAC for `forgeproviders` and their finalizers, Helm values for `--enable-forge-providers` and the trusted provider Services (each with its CA, a projected token, its `ControllerRead` identity and its asset prefixes), and must be able to reach each provider Service. None of this is rendered while the flag is off.
- **Publisher.** Pull requests on a provider need a publisher that advertises the new broker endpoint, and the controller checks for it first.
- **Rollback.**
  - The release before the one that serves providers ships every new field in its types and CRDs, so nothing is pruned, and refuses them: a monitor or scan whose `provider` isn't `github` gets a false `Ready` condition, and a Task with `workspace.forgeProviderRef` fails before its prompt. Rolling back by one release therefore stops provider-backed work without running any of it another way.
  - Older controllers differ. Their scan controller refuses `external` (`ValidateRepositoryScanSource`). Their monitor controller never reads `provider`: it parses a non-GitHub `repoURL` as a GitHub URL and fails. An `external` monitor on a github.com URL, as in GitHub's stage 2, would run there as an ordinary GitHub monitor, but with its credentials under `spec.forge`, which that controller doesn't read, so it can only read a public repository and can't write. They also ignore `workspace.forgeProviderRef`, so a Task on a github.com repository would run as an ordinary GitHub Task, `createPR` included, and a Task on another host would clone with its own read credential and fail any pull request. Don't roll back further than one release while such objects exist.
  - Rolling back during GitHub's stage 1 restores the in-controller renderer. It reads the same markers, because no stage changes them.
- **Events** from a provider never reach `/webhooks/github`, and that route stops serving monitors whose `provider` isn't `github`.

## Known limitations and open questions

- **Minting that only one forge can do.** Where a forge's tokens can only be minted through that forge's own API, such as a GitHub App installation token, the mint stays in core until the forge migrates. Should a provider then get a `credentials.mint` capability, with core still choosing the role and making the checks, or should such mints stay core credential types?
- **Provider-held identities**, for a provider that runs outside the cluster or must use an identity core can't hold, aren't in this version.
- **Agent tools.** Agents working on a provider's repositories get their workspace and Orka's own outputs, but no forge tools. Neutral tools through the controller's MCP broker, backed by the provider, need their own record.
- **Gerrit.** Reading Gerrit changes and posting reviews and comments fit the model. Three things don't, so a Gerrit provider doesn't advertise them, and the features that need them aren't admitted until a later record:
  - `statuses.write`: Gerrit has no named statuses, and a label vote can't carry a per-monitor readiness name or a pending state. So a monitor that publishes reviews, which always publishes readiness, isn't admitted on Gerrit;
  - `source.push`: a change has no source branch, so there is no repair;
  - `changes.write`: a change is opened by pushing a commit with a Change-Id to a review ref, not from a branch.
- **Event retention.** The contract doesn't say how long a provider keeps events. A gap loses commands, which `EventsGap` reports, and the inventory poll covers everything else, at the poll's latency.
- **Verdicts Orka casts.** Orka publishes reviews without a vote today (`review.publish.event` accepts only `COMMENT`). Casting votes would need a capability and a decision about what Orka's verdict means on each forge.
- **Readiness through a provider outage.** A success Orka published stays on the forge while the provider is unreachable, because no surveyed forge lets a status expire. It still names one head and revision, so it never carries over to new commits. Operators who make Orka's readiness a required check keep the forge's own required CI and review rules too, which work without Orka. A status lease would need forge support that doesn't exist today.
- **Rate limits.** Core backs off on `RateLimited` per provider, not per monitor. A fair share across monitors is future work.
- **Keyless monitors.** #1719 covers Task read credentials. A keyless monitor on Azure DevOps needs #1719's type on the `spec.forge` references too.
- **Rollout of the controller's identity.** For Azure DevOps Services, `ControllerRead` starts with minting from the controller's own workload identity, which needs #1719's type extended to the controller, so the first provider needs no long-lived secret. A chart-mounted Secret is for forges with no keyless option, such as Azure DevOps Server. Which comes first for GitHub, a GitHub App key (#1233) or a Secret?
- **Keyless writes on Azure DevOps.** #1719 mints read credentials only. Minting `Forge` and `TargetWrite` credentials from a workload identity for Azure DevOps needs a decision of its own before Orka writes to Azure DevOps.
- **The rest of ADR 0082's loop.** The documents and `threads.open` capability that 4.1 lists as missing for ADR 0082 are added with its slices, as optional capabilities, without a new contract revision.
- **What core still can't check.** Core checks every rendered byte, but can't see the forge request itself. The server kit's digest check catches a provider bug that would post other bytes, not a provider that lies. Whether `pkg/forge`'s parser reads a dialect the way the forge renders it is checked against the live forge in the conformance suite, not at runtime.

From the GitHub spike (13.2):

- **Where the GitHub stage 1 seams go.** The review and issue status renderers mix policy, wording and markup in one function each. Should the selection and grouping move into a document builder in core before the renderer moves, so the corpus can prove each step on its own?
- **Mutation records for two-write operations.** A fixed finding whose comment was edited but whose thread wasn't resolved is today one failed mutation record. Should `MarkFindingFixed` report a partial outcome as `Applied` with `resolved: false`, or as its own outcome?
- **CI evidence.** Job logs are read by job ID through GitHub Actions. Other forges tie logs to pipelines and runs. Is a check ID enough for every forge, or does `checks.evidence` need a run reference?
- **Ask replies on a provider without `comments.read`.** `ask` answers in the conversation it came from. Should a provider that can post but not read comments still allow `ask` from the API and CLI command intake (`POST /api/v1/monitors/repositories/:name/commands`), with the reply posted?
- **Presentation settings.** #1717's comment asset base URL becomes a GitHub implementation setting. Should providers declare their presentation settings in `ProviderInfo`, so the API and UI can show them?

## Slices

Each slice gets an issue under #1721.

- [ ] `pkg/forge`: the protos, the model and document types and `forge.Provider`, the server kit with its text, field, digest and caller checks and its structured logging, `forgehttp`, the neutraliser, the dialect parsers, the render checks and the reference renderer, `forgetest` with its fixture recorder and adversarial corpus, `forgefake`, and the import guards: new issue needed
- [ ] `ForgeProvider`, the handshake and `Ready`, trusted Services, and `--enable-forge-providers`: new issue needed
- [ ] Task workspaces on a provider, read-only first: `workspace.forgeProviderRef`, `ResolveRepository` and `GetRepository`, the identity check against core's host rules, and the Git authorization scheme in the broker: new issue needed, building on #1718, #1719 and #1233's credential `type`
- [ ] Read-only monitors on a provider: `provider: external`, `spec.forge`, the `ControllerRead` identity and the readability check, the field classification and `ForgeDegraded`, inventory, content and checks, and review Tasks whose results are stored in Orka: new issue needed
- [ ] Keyless monitor and scan credentials: #1719's type on the `spec.forge` references and for the controller's `ControllerRead` identity: new issue needed
- [ ] Events: `WatchEvents`, cursors and `EventsGap`, dedupe, the admission-time cutoff, and comment and label commands with permission reads; the built-in webhook skipping `external` monitors: new issue needed
- [ ] Orka's documents on a provider: review, issue status, reply and change description documents, marks, `ListMarks`, fixed findings, publishing readiness with qualified status IDs, opaque IDs in the three consumers of section 12, and `ReadinessStale`: new issue needed
- [ ] Change writes: the broker's endpoint for forge operations, the `<kind>:` forge ID, and issue implementation through `ReconcileChange`: new issue needed
- [ ] RepositoryScan on a provider: new issue needed
- [ ] GitHub stage 1, steps 1 and 2: the in-process implementation, the operations that fit by delegation, and the reshaped reads: new issue needed
- [ ] GitHub stage 1, steps 3 and 4: document builders in core, the renderers and their decoder behind `forge.Provider`, the rendering subset and its flag, the golden comment corpus, marks and fixed findings: new issue needed
- [ ] GitHub stage 1, step 5: `ReconcileChange` for issue implementation and the publisher, including ADR 0082's slice for the loop's forge interface: new issue needed
- [ ] GitHub stages 2 and 3; stage 3 needs its own record

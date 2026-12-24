# 82. Keep a labelled pull request moving until it merges: one loop, one memory per role

Date: 2026-12-07

## Status

Proposed. This record decides #1544 (Orka owns a labelled pull request until it merges) and #1546 (the order of work on that pull request, and one memory per role) as one design, together with how reviews of an owned pull request converge and how Orka splits a big issue into a stack of small pull requests. It takes in the parts of #1507, #1467, #1545, #1490, #1543, #1502, #1503, #1505, #1652, #1653 and #1654 that the loop needs; each keeps its own issue for the implementation (Slices).

- Everything but two parts is opt-in: `spec.repair.ownership: UntilMerged` turns on the loop, `spec.memory` role memory, `spec.review.charter` a repository's own review bar, `spec.review.followUps` follow-up issues, and `spec.issues.stack` stacks of small pull requests. Two parts apply to every monitor. Section 4 changes how monitor repairs and issue implementation publish, and how a stuck branch is recovered, because today's path fails on any branch a person also pushes to; two controller flags turn it off (4.5). And 3.6 stops a finding on lines the monitor's own repair wrote from blocking below P1, and keeps findings that don't block out of automatic repairs, because otherwise each repair can bring the next round's blockers; a third flag turns it off.
- It adds no readiness gate and no storage `ContractRevision` change. It adds two optional runtime capabilities, each admitted like any other: laying a merge the publisher made over a workspace, for conflict repair (2.3), and a structured upstream status for provider failures (6.1). Without them, a conflict is a Needs-a-person hold and provider failures stay untyped.
- It supersedes, amends or extends entries of [ADR 0064](0064-code-comment-decisions-controller.md), most of them only under `UntilMerged`, and extends two of [ADR 0063](0063-code-comment-decisions-round-1.md)'s (section 9). On acceptance, their Status lines and index rows record that.
- It needs [ADR 0038](0038-repository-monitor-repair-validation.md) implemented for monitor repairs first (#1167, #1187), and amends it (section 9). On acceptance, 0038's Status records that.
- It relies on [ADR 0067](0067-code-comment-decisions-storage.md)'s Session and branch-claim decisions unchanged (4.4).
- It answers the questions that the proposed ADR 0078 leaves to #1546, and uses the token budgets of the proposed ADR 0079 as a hold cause without redefining them. They are proposed in #1532 and #1533, both still open while their design is reworked. If either changes the parts cited here, this record is revisited.
- [ADR 0083](0083-independent-plan-pieces-as-sub-issues.md), also Proposed, refines this record for independent pieces: a split plan's pieces are filed as sub-issues and implemented once a maintainer approves the split, as 7.2 waits for `implement` on a multi-layer plan. It narrows the Alternatives entry on splitting a big issue into separate issues and changes no rule here.

Line references are to `main` at `75b2574`, except those marked `d3e4e75`, which are to code that landed on `main` later. Paths without a directory are in `internal/controller/`.

## Context

### What a label starts today

A full-repair label (`spec.repair.includeLabels`) runs a review-fix loop on a pull request (`repositoryMonitorPullRequestRepairScope`, `repositorymonitor_inventory.go:1025-1036`). Several things end that loop without anyone deciding to:

- **Repair budgets run out for good.** `repositoryMonitorRepairPolicy` counts every repair job, every branch update and every policy command that ran out before its Task, over the pull request's whole life (`repositorymonitor_repair.go:883-991`). The defaults are 5 per pull request and 2 per head (`:977`). A job counts once its Task exists, whatever ended it (`:1012-1033`), so infrastructure failures use the budget too, including a repair refused at admission for an Agent configuration error (#1479). With the budget gone, a `needs_changes` review reads as "Review requires changes that automation cannot repair" (`repositorymonitor_readiness.go:132-140`, `:201-216`), and CI that the pull request broke after a passed review leaves readiness pending, with nothing left to fix it (`:182-183`).
- **Conflicts go to a person.** Intent selection updates a `behind` head and has nothing for a conflicted one (`repositorymonitor_automation.go:100-101`). Readiness fails with "Pull request has merge conflicts that require human resolution" (`repositorymonitor_readiness.go:141-143`), and GitHub's update-branch call treats a conflict's 422 as permanent (`repositorymonitor_repair.go:523-529`).
- **A red push starts another round.** Monitor repairs aren't validated before they are pushed: ADR 0038 isn't implemented for them (#1167; #1187 proposes it). #1550 validates a security scan's patch in the dispatcher before publication (`acp_prepush_validation.go:33-42`, called at `acp_publication.go:91`), for scan Tasks only.
- **The review round limit** turns the verdict into `needs_human` (`repositorymonitor_review_ingest.go:273-283`), but the note only asks the author to "consider whether the approach should change" (`repositorymonitor_review_rounds.go:67-70`).
- **Some stops don't show.** A person's `stop` cancels work and holds the item until `resume` (`repositorymonitor_repair.go:209-241`). A refusal Orka makes for itself sets a skip reason and a failed repair state (`repositorymonitor_automation.go:222-242`), but the next pass recomputes the repair state from stored jobs, mutations and policy commands (`repositorymonitor_inventory.go:155-161`, `repositorymonitor_repair.go:1730-1830`), so a refusal that left none of those doesn't keep readiness failed. A repairer's `needs_human` answer on a thread (`repositorymonitor_repair.go:1436`) doesn't reach readiness at all.
- **A declined thread gets no answer.** Replies and acknowledgements need a pushed commit (`repositorymonitor_external_comments.go:488-490`), so a thread the repairer declines without pushing comes back in every round, and its author never sees the reason.
- **Nobody can close a finding.** The ledger knows only `open` and `fixed` (`repositorymonitor_findings_ledger.go:21-22`), a same-head review can't fix a finding (ADR 0064, "Same-head reviews can add but never fix findings"), and no command dismisses one.
- **Removing a repair label doesn't stop running work.** Retirement runs only when `targets.pullRequests.includeLabels` is set (`repositorymonitor_inventory.go:904-907`). Without it, a pull request whose repair label is removed stays reviewed, and only a repair still queued is withdrawn (`website/docs/guides/repository-monitors.md:180`).

After any of these, the pull request waits until someone notices, works out why and intervenes.

### A branch both a person and Orka push to

Repair and issue implementation Tasks continue one publication Session per branch, `monbranch-<monitor>-<hash>`, with `append: false` (`repositorymonitor_repair.go:1163-1165`, `repositorymonitor_issue_actions.go:528`, `:627-629`). That Session owns the branch's BranchClaim (`acp_publication.go:133-140`), and the claim lives until the Session is deleted (`internal/store/kube/session_cleanup.go:290-311`). Monitors never delete these Sessions.

- **A person's push breaks every later repair.** After Orka's first push, the Session's verified baseline is Orka's last pushed commit. When a person then pushes, the next repair's `expectedRemoteSHA` is the new head, and the Task fails before its prompt is sent: "workspace expectedRemoteSHA conflicts with the verified session baseline" (`acp_workspace.go:157-161`, `:402-416`). The job still counts against the budgets (`repositorymonitor_repair.go:1012-1033`), and a later poll queues another repair on the same head under a new command identity (`repositorymonitor_automation.go:66`), until the head's budget is gone.
- **Dropping the Session alone wouldn't help.** The Session-owned claim makes any other owner's claim on that branch fail (`acp_publication.go:734-742`). A claim is taken only at publication (`:151`), after the model has run (`acp_dispatcher.go:2332`, `:2376`), and a claim error becomes an untyped `PublicationFailed` (`:2385-2394`).
- **Some branches are already stuck.** A Session publication that ends in a delivery conflict or an unknown outcome leaves the Session and its claim reconciliation-blocked (`internal/store/kube/session_turn.go:623-640`, `:376-378`). Session cleanup refuses a blocked Session (`internal/store/kube/session_cleanup.go:257-260`). The recovery that takes an independent branch receipt (`ACPSessionContinuity.RecoverBlockedSession`, `acp_session_recovery.go:81`) has no production caller.

Recorded decisions bound any fix: ADR 0063, "Preflight requires exact baseline"; ADR 0064, "Verified baseline derives only from Publication receipt" and "Live RuntimeSession reuse requires an exact workspace identity match"; and ADR 0067, "Branch claim reclamation is exact and idempotent" (Session claims are released only by Session lifecycle code) and "Deleted Session names are never reused".

### The order of work

- A poll every 30 seconds (`repositorymonitor_automation.go:18`) acts on whatever has arrived. A labelled head waits only for its own review (`:41-54`); CI holds the review only with `review.requireGreenCI`.
- Intent selection updates a `behind` branch first (`:100-101`), then fixes findings and threads (`:107-113`), then CI the pull request broke (`:115-121`). Each is a separate repair, a separate push and a separate review.
- "Broke CI" is decided while other checks are still pending (`repositorymonitor_repair_labels.go:112-136`, `repositorymonitor_automerge.go:130-155`).
- In each pass, readiness is reconciled before repair selection (`repositorymonitor_inventory.go:155-168` before `:188-199`).
- Automatic steps wait for each other (`repositorymonitor_automation.go:35-40`), but a commanded `fix` or `fix_ci` creates its Task without checking for another active repair (`repositorymonitor_repair.go:330-376`); work actions deduplicate only per head and desired action (`repositorymonitor_workflow.go:103-112`). Today the per-branch Session's lease serializes the pushes.

### Reviews that don't converge

Orka already separates findings that block from the rest. It derives the verdict from the open findings: only a finding at `review.blockingPriority` (default P1) or above keeps a pull request at `needs_changes`, whatever the reviewer said (`repositorymonitor_findings_ledger.go:296-323`, applied at `repositorymonitor_review_ingest.go:238`). A follow-up review gets the open findings and the delta since the last reviewed head, and is told to report only defects that the delta introduces or exposes (`repositorymonitor_findings_ledger.go:416-438`). A new finding on a line outside the delta blocks only at P1 or above (`:221`, `:305`). These gaps remain:

- **Nothing says what a priority means.** The review prompt lists `P0|P1|P2|P3` (`repositorymonitor_inventory.go:780`) and never defines them, so where the line falls moves with the model. A monitor that sets `blockingPriority: P2` blocks on whatever the reviewer calls P2.
- **Repairs take every open finding.** The repair prompt carries all open findings, blocking or not (`repositorymonitor_repair.go:1384-1391`), so each repair widens the change, and the next review has new code to find things in.
- **Base code counts as the change.** A follow-up review's delta is the comparison of the two heads, limited to the files the pull request changes (`repositorymonitor_findings_ledger.go:74-82`; ADR 0064, "Incremental reviews cover only the pull request's own files"). After a head merges the base, the base's changes to those files count as part of the change.
- **A rewritten head starts again.** A rebase or force-push gets a full review (ADR 0064, "Rebased or truncated deltas get a full review"), and a full review starts an empty ledger (`repositorymonitor_findings_ledger.go:190`), so earlier findings come back under new IDs, along with new ones.
- **A repair's lines count as the pull request's own.** A follow-up review holds the lines the last repair wrote to the bar it sets for the pull request's own code, so each repair can bring the next round's blockers with it.
- **Only a count ends the rounds.** `review.maxRounds` counts heads in a row reviewed without a pass (`repositorymonitor_review_rounds.go:27-60`). It can't tell a round that closed three findings and opened one from a round that changed nothing.
- **Every round is public.** With publishing on, each reviewed head gets a GitHub review with an inline thread for each new finding inside the change at `publish.inline.minPriority` (default P2) or above (`repositorymonitor_publish.go:820-827`), and each repair replies in the threads it addressed. A thread from an allowed bot also starts a repair, even after Orka's own review passed.
- **Settling doesn't wait for people.** #1566 settles a head on pushes, check results and the allowed bots' reviews (`evaluateRepositoryMonitorSettle`, `repositorymonitor_settle.go:72-107` at `d3e4e75`), so a repair can start while a person is still commenting or a requested reviewer is still reviewing.

On #1473, the reviews of 8f40d464 and 80dbce01 were both `needs_changes` with four P2 findings each and nothing above P2, which the derived verdict gives only when `blockingPriority` is P2 or P3. Three of the second review's findings were still open from the first: the repair between them fixed one. `review.maxRounds` has no default (`api/v1alpha1/repositorymonitor_types.go:415-423`), so nothing ended the rounds.

On #1582, five automatic repairs ran on one pull request. P2 findings blocked there, and no review found a P0 or P1. Four of the five reviews after a repair reported new findings, and each new finding sat on lines the repair just before it had written. The other review passed, and a bot reviewer's thread then started another repair, whose lines held the next review's two new findings. The last repair's commit failed the build in the review's validation, and a person's commit fixed it.

### A big issue becomes one pull request

The implement label (`orka:implement` by default, `api/v1alpha1/repositorymonitor_types.go:266-271`) first runs a plan Task, and a ready plan queues the implementation without another command (`repositorymonitor_issue_actions.go:194-195`, `:1368-1397`). The implementation is one "tracer-bullet vertical slice" (`:668`) of at most `maxChangedFiles` files (default 12), published as one pull request on the monitor's base branch (`:2483`). A decompose action drafts child issues but creates none (`:671`). The inventory lists only pull requests on the base branch (`repositorymonitor_inventory.go:1340-1342`, `:1075-1087`), so a pull request based on another pull request's branch isn't seen at all.

### What each Task remembers

- The review Task has no Session (`repositorymonitor_inventory.go:479-510`). A follow-up review gets the open findings and the delta since the last reviewed head (`:735-748`). A review Task that already exists is adopted only if it is byte-identical to the one the monitor would create (`:527-540`; ADR 0064, "Pre-existing review Tasks are adopted only if byte-identical").
- The per-branch publication Session holds a turn per Task, not history.
- The repair prompt carries the latest review's summary and open findings within 8 KiB, the unanswered trusted threads and the CI evidence (`repositorymonitor_repair.go:1378-1428`, `repositorymonitor_review_ingest.go:58`). It doesn't carry what earlier rounds decided. A thread already answered drops out until it gets a new trusted comment (`repositorymonitor_external_comments.go:223-226`; ADR 0064, "Handled threads are acknowledged by revision"), and earlier repair outcomes, such as a fix that failed, aren't in it at all.
- The monitor already stores most of those decisions: the findings ledger on each review record (`repositoryMonitorMergeFindingLedger`, `repositorymonitor_findings_ledger.go:172`; ADR 0064, "Review records carry a cumulative findings ledger"), thread replies and acknowledgements as mutation records (`repositorymonitor_external_comments.go:741-763`), and repair jobs with their outcomes (`repositorymonitor_repair.go:1647-1655`). The repairer's per-item answers are read from its result to post replies and aren't kept (`repositorymonitor_external_comments.go:521-526`), by a parser that takes the first JSON object in the result text that has `addressedThreads` (`:455-480`).

In one busy hour with repair on, 27 Tasks read 17.9M input tokens to write 0.15M, about 660k each, mostly rediscovering the pull request (#1546).

### What a Session would carry

#1546 first proposed continuing each role's Session with `sessionRef.append: true`. That path:

- replays the Session's transcript as a bootstrap (`acp_dispatcher_session.go:496-531`): at most `maxMessages` messages (default 50, `:526-531`), 128 KiB in total and 32 KiB per message, cut with a marker (`acp_session_transcript.go:18-20`). The bootstrap is part of every model call's input;
- appends the Task's whole prompt and the agent's final result text (`acp_dispatcher_session.go:202-210`, `acp_session.go:639-645`). An instruction planted in a review thread or CI output that the agent repeats would be replayed to every later turn as the agent's own words;
- carries publication lineage for a write role, which is the failure in the section above;
- restores native sessions only for Codex with `supportsNativeSessions` (`acp_dispatcher.go:1109`, `acp_native_session.go:173-185`), and captures them only for turns that append (`acp_native_session.go:199-201`).

A Session also isn't a private record: any Task in the namespace can name it in `sessionRef`, which creates or joins it (`session_manager.go:68-92`, `:163-175`); its name can't be used again once it is deleted (ADR 0067); and offline consolidation reads chat and Task Sessions (ADR 0051).

### How failures are told apart

- A failed review Task becomes a rejected review record with the Task's free-text message, and a `review_result_rejected` event (`repositorymonitor_review_ingest.go:922-961`). #1552 backs off failed reviews of a head from those records: base·2^(n−1), capped, with jitter seeded from the newest failed record, and after `review.maxFailedAttempts` (default 3) failures in a row it stops reviewing the head, marks it `needs_human` with reason `review_failed_repeatedly` and fails readiness (`repositorymonitor_review_backoff.go:66-112`, `:206-215`; `repositorymonitor_inventory.go:252-269`). A person's `review` command restarts the count (`repositorymonitor_review_backoff.go:141-166`).
- A failed repair keeps its phase or a delivery reason (`repositorymonitor_repair.go:1647-1655`). Delivery reasons tell a branch that moved before the push (`BranchMoved`, `acp_publication.go:192-196`) from a conflict found after it (`DeliveryConflict`, `:555`).
- The runtime reports a model provider's failure with the code `provider_upstream_error` (`workers/acp/supervisor/prompt_handlers.go:2299-2304`), which covers every upstream status of 400 or above (`workers/acp/supervisor/provider_proxy.go:1199-1202`), including a 403 for a request outside the runtime's profile (`:774-776`). The status reaches the controller only inside the message text: the failed event carries a stop reason, a code, a message and a retry flag (`internal/harness/v2/event_types.go:537-542`). The controller maps every failed prompt to `PromptFailed` with a generic message (`acp_dispatcher.go:6966-6979`, `:7101`). The API's typed execution reasons are `AtCapacity`, `WaitingForCapacity` and `RuntimeLost` (`api/v1alpha1/task_runtime_types.go:97-105`), and `AtCapacity` is also the dispatcher's catch-all requeue reason. #1551 retries a provider's 429 in the auth proxy, and #1453 logs the cause.

## Decision

### 1. Ownership

#### 1.1 What owning means

While Orka owns a pull request, it keeps moving it towards merge in the order of section 2, and it never stops without a recorded hold (1.4). Orka still never merges: GitHub's auto-merge, enabled by a person, merges once readiness and the repository's own rules pass (`website/docs/guides/repository-monitors.md:519`).

`spec.repair.ownership` selects it:

| Value | Behaviour |
| --- | --- |
| `Bounded` (default) | Today's behaviour, with section 4. |
| `UntilMerged` | This record, for the pull requests in 1.2. |

Validation accepts `UntilMerged` only when all of these hold:

- `spec.repair.enabled` is true. The administrator's authorization for automatic repair stays the root of everything Orka does to a pull request (ADR 0064, "Automatic repair authorization comes from the administrator").
- `spec.validation.image` and ADR 0038's `spec.validation.repairCommand` are set, so every repair Orka writes is validated before it is pushed. A sync pushes only the base's commits, and CI checks the result (2.8). The implementation turn that opens a pull request is checked by its review and CI once it is open, as today, except for stack layers (7.1).
- `spec.repair.updateBranchStrategy` isn't `rebase`. A rebase rewrites a branch a person may also push to, and the clean-room rebase refuses forks (`repositorymonitor_rebase.go:52-54`).
- `spec.repair.includeLabels` is set, or issue implementation is enabled. Validation already allows only one of the two on a monitor (`repositorymonitor_inventory.go:986-988`, `:1058-1069`), so each monitor has one way in (1.2).

#### 1.2 How it starts

An open pull request on the monitor's base branch is owned while:

- **On a monitor with repair labels, a person handed it over.** It carries a `spec.repair.includeLabels` label. The account that added it must pass the existing actor check (`repositoryMonitorRepairLabelActorPermitted`, `repositorymonitor_repair_labels.go:140`) before every step that writes, as before each repair today. A label whose actor fails the check doesn't end ownership; it is a Needs-a-person hold (1.5).
- **On a monitor with issue implementation, Orka opened it.** The store holds the implementation job's record of the pull request it opened (`createIssueImplementationPullRequest`, `repositorymonitor_issue_actions.go:2462-2522`). A marker in a body or comment never counts, and neither does the issue's single linked-pull-request field, which a later implementation can replace. After a store loss, #1531 records the pull request again when a person sends `plan` or `implement` for the issue, and that confers ownership only when the forge credential acts as an application rather than a person, for a pull request authored by that application's own login, on a head branch starting with this monitor's `<branchPrefix>-<issue>-` (`repositorymonitor_issue_actions.go:631-635`). With a person's token, that person's own pull requests would match, so none is adopted. A pull request #1531 adopts only because GitHub links it to the issue isn't owned. Under `UntilMerged`, #1531 adopts only when no other monitor on the repository uses the same effective prefix, which the default `orka/issue` makes likely; the controller reports a shared prefix in the monitor's condition.

- **On a monitor with stacks, it is a layer** that Orka's stored layer records name (7.3), whatever its base branch.

A pull request is owned by at most one monitor. When two `UntilMerged` monitors would own the same pull request, the one created first owns it, and the other reports `OwnershipConflict` in its condition and treats that pull request as `Bounded`.

Pull requests with only a `ciOnlyLabels` label, and pull requests an issue implementation monitor repairs without a label (`repositorymonitor_inventory.go:1025-1036`), are never owned and keep `Bounded` behaviour. Owning every reviewed pull request would put syncs and conflict repairs on contributors' branches without anyone asking.

Ownership is derived on every pass from the labels and the store. An ownership episode starts when ownership starts or a `resume` arrives, and the monitor records an `ownership_started` event for each; the newest such event marks the current episode. It ends when ownership ends (1.3).

#### 1.3 How it ends

| End | What happens |
| --- | --- |
| Merged or closed | Ownership ends. |
| Ownership label removed, or the pull request leaves the monitor's scope | Ownership ends as its own step, whatever the monitor's review scope: the monitor cancels the pull request's running write Tasks and queued write commands, closes its holds and refreshes readiness. A push already past the publisher's cancellation boundary completes (ADR 0063, "Publish cancellation boundary"), and nothing follows it. Then today's handling continues: retirement for an excluded pull request (`repositorymonitor_inventory.go:926-961`), and for one that is missing or on another base (`:863-902`), which cancels nothing on its own. |
| A later implementation of the same issue opens another pull request | Ownership of the earlier one ends with the step above. |
| Monitor set back to `Bounded` | Today's behaviour resumes. Open holds are closed. Repairs made under `UntilMerged` count against the lifetime caps again, so the pull request may have none left. |

A person's `stop` doesn't end ownership. It is a hold that survives retirement and head changes, as today (ADR 0064, "Explicit stops survive retirement" and "Stop carries across head changes; other outcomes wait").

#### 1.4 Holds

Every pause of one owned pull request is one of three holds. Waiting inside a step, such as a head settling, CI running or a Task running, isn't a hold.

| Hold | Set by | When | Lifts |
| --- | --- | --- | --- |
| **Stopped** | A person | A `stop` command, a pause or protected label (`spec.policy`), or a draft | Only by a person: `resume`, removing the label, marking the pull request ready |
| **Paused** | Orka | A typed cause Orka expects to clear (6.1) | By itself, when the next attempt is due (6.2) or the cause's evidence clears; also by anything that lifts a Needs-a-person hold |
| **Needs a person** | Orka | A decision Orka can't make, or a failure specific to this pull request that outlasts its limit (1.5, 6.4) | Only as 1.6 says |

These pause a monitor's owned work as a whole, and are reported as monitor conditions rather than on each pull request: a suspended monitor (`spec.suspend`), a configuration error (6.1), an exhausted token budget or a forge rate limit (6.1, 6.3), and an open breaker (6.4). Pull requests waiting on a breaker are Paused with its cause but post nothing. One outage must not leave a note on every pull request.

#### 1.5 The one question

A Needs-a-person hold on an owned pull request posts one note, a pull request conversation comment, and the note asks exactly one question a person can answer. `Bounded` monitors post no notes; their holds show in readiness and monitor events.

- **The question:** one sentence, ending in a question mark.
- **Why:** the evidence in one or two lines, such as the conflicting paths or, where #1516's opt-in output tail is on, a parsed failure (file, line, rule). Never raw tool output, because validation runs the pull request's own code (#1543); otherwise validation output isn't collected at all (ADR 0064, "Validation command output is never collected").
- **How to continue,** as the cause allows (1.6): push a fix; or answer in a comment and send `resume`; or, for a finding, dismiss it through Orka. The Task ceiling's note says that `resume` is needed, since a push doesn't lift it, and an explicit round limit's note says that a push gets one review and more rounds need `resume` (3.7).

The cause fixes the question. When several causes hold at once, the first matching row wins:

| Cause | Question |
| --- | --- |
| A security-sensitive verdict, or an open security-sensitive finding | While `review.publish.postSecuritySensitive` is false, its default (`api/v1alpha1/repositorymonitor_types.go:497-500`), word for word the generic question for a `needs_human` that came without a question of its own; see the rules below. When it is true: "Can a person review this change for security?", with no finding details (ADR 0064, "Security-sensitive findings are never named in published reviews") |
| The label's actor lacks permission (1.2) | "Can someone with write access re-add `<label>`?" |
| Another workload holds the branch (4.2) | "Can an operator release this branch, or can you push the change yourself? `<owner kind>` holds it." |
| Orka can't push to the branch | "Can you let Orka push to this branch, or push the change yourself? `<reason>`" (maintainer edits off, a denied path) |
| A conflict Orka won't or couldn't resolve (2.3) | "Can you merge `<base>` into this branch? `<reason>`" (a fork, a denied or workflow path, an unresolved conflict in `<path>`) |
| ADR 0038's validation retries ran out (2.5) | "Can you fix `<check>`? Orka's fixes keep failing it.", naming `<file>:<line>` only where #1516's opt-in output tail is on |
| A validation environment failure or timeout (2.5) | "Can you check the validation environment? `<check>` ran out of `<resource>` on this commit." |
| The repairer declined a blocking finding that is still open, and the round made no progress, the repair pushed nothing, or the head's repair limit was reached (2.7, 3.7) | "Is finding `<id>` (`<title>`) valid? The repairer declined it: `<reason>`." |
| A repair pushed nothing otherwise (3.7) | "Can you fix `<items>`? Orka's last repair changed nothing for them." |
| A round brought back a fixed finding (3.7) | "Should the approach change? Orka's last repair brought back finding `<id>` (`<title>`), which an earlier commit fixed." |
| A round didn't reduce the blocking findings (3.7) | "Should the approach change? Orka's last repair didn't reduce the blocking findings: `<ids>`." |
| An explicit round limit (3.7) | "Should the approach change? `<n>` commits in a row left blocking findings open: `<ids>`." |
| Two Orka pushes in a row broke CI (2.7) | "Can you check `<check>`? Orka's last two commits passed its validation but failed it in CI." |
| CI on a fork waits for a maintainer's approval | "Can a maintainer approve the workflow runs for `<sha>`?" |
| The base requires up-to-date branches and the sync cap is reached (2.8) | "Can this merge when the base is quieter, or can the base use a merge queue? Orka synced it `<n>` times today." |
| The repairer or reviewer returned `needs_human` | Its `question` field (2.4), or "Can a person look at this change? The reviewer asked for one." |
| The Task ceiling was reached (2.7) | "Can a person look at this change? Orka ran `<n>` Tasks on it without getting it ready." |
| Orka's record of the branch is behind a push it didn't make, with job Sessions off (4.5) | "Can you push the change yourself? Orka's record of this branch is behind a push it didn't make." |
| A failure specific to this pull request outlasted its limit (6.4) | "Orka's `<step>` keeps failing on this commit (`<cause>`). Can you check it?" |

Rules:

- **Unpublished security findings stay unpublished.** While a review of the head is security-sensitive, or the ledger has an open security-sensitive finding, and `postSecuritySensitive` is false, Orka publishes no agent-written text on the pull request: no note with agent text, no conflict summary, and no repairer note in thread replies, which carry only their status. The loop runs no conflict repair in that state. The verdict itself is the hold; no hold record is written, so readiness keeps today's "Review did not establish readiness." (`repositorymonitor_readiness.go:145-147`), and the cause lives only in monitor events, as review publishing already keeps such reviews private (`repositorymonitor_publish.go:178-180`; ADR 0064, "Security-sensitive findings keep later reviews unpublished"). So that such a pull request doesn't stop unseen, Orka posts that generic `needs_human` question once per head, written by the controller and word for word the note it posts when a reviewer asks for a person without saying why, so the note says nothing that a missing review doesn't. The real cause stays in monitor events and a `SecurityReviewNeeded` condition.
- **One note per question.** A note's mutation record ID derives from the monitor UID, the pull request and the cause, plus the head for a cause that belongs to one commit. So a repeated poll never posts twice, and a hold that lifts and comes back on the same head reuses its note. Causes that don't depend on the commit, a branch Orka can't push to, another workload holding the branch and the Task ceiling, key their note by the ownership episode instead, so a push doesn't post the same question again. The note about a label's actor is keyed by the label and the actor, since re-adding a label starts a new episode, so removing and re-adding it by the same account posts nothing new.
- **Orka recognises its own notes by their stored mutation records.** Before it posts, and after a post whose outcome is unknown, it lists the pull request's comments by the exact login the forge credential acts as and the note's marker, so a note is never posted twice. After a store loss, the same login-and-marker rule finds open notes, but only when the credential acts as an application (1.2); with a person's token, a store loss can post a question again. A marker alone never counts.
- **Every value in a note that an agent or a tool produced is untrusted.** An agent's `question` is one sentence of at most 200 characters. Paths must exist in the head's tree. Mentions are neutralized and URLs dropped. Everything goes through `sanitizeRepositoryMonitorReviewText`, as review bodies do.
- **The readiness description** starts with "Needs you:" and the question, cut to GitHub's 140 characters (#1543).

#### 1.6 Lifting a hold, answers and dismissals

A Needs-a-person hold lifts only through:

- **A new head.** A hold belongs to its head, so any push starts the loop again on the new head. A cause that doesn't depend on the commit, such as a branch Orka can't push to or another workload holding it, is checked again only when the step that hit it runs again, and holds again only if it is still there; its note isn't posted twice (1.5). The Task ceiling is the exception: only `resume` or re-labelling lifts it, so it is recorded again on each new head (1.7). A hold from 3.7 lifts with it, since the review of a head a person pushed isn't a round and starts a new comparison (3.5). An explicit round limit lifts for the new head's review, but its count runs over heads in a row, so unless that review passes, the hold comes back at once, before any repair; a new episode, from `resume` or re-labelling, restarts the count (3.7).
- **`resume`**, from an account the existing command authorization accepts (`internal/api/github_monitor_commands.go:528-535`). It starts a new ownership episode: the round count, the per-head repair count and the Task ceiling restart, and a same-head review is requested, which isn't a round, so the next repair is compared with it (3.5, 3.7). While the head's review is security-sensitive, or the ledger has an open security-sensitive finding, none is requested, since a same-head review must not re-roll a security verdict.
- **Re-adding the ownership label**, by an account that passes the actor check. Like `resume`, it starts a new episode and requests a same-head review, with the same exception.
- **A dismissal,** for a hold that 3.7 or an explicit round limit set, or one whose note names the dismissed finding: the derived record it writes takes its verdict from before those apply, and the hold command is marked completed (below).
- **Fresh evidence that the cause is gone,** such as the forge reporting the pull request mergeable again (a state it is still computing doesn't count), the label's actor now permitted, the branch now writable, or the claim now free (4.2).

A security-sensitive hold lifts only on a new head. `resume` and re-labelling can't lift it, because a same-head review must not re-roll a security verdict.

Comments never lift a hold. They carry answers, which reach the next round only as untrusted data:

- **Answers to a note** are the pull request comments posted after the note and up to the `resume` that lifts its hold, by accounts the command authorization accepts, excluding bots and the login the forge credential acts as. A pull request comment has no reply-to link, so the window and the author check are what tie a comment to the question. At most three, each sanitized and cut to 2 KiB, reach the author's next turn and the next review. These are the only pull request discussion a write role gets, a narrow exception to ADR 0078 §1 and §8, which keep it out of write roles' bundles.
- **Replies in review threads** the repairer may answer reach the author as today's external threads do (`repositoryMonitorExternalCommentAuthorAllowed`, `repositorymonitor_external_comments.go:303-328`).
- **Replies on Orka's own finding threads** reach the reviewer through the pull request discussion that #1505 and ADR 0078 §8 give it, with the same author filter. Orka finds its finding threads from its stored publish records, as the fixed-finding marking already does (`repositorymonitor_finding_threads.go:116-151`), not from the marker that thread intake matches today (`repositorymonitor_external_comments.go:176-178`).

**A person can close a finding.** A new `dismiss` command names a finding ID. A label can't carry one, so it comes only through Orka's API and CLI, whose command request gains a `findingID` (`internal/api/monitor_handlers.go:57-62`). The API server authorizes it with its own access check on the monitor, the `create` verb on a `repositorymonitors/dismissals` subresource (`authorizeKubernetesResourceAction`, `:265`), which operators grant apart from other commands, so write access to the repository isn't enough for a pull request's author to clear its blockers. It is refused for a security-sensitive finding, which only a new head's review closes. The controller posts one short note naming the dismissed finding, in the finding's thread when it has one (2.6), so the pull request shows why it no longer blocks. Review records can't change once written (`pkg/storage/v1/store.go:257-259`), so the processed `dismiss` command is the dismissal's record, and the controller applies dismissals wherever it builds a ledger: a dismissed finding is neither open nor fixed, a later finding that repeats it at its anchor is dropped rather than opened under a new ID, and the derived verdict leaves it out, unless the repeat is more severe, is in a blocking category the dismissed finding wasn't, or is security-sensitive. The anchor is the dismissed finding's file and title, within three lines of the line it named, carried forward through each later delta's hunks; once a delta changes that line, the anchor is gone. A repeat anywhere else is a new finding, since ADR 0064's "Finding repeat matching rule" matches on file, title and a severity no higher, not on lines. Ledgers written after a dismissal record the finding as `dismissed`. After accepting a dismissal, the controller writes a derived review record, only for the head of the latest accepted review and only while that is still the pull request's head: the command's `targetSHA` names it, and a dismissal for any other head is refused. The record has no Task, the source review's validation evidence, the ledger with the dismissal applied, and the verdict derived from that ledger as ingest derives it before 3.7's holds and any explicit round limit apply, so a head held only by them passes once its last blocking finding is dismissed, and any other `needs_human` stays. It can be `passed` only when the source review saw every change, by the same check ingest applies (`repositoryMonitorReviewContextGap`, `repositorymonitor_review_context.go:610`; ADR 0064, "Passed verdicts require a complete change set" and "Passed verdicts without full context are downgraded"); otherwise the dismissal requests a same-head review instead. A `review_derived` monitor event written with it names the record it came from and that check's result, since review records have no field for either (`pkg/storage/v1/monitor_types.go:298-325`). No new review is published: the head's published review has its summary rewritten, as any verdict change does (ADR 0064, "One Orka review per head; verdict changes rewrite its summary"), or, on an owned pull request, the head's summary comment is (2.6). Readiness reads the record like any other, and it isn't a round (3.5). Dismissal answers "Is finding `<id>` valid?" with "no" without a push. No agent output can dismiss a finding. Dismissals are lost with the store, and a later review may then raise the finding again.

#### 1.7 Where holds live

Holds add no stored field and no record type. Each lives in records every backend already keeps, and the existing repair-state derivation reads them (`repositoryMonitorRepairStateForHead`, `repositorymonitor_repair.go:1730-1830`):

- **Stopped:** the item's `stopped_by_command` skip reason, the labels and the draft flag, as today.
- **Needs a person:** a controller-policy command on the head with intent `fix`, created already `processed`, whose work action is `blocked` with `BlockedReason` `needs_person:<cause>` and the question, the episode and the note's ID in its metadata. The derivation already reads a blocked policy action as a failed repair (`:1786-1829`), so readiness fails (`repositorymonitor_readiness.go:126-128`). Lifting marks the command `completed`, which the derivation skips (`repositorymonitor_repair.go:1796-1798`). The derivation reads commands for one head (`:1793`), so the Task ceiling is recorded again on each new head, and any other hold comes back on a new head only when its step hits the cause again (1.6), as an explicit round limit does when the new head's review doesn't pass, with the same note only for a cause that doesn't depend on the commit (1.5). The item's skip reason mirrors the hold for the CLI and the dashboard but isn't the source of truth, because review selection can overwrite it (ADR 0064, "Repair refusals are recorded once per head and reason").
- **Paused, for a repair or sync:** the step's own record ends with its typed cause: a repair job's failure reason, or, for an attempt that never got a Task, its policy command's work action `blocked` with `BlockedReason` `paused:<cause>`. Under `UntilMerged`, the derivation maps both to a new derived repair state, `paused`, which the existing "Repair is in progress" rule reports as pending (`repositorymonitor_readiness.go:129-131`, `repositorymonitor_automerge.go:55-62`). The action is terminal, and only active work actions deduplicate (`repositorymonitor_workflow.go:103-112`), so a person's `fix` runs at once.
- **Paused, for a review:** the `review_result_rejected` event carries the typed cause in its metadata (`repositorymonitor_review_ingest.go:961`). Under `UntilMerged`, #1552's count of failed reviews skips failures whose event carries one (`repositorymonitor_review_backoff.go:89-112`), and the review is retried on 6.2's schedule.

**Command identities.** Today a policy command's identity hashes the repair counts (`repositorymonitor_automation.go:66`), and a command that exists and isn't `accepted` ends the attempt (`:67-88`). An uncharged attempt doesn't change the counts, and under `UntilMerged` the counts can go down, as the rate window moves or a `resume` restarts them, so an identity would repeat and the pull request would stop with no Task, hold or event. So a policy command's identity hashes the ownership episode (the newest `ownership_started` event, or none for a pull request Orka doesn't own) and a sequence instead: the number of earlier policy commands for the same pull request, head and intent that are no longer `accepted`. A repeated poll finds the `accepted` command and drives it, each new attempt gets a new identity, and the counts only decide whether an attempt may start. Before it computes an identity, the policy drives any `accepted` policy command for the head and intent, whatever form its identity has, so a command an older controller created isn't repeated. Hold commands have a prefix of their own and are keyed by the pull request, the head, the cause, the episode and the number of earlier lifted holds of that key. A new attempt's job is newer than the old failure, so the derivation reads it instead.

Hold commands aren't repair attempts. In every mode, the budget counts (`repositorymonitor_repair.go:947-976`) and the repair rate skip any policy command whose blocked reason starts with `needs_person:` or `paused:`. Intent, desired action and blocked reason are free strings in the storage contract (`pkg/storage/v1/monitor_types.go:109-139`), and event metadata is free-form JSON.

An older controller reads an open hold as a failed repair on that head and counts hold commands against its lifetime caps. Within those caps it may still run another repair on the head, as it does after any failed repair today (`repositorymonitor_automation.go:35-40`).

#### 1.8 Readiness gets no new gate

`repositoryMonitorReadyOutcome` stays the fixed sequence it is (`repositorymonitor_readiness.go:110-186`). A hold supplies the description (#1543) and never adds a condition of its own:

- a Paused step reads as pending through the existing repair-state rule (1.7);
- a Needs-a-person hold reads as failure through the existing failed-repair rule (1.7), and the causes that already fail readiness, a conflict, `needs_human` or `security_sensitive`, still do;
- under `UntilMerged`, the repair-eligibility check (`:201-235`) asks the repair rate (6.3) instead of the lifetime caps, and a head whose repair waits for the rate reads as pending there, before any paused record exists.

A conflicted owned pull request that Orka will repair still reads as failure until the conflict repair's work action is active, which then reads as pending (`:117-125`); #1543 replaces "require human resolution" with what Orka is doing. A deferred sync (2.8) and a monitor-wide breaker (6.4) don't change readiness at all. Gates such as #1528's expected checks and #1506's human approval wait for one readiness gate contract, which comes before any further gate. This record needs neither.

### 2. The loop

#### 2.1 The order

The monitor works on an owned pull request one step at a time. It starts no step while another step's work for that pull request is active, as today (`repositorymonitor_automation.go:35-40`). Commands follow the same rule for writes: a write command (`fix`, `fix_ci`, `update_branch`) for a pull request with any write in flight, whether a repair, a conflict repair, an implementation or layer job, or an update-branch call, waits until it ends, and then starts from the head the forge shows. A person's queued command runs before the next automatic step, so automatic work can't starve it. That is the single writer #1184 asks for, per pull request, and it replaces the serialization the per-branch Session gave (section 4). It applies in every mode.

| # | Step | Done by | Model tokens |
| --- | --- | --- | --- |
| 1 | **Settle:** wait until the head stops moving, then until CI and the other reviewers are done (#1507) | Controller | None |
| 2 | **Conflicts first:** if the head conflicts with the base, one conflict repair (#1467) | Repair Task | Yes |
| 3 | **Review** the quiet head: the change since the last review, and the earlier findings (section 3) | Review Task | Yes |
| 4 | **One round:** everything actionable goes into one repair (#1507) | Repair Task | Yes |
| 5 | **Check before pushing** (ADR 0038) | Validation Task and controller | None |
| 6 | **Close the loop:** reply in the threads, resolve what was fixed, update the head's summary (#1490, #1654) | Controller | None |
| 7 | **Repeat** from step 1 until nothing is actionable and CI passes, within the limits | Controller | None |
| 8 | **Sync with the base last** (#1545) | Controller, through the forge's update-branch call | None |
| 9 | **Merge** | GitHub auto-merge | None |

The rest of the loop is controller work and costs no model tokens: holds and their notes, backoff and the breaker, claim checks and recovery (section 4), readiness, carrying a review forward over a sync (#1502), building the decision list (5.3) and turn records (5.2).

#### 2.2 Settle

The loop uses #1507's `spec.repair.settle`, which #1566 implements: `quietPeriod` 2m, `reviewerGrace` 10m, `maxWait` 45m.

- Under `UntilMerged` it applies with those defaults when the block is unset. `maxWait: 0` still turns it off.
- **Quiet:** no push and no new comment from a person for `quietPeriod`, and every `repair.externalComments.allowedBots` reviewer has reviewed the head and no requested reviewer is still pending, or `reviewerGrace` has passed. The review (step 3) starts on a quiet head: its own validation doesn't need CI, and waiting for the other reviewers and for people still commenting lets it see their threads, so one repair answers a whole wave of feedback (#1654).
- **A comment from a person** is a pull request comment, review or review comment by an account that isn't a bot or the login the forge credential acts as, and that the author filter of `repair.externalComments` accepts (`repositoryMonitorExternalCommentAuthorAllowed`, `repositorymonitor_external_comments.go:303-328`), or, with external comments off, that has write access. Anyone else's comment never delays settling.
- **A requested reviewer** is pending while the pull request lists them, or their team, as requested, other than that login. `reviewerGrace` bounds the wait for them as for the bots, since a repository's code owners are requested automatically and may not review for days.
- #1566 settles on pushes, check results and the allowed bots' reviews (`evaluateRepositoryMonitorSettle`, `repositorymonitor_settle.go:72-107` at `d3e4e75`). A person's comment and a requested reviewer are new, and apply wherever settling does, since a maintainer's pass ends the same way on any monitor.
- **Settled:** quiet, and every check run and commit status on the head has completed, not counting Orka's own readiness status (`repositorymonitor_readiness.go:83-106`), or `maxWait` has passed. `maxWait` counts from the push, so neither comments nor a reviewer who doesn't review can hold a head longer. Repairs (steps 2 and 4) start on a settled head.
- A conflicted head is settled once it is quiet: GitHub runs no pull request workflows while a branch conflicts, so its checks would never complete.
- API commands skip settling, as #1507 specifies.
- The two-minute quiet period that #1155 proposes before feedback repairs is `settle.quietPeriod` on an owned pull request.

#### 2.3 Conflicts first

While the head conflicts with the base, nothing else can finish: CI doesn't run and no review can pass. So a conflict is repaired first, before the head's review, for pull requests whose head branch is in the monitored repository. A fork's conflict is a Needs-a-person hold, and a conflict while an unpublished security finding is open waits on the security verdict (1.5).

1. **A check that costs no tokens.** From the forge's comparisons, the controller lists the paths the base changed since the merge base and the paths the pull request changed. The conflict is a Needs-a-person hold, naming the path, when a path that conflicts or that the pull request touches falls under the repair's path policy (`DenyRepositoryControlPaths` and `AllowedPaths`, `repositorymonitor_issue_actions.go:1515-1521`), or when the base changed any repository control path, workflow files included, or any path under a name the workspace delta always protects (`internal/workspacedelta/policy.go:26-41`). A merge carries the base's changes through the delta, where the delta's capture, ADR 0038's patch check or the forge would refuse those (ADR 0063, "Built-in protected names are mandatory"; `workers/acp/supervisor/prompt_handlers.go:1651-1655`). A truncated comparison holds too, since the check can't be complete.
2. **The workspace.** A conflict repair Task, intent `resolve_conflicts`, gets an ordinary write workspace on the head, plus a new optional field, `workspace.mergeSHA`: the base commit the monitor captured from the base branch. The publisher, which already prepares write workspaces in its clean room (ADR 0063, "Workspace/Publisher service boundary"), also merges `mergeSHA` into the head there with `git merge-tree`, as its clean-room rebase already does (ADR 0063, "Clean-room rebase fails closed"), and returns the result as a second artifact: every path the merge changed, conflicted ones with their conflict markers, and the list of paths that merged cleanly. No repository code runs, and the runtime gets neither Git history nor a forge credential. The supervisor takes the head as the workspace's baseline, as today, then lays the merge over the checkout before the prompt, keeping the clean-path list outside the tree the agent can write. A publisher that can do this advertises it in `/v1/capabilities`, a runtime that can lay a merge over its checkout advertises `supportsWorkspaceMerge`, and the monitor creates conflict repairs only when both do. The dispatcher prepares a merge workspace only for a Task whose UID the monitor recorded for its job (4.2), and fails a merge Task before its prompt, uncharged, when either capability is gone. Before the prompt, the supervisor also fails the Task, uncharged, when a path the base changed is hidden by the head's ignore rules, which the delta would drop (ADR 0063, "Ignore rules come only from the trusted baseline"); that is a Needs-a-person hold too.
3. **The inputs.** The Task gets its own diff against the merge base, the base commits that touched the conflicting files as SHAs and paths, and the decision list (5.3). It never gets the pull request's title or description, which aren't a write role's inputs (ADR 0078 §1). It resolves the conflicts, and also brings base code that needs the change into line with it, such as new files that still use a renamed name (#1467). Its result lists as deliberate edits every path it changes that merged cleanly.
4. **The result is checked against the merge, not trusted.** When it publishes, the publisher merges the head and `mergeSHA` again (`git merge-tree`, from the history its bundle carries, step 6), never trusting the workspace's copy. For every path that merged cleanly, the resulting tree must hold the merge's entry, absence included, unless the repairer's result lists the path as a deliberate edit, so neither a base change nor part of the pull request's own change can be dropped silently. A path the publisher can't resolve fails the attempt. Entries equal to the merge's are the base's or the pull request's, not the agent's, so the runtime's `AllowedPaths` check skips them in a merge workspace, which amends ADR 0064, "Monitor write Tasks share one publish path policy", under `supportsWorkspaceMerge`; step 1 keeps control paths and protected names out. Conflicted paths and deliberate edits are the agent's own and meet the path policy as any repair does. A delta that exceeds the workspace's patch limits ends the attempt.
5. **The check.** ADR 0038's gate applies the delta to a checkout of the head, so it validates exactly the tree that would be published.
6. **The publication.** The publisher publishes the head plus the delta as a two-parent merge commit (the head, then `mergeSHA`), compare-and-swap on the head as section 4 says. It does so only when it advertises the operation in `/v1/capabilities` (`internal/publisher/service/types.go:21`, `:287-300`) and `mergeSHA` is reachable from the base branch named in the publication request; today a prepared commit must have exactly one parent (`internal/publisher/prepare.go:465-467`). The prepared bundle carries `mergeSHA`'s history as well as the baseline's (ADR 0063, "Prepared bundles carry full baseline history"). The old head stays reachable as the first parent, so a person can undo the merge without a backup branch.
7. **The summary.** One comment summarizes which files conflicted and how each was resolved, from the repairer's structured result, under 1.5's rules for untrusted values.

The review that follows is a full review, shown the open findings (3.2) and the deliberate edits by name. With the base as a parent, the pull request's diff is the base against the new head, so it shows every path the agent changed. A conflict repair's head is never carried forward under #1502.

It also becomes a Needs-a-person hold when the repairer reports a conflict it can't resolve, ADR 0038's retries run out, the delta exceeds the patch limits, or the repairer's runtime or the publisher lacks the capability. A conflict repair counts against the repair rate like any other repair.

#### 2.4 One round

When the head is settled and there is work, one `fix` repair carries everything actionable (#1507):

- the blocking findings of the latest review of this head (3.1), and, for a person's `fix` command, its follow-ups too;
- the unanswered trusted threads (`repair.externalComments`): every thread with an unanswered comment from a person (2.2), and a thread with only bots' comments when a blocking finding of the head's review names it in `alreadyRaised`, #1505's link from a finding to the thread that raised it (#1651). Other bots' threads get a reply instead (2.6), so a bot's thread no longer starts a repair that Orka's review didn't ask for (#1654);
- the failing checks the pull request introduced, with the existing CI evidence (`repositorymonitor_repair_labels.go:101-138`), but never checks that also fail on the base;
- after a `resume`, the hold's question and its answers (1.6).

The repairer answers each finding and thread: `fixed`; `wont_fix`, with a reason; or `needs_human`, with one question. Threads use those statuses already (`repositorymonitor_repair.go:1436`). The repair result gains the same list for findings (`addressedFindings`), a bounded `notes` field (5.2) and an optional `question`, and the review result gains the same optional `question` for a `needs_human` verdict.

On an owned pull request, every answer that sets a hold or whose text is posted, thread replies and their notes included, is read only from a schema-versioned result object, and a result with more than one candidate object is rejected, as the review parser already does. None is read the way `addressedThreads` is read today (`repositorymonitor_external_comments.go:455-480`). Monitor results are decoded without rejecting unknown fields (`repositorymonitor_review_ingest.go:769`, `repositorymonitor_external_comments.go:460-465`), so an older controller ignores the new ones. The monitor keeps the answers as one `repair_answers` monitor event per repair job, at most 8 KiB.

On an owned pull request, a thread's `wont_fix` or `needs_human` answer gets its reply and acknowledgement even when the repair pushed nothing, so the thread's author sees it and the thread doesn't come back in every round. A `needs_human` answer from the repairer sets a Needs-a-person hold with its question. A declined finding stays open: only a fix the reviewer verifies, or a person's `dismiss`, closes it (1.6).

`fix_ci` alone is used only when there are no findings or threads. With `review.requireGreenCI`, CI the pull request broke is still fixed before the review (ADR 0064, "requireGreenCI repairs fix CI before review").

#### 2.5 Check before pushing

Every repair and conflict repair on an owned pull request passes ADR 0038's gate, as #1187 implements it.

- **Retries continue the job.** ADR 0038 continues "the repair session with the failure evidence", and #1187 does that with retry Tasks `<task>-rv<n>` that continue the repair's runtime session. They continue the job's own publication Session (4.1), so a retry keeps the failed attempt's working state and every retry starts from the same head. The job's `maxValidationRetries` limit is unchanged.
- **Running out of retries.** The job ends as 0038 says, with `repair_validation_failed` and nothing pushed, and the pull request gets a Needs-a-person hold whose question names the failing check, and the parsed failure only where #1516's opt-in output tail is on (#1516, #1518).
- **A check that can't run.** #1187 records this as `repair_validation_unavailable`, and its causes are told apart. An image that can't be pulled, or a checkout that fails, doesn't depend on the change, so it is a Paused cause (6.1). A patch the validation rejects counts as the change's own failure. A timeout, like #1513's environment failures (the declared environment exit, an OOM kill), is a Needs-a-person hold, because the change itself may be what exhausted the environment.
- **A check that was cut off.** #1187 ends a repair without publishing when a controller restart interrupts its validation, or its monitor goes missing. That is Paused with cause `validation_interrupted`. It counts against the repair rate and the Task ceiling, which bound spend, but not against `maxRepairsPerHead`, and it never escalates to a hold by itself.

#### 2.6 Close the loop

On an owned pull request, Orka's own findings go to the store, readiness and one summary comment per reviewed head, not to a thread each (#1654):

- **One summary comment per reviewed head.** Each head Orka reviews gets one pull request comment, which the controller edits in place as the work on that head moves on: the review's blocking findings and follow-ups, then the repair's outcome, with the pushed commit and each item's answer, then the threads it closed and the round's progress (3.7). A same-head review rewrites the same comment, and a carried head (3.2) is noted in the comment it carries. The controller renders the whole comment from its records at every edit and never reads the comment's body back, since a maintainer can edit it. Orka publishes no GitHub review of an owned head, and readiness links to the comment (#1570). The comment's mutation record is keyed by the monitor UID, the pull request and the head, and after an unknown outcome Orka finds the comment by the login-and-marker rule for notes (1.5). Issue status comments are already edited in place this way (`repositorymonitor_issue_actions.go:2608-2614`). Agent text in the comment goes through `sanitizeRepositoryMonitorReviewText`, and the comment never names a security-sensitive finding, even a fixed one (ADR 0064, "Security-sensitive findings are never named in published reviews"). While a review of the head is security-sensitive, or the ledger has an open security-sensitive finding, and `postSecuritySensitive` is false, the comment isn't posted or edited and Orka posts no follow-up replies (below): 1.5's generic note is the only text Orka posts, as review publishing skips such reviews today (`repositorymonitor_publish.go:178-180`). It follows `review.publish`: with publishing off it isn't posted, and a verdict that `review.publish` wouldn't post adds nothing to it.
- **Inline threads only where a person must answer.** A blocking finding gets a thread only when the repairer answered `wont_fix` or `needs_human` for it, or a Needs-a-person hold names it, so a person can answer at its line. A security-sensitive finding never gets one, and nor does a follow-up: a follow-up the repairer declined after a person's `fix` is listed in the summary with the reason. Each finding gets at most one thread, keyed by its ID, within `publish.inline`'s limits; a finding on a line the diff can't take a comment on is named in the summary only.
- **Threads of findings that stop blocking.** When a finding with a thread stops blocking without a fix, because a changed charter, `blockingPriority` or `blockingCategories` makes it a follow-up (3.3) or a person dismisses it (1.6), the controller replies once in the thread that the finding no longer blocks and why, and resolves the thread. For a dismissal that reply is 1.6's note, and while 1.5's rule for security-sensitive reviews holds, the reply waits. So a repository that requires resolved conversations isn't held up by a thread whose finding doesn't block, unless the forge refuses the resolution, which is reported as for fixed findings (below).
- **Threads others opened.** After a verified push, trusted external threads get the existing reply with their status and note (`repositorymonitor_external_comments.go:504-596`), and are resolved as the operator chose with `resolveBots` and `resolveOnFix` (`api/v1alpha1/repositorymonitor_types.go:636-645`). A bot's thread that the head's review didn't rate blocking (2.4) instead gets one reply from the controller, and on a later reviewed head another only if the thread has a new comment since Orka's last reply in it, at most one per head. So a bot that answers the reply gets at most one more reply per head, and a quiet thread gets none. The reply says that Orka's review didn't rate the thread blocking. The summary lists the thread as a follow-up when a follow-up finding names it in `alreadyRaised`, and as not acted on otherwise. The reply claims no fix and resolves nothing, so the thread stays for a person.
- **Orka's own findings** close only when a later review verifies the fix. The summary records it, and a finding with a thread gets the existing "Addressed" note and resolution (`repositorymonitor_finding_threads.go:33`).

These are controller calls. A refused resolution is recorded today as a failed `mark_finding_threads` mutation and retried for an hour (`repositorymonitor_finding_threads.go:361-395`), after which nothing reports it. On an owned pull request, the final failure becomes a warning event naming the pull request and the forge's error, and the readiness description says how many of its threads Orka couldn't resolve (#1490). It isn't a hold: the reply is posted, and Orka can't tell whether the repository requires resolved conversations.

#### 2.7 Repeat within limits

The loop returns to step 1 after each push. These limits stop it cycling; each ends in a Needs-a-person hold. Attempts that ended with a cause a breaker has confirmed as shared (6.4) don't count towards the first three, so an outage never reaches a person through them.

- **Progress.** A round that doesn't reduce the blocking findings, a round that brings back a fixed finding, and a repair that pushes nothing for what it carried each hold at once (3.7). `review.maxRounds` has no default; a value the operator sets still holds when it is reached.
- **Repairs on one head.** `maxRepairsPerHead` still counts every repair on a head, and reaching it is a hold, asking about a declined finding when there is one. A `resume` restarts that count.
- **Red CI after validation.** Two Orka commits in a row that passed ADR 0038's gate and then broke CI.
- **Tasks per pull request.** `spec.repair.maxTasksPerPR` (default 30 under `UntilMerged`) caps the Tasks the monitor creates for the pull request in one ownership episode, whatever ended them: reviews, repairs, conflict repairs and validation retries. Tasks that ended before their prompt with a typed cause don't count, and nor do a pull request's first three failures in the episode that a breaker covers (6.4); later ones do, so no pull request stays covered for ever. The count comes from the monitor's own records, review records including rejected ones and repair jobs with their retries, which every storage backend keeps. Usage records aren't used for it, since a backend may lack them and they are pruned (`usage.go:100-101`).

The repair rate (6.3) pauses rather than holds.

#### 2.8 Sync with the base last

When the pull request is otherwise ready and the base has moved on, the controller updates the branch (#1545):

- **Otherwise ready** means the readiness sequence would publish success for the current head. There is no new predicate.
- **Moved on** means the forge's comparison of base and head reports the head behind (`behind_by > 0`), not only GitHub's `behind` state, which appears only when the base requires up-to-date branches.
- **The decision uses a fresh read** of the pull request, made in the same pass before readiness is published, not the inventory's snapshot. The sync command is accepted before readiness is published, and its active work action keeps readiness pending (`repositorymonitor_readiness.go:117-125`), so on the inventory path success is never published for a head the loop is about to replace. For owned pull requests the sync step therefore runs before the readiness reconcile, which today comes first (`repositorymonitor_inventory.go:155-199`). The `stop` and `resume` handlers publish readiness directly (`repositorymonitor_repair.go:222`, `:238`), so after them a head can briefly read ready before its sync. Sync last is Orka's order, not the forge's: a success published before the base moved, or by those handlers, stays on the head, so where the base neither requires up-to-date branches nor uses a merge queue, the forge can merge before the sync. A repository that needs every merge to include the latest base requires one of those.
- **Why this isn't a gate.** Readiness waits on the sync only through the existing rule that an active work action on the head reads as pending, the same rule every repair uses. The cost is that success waits for one more CI run, once per head a sync didn't create, as #1545 accepts.
- **The update** is GitHub's update-branch call (`repositorymonitor_repair.go:487-521`). Its 422 stays permanent for that call (ADR 0064, "update-branch 422 is permanent"); a fresh read then tells a moved head, which supersedes the sync, from a conflict, which goes to step 2.
- **Bounds.** A head Orka created by a sync isn't synced again until a person or a repair pushes, unless the forge requires up-to-date branches. Syncs are capped at 4 per pull request in any 24 hours. Past the cap, the sync is skipped and readiness publishes as computed. When the base requires up-to-date branches, the pull request can't merge without a sync, so reaching the cap is a Needs-a-person hold (1.5).
- **Merge queues.** With a merge queue on the base branch, step 8 is skipped: the queue tests each pull request against the latest base. When the credential can't read the base branch's rules, the monitor syncs only if GitHub reports the pull request `behind`, which it does only when up-to-date branches are required; otherwise it skips the sync, because a sync takes a queued pull request out of the queue, and says so in its condition.
- **A failing base.** While the base's latest commit fails a check that also ran on the pull request's head, the sync is deferred, not held: the monitor records one `sync_deferred` event per head, base commit and failing check, and publishes readiness as computed. If that lasts 24 hours, the monitor's `OwnedWorkPaused` condition names the base's failing check, since it affects every behind pull request.
- **One exception runs earlier.** When a failing check is inherited, failing on the pull request's base commit too, and passes on the base's latest commit, the sync runs before any `fix_ci`, because the base already carries the fix.

A sync doesn't count against the repair rate. A head that only merges the base keeps the last review (#1502), and CI runs once against the current base. A sync that breaks CI is the base interacting with the change, and the loop treats it like any CI the pull request broke.

#### 2.9 Interruptions

- **A person pushes.** The new head restarts settling. A repair whose preflight finds the branch moved (`BranchMoved`, `acp_publication.go:192-196`) pushes nothing. It counts against the repair rate, because it used tokens, but it isn't a failure and sets no hold. A conflict found once the push has started (`DeliveryConflict`, `:555`) may have landed and then been overwritten, and it leaves the job's Session blocked, so the branch is recovered and classified first (4.3), Paused with cause `publication_unsettled` meanwhile.
- **A command arrives.** API commands run straight away, as today, except that a write command waits for an active write (2.1).
- **The label is removed.** Ownership ends and running work is cancelled (1.3).

### 3. Reviews that converge

An owned pull request converges when its reviews stop finding new reasons to block it, and Orka stops going round when its repairs stop reducing them. These rules apply under `UntilMerged`. Blocking categories (3.1) also apply to any monitor that sets `spec.review.blockingCategories` (#1567) or names a review charter (3.3), and 3.6's rule for lines a repair wrote applies to every monitor, behind its flag.

#### 3.1 Blocking findings and follow-ups

Every finding is either blocking or a follow-up, and the controller decides which, as it decides the verdict today:

- **Categories.** The reviewer gives each finding a `category`: `security`, `fail_open`, `contract`, `correctness`, `edge_case`, `reliability`, `performance`, `maintainability`, `tests` or `docs`. `correctness` is wrong behaviour on a path the code commonly takes, and `edge_case` is wrong behaviour on any other path. Some categories block at any priority: `spec.review.blockingCategories` lists them (#1567), and a charter can replace the list (3.3). Under `UntilMerged`, `security`, `fail_open` and `contract` always block at any priority: a charter or the spec can add categories and move the priority, but never drop those three. A missing or unknown category adds nothing, so the finding blocks by priority alone, as today.
- **The rule.** An open finding blocks when its priority is at or above the blocking priority, or its category blocks at any priority. Outside the change a re-review judged (3.2), a finding blocks by its priority only at P1 or above, as today (ADR 0064, "Findings outside reviewed changes block only at P1 or above"), so a re-review can't turn an old note in unchanged code into a blocker. On every monitor, a finding on lines the monitor's own repair wrote blocks by its priority only at P1 or above too (3.6). Under `UntilMerged`, a `security`, `fail_open` or `contract` finding still blocks anywhere in the pull request's own diff, since 3.2 already leaves base lines out and a defect like that shouldn't merge for having been found late; the round limit bounds what that costs. Every other finding follows today's rule outside the change, as #1567 does on any monitor. A security-sensitive finding still makes the verdict `security_sensitive`. With the default P1, a P2 finding blocks only when it is a security, fail-open or contract finding; common-path correctness is P1 by the charter's definitions (3.3). The controller doesn't reinterpret either value: either one is enough to block, and section 8 counts findings whose priority and category disagree with the charter's definitions.
- **Follow-ups.** Every other open finding is a follow-up. The verdict is `passed` when no blocking finding is open, so there is no new verdict value, and readiness says "Passed with `<n>` follow-ups" (#1543).
- **One decision.** The controller writes its decision to a `blocking` field on each ledger entry, which a reviewer can't set (ADR 0064, "Finding ledger fields are set only by Orka"), and recomputes it for every open finding at each review, under the charter that review recorded (5.3). Publishing, repair and readiness read that field.

Follow-ups don't hold up the loop:

- Automatic repairs carry only blocking findings, with the threads and CI of 2.4, on every monitor (3.6). A person's `fix` command carries the follow-ups too. Today a repair carries every open finding (`repositorymonitor_repair.go:1384-1391`).
- A finding reaches the pull request in its head's summary comment. Only a blocking finding that the repairer declined or a person must decide gets an inline thread, and Orka resolves that thread once the finding stops blocking, fixed or not (2.6), so a repository that requires resolved conversations isn't held up by a follow-up, unless the forge refuses the resolution, which readiness reports (2.6). Today any new open finding inside the change at `publish.inline.minPriority` (default P2) or above gets a thread (`repositorymonitor_publish.go:820-827`, `api/v1alpha1/repositorymonitor_types.go:522-526`).
- A follow-up never sets a hold.

#### 3.2 What a re-review judges

A re-review is any review of a head after Orka has reviewed an earlier head of the same pull request: today's follow-up review, and the full review of a rewritten head. It judges the change since the last reviewed head and the earlier findings.

- **The change is the pull request's own.** A line is inside the change only when the delta since the last reviewed head changes it and the pull request's own diff at the new head changes it too. Both come from the forge's file lists, which the controller already turns into changed lines (`repositorymonitor_findings_ledger.go:343`). Lines a merge brought in from the base are outside the change, whichever file they are in.
- **A head with nothing new of its own keeps its review** (#1502): one whose pull request diff is patch-equivalent, file by file, to the last reviewed head's. Under `UntilMerged`, #1502's `carryForward` defaults to `patchEquivalent` instead of `mergeOnly`, and the comparison also covers a head that merged the base into files the pull request changes, which `mergeOnly` doesn't carry. So a sync, and the forge's own rebase of a stack's upper layers after a lower one merges (7.4), keep their review. #1502's exclusions stand: a `security_sensitive` or `needs_human` verdict, a truncated context or a stale review is never carried. A carried head isn't a round (3.5). Two rules make carrying safe and useful. Patch equivalence fails closed: a file that either side has no complete patch for, such as a large or binary file, makes the head not equivalent, unlike the coverage default in ADR 0064's "Files without a patch count as fully covered". And a record with no Task, carried or derived (1.6), names the record it came from in a monitor event written with it, so a later follow-up review's coverage check follows that link to the reviewed record instead of falling back to a full review (ADR 0064, "Follow-up reviews require a base that saw every change" and "Reviews whose Task is gone are not built on").
- **A full review keeps the ledger.** A head that rewrote history and isn't patch-equivalent, and the head a conflict repair creates (2.3), still get a full review, but the review is shown the open findings and marks each fixed or open, as a follow-up review does, instead of starting an empty ledger (`repositorymonitor_findings_ledger.go:190`). Findings keep their IDs and threads. All of a full review's new findings count as inside the change, since no delta can be proven.
- **The prompt says so.** The reviewer judges the change and the earlier findings and uses the rest of the pull request only as context, as the follow-up instruction already says (`repositorymonitor_findings_ledger.go:416-438`), with the charter's definitions of each priority and category (3.3). Re-reviews use the reviewer's context mode from `spec.context` (ADR 0078), which `UntilMerged` doesn't change; in its `index` mode, which decides #1503, a re-review gets the delta and the earlier findings first and every patch as a file it reads on demand. #1505 gives the reviewer the open threads other reviewers raised, so it marks a finding `alreadyRaised` instead of repeating it, and 1.6 adds the replies on Orka's own finding threads. The review of a repair head asks 3.6's two questions first.
- `review.exhaustive` still repeats only full reviews.

#### 3.3 The review charter

What blocks a change is the repository's decision, so the bar can live in the repository:

- `spec.review.charter.path` names a file on the monitor's base branch, such as `.orka/review-charter.yaml`. The controller reads it at the base branch's head when it creates each review Task and records that commit (5.3). It never reads it from the pull request's head, so a pull request can't change its own bar; a pull request that changes the charter is reviewed under the charter on the base, like any other.
- The file holds `schemaVersion: orka.reviewCharter.v1`, a `blockingPriority`, `blockingCategories` (the categories from 3.1's list that block at any priority), a definition of each priority of at most 1 KiB, and `guidance` of at most 4 KiB, within 16 KiB in all.
- The charter's `blockingPriority` and `blockingCategories` replace `spec.review.blockingPriority` and `spec.review.blockingCategories`, which stay the defaults. No charter makes a P0 or security-sensitive finding a follow-up, and under `UntilMerged` none drops `security`, `fail_open` or `contract` either (3.1).
- Without a charter path, an `UntilMerged` monitor uses a built-in charter: `spec.review.blockingPriority` (default P1), `spec.review.blockingCategories` (default `security`, `fail_open` and `contract`), and these definitions:
  - P0: merging it breaks the common path for everyone, loses or exposes data, or opens a security boundary.
  - P1: wrong behaviour on a common path, a broken API or storage contract, or a check that fails open.
  - P2: wrong behaviour on an uncommon path, or changed behaviour with no test.
  - P3: maintainability, naming, documentation or style.
- A `Bounded` monitor without a charter path uses `spec.review.blockingCategories`, empty by default, which keeps today's priority-only rule.
- The definitions and guidance reach the reviewer as the repository's review policy, naming the commit they came from. A charter that doesn't parse, or is missing from the base, doesn't stop reviews: the monitor reports it in a condition and keeps the last commit of it that parsed, or, if none ever did, uses the monitor's own `blockingPriority` and `blockingCategories` with the built-in definitions. A forge error while reading it pauses the review as a forge failure (6.1), so a passing outage never lowers the bar.
- A changed charter applies from the next review, which recomputes `blocking` for every open finding (3.1).

#### 3.4 Follow-ups after merge

`spec.review.followUps.issues` decides what happens to the follow-ups still open when an owned pull request merges:

- `Off`, the default: they stay in the ledger and the last published review or summary comment.
- `OnMerge`: when an owned pull request leaves the open list, the monitor reads it once more, and if it merged, files one issue, "Follow-ups from #`<n>`". The issue lists the follow-ups open in the ledger of the latest accepted review, one checklist line each with priority, category, title and `path:line` at the reviewed head, and a description cut to 500 characters. It lists at most 20 and names the number left out.

Rules for filing:

- Only follow-ups that a published review or summary comment already showed are filed. Security-sensitive findings, findings from a review kept unpublished, and findings in the `security` or `fail_open` category, whatever the charter's lists, never are, since they would describe a weakness the merged code may still have. Every value goes through the sanitizer that review bodies use.
- Labels come from `spec.review.followUps.labels`. Validation rejects every label that starts work on the monitor: its issue command labels, including the default `orka:*` names (`spec.triggers.github.labels.issues`, `api/v1alpha1/repositorymonitor_types.go:241-271`), and the labels of its issue scope. So a follow-up issue starts no Orka work by itself, and a person adds the implement label to the ones worth doing.
- The filing is a mutation record keyed by the monitor UID and the pull request. After an unknown outcome or a store loss, the monitor first lists issues by the credential's login and the issue's marker, under the same application-only rule as notes (1.5).
- A refused filing is a warning event and nothing more, since the pull request has already merged.

#### 3.5 Rounds

A round is the repairs that lead from one reviewed head to the next, and the review of the head they pushed (#1653). 3.6 uses rounds on every monitor, and 3.7 under `UntilMerged`.

- **A repair head** is a head that only this monitor's repairs lead to from the head of the review before it. The review before it is the accepted record this review's delta starts from, its plan base, carried and derived records included (3.2). A chain of this monitor's successful `fix` or `fix_ci` repair jobs for the pull request must lead from that record's head to this one: the first job started at that head (`RepairJob.HeadSHA`), each later job started at the commit the one before it pushed, and the last one pushed this head (`RepairJob.PushedSHA`, `pkg/storage/v1/monitor_types.go:431`).
- **Why the chain proves it.** A job's push lands only on the head the job started from. The dispatcher fails a Task whose Session baseline isn't its `expectedRemoteSHA` (`acp_workspace.go:412-414`), and a new Session, which has no baseline, checks out `workspace.ref`, which the monitor sets to the same head (`repositorymonitor_repair.go:1117`, `:1128`); the monitor accepts a delivery only when the commit it replaced is that `expectedRemoteSHA` (`repositoryMonitorACPDeliveryReceipt`, `repositorymonitor_issue_actions.go:1575-1577`); and the publisher's commit has exactly one parent, its baseline (`internal/publisher/prepare.go:465-467`). So every commit between the two heads is one those jobs wrote. As an independent check, the forge's comparison of the two heads, which the review's delta already reads, must report the status `ahead`, a total commit count equal to the chain's length, and exactly the jobs' pushed commits, in order, or the head isn't a repair head. A person's commit, a sync (2.8), a conflict repair's merge (2.3), another monitor's push and a job the store no longer holds each break the chain.
- **A round** is the review of a repair head. It is compared with the review before it (3.7).
- **Not a round:** the review of any other head, such as the first review, the review after a person's push or the full review after a conflict repair, which starts a new comparison instead; a carried head (3.2), including the heads Orka's syncs create; a same-head review, including the one `resume` requests (1.6); a derived record (1.6); and a review that failed or was rejected, which is retried (6.2).

#### 3.6 Lines a repair wrote

These rules apply to every monitor (#1652).

- **`origin`.** When it ingests an incremental review of a repair head (3.5), the controller sets `origin: repair` on each new finding whose line is an added (`+`) line of the delta's patch for its file: a line this monitor's own repairs wrote. It reads the added lines from the patch, not from the changed lines that coverage uses, since a hunk's range also takes in context lines and unchanged lines between nearby edits, and `covers` counts a file whose hunks add nothing as fully covered (`repositoryMonitorHunkHeadRange`, `repositorymonitor_findings_ledger.go:357-380`; `covers`, `:327-341`). It sets none when the delta was truncated or unavailable, so the controller couldn't build the review's changed lines (`repositoryMonitorReviewChangedLines`, `:451-468`), on a file whose patch was left out (ADR 0064, "Files without a patch count as fully covered"), or on a finding without a positive line. Wherever the controller can't place a finding on a repair's lines, the finding meets the pull request's bar. A finding first reported at any other head, or by a full or same-head review, has no origin. Nor has a finding with the same file and claim as one an earlier review marked fixed, matched as ADR 0064's "Finding repeat matching rule" matches repeats but at any priority, so a repair can't turn a blocker into a follow-up by writing it again (3.7). `origin` is set when a finding is first reported and never changes. It joins the ledger fields only Orka sets (ADR 0064, "Finding ledger fields are set only by Orka"): ingest clears any value a reviewer supplies, as it clears `outsideChanges` (`repositoryMonitorMergeFindingLedger`, `repositorymonitor_findings_ledger.go:205`).
- **What blocks.** A finding with `origin: repair` blocks by its priority only at P1 or above, as a finding outside the change does (ADR 0064, "Findings outside reviewed changes block only at P1 or above"), and a category that blocks at any priority still blocks it (3.1). Otherwise it is a follow-up, and readiness says "Passed with `<n>` follow-ups" (#1543). So at a repair head, no new finding blocks by its priority below P1, wherever it is. At the default blocking priority, P1, the rule changes nothing; it matters where the monitor or its charter blocks at P2 or P3 (`repositoryMonitorFindingBlocks`, `repositorymonitor_findings_ledger.go:296`).
- **What the re-review asks.** The review of a repair head asks two questions first: is each blocking finding fixed, and did the repair introduce a defect at P0 or P1, or one in a category that blocks at any priority? It still reports the other defects the delta introduces or exposes, as the follow-up instruction asks today (`repositorymonitor_findings_ledger.go:416-438`), and the controller sorts them. Naming P0 and P1 tells the reviewer where the bar is, so the charter's definitions set priorities (3.3), and section 8 counts findings whose priority disagrees with them.
- **What repairs carry.** Automatic repairs carry only blocking findings, with the threads and CI of 2.4, and a person's `fix` command carries the follow-ups too (3.1). Today a repair carries every open finding (`repositorymonitor_repair.go:1384-1391`), so a repair for one blocker also rewrites code for every follow-up, and the next review has more new lines to judge.
- **Why.** A repair's lines are Orka's answer to a round's findings, threads and CI, and they are reviewed again straight away. Held to the bar of the pull request's own code, each repair becomes a source of the next round's blockers: on #1582, every new finding after a repair sat on the repair's own lines (Context). ADR 0064 already holds lines outside the change to P1, and this holds a repair's lines to the same bar. Code a person wrote keeps the pull request's bar, and a repair that breaks a common path, a contract or a check still blocks. The rule holds whatever the repair carried, a person's thread or `fix` command included, or, on monitors without `UntilMerged`, an allowed bot's thread: the lines are still Orka's, and their findings stay open and listed as follow-ups. A person who wants one fixed sends `fix`, which carries follow-ups, or pushes the fix.
- **The flag.** `--monitor-repair-written-follow-ups`, on by default from its first release, covers this section on monitors that don't use `UntilMerged`; turned off, they keep today's rules. `UntilMerged` applies it whatever the flag says.

#### 3.7 Progress ends the rounds

Under `UntilMerged`, the rounds continue only while each one reduces the blocking findings (#1653).

- **The measure.** A review's measure is the number of its open blocking findings at each priority: P0, P1, P2 and P3 (3.1, 3.6). Follow-ups and dismissed findings (1.6) don't count. A round makes progress when its measure is smaller than the measure of the review before it (3.5), compared from P0 down: the first priority whose counts differ decides. Both measures are computed under the charter the round's review recorded (3.3), with the dismissals current when the round's review is ingested, so neither a charter change nor a dismissal is progress or a setback.
- **What is judged.** A round whose review has no blocking finding left passes, which ends the run. A round whose base had no blocking finding, because its repair was for CI or a person's thread, starts a new run, as a review that isn't a round does, so Orka gets one round to repair what that repair broke; only the check for a fixed finding coming back applies to it. Every other round is judged by its measure.
- **Why the rounds end.** Within a run, each round that continues has a smaller measure than the review before it, in that order. Counts are natural numbers compared from P0 down, so the order has no infinite decreasing sequence, and every run ends: either no blocking finding is left and the review passes, or a round makes no progress and holds. The order doesn't bound how many rounds that takes, because a round may close one P1 and open two lower blocking findings, so the Task ceiling (2.7) and the repair rate (6.3) still bound the spend. Any review that isn't a round (3.5), and a round whose base had no blocking finding, starts a new run. Without a person, those come only from syncs, which carry the measure they found, from conflict repairs and repairs for CI, which count against the repair rate and the Task ceiling, and from exhaustive review passes, which stop after three (`review.exhaustive`).
- **What holds.** Each of these is a Needs-a-person hold (1.5), and its note names the findings and checks that didn't move:
  - **No progress.** A judged round's measure isn't smaller. The note names the blocking findings open before and after the round, and those the round opened.
  - **A fixed finding comes back.** A round's review reports a blocking finding that reopens one an earlier review in the ownership episode marked fixed: the same file and claim, matched as ADR 0064's "Finding repeat matching rule" matches repeats but at any priority, at the fixed finding's anchor. The anchor is the fixed finding's line, carried forward through each later delta as 1.6 carries a dismissal's anchor, except that a line a delta rewrote carries forward to the lines that replaced it. A finding within three lines of the anchor is at it. Such a finding takes no origin (3.6), so it meets the pull request's bar. This holds even when the measure fell, since a repair that undoes an earlier fix is going round in a circle.
  - **An empty repair.** An automatic repair's Task succeeded with the repairer's result but published nothing, while a blocking finding or an introduced CI failure it carried is still open. With no new head there is no round, so this holds on the head the repair started from, and when the repairer declined a blocking finding, the note asks about that finding (1.5). A repair that pushed nothing because the branch moved (2.9), because it was cancelled, because a typed cause paused it (6.1), or because ADR 0038's check failed or couldn't run (2.5) isn't empty, and neither is one whose repairer answered `needs_human`, which holds with its own question (2.4). Today an empty repair ends as a failed job, which #1646 backs off and, after three in a row on one head, parks (`repositoryMonitorRepairDefaultMaxRetryableFailures`, `repositorymonitor_preflight.go:27` at `d3e4e75`); under `UntilMerged` it holds at once.

  A round whose review is `needs_human` or `security_sensitive` holds for that reason instead (1.5). Each of these three holds writes a hold command on its head (1.7), which keys its note and enters the decision list (5.3). For the first two, ingest also raises the verdict from `needs_changes` to `needs_human`, as the round limit does today (`repositorymonitor_review_ingest.go:273-283`), so readiness fails and no automatic repair starts. A person continues as 1.6 says: a push, `resume` or re-labelling starts a new run, and a dismissal lifts the hold and takes the finding out of the measure.
- **Events.** Each round writes a `review_round_progress` monitor event with both heads, both measures, its outcome (`passed`, `progress`, `no_progress`, `reopened` or `new_run`) and the IDs of the findings involved, and an empty repair writes one with the outcome `empty_repair`. A metric counts the outcomes (section 8).
- **No count by default.** `review.maxRounds` keeps no default under `UntilMerged`, as on every monitor today (`api/v1alpha1/repositorymonitor_types.go:415-423`): lack of progress, not a count, ends the rounds. A value the operator sets still applies, counting heads in a row reviewed without a passed review (`repositorymonitor_review_rounds.go:27-60`), except that carried heads, including the heads Orka's syncs create, don't count, and the count starts again with each ownership episode. Reaching it is a Needs-a-person hold that names the blocking findings still open (1.5). Unless the next head's review passes, it holds again at once, before any repair, so more rounds need `resume`, which starts a new episode. The Task ceiling (2.7) and the repair rate (6.3) stay as spend limits.

### 4. A branch both a person and Orka push to

This section applies to every monitor, `Bounded` included.

#### 4.1 Each job publishes through its own Session

A person pushing to a pull request Orka works on is normal: it is their branch. So Orka publishes only onto the head it observed when it started the work, never onto a baseline it remembers.

- Every monitor repair job, a repair or a conflict repair, and every issue implementation job publishes through its own publication Session, named for the job (`monjob-<monitor>-<hash of the job ID>`). The Session starts at the head the monitor read from the forge when it created the job's first Task (`expectedRemoteSHA`, `repositorymonitor_repair.go:1128`), or at no branch for a new implementation.
- The job's validation retries continue that Session (2.5). Every retry starts from the same head, so the Session's lineage can't go stale within the job.
- The job's Session takes the branch's claim at its first publication (`acp_publication.go:133-140`, `:151`, `:748-752`) and holds it until the Session is deleted. Preflight fails closed if the branch has moved since (2.9).
- When the job ends and its last Task has settled, the monitor deletes the job's Session. Session lifecycle code releases its claim (`internal/store/kube/session_cleanup.go:290-311`), and the name is never needed again. Each deletion leaves a cleanup record that keeps the name from being reused (ADR 0067), a row of a few hundred bytes per job (`internal/store/sqlite/sqlite.go:210-220`) that is never deleted, so these rows grow with the number of jobs, to a few hundred megabytes per million. Section 8 counts them, and a retention horizon for them is a later slice.
- A branch's legacy per-branch publication Session, from earlier repairs or issue implementation, is deleted the same way before a job Session first claims the branch, after recovery if it is blocked (4.3). That moves the branch to job Sessions.

#### 4.2 Claims are checked before any model call

Before it creates a job's first Task, the monitor reads the branch's claim (`store.CanonicalBranchClaimID`, `acp_publication.go:721`):

| The claim | What the monitor does |
| --- | --- |
| None | Creates the Task. |
| Owned by this monitor's legacy per-branch Session, or by the Session of one of its earlier jobs, available and with no active Task | Deletes that Session, which releases the claim, then creates the Task. |
| Reconciliation-blocked, and owned by such a Session | Recovers it (4.3), then as above. |
| Owned by a running job of this monitor | Waits (2.1). |
| Owned by such a Session that cleanup refuses for another reason, such as a lease still held or a prompt attempt not yet settled (`internal/store/kube/session_cleanup.go:257-260`) | Waits, Paused with cause `publication_unsettled`, as during recovery (4.3). |
| Owned by anything else: another monitor, a scan, a person's Session | Creates no Task. It is Paused with cause `branch_claimed` and checked again on 6.2's schedule, since most claims end with their job; after three attempts on the head it is a Needs-a-person hold (1.5), with the owner in a monitor event for the operator. |

Before `Create`, the monitor records the Task's name in its job's work action. After its own `Create` succeeds, it records the UID that `Create` returned. A Task it finds on `AlreadyExists` is adopted only when it matches the digest the controller recorded before `Create` (5.3), which is how a controller that stopped between `Create` and recording the UID finds its own Task; its UID is then recorded. Any other is never adopted, as ADR 0078 §2 treats its context bundles, and the attempt starts again under a new identity, uncharged. After three such restarts on a head, it is a Needs-a-person hold, since something else is creating Tasks under the monitor's names. A Task whose `sessionRef` names a job publication Session (`monjob-`), or that carries `workspace.mergeSHA`, waits before its workspace is prepared until a record names its UID, and fails before its prompt, uncharged, if the record names another UID, or none after five minutes. Other monitor Tasks, reviews included, don't wait. For a recorded Task, the dispatcher repeats the claim check while it prepares the workspace and before the prompt is sent. A branch claimed by anything but the job's own Session, or a Session baseline that doesn't match `expectedRemoteSHA` (`acp_workspace.go:412-414`), fails the Task before its prompt with a typed execution reason, `PublicationLineageConflict`. A claim conflict found at publication, after the model ran, which only a race between the checks allows, gets a delivery reason of its own, `ClaimConflict`, instead of an untyped `PublicationFailed` (`acp_dispatcher.go:2385-2394`), and counts like a lost compare-and-swap (2.9).

In every ownership mode, a Task that ends with `PublicationLineageConflict`:

- doesn't count against the repair budgets or the rate, since it ended before its prompt;
- isn't retried on the same head until its cause changes: a new head, a recovery that frees the claim, or the claim's owner going away. The monitor re-checks the cause on each poll without creating a Task, and records a hold on the head (1.7): Paused with cause `publication_unsettled` while recovery runs, and Paused with cause `branch_claimed` when another owner holds the claim, which becomes a Needs-a-person hold after three checks on the head, as the claim table says. When the check passes, the next attempt gets a new identity (1.7), and its job replaces the hold in the derivation. Until then, on a `Bounded` monitor, the failure fails readiness on that head.

#### 4.3 Recovering a stuck branch

The controller gains the production caller that recovery lacks today. For a Session of this monitor, legacy or job, that is reconciliation-blocked, it:

1. takes an independent observation of the branch from outside the runtime (ADR 0064, "Blocked Session recovery needs an independent receipt");
2. classifies it by ancestry, as the publisher's own verification does (`internal/publisher/verify.go:86-116`): the branch at the prepared commit means it was published; a descendant of it means it was published and then built on; the baseline means it wasn't published; anything else means the commit isn't on the branch, whether it never landed or landed and was overwritten (2.9), so the job is recorded as not on the branch and no thread gets a "fixed" reply;
3. records the result on the repair job and passes the receipt to `RecoverBlockedSession` (`acp_session_recovery.go:81`), which returns the Session and its claim to available (`:126-140`). A terminal Publication isn't rewritten: its states have no transitions out (`pkg/storage/v1/control_types.go:153-160`);
4. deletes the Session as 4.1 says.

When the forge can't be read, the branch stays Paused with cause `publication_unsettled` and the observation is retried on 6.2's schedule, at most three times; then, or when the observation can't be classified, for example because the publication's record is missing, the hold becomes Needs a person. Legacy Sessions that existing installations already have in this state are recovered the same way by the first job on their branch after the upgrade.

#### 4.4 What it keeps and amends

- **ADR 0063, "Preflight requires exact baseline": kept.** A job's claim starts at the observed head, and any movement after that still fails closed.
- **ADR 0064, "Verified baseline derives only from Publication receipt": kept.** A job Session's baseline advances only from its own publications' receipts, and recovery uses `RecoverBlockedSession`'s receipt as recorded.
- **ADR 0064, "Live RuntimeSession reuse requires an exact workspace identity match": kept.** Retries reuse the job's runtime only when the identity matches, as #1187 relies on.
- **ADR 0064, "Ambiguous publication blocks the Session" and "Blocked Session recovery needs an independent receipt": kept,** with a production caller for the recovery.
- **ADR 0067, "Branch claim reclamation is exact and idempotent" and "Branch claim reclamation deletes only the exact claim": kept.** Session claims are released only by deleting the Session, which is Session lifecycle code.
- **ADR 0067, "Deleted Session names are never reused": kept.** Job Session names are unique, and a deleted legacy name is never needed again by this controller (4.5 covers a rollback).
- **ADR 0064, "Fork repair session keys use repo:branch": superseded.** Sessions are keyed by job. Claim IDs already include the repository (`acp_publication.go:721`), so fork branches with common names don't collide.
- **ADR 0064, "Repair attempt bounds count durable attempts": amended** by 4.2 and 1.7.

Two other ways were rejected. Standalone repair Tasks with no Session would lose the failed attempt's working state on every validation retry, so each retry would pay to redo the fix. Keeping the per-branch Session and re-baselining it from an independent receipt whenever someone else pushes would amend "Verified baseline derives only from Publication receipt"; releasing only its claim would amend 0067's rule that Session claims are released only by Session lifecycle code.

#### 4.5 The flag, rollback and Tasks in flight

- **The flags.** Two controller flags cover every change section 4 makes to monitors that don't use `UntilMerged`, and each stays for one release after it turns on by default. 3.6 has a third, `--monitor-repair-written-follow-ups`, on by default from its first release, which stays for one release too. 2.2's change to settling needs none, since settling is opt-in.
  - `--monitor-repair-job-sessions` covers job Sessions, the claim checks and the dispatcher's wait (4.2), command identities (1.7) and serialized writes (2.1), except that writes stay serialized for a branch already moved to job Sessions, which no per-branch Session lease serializes any more. It ships off by default and turns on by default a release later, so a controller one release older already knows job Sessions. Turned off, a branch that still has its per-branch Session keeps using it, as today, a branch that has none yet gets one, as today, and commands keep today's identities; a branch already moved stays on job Sessions, since its per-branch Session is gone. Recovery of stuck Sessions (4.3) runs only with it on.
  - `--monitor-uncharged-lineage-failures`, on by default from the first release, covers typed lineage failures and their holds (4.2), with either setting of the first. With job Sessions off, a per-branch Session whose baseline is behind the head fails the repair before its prompt, uncharged and not retried on that head, and the head gets a Needs-a-person hold, `stale_branch_session`; with today's identities, a cause that clears on the same head waits for a new head.
  - `UntilMerged` needs both flags on. With either off, the monitor reports a condition and runs as `Bounded`.
- **Rollback.** A one-release rollback never strands a moved branch, because job Sessions shipped a release before they were on. A controller from before them can't recreate a deleted per-branch Session (ADR 0067), so its repair on a moved branch waits until the Task times out and then counts as a failed repair, bounded by its lifetime caps, with no model tokens spent.
- **Tasks in flight.** Repair Tasks created before the upgrade name the per-branch Session. Recovery of a repair Task compares the whole expected spec (`repositorymonitor_repair.go:1189`, `repositorymonitor_issue_actions.go:565-590`), so the new controller also accepts that earlier shape, by today's check, for a Task created before it first started, and lets it finish. The branch moves at its next job.

### 5. One memory per role

#### 5.1 Roles

An owned pull request has two roles. They stay apart so the reviewer judges the change independently of the work that produced it, and can run on a different model (#784):

- **Author:** the implementer's turn, when Orka opened the pull request, and every repair, conflict repair and validation retry.
- **Reviewer:** every review of a head.

#### 5.2 Memory is monitor records

Memory has two layers, both rendered from records the controller already writes:

1. **The decision list,** always on for owned pull requests (5.3): the findings ledger, thread mutation records, repair jobs, `repair_answers` events (2.4), dismissals and holds.
2. **Turn records,** opt-in (5.7): one record per earlier turn of the role in the ownership episode, rendered when a prompt is built.
   - Reviewer: from its review record, the verdict, the finding IDs and statuses, and the summary.
   - Author: from the repair job and its `repair_answers` event, each item's status, the changed paths, the validation outcome, the pushed commit, and the `notes`.

Nothing new is stored for a turn, so memory grows only with the records the monitor keeps anyway, plus one `repair_answers` event of at most 8 KiB per repair job. Raw agent output, tool output, CI text and file contents never enter a turn record. Agent-written fields, the summary and `notes`, are sanitized and cut to their bounds when rendered, and framed as untrusted. A security-sensitive review's summary isn't rendered.

Memory lives in monitor records rather than in Orka Sessions, as #1546 first proposed:

- Only the controller writes review records, repair jobs and `repair_answers` events. The API server and the validation tools that agents call write monitor events too, but only their own fixed types (for example `internal/api/github_monitor_pause.go:154`, `internal/tools/repository_validation_binding.go:107`), so no user or agent path can write one of the controller's types. Anyone who can create a Task can create or join a Session by naming it in `sessionRef` (`session_manager.go:68-92`, `:163-175`).
- A Session's name can't be used again once it is deleted (ADR 0067), while ownership episodes come and go.
- Offline consolidation reads Sessions (ADR 0051), and could carry a summary into memory proposals for the whole namespace. Nothing consolidates monitor records, and they go when the monitor does (`internal/store/sqlite/monitor_store.go:230-234`).

Continuing a role's Session as the Task's own Session is rejected for now too: the replayed bootstrap goes into every model call (`acp_dispatcher_session.go:496-531`) and holds only prompts and final results, the content an index line and a file give when the agent asks for them; appending raw results would replay planted instructions as the agent's own words (`acp_session.go:639-645`); for the author it carries publication lineage; and native continuation is Codex-only (`acp_dispatcher.go:1109`). A later record can add runtime continuation for the reviewer, the role without publication lineage, if the measures in section 8 show that index-and-file memory loses to it.

#### 5.3 What each prompt carries

In ADR 0078's `index` mode, every prompt on an owned pull request is a short brief plus an index, with detail in files; `full` mode carries the same parts inline (end of this section):

1. **The task,** and the head it is for.
2. **The delta since this role's last turn.**
   - Reviewer: the code delta since its last reviewed head (today's follow-up review, `repositorymonitor_inventory.go:735-748`), and the threads, comments and CI results that changed since that review. In `full` mode the prompt still carries the whole diff alongside the delta, as today.
   - Author: commits others pushed since its last push, as SHAs and changed paths only; findings opened, fixed or dismissed since its last turn; threads whose revision changed; the current introduced CI failures; and, after a `resume`, the hold's question and its answers (1.6).
3. **The decision list,** as index lines:
   - the findings ledger: ID, priority, category, blocking or follow-up, `path:line`, status, title, and the author's last answer to each;
   - thread answers: thread ID, status, and the revision answered;
   - repair outcomes: intent, head, and outcome (the pushed commit, a parsed validation failure, or a refusal reason);
   - holds: cause, question, and how the hold lifted.
4. **Turn records** (`Turns` mode only): one index line per earlier turn of this role in the episode, newest first, with each turn's record as a file.

What a write role gets, the question ADR 0078 §1 leaves to #1546: the author gets all four parts, with limits. It never gets the reviewer's turn records, commit messages, or the pull request's title, description or discussion, apart from the trusted threads its repair may answer and a note's answers (1.6). While `postSecuritySensitive` is false, security-sensitive findings never enter a write role's decision list; such a pull request waits for a person anyway (1.5). Decision lines written by another role or a person reach it as claims to verify, as findings do today.

The reviewer gets the decision list as ADR 0078 §3 already says. Thread answers, repair outcomes and decline reasons are claims by a role that reads untrusted input, so the reviewer re-verifies every open finding against the head, and a decline never changes a finding's status or whether it blocks.

In ADR 0078's `full` mode, today's prompt, the decision list is the same index lines inline, capped at 8 KiB with the number dropped named, and counted in the prompt's existing budget. Finding bodies stay where today's prompts carry them. Before it creates a Task, the controller writes a `task_inputs` monitor event whose metadata names the Task, with the charter commit (3.3) and a digest of the Task it is about to create. A retried `Create` writes a new one first, and the newest event for a Task name wins. Adopting a Task that already exists compares it with that digest instead of rebuilding its prompt from records that may have moved on, and never takes inputs from the Task's own metadata, so a Task created ahead of the monitor can't choose an older charter. For job Tasks, on any monitor with job Sessions on, the same check replaces the preamble-and-head check (ADR 0064, "Retried repair handoffs adopt the stored prompt"); the stored prompt, frozen evidence and all, is still what runs.

#### 5.4 Bounds

| What | Bound |
| --- | --- |
| A turn record | 8 KiB, with `notes` ≤ 1 KiB; cut at a line and marked |
| A `repair_answers` event | 8 KiB |
| Turns indexed per prompt | the newest 20 of the role in the episode; older ones counted, not listed |
| Decision list | in `index` mode, open findings within today's 64 KiB listing cap (`repositorymonitor_findings_ledger.go:382`), the newest 50 thread answers and the newest 20 repair outcomes, naming the number dropped; in `full` mode, 8 KiB |
| A note's answers | three comments of 2 KiB each (1.6) |
| Whole prompt | ADR 0078's budget |

Turn records need ADR 0078's `index` mode for that role, since they reach the agent as files, so validation rejects `Turns` for a role in `full` mode. That narrows 0078 §5, which calls all four combinations of context mode and memory valid. The author's memory follows the `repairer` context mode, the same key as memory's override. ADR 0078 allows `index` for write roles only after its repair slice ships and passes its evaluation, so the author's turn records wait for that. The decision list works in both modes.

#### 5.5 Lost, trimmed or stale memory

- **Turn records are lost or trimmed.** The next prompt has fewer index lines. The decision list and the delta come from other monitor records, so no decision is lost; the agent rereads what it needs.
- **The store is lost.** The decision list is rebuilt from what survives, and the first review is full (ADR 0064, "Unreadable findings records fall back to a full review"). Labelled pull requests are owned again through their labels, Orka's own once #1531 records them (1.2), and open holds are rebuilt from Orka's notes by the login-and-marker rule (1.5). A `stop` is stored only in the item, so like today it doesn't survive; a pause label does. Restored pull requests, owned ones with Orka's reviews or notes on the forge but no stored records, wait with cause `restored` and are admitted at most one per poll, so a rebuilt store doesn't start every review at once, the storm #1501 describes. Waiting for admission isn't a failure and never escalates.
- **An older turn names a file that is gone.** The current index is the only authority, and the prompt says so.

#### 5.6 Lifetime

A prompt renders turn records only from the current ownership episode, so a new episode starts with none. The records they come from go when the monitor is deleted.

#### 5.7 Fields

```yaml
spec:
  repair:
    ownership: UntilMerged   # Bounded | UntilMerged; default Bounded
    rateWindow: 24h          # UntilMerged only (6.3)
    maxTasksPerPR: 30        # UntilMerged only (2.7)
    settle: {}               # #1507; defaults apply under UntilMerged
  memory:
    mode: Fresh              # Fresh | Turns; default Fresh
    overrides:               # optional, by role: reviewer, repairer
      reviewer: Turns
```

- `Fresh` keeps today's prompts for pull requests Orka doesn't own, and adds the decision list for owned ones.
- `Turns` adds turn records, for owned pull requests only. The `repairer` key covers the whole author role, including an implementer's turn on an owned pull request; an `implementer` key is rejected, so the author role has one setting.

This answers ADR 0078's first two open questions: memory gets its own block beside `spec.context`, rather than the `spec.repair.memory: Fresh | Session` that 0078 §5 assumes, with the same per-role overrides, and the two are measured together. `Turns` becomes the default only through a later record, and only if it beats `Fresh` on the measures in section 8.

### 6. Failure handling

#### 6.1 Classify failures from typed evidence only

A failure counts as the change's own unless the controller holds typed evidence of one of these causes. The change's own failures count against the limits of 2.7 and lead towards a Needs-a-person hold. These causes make a Paused hold instead:

| Cause | Evidence | Scope |
| --- | --- | --- |
| Token budget | ADR 0079's `BudgetExhausted` or `BudgetUsageUnknown` queueing, or the monitor's `budget_exhausted` skip | Monitor-wide by its evidence |
| Forge rate limit or 5xx | The forge API error the controller received | Monitor-wide by its evidence |
| Repair or sync rate | The monitor's own counts (6.3, 2.8) | This pull request; lifts as the window moves |
| Restored after a store loss | 5.5 | This pull request; never escalates |
| Runtime capacity or loss | A Task that ended with `RuntimeLost`, or ended without reaching its prompt while waiting for capacity. Queueing reasons such as `AtCapacity` alone aren't evidence, since the dispatcher also uses it as a catch-all requeue reason. | Seen on one Task |
| Model provider | A new execution reason, `ProviderUnavailable`, for an upstream status of 429 or 5xx, a stalled stream or a transport failure | Seen on one Task |
| Validation can't run | An image pull or checkout failure in the validation Task (2.5) | Seen on one Task |
| Publication unsettled | `PublicationLineageConflict` while recovery runs (4.2, 4.3) | Seen on one Task |
| Branch claimed elsewhere | Another workload's claim on the branch, read before any Task (4.2) | This pull request |
| Validation interrupted | #1187's end of a repair whose validation a restart cut off (2.5) | This pull request; never escalates |

A cause seen on one Task belongs to this pull request until a breaker confirms it is shared (6.4). The provider's status needs typed evidence the runtime doesn't send today: the failed event has no status field (`internal/harness/v2/event_types.go:537-542`). A runtime that reports one adds a structured upstream status to its failed event and advertises it as a capability, so a controller and a runtime that don't both know the field keep today's untyped `PromptFailed`. With that status, a 401, 403 or 404, including the 403 for a request outside the runtime's profile, becomes `ProviderRejected`, and a 400, 413 or 422, such as a prompt that is too large, is the change's own failure. The controller sets these reasons only on Tasks that carry the monitor's labels; a label grants nothing but a more specific failure reason, and other Tasks keep `PromptFailed`.

A configuration error isn't Paused. An admission refusal for an Agent's configuration (#1479), a missing Secret or a missing Agent doesn't count against any limit: the monitor sets its condition at once, naming the error, and starts no owned work until the monitor or the object it names changes. `ProviderRejected` stops the monitor's owned work only once a breaker confirms it on more than one pull request, since one Task's prompt can provoke a 403; until then it counts as that pull request's failure. While the condition holds, the monitor probes again on 6.2's schedule. A Task stopped at its own token ceiling (ADR 0079's `TokenLimitExceeded`) counts as the change's own failure, since the work didn't fit.

Free text in a Task's message never classifies a failure. Without the typed status, the breaker still keeps one outage from leaving a note on every pull request.

#### 6.2 Backoff

Every Paused step uses the schedule #1552 uses for reviews (`repositorymonitor_review_backoff.go:66-87`): the next attempt follows the last by base·2^(n−1), capped, with up to 25% jitter seeded from the newest record's ID, so every poll computes the same time. The defaults are 1 minute and 1 hour. The attempt count is the run of Paused records on the head, ended by any other outcome. A Paused cause also lifts early when its evidence clears: ADR 0079's window moves on, capacity frees, the forge's rate limit resets, or a claim's recovery finishes. The 30-second workflow poll wakes held items (`repositorymonitor_automation.go:161-208`), so no timer is added.

#### 6.3 Budgets and the repair rate

- **Model tokens** belong to ADR 0079. When it queues a Task, or the monitor skips a scope with `budget_exhausted`, owned pull requests in that scope are Paused with cause `budget`. They don't count against the repair rate and never escalate; the monitor's `BudgetExhausted` condition tells the operator.
- **The repair rate.** Under `UntilMerged`, `maxRepairsPerPR` limits repairs within the trailing `rateWindow` (default 24h) instead of over the pull request's life, and `maxRepairsPerHead` keeps its meaning and its use in 2.7. Every attempt that reached the model counts against the rate, whatever ended it, a lost compare-and-swap and a `ClaimConflict` included, because the rate bounds spend. Attempts that ended before any model call with a typed cause don't count, nor do hold commands (1.7). The count still includes commands that ran out before a Task existed, so it can't be bypassed (ADR 0064, "Repair attempt bounds count durable attempts"); only the window and the exclusions change. Reaching the rate pauses the pull request until the oldest counted attempt leaves the window.
- **Convergence** comes from the limits in 2.7, not from a lifetime repair cap.

#### 6.4 When a hold lasts, and outages

- **A cause seen on one Task** is tried at most three times on one head, the first attempt included, while no breaker covers it; the next failure is a Needs-a-person hold. A failed recovery observation (4.3) follows the same rule.
- **Correlated failures trip a breaker.** Only failures shaped like infrastructure count: a Task that ended before or during its model call without a result, with a typed cause from 6.1 or none, a forge error, or a validation that couldn't run. A change's own outcomes never do: a validation that failed, a rejected patch, red CI, a declined finding or a `needs_human` answer. When owned pull requests on a monitor have such failures of the same step three times between them within ten minutes, from at least two pull requests, with the same typed cause or with none, the monitor opens a breaker for that step and cause, and the cause counts as shared. The pull requests waiting on it are Paused with the breaker's cause and post no notes. The monitor starts one probe attempt per backoff interval across all of them, taking the pull requests in turn so one bad change can't keep the breaker open, and it sets an `OwnedWorkPaused` condition naming the cause and how many pull requests wait. When a probe succeeds, the breaker closes and the waiting pull requests resume, spread by their jitter. Correlation isn't free text: it counts outcomes, not messages. A monitor with a single owned pull request can't correlate, so an outage there reaches a person after three attempts, erring towards asking. The monitor records each breaker's opening and closing as `breaker_opened` and `breaker_closed` monitor events with the step, the cause and the time, and an attempt is covered by a breaker when it failed with that step and cause while the breaker was open. A restarted controller rebuilds open breakers from those events and the last ten minutes of failure records, and picks the next probe as the waiting pull request whose last attempt is oldest. A breaker that has been open for 24 hours stops covering failures: its pull requests' failures count again and reach a person through their own limits, and the condition says so.
- **Causes monitor-wide by their evidence,** an exhausted budget or a forge rate limit, and the repair or sync rate, never escalate.
- **A failure specific to the pull request,** with no typed cause and no breaker open, counts, and becomes a Needs-a-person hold when its own limit runs out: #1552's `maxFailedAttempts` for reviews, ADR 0038's `maxValidationRetries` for validation, and the limits in 2.7 for repairs.

#### 6.5 No storms

Nothing in the loop creates a Task on every poll:

- a Paused step waits for its computed time, and an open breaker allows one probe per interval per monitor;
- the monitor creates no Task in a scope whose budget is exhausted (ADR 0079);
- each pull request runs one write at a time (2.1), and at most `maxTasksPerPR` Tasks in an ownership episode (2.7);
- the claim is checked before any Task is created, and a lineage failure isn't retried on the same head until its cause changes (4.2);
- restored pull requests are admitted one per poll (5.5).

Before a breaker opens, the first failures of an outage can start one Task per owned pull request. After it opens, the worst case is one probe per monitor per backoff interval, at most one an hour once the cap is reached.

### 7. Small pull requests for big issues

This is a later slice. It needs ownership (section 1), job Sessions (section 4) and the charter (3.3) first. It is opt-in with `spec.issues.stack`, which requires `UntilMerged`.

#### 7.1 The plan proposes layers

- The plan's result gains `layers`: an ordered list, bottom first, each with a title, a goal, acceptance criteria, allowed files and validation commands. Every layer must build and pass validation on its own: layer jobs pass ADR 0038's gate as repairs do, which extends 0038 to them (section 9). Only the top layer closes the issue.
- The planner estimates the change, and a change larger than one layer's budget must be split. The budget per layer is `stack.maxChangedFiles` (default the existing `maxChangedFiles`, 12) and `stack.maxChangedLines` (default 400), and a plan has at most `stack.maxLayers` (default 6) layers. A change that doesn't fit is a Needs-a-person hold on the issue that asks how to split it.
- A one-layer plan runs as today.

#### 7.2 Reviewing the plan

1. **Shape,** checked by the controller: the layer count, each layer's allowed files within the monitor's path policy, and each of the plan's acceptance criteria assigned to exactly one layer.
2. **Substance,** judged by the reviewer role in a read-only plan review Task against the issue and the charter: whether each layer can merge on its own, whether the order holds, and whether the layers cover the issue. Its findings follow 3.1. A blocking finding sends the plan back to the planner once; a second one is a Needs-a-person hold on the issue.
3. **Approval,** by a person. A plan with more than one layer waits until a person sends `implement` again, and the issue's status comment shows the layers meanwhile. A one-layer plan still starts its implementation by itself (`repositorymonitor_issue_actions.go:1368-1397`).

#### 7.3 Opening the layers

- Each layer is one implementation job, with its own publication Session (4.1) and its own branch, `<branchPrefix>-<issue>-<layer>-<hash>`. Layer 1 targets the base branch, and each later layer targets the branch of the layer below. Where the forge has native stacks, such as GitHub's stacked pull requests, the layers form one stack, which needs every layer in one repository.
- Layers open bottom-up, and at most `stack.maxOpenLayers` (default 2) are open at once. A layer starts once the layer below has a passed review, so no layer is built on one that is still changing for its findings. Where the forge has no native stacks, one layer is open at a time.
- Every layer is Orka-authored, so Orka owns it (1.2). The inventory adds the open pull requests that Orka's stored layer records name; a pull request someone else opens against a layer's branch isn't added, reviewed or repaired.
- A lower layer's description names the issue and its place in the stack; only the top layer closes the issue.

#### 7.4 Merging forward

- Each layer runs the loop of section 2 against the layer below. Its review covers its own diff. Its sync (2.8) brings in the layer below with the forge's update-branch call, which makes a merge commit, and a conflict with the layer below is a conflict repair (2.3). Orka never rebases or force-pushes a layer. Where the forge needs a stack rebased before it can merge it, that is the forge's own operation, run by whoever merges.
- Readiness is per layer, and Orka still never merges. The forge merges a stack from the bottom. When a layer merges, the forge retargets the layer above to the base branch, and after a squash merge GitHub also rebases the remaining layers itself. A rebased layer is a new head like any person's push (4.1), and keeps its review when its own diff is unchanged (3.2). Where the forge doesn't retarget, the monitor sets the next layer's base to the base branch.
- A Needs-a-person hold on a layer stops new layers above it. If a person closes a layer, the stack ends: Orka opens no more layers and asks on the issue what to do.
- Each layer has its own `maxTasksPerPR`. The stack counts once against `maxAttemptsPerIssue` and `maxActive`.

### 8. Measuring it

Each part claims a measured effect, reported before and after on the same fixed set of pull requests (#1555), with review quality held by #976's recall check:

| Part | Measure it moves | Source |
| --- | --- | --- |
| Ownership and holds (1) | **Restarts needed:** person actions that restart an owned pull request without answering an open question (`resume`, re-labels, review or fix commands), per merged pull request. Also holds by kind and cause, and findings dismissed. | Command events by source; hold records |
| Settle and one round (2.2, 2.4) | **Rounds per pull request:** reviewed heads and repair Tasks per merged pull request. Also tokens per merged pull request, and Orka pushes between two pauses in people's comments and pushes (target 1). | Review records, repair jobs, usage |
| Findings internal (2.6) | Comments and threads Orka posts per merged pull request | Mutation records |
| Check before pushing (2.5) | Red pushes: Orka commits whose CI failed, per pull request (target 0) | Repair jobs' pushed commits and CI results |
| Conflicts first, sync last (2.3, 2.8) | Restarts needed for conflicts; CI runs and syncs per merged pull request | Hold records, mutation records |
| Convergence (3) | **Rounds per pull request,** as above; rounds by progress outcome; blocking findings by priority and category; new findings per re-review, how many lie outside the pull request's own change, and how many sit on lines a repair wrote, blocking or not; findings whose priority and category disagree with the charter's definitions; follow-ups per merged pull request, and how many of their issues are later fixed | Review records and their ledgers; `review_round_progress` events; follow-up issues |
| Small pull requests (7) | Changed lines and rounds per layer; time from a plan's approval to its stack's merge; tokens per merged layer | Plans, layer pull requests, usage |
| Shared branches (4) | Lineage failures before and after the prompt, the tokens they used and the budget charged to them (target 0 for the last); branches recovered; cleanup records left by job Sessions | Repair jobs, execution and delivery reasons, usage |
| Memory (5) | **Tokens per merged pull request,** rounds per pull request, repeated findings (findings the ledger matches as repeats) | Usage by work ID and role (`usage.go:99-122`) joined with merged pull requests; review records |
| Failure handling (6) | Tasks per pull request per hour during an outage; failed Tasks with a typed Paused cause; notes posted during an outage (target 0 once a breaker is open); restarts needed | Usage records, hold records |

Tokens per merged pull request is the sum of input, cached and output tokens of every Task under the pull request's usage work ID, over merged pull requests. Today only issue implementation links a pull request to its merge outcome (`recordMonitorUsagePRLink`, `repositorymonitor_issue_actions.go:1893`, `repositorymonitor_usage.go:55-106`), so the measures slice links every owned pull request. `Turns` memory becomes a default only if it beats `Fresh` on tokens per merged pull request, rounds per pull request and repeated findings, as #1546 requires.

### 9. What this amends

| Decision | Scope | Becomes |
| --- | --- | --- |
| ADR 0064, "Automatic repair intent selection" | `UntilMerged` | Superseded by section 2: conflicts first, one round, sync last. |
| ADR 0064, "Only a fresh review of the head drives repair" | `UntilMerged` | Superseded for conflict repairs, which run before the head's review (2.3). |
| ADR 0064, "Branch updates count against repair budgets" | `UntilMerged` | Superseded: syncs don't count; they are bounded per head and per day instead (2.8). |
| ADR 0064, "Repair labels run a review-fix loop" | `UntilMerged` | Partly superseded: findings, threads and introduced CI failures share one round (2.4), and a bot's thread joins it only when the review rated it blocking (2.4). |
| ADR 0064, "Repair labels run a review-fix loop" | Both, with 3.6's flag | Amended: automatic repairs carry only blocking findings (3.6). |
| ADR 0064, "Automatic repair prefers CI the pull request broke" | `UntilMerged` | Partly superseded: CI and findings share one round. Inherited failures are still left alone, except for 2.8's sync-first case. |
| ADR 0064, "Repair attempt bounds count durable attempts" | Both | Amended: lineage failures before their prompt and hold commands don't count in either mode (4.2, 1.7). Under `UntilMerged` the count also runs over a window, without attempts that ended before any model call with a typed cause (6.3). |
| ADR 0064, "Each same-head repair attempt gets its own command identity" | Both | Amended: the identity hashes the ownership episode and a sequence of earlier commands instead of the counts, so it stays unique when counts go down or don't change; hold commands get identities of their own (1.7). |
| ADR 0064, "Review rounds count distinct accepted heads since a held pass" | `UntilMerged` | Amended: the count applies only when the operator sets `review.maxRounds`, which has no default; carried heads, including those Orka's syncs create, don't count, and the count starts again with each ownership episode. Rounds end when they stop reducing the blocking findings (3.5, 3.7). |
| ADR 0064, "Exceeding review rounds escalates to needs_human" | `UntilMerged` | Amended: it still escalates, with a question (1.5), and `resume` restarts automatic repair (1.6). A round that doesn't reduce the blocking findings, or that brings back a fixed one, escalates the same way (3.7). |
| ADR 0064, "Readiness refresh result feeds back into inventory selection" and "No work starts from a stale inventory" | `UntilMerged` | Amended for the sync step, which reads the pull request fresh and runs before the readiness reconcile (2.8). |
| ADR 0064, "Incremental reviews cover only the pull request's own files" | `UntilMerged` | Amended: a re-review also covers only the pull request's own lines (3.2), and the review after a conflict repair is full (2.3). |
| ADR 0064, "Incremental review coverage comes from the prompt's delta" | `UntilMerged` | Amended: coverage is the delta's lines that the pull request's own diff also changes (3.2). |
| ADR 0064, "Rebased or truncated deltas get a full review" | `UntilMerged` | Amended: a patch-equivalent head keeps its review (#1502), and the full review of a rewritten head keeps the ledger (3.2). |
| ADR 0064, "Findings ledger merge rules" | Both | Amended: dismissals apply in every mode, and a finding that repeats a dismissed one is dropped (1.6). Under `UntilMerged`, a full review shown the open findings may mark them fixed too (3.2). |
| ADR 0064, "Findings outside reviewed changes block only at P1 or above" | `UntilMerged` | Amended: a `security`, `fail_open` or `contract` finding blocks anywhere in the pull request's own diff (3.1). |
| ADR 0064, "Findings outside reviewed changes block only at P1 or above" | Both, with 3.6's flag | Extended: a finding on lines the monitor's own repair wrote blocks by its priority only at P1 or above too (3.6). |
| ADR 0064, "Inline comments only for findings first reported at this head" | `UntilMerged` | Amended: only a blocking finding that the repairer declined or a person must decide gets a thread, and Orka resolves the thread once the finding stops blocking (2.6). |
| ADR 0064, "One Orka review per head; verdict changes rewrite its summary" | `UntilMerged` | Superseded on owned pull requests: each reviewed head gets one summary comment, edited in place, instead of a GitHub review (2.6). |
| ADR 0064, "No replies without structured confirmation" | `UntilMerged` | Amended: a bot's thread the review didn't rate blocking gets at most one controller reply per reviewed head, only when the thread changed since Orka's last reply, saying so; the reply claims no fix and resolves nothing (2.6). |
| ADR 0064, "Policy commands exhausted before a Task count once" | Both | Amended: the later attempt's new identity comes from the sequence of 1.7. |
| ADR 0038, which covers only monitor repairs | Stacks | Extended: stack layer jobs pass the same gate before they are pushed (7.1). |
| ADR 0064, "Monitor write Tasks share one publish path policy" | `UntilMerged` | Amended: in a conflict repair, entries equal to the clean merge's skip the `AllowedPaths` check; the publisher's check against the merge covers them (2.3). |
| ADR 0064, "Follow-up reviews require a base that saw every change" and "Reviews whose Task is gone are not built on" | Both | Amended: a record with no Task, carried or derived, is checked through the record it came from (1.6, 3.2). |
| ADR 0064, "Pre-existing review Tasks are adopted only if byte-identical" | `UntilMerged` | Amended: the comparison is with the digest recorded before `Create`, not a rebuilt Task (5.3). |
| ADR 0064, "Retried repair handoffs adopt the stored prompt" | Both, with job Sessions on | Amended: a job Task is adopted only when it matches the digest recorded before its `Create` (4.2, 5.3). |
| ADR 0064, "Readiness is published only for reviewed pull requests" | Stacks | Amended: the layers that stored layer records name are in scope whatever their base branch, so they are reviewed, get readiness and aren't retired as on another base (7.3). |
| ADR 0063, "Prepared bundles carry full baseline history" | `UntilMerged` | Extended: a conflict repair's bundle carries `mergeSHA`'s history too (2.3). |
| ADR 0063, "Workspace/Publisher service boundary" | `UntilMerged` | Extended: preparing a conflict repair's workspace also returns the publisher's clean-room merge as a second artifact; the runtime still gets no Git history or forge credential (2.3). |
| ADR 0064, "Finding ledger fields are set only by Orka" | Blocking categories, a charter, or `UntilMerged` | Extended: `blocking` joins the fields only Orka sets (3.1). |
| ADR 0064, "Finding ledger fields are set only by Orka" | Both | Extended: `origin` joins the fields only Orka sets (3.6). |
| ADR 0064, "Reviewers cannot set Orka's ledger fields" | Both | Extended: ingest also clears `blocking`, `dismissed` and `origin` on reviewer findings (1.6, 3.1, 3.6). |
| ADR 0064, "Finding repeat matching rule" | Both | Extended: a dismissal's anchor (1.6) and a reopened finding's anchor (3.7) add nearness to it, and a finding that matches a fixed one, at any priority, takes no origin (3.6). |
| ADR 0064, "Thread-marking failures never block review ingestion" | `UntilMerged` | Amended: they still never block, but the final failure becomes a warning event and readiness text (2.6). |
| ADR 0064, "Fork repair session keys use repo:branch" | Both | Superseded: publication Sessions are keyed by job (4.4). |
| ADR 0038, feeding failures back | Both | Retries continue the job's own publication Session rather than a per-branch one (2.5). |
| ADR 0038, a validation Task that can't run | `UntilMerged` | Split by cause: an image pull or checkout failure is Paused, a rejected patch counts as the change's own, and a timeout or #1513's environment failure is a Needs-a-person hold (2.5). |

This record also answers ADR 0078's open questions 1 and 2 (5.7) and its §1 question about write roles (5.3), narrows its §1 and §8 for a note's answers (1.6) and its §5 statement about valid combinations (5.4). It doesn't amend 0078, which isn't accepted.

Unchanged and relied on: ADR 0063, "Preflight requires exact baseline", "Publish cancellation boundary", "Clean-room publication boundary" and "Clean-room rebase fails closed"; ADR 0067, "Branch claim reclamation is exact and idempotent", "Branch claim reclamation deletes only the exact claim" and "Deleted Session names are never reused"; and ADR 0064's "Verified baseline derives only from Publication receipt", "Live RuntimeSession reuse requires an exact workspace identity match", "Ambiguous publication blocks the Session", "Ambiguous publication keeps its branch claim", "Blocked Session recovery needs an independent receipt", "Recovery never reclaims a replaced owner", "update-branch 422 is permanent", "Same-head reviews can add but never fix findings", "Automatic repair authorization comes from the administrator", "requireGreenCI repairs fix CI before review", "Exhaustive review passes finish before repair moves the head", "Explicit stops survive retirement", "Stop carries across head changes; other outcomes wait", "Readiness is a commit status; GitHub owns approval and merge", "Review records carry a cumulative findings ledger", "Passed verdicts with blocking ledger findings become repairable", "Security-sensitive findings keep later reviews unpublished", "Reviews shown a sensitive finding stay unpublished", "Security-sensitive findings stay out of repair commits", "External threads are trust-gated per comment", "Passed verdicts require a complete change set" and "Passed verdicts without full context are downgraded". Validation output stays uncollected (ADR 0064, "Validation command output is never collected"; ADR 0038), except where an operator turns on #1516's opt-in output tail.

### 10. The forge boundary

The monitor has no forge interface today; its GitHub calls are spread through the controller, selected by `spec.provider: github` (`api/v1alpha1/repositorymonitor_types.go:16-20`) and authenticated with `forgeCredentialRef` (`:65-69`). The loop's new code calls the forge only through one interface, with GitHub as its only implementation:

| Operation | Used by |
| --- | --- |
| Read the login the credential acts as | 1.2, 1.5, 1.6 |
| Read a pull request: head, base, labels, draft, mergeability, author, whether it merged, requested reviewers, and its changed files with patches | 1.2, 2.2, 2.3, 2.8, 3.2, 3.4 |
| List pull requests by author and head branch prefix | 1.2 |
| Compare two commits: ahead and behind counts, the commits between them, changed paths and their patches, whether the list was truncated | 2.3, 2.8, 3.2, 3.5 |
| Read a branch head, a file at a commit, and whether a path exists in a commit's tree | 1.5, 3.3, 4.3 |
| List checks and statuses on a commit | 2.2, 2.4, 2.8 |
| Read the base branch's rules: required up-to-date branches, merge queue | 2.8 |
| Update a branch from its base, compare-and-swap on the head | 2.8 |
| Open, list, reply to and resolve review threads | 1.6, 2.4, 2.6 |
| List, post and edit pull request comments, and list reviews and review comments with their authors and times | 1.5, 1.6, 2.2, 2.6 |
| Read a label's actor and an account's permission | 1.2, 1.6 |
| Set a commit status | 1.8 |
| Create an issue, and list issues by author and marker | 3.4 |
| Open a pull request on a given base, link pull requests into a stack, and change a pull request's base | 7.3, 7.4 |

Hold causes, decision lines and turn records use forge-neutral names, and nothing forge-specific enters a Task spec, a Session or the storage contract. Moving today's GitHub paths behind the same interface is left to the slices that touch them.

## Alternatives considered

- **Keep lifetime budgets and add a "retry everything" command.** A person would still have to restart work after every infrastructure failure, which is the problem.
- **Keep role memory in Orka Sessions.** Rejected in 5.2: any Task can join a named Session, deleted names can't be reused, and consolidation reads Sessions. Continuing them as the Task's own Session is rejected there too.
- **Standalone repair Tasks with no publication Session.** Rejected in 4.4: retries would lose the failed attempt's working state.
- **Keep the per-branch publication Session**, re-baselined from a receipt or with only its claim released. Rejected in 4.4: each amends a recorded rule to keep a Session that carries nothing a repair needs.
- **Hold for a person whenever someone else pushed.** A person pushing to their own pull request is the normal case; every collaborative pull request would stop.
- **Store holds as new item fields.** A new mandatory field bumps the storage contract for every backend. Policy commands and work actions already carry holds, and the derivation already reads them.
- **Make the sync a readiness gate ("up to date with the base").** That is a new hard-coded gate. Accepting the sync command before readiness is published gets the same order from the existing work-action rule.
- **Hold readiness while the base is red.** That is a gate too. A failing base defers the sync and is reported on the monitor (2.8).
- **Merge in the runtime.** The runtime has no Git history and no forge credential, by the clean-room boundary (ADR 0063, "Workspace/Publisher service boundary"), so merging there would put both in the Pod where the agent reads untrusted content. The publisher merges instead, and the runtime only lays the result over its checkout (2.3). Either way the base's changes pass through the delta, so a base change to a control path or a protected name sends the conflict to a person.
- **Capture the delta against the clean merge instead of the head.** The base's changes would never pass through the delta, so 2.3's holds for control paths and protected names would go, but the runtime, ADR 0038's validator and the publisher would all have to build the same merge. It is left to a later record, which section 8's count of those holds can justify.
- **Resolve conflicts by rebasing.** It rewrites the pull request's history, needs a backup branch and a resolution per commit. A merge commit keeps the old head as a parent. `UntilMerged` doesn't accept the rebase strategy.
- **Let a reply lift a hold.** A pull request comment has no reply-to link, so any later comment would count, including ones about something else. `resume` is explicit and already authorized; comments in the window still carry the answer (1.6).
- **Own every reviewed pull request.** Too wide: syncs and conflict repairs would land on contributors' branches without anyone asking. Ownership needs a label from a permitted account, or Orka's authorship.

- **Only move the blocking priority.** At P1, a fail-open or contract finding the reviewer rated P2 never blocks; at P2, every edge case and maintainability note does, and the loop doesn't converge (#1473). A category that blocks at any priority makes the first block without making the second block (3.1).
- **Require both a high enough priority and a blocking category.** It would let a P2 contract finding through, and drop a P1 the reviewer filed under the wrong category. Either reason is enough to block (3.1).
- **Keep the blocking bar only in the monitor.** The people who own the code decide what blocks it, through a reviewed change to their repository. The monitor's `blockingPriority` stays the default (3.3).
- **File one issue per follow-up, or file them when the review passes.** One issue per merged pull request keeps the noise to one item, which a stack plan can split (section 7), and filing at merge skips follow-ups that a later push fixed (3.4).
- **Implement follow-ups automatically.** Each follow-up pull request could file follow-ups of its own, a chain nobody chose. A person picks the ones worth doing (3.4).
- **Split a big issue into separate issues instead of a stack.** Each child issue would merge on its own, so a later piece couldn't build on an earlier one before that merged. A stack lets each layer build on the one below while each stays small (section 7). The decompose action still drafts child issues for work that really is independent.
- **Rebase a stack's layers onto the layer below.** It rewrites branches a person may push to. Layers merge forward instead, and the forge's own rebase is the only rewrite (7.4).

## Consequences

- A labelled pull request ends merged, or in a hold that asks one question, without anyone restarting the monitor, once ADR 0038's gate and the typed failure evidence exist. The exceptions are deliberate: an unpublished security finding asks no public question, and a red base is reported on the monitor rather than on each pull request.
- A person can answer every question without pushing: `resume` with a comment, or `dismiss` for a finding.
- On every monitor, repairs keep working after a person pushes, a stuck branch is recovered, and a publication lineage failure before the prompt costs no budget and isn't repeated on the same head.
- Each owned pull request gets one more CI run against the current base before it merges, and up to 4 syncs a day. Where the base neither requires up-to-date branches nor uses a merge queue, an earlier success can let the forge merge it first (2.8).
- The repair rate allows more repairs over a pull request's life than today's cap. ADR 0079's budgets bound total spend; the progress rule (3.7), `maxRepairsPerHead`, the red-CI limit and `maxTasksPerPR` bound how long a pull request can go round before a person is asked.
- Rounds end on lack of progress, not on a count: a pull request whose repairs keep closing blocking findings keeps going, and one whose repair trades a finding for another at the same priority, changes nothing, or undoes an earlier fix reaches a person after that round.
- On every monitor, a repair can't block its own pull request with a P2 or P3 outside the blocking categories in the lines it wrote; such findings stay open as follow-ups.
- An owned pull request carries one Orka comment per reviewed head, plus a thread only where a person must answer, instead of a GitHub review per head and a thread per finding.
- New surfaces to maintain:
  - fields: `repair.ownership`, `repair.rateWindow`, `repair.maxTasksPerPR` and `spec.memory`, plus `UntilMerged` defaults for `repair.settle`;
  - the `dismiss` command, and dismissals applied from command records;
  - the `resolve_conflicts` intent, `workspace.mergeSHA`, the publisher's clean-room merge and the runtime's `supportsWorkspaceMerge`, the check against the merge, and the publisher's two-parent publication behind its advertised operations;
  - the execution reasons `ProviderUnavailable`, `ProviderRejected` and `PublicationLineageConflict`, and the runtime's structured upstream status behind its capability;
  - job publication Sessions, claim checks before Task creation and during workspace preparation, production recovery of stuck Sessions, and the `--monitor-repair-job-sessions` flag;
  - the finding `category`, `spec.review.blockingCategories` and the ledger's `blocking` field, `spec.review.charter` and the built-in charter, and `spec.review.followUps` with follow-up issues;
  - repair heads, the ledger's `origin` field and the `--monitor-repair-written-follow-ups` flag; the progress rule, its holds, and the `review_round_progress` event and metric; the summary comment per reviewed head; and settling on people's comments and requested reviewers;
  - later, layered plans, plan review, the stack-aware inventory and `spec.issues.stack`;
  - the result fields `addressedFindings`, `notes` and `question`, read from a schema-versioned result, and `repair_answers`, `task_inputs`, `breaker_opened`, `breaker_closed` and `sync_deferred` events;
  - hold commands, notes, the breaker and its `OwnedWorkPaused` condition;
  - the forge interface for the loop's calls.
- Where the forge refuses Orka's credential, Orka still can't resolve threads; it now says so instead of only recording it.
- An owned pull request can merge with known follow-ups. With follow-up issues on, each merged pull request leaves at most one issue listing them; otherwise only its last review or summary comment does.
- What blocks a change is written down once per repository, and every blocking finding blocks for a named reason: its priority or its category.
- Later, a big issue arrives as a stack of pull requests of at most about 400 changed lines each, at the cost of one plan approval by a person.

## Impact on existing installations

- **Every monitor (section 4).** Repairs and issue implementation stop continuing the per-branch publication Session. Each job publishes through its own Session, starting at the head the monitor observed, and the monitor checks the branch's claim before it creates the job's first Task. The first job on a branch deletes the branch's per-branch Session, recovering it first when it is blocked, which existing installations can already have after a delivery conflict or an unknown outcome. Repairs after a person's push then publish instead of failing before their prompt, and a lineage failure before the prompt no longer uses the budget or repeats on the same head. Write commands for one pull request wait for each other (2.1). `Bounded` monitors post no notes; their holds show in readiness and monitor events. Policy commands get identities of a new form (1.7). Two flags turn this off (4.5): `--monitor-repair-job-sessions`, which ships off by default and turns on a release later, for job Sessions, claim checks, identities and serialized writes, except on branches already moved, and `--monitor-uncharged-lineage-failures` for the accounting of lineage failures. 4.5 also says what a rollback costs. The decisions this keeps and amends are in 4.4 and section 9.
- **Every monitor (3.6).** A finding on lines the monitor's own repairs wrote blocks by its priority only at P1 or above, and automatic repairs carry only blocking findings. On a monitor whose blocking priority is P2 or P3, a P2 or P3 finding a repair introduced stops blocking; it stays open, and a person's `fix` command still carries it. On any monitor, an automatic repair stops fixing findings that don't block. `--monitor-repair-written-follow-ups`, on by default, turns both off on monitors that don't use `UntilMerged`.
- **Settling** (opt-in through `spec.repair.settle`, #1566): a head also waits for a quiet period without a person's comment, and for requested reviewers within `reviewerGrace`, on every monitor that settles (2.2). `maxWait` still bounds the wait.
- **Everything else is opt-in.** `spec.repair.ownership` defaults to `Bounded` and `spec.memory.mode` to `Fresh`. `UntilMerged` changes only owned pull requests (1.2) and is rejected unless repair is enabled, ADR 0038's validation is configured, the update strategy isn't `rebase` and the monitor has one way in (1.1).
- **Defaults that change under `UntilMerged`:** `repair.settle` applies with #1507's defaults, rounds end when they stop reducing the blocking findings while `review.maxRounds` keeps no default (3.7), `maxRepairsPerPR` counts over a 24-hour `rateWindow`, `maxTasksPerPR` is 30, and syncs move from first to last, at most 4 a day.
- **Reviews under `UntilMerged`:** without a charter path, the built-in charter applies, so security, fail-open and contract findings block at any priority. Follow-ups get no automatic repair. Each reviewed head gets one summary comment, edited in place, instead of a GitHub review, and a finding gets an inline thread only when the repairer declined it or a person must decide (2.6). A bot's thread starts a repair only when the review rated it blocking; otherwise it gets a reply that lists it as a follow-up. A re-review's change leaves out lines merged in from the base, `carryForward` defaults to `patchEquivalent`, and a full review keeps the ledger. A monitor that sets `blockingPriority: P2` still blocks on every P2 under `UntilMerged`; 3.1's convergence needs P1 with the blocking categories.
- **Thread replies:** under `UntilMerged`, a declined thread gets its reply without a push (2.4), while `repair.externalComments.replyOnFix` is documented as replying after a verified repair commit (`api/v1alpha1/repositorymonitor_types.go:631-634`); its documentation changes with it.
- **Blocking categories and the review charter** are opt-in on every monitor (`spec.review.blockingCategories`, #1567, and `spec.review.charter.path`). Without either, a `Bounded` monitor keeps today's priority-only rule. With categories, `blockingPriority` no longer describes everything that blocks, and its documentation says so.
- **Follow-up issues** are off by default (`spec.review.followUps.issues: Off`). Turning them on needs a credential that may create issues.
- **Stacks** are off by default and need `UntilMerged` (section 7).
- **Commands.** `dismiss` is a new API and CLI command with a permission of its own (1.6), on any monitor and refused for security-sensitive findings; it changes nothing until someone sends it.
- **Forge access.** An owned pull request adds reads: the compare API, check runs on the base, and the base branch's rules. Where the credential can't read the rules, the monitor syncs only when GitHub reports the pull request `behind`, and says so in its condition. Notes are pull request comments, which the existing review replies already need permission for.
- **Storage:** no `ContractRevision` change. Holds are policy commands and work actions with new string values; `ownership_started`, `repair_answers`, `task_inputs`, `breaker_opened`, `breaker_closed`, `sync_deferred` and `review_round_progress` are monitor events, and typed review causes and monitor Task UIDs ride in metadata; dismissals are processed commands; summary comments are mutation records; `category`, `blocking` and `origin` are values in the ledger's JSON. The charter is a file in the repository, not a stored object.
- **Runtimes:** conflict repair needs a runtime that advertises `supportsWorkspaceMerge`; without one, a conflict is a Needs-a-person hold, much as today's "require human resolution". `ProviderUnavailable` and `ProviderRejected` need a runtime that reports a structured upstream status and advertises it, and the controller sets them only on Tasks that carry the monitor's labels. Execution reasons are a pattern-checked string, not an enum (`api/v1alpha1/task_runtime_types.go:97-100`). Turn records reach the agent through ADR 0078's context bundle, behind its `supportsAgentContext` capability.
- **Publisher:** conflict repair also needs a publisher that advertises the clean-room merge and the two-parent publication, and checks the result against the merge.
- **Upgrade order:** apply the CRD before the controller, as for any new field. The dispatcher refuses a `workspace.mergeSHA` it can't honor, failing the Task before its prompt, one release before the monitor creates conflict repairs.
- **Charges already made:** failures charged before the upgrade stay charged, since free text never classifies a failure. On a `Bounded` monitor, a pull request that has used its lifetime `maxRepairsPerPR` stays without automatic repair, as today; moving the monitor to `UntilMerged`, where the count covers a window, gives it repairs again.
- **Rollback:** an older controller ignores the new fields and behaves as `Bounded`. It reads an open hold as a failed repair on its head and counts hold commands against its lifetime caps; within those caps it may still repair a held head, as after any failed repair today. A controller from before job Sessions, two releases back, can't serve a branch moved to them (4.5). Rolled back by one release, its dispatcher still refuses a `workspace.mergeSHA`, so a conflict repair never runs as an ordinary one. Notes already posted stay. It ignores the new result fields, since monitor results are decoded without rejecting unknown fields, and a finding a ledger records as `dismissed` reads to it as not open, but it matches repeats only against open findings, so a dismissed finding raised again is open under it. It ignores `category` and the ledger's `blocking` field and blocks by priority alone, so a finding that blocked only by its category stops blocking under it. It ignores `origin`, so a finding that was a follow-up only because a repair wrote its line blocks again under it. It publishes a GitHub review and threads for owned pull requests, as for any other; summary comments already posted stay. It can't match policy commands in the new identity form, so it may start one more attempt on a head, within its caps.

## Known limitations and open questions

These are known gaps in this record, left for the slices or a later record to settle:

- **Adopting a Task found on `AlreadyExists`** (4.2, 5.3). The recorded digest must cover the Task's labels, annotations and controller reference as well as its spec, as today's check does (`repositorymonitor_issue_actions.go:565-590`). A Task in ADR 0078's `index` mode follows 0078 §2 instead, which never adopts one, so such an attempt starts again under a new identity.
- **Where a dismissal is stored** (1.6). Command events have no field for a finding ID (`pkg/storage/v1/monitor_types.go:383-411`). The slice carries it in an existing field, such as the command's work-action metadata, without a storage contract change, and says how each ledger build finds dismissals.
- **Where an ownership episode ends** (1.2, 1.7). Only `ownership_started` is recorded, so a label removed and re-added between two polls looks like one episode. The slice should also record `ownership_ended`, and start a new episode when a label's added time is later than the current episode's start.
- **Answering "Is finding `<id>` valid?" with no** (1.5, 1.6). Only `dismiss` says no, and it needs its own permission. A comment followed by `resume` reruns repairs that can't close a finding a same-head review won't fix. The note for this cause should say that a maintainer with the dismissals permission can dismiss it, and `resume` without a new answer shouldn't rerun repairs.
- **A security-sensitive status without that verdict** (1.5). A review that marks a sensitive finding fixed keeps `securityStatus: security_sensitive` with a passed verdict (`repositorymonitor_review_ingest.go:240-242`). The hold should follow the verdict and open sensitive findings, and the status should only keep publication private.
- **Text the repairer writes for the public** (1.5, 2.3 step 7, 2.4). Note questions, decline reasons and the conflict summary rely on the reviewer's security classification. Before these channels ship, repair results need a security flag of their own that suppresses their text, and `<reason>` needs the same bound as `question`.
- **Entries a workspace can't hold** (2.3 step 1). A base change that adds a submodule or an unsafe symlink should hold the conflict before any model call, as control paths do, instead of failing in preparation or at the publisher's check.
- **CI that never completes** (1.4, 1.8). Waiting for CI isn't a hold, so a pull request whose check never finishes waits without a question. A later revision should hold after a set time, naming the pending check.
- **Stricter result parsing on every monitor** (2.4). Only owned pull requests read answers from a single schema-versioned object. The one-round slice should apply it to every monitor behind its flag.
- **Stacks the forge only retargets** (7.4). Where the forge retargets the next layer after a lower one merges but doesn't rebase it, the layer's diff includes merged code until a sync. The stack slice should sync first after a retarget, so the head is carried forward (3.2).
- **Records that grow** (4.1, 5.2, 5.3). `task_inputs` and `repair_answers` events, like the job Sessions' cleanup records, stay until the monitor is deleted. Section 8 should count them, and they need a retention rule.
- **A repair still running after a person's push** (2.9). It keeps validating, then ends in a certain `BranchMoved`. It should be cancelled before the publication boundary once the head moves.
- **Follow-up issue labels** (3.4). Validation checks only this monitor's labels, so another monitor's implement label on the same repository would still start work.
- **Merging before the sync** (2.8). Without required up-to-date branches or a merge queue, an earlier success, or one the `stop` and `resume` handlers publish, lets the forge merge before Orka's sync; only the forge can enforce the order.
- **The rollback promise** (4.5) holds only if `--monitor-repair-job-sessions` wasn't turned on before its default changed.
- **Repair heads need the store** (3.5, 3.6). The chain of repair jobs is lost with the store, so after a store loss no head is a repair head until the next repair: findings block by the pull request's bar, and no round is compared.
- **Repair heads the controller can't place** (3.6). When a repair head's delta is truncated or unavailable, or a file's patch is left out, findings there get no origin and meet the pull request's bar, so on a monitor that blocks at P2 such a head can still start a round of P2 blockers.
- **A trusted account that keeps commenting** (2.2) keeps a head from going quiet until `maxWait`.
- **Bot threads before #1505** (2.4). Until a review can name a bot's thread in `alreadyRaised`, no bot's thread enters an owned pull request's repair; each gets 2.6's reply instead.

Open questions for the review of this record:

- Should `Bounded` monitors get `security`, `fail_open` and `contract` as default blocking categories, or keep #1567's empty default?
- Should a follow-up issue ever start Orka's implementation by itself?
- Should every multi-layer plan wait for a person, or may a reviewed plan within the layer budget start by itself?
- Should a later record capture a conflict repair's delta against the clean merge, so base changes to control paths no longer hold conflicts (2.3)?
- Should the progress rule (3.7) also end the rounds on `Bounded` monitors with repair labels, where today only budgets and an optional `maxRounds` do?

## Slices

Each slice maps to an issue. "New issue needed" marks work no open issue covers. Three apply to every monitor: #1567 is opt-in, and the shared-branch slice and #1652 ship behind their flags. #1543 and #1167 keep their own scope. The rest ship behind `UntilMerged`, `spec.repair.settle`, `spec.memory`, `spec.review.charter`, `spec.review.followUps` or `spec.issues.stack`.

- [ ] Blocking categories, on any monitor: a `category` on each finding and `spec.review.blockingCategories`, whose findings block at any priority: #1567
- [ ] Shared branches, for every monitor: job publication Sessions for repairs and issue implementation; deleting legacy per-branch Sessions; claim checks before Task creation and, for recorded monitor Tasks, in workspace preparation, with monitor Tasks waiting for their record; production recovery of stuck Sessions, classified by ancestry; command identities keyed by episode and sequence, and hold commands with identities of their own; `PublicationLineageConflict` before the prompt, uncharged and not retried on the same head, and `ClaimConflict` after it; the flags: new issue needed. Write commands serialized per pull request: #1184
- [ ] ADR 0038 for monitor repairs, which `UntilMerged` requires: #1167 (#1187), with retries continuing the job's Session and `repair_validation_unavailable` split by cause; retry Tasks recorded on their repair job; validation output as evidence: #1516, #1518; environment failures: #1513
- [ ] The runtime's structured upstream status and its capability, with `ProviderUnavailable` and `ProviderRejected` on monitor Tasks; typed causes on rejected reviews: new issue needed (#1453 only logs the cause; #1454 covers Codex retries). Configuration refusals that don't count: #1479, with its fix in #1481
- [ ] `repair.ownership`, ownership start and end, holds as policy records, notes, answers, `resume` restarting the counts, `rateWindow`, `maxTasksPerPR`, the breaker and `OwnedWorkPaused`: #1544. Notes ship with or after the breaker and the typed provider status (6.1), so an outage on a monitor with two or more owned pull requests posts none.
- [ ] The `dismiss` command through the API and CLI with its own permission, dismissals applied at their anchors, and a derived review record after each: new issue needed
- [ ] Readiness descriptions for steps and holds: #1543
- [ ] Settle, with review on a quiet head and repair on a settled one: #1507, merged in #1566; waiting for people's comments and requested reviewers: #1654
- [ ] One round: #1507 for the prompt; `addressedFindings`, `notes`, `question` and `repair_answers` from a schema-versioned result, and replies to declined threads without a push: new issue needed. Bots' threads in a repair only when the review rated them blocking, after #1505: #1654
- [ ] Lines a repair wrote, on every monitor behind `--monitor-repair-written-follow-ups`: repair heads, `origin`, the P1 rule for them, the repair head's two questions, and automatic repairs with blocking findings only: #1652
- [ ] Rounds that end on lack of progress: the measure, its three holds, `review_round_progress` and its metric, and no `maxRounds` default under `UntilMerged`: #1653
- [ ] Findings internal: one summary comment per reviewed head, inline threads only where a person must answer, and the follow-up reply on bots' threads: #1654
- [ ] Convergence: the ledger's `blocking` field, the built-in and repository charters, the pull request's own lines as a re-review's change, and the ledger kept across rewrites: new issue needed. Carrying a review forward, `patchEquivalent` by default under `UntilMerged` and covering merges: #1502. Delta-first re-reviews: ADR 0078's review slice, which closes #1503. Other reviewers' threads as review input: #1505
- [ ] Follow-up issues on merge: new issue needed
- [ ] Conflicts first: `resolve_conflicts`, the full review after it and the summary comment: #1467, which proposed a rebase with a backup branch that 2.3's merge commit replaces; `workspace.mergeSHA`, the publisher's clean-room merge, `supportsWorkspaceMerge`, the dispatcher's refusal a release earlier, the check against the merge and the publisher's two-parent publication: new issue needed
- [ ] Close the loop, with visible resolution failures: #1490
- [ ] Sync last, the sync cap, the merge-queue skip and the deferred sync on a failing base: #1545; carrying the review forward over a sync: #1502
- [ ] After a store loss: recording Orka's pull requests again on a command, with the login, prefix and shared-prefix checks, #1531; rebuilding holds from notes and admitting restored pull requests one per poll, #1544
- [ ] The decision list in owned-pull-request prompts: #1546
- [ ] Turn records and `spec.memory`: #1546, after ADR 0078's review slice (#1503) and, for the author, its repair slice
- [ ] The forge interface for the loop's calls: new issue needed
- [ ] Later: a retention horizon for deleted Session names, which would amend ADR 0067 "Deleted Session names are never reused": new issue needed
- [ ] Measures, with every owned pull request linked to its merge outcome: new issue needed
- [ ] Later: stacks of small pull requests for big issues, with layered plans, plan review and approval, the stack-aware inventory and merging forward (section 7): new issue needed

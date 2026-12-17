# RepositoryMonitor review replay

Measure review prompt changes on first reviews, follow-ups and local Git history. Run the commands below from the repository root with Python 3.11 or later and the repository Go toolchain. Go test overlays exercise the controller's prompt builder, the model evaluation grader and RepositoryMonitor reconciliation. The commands run without a model, GitHub credentials or a cluster. Only the cycle overlay creates Tasks, using a fake Kubernetes client.

## Build and check fixtures

```sh
replay=test/modeleval/review_replay
work=$(mktemp -d)
python3 -m unittest discover -s "$replay"
python3 "$replay/renderer.py" "$work/bin"
python3 "$replay/pairs.py" first "$work/first" --binary "$work/bin/render"
python3 "$replay/pairs.py" controls "$work/controls" --binary "$work/bin/render"
```

The first set uses the 12 public PR review evaluation cases. Each baseline must match the existing evaluation bridge byte for byte. The 14 controls include prior findings, same-head review, an untrusted thread, a caller affected by a sentinel change, incomplete evidence, priority thresholds and validation policy. The controls assume a reviewer with no tool access. They cannot establish how the model uses a real validation image.

Arm A is the rendered prompt. Arm B preserves the full diff, compactly serializes JSON and shortens the instruction prefix. It keeps the blocking threshold, validation rule, output contract and follow-up instructions. No projected text should be stored in a Task. Adoption and changed-line attribution depend on the original prompt.

Each output directory contains numbered prompt files and a `manifest.json`. The manifest records content hashes and three trials with seed 20261216. The case order is shuffled per trial and each case alternates between AB and BA. At base `bafa22ec0ca75b9afb1c9997083afcd4b3b6d708` the manifest SHA-256 digests are

| Suite | SHA-256 |
| --- | --- |
| first | `e2b85f59a3893142b4b15245cbe30b98c7ca2e35818d5fedb3ca8b59c106919a` |
| controls | `d36c436bcead63832b216dcd125561c6031cd377901ea5a47e77e02a0c87e70e` |

A changed digest means the inputs or schedule changed. Pin both arms again before comparing new results. Keep prompts and raw outputs in a private directory outside the checkout.

## Grade paired results

Use the same model, effort, runtime and tool policy within each comparison. Check the prompt hash before each run. Write one JSON object per scheduled arm to a JSONL file. Use the zero-based `pair` index into `manifest.json` and its `case`, `trial` and `order` fields. The case ID comes from `suite[case].id`. Keep failed attempts in the data. Include all attempts in the usage for that arm. If a result cannot be reconciled, set `reconciled` to false.

This example illustrates the input format. A null answer will fail the review schema check.

```json
{"id":"timeout-seconds-unit","pair":0,"case":4,"trial":1,"arm":"A","model":"example","effortRequested":"default","state":"completed","answer":"null","elapsedMs":1200,"usage":{"input_tokens":900,"cache_read_input_tokens":500,"cache_creation_input_tokens":100,"output_tokens":80}}
```

Use a string containing the model's exact review JSON as `answer`. The four usage counters must be disjoint. If a provider reports inclusive input, subtract any separately reported cache reads and writes from that input first. If cache creation is included in input and cannot be separated, set the top-level `cacheWriteReported` to false. Include reasoning in output once. Use null for an unknown value. A zero is an observed count.

```sh
python3 "$replay/score.py" first "$work/first.jsonl" --trials 3 \
  --binary "$work/bin/render" --grader "$work/bin/grade" --out "$work/graded.jsonl"
```

Choose `--trials 1` for a predefined one-trial run and replace `first` with `controls` for the synthetic cases. Unscheduled, duplicate and mixed-model rows are rejected. Entirely missing pairs stay in the denominator. Missing counts and unreconciled records suppress savings. The scorer reports strict grades separately from raw verdicts, decisions based on the ledger, and decisions after the missing-context gate. Review extra findings manually. An extra finding can be valid.

Intervals resample fixture IDs with all their trials together, using 10,000 draws with seed 42. The family sensitivity analysis groups first reviews by Go package and omits intervals for fewer than three families. These small benchmark intervals describe resampling of the fixtures. They do not address production case mix, billing, or downstream repair costs.

## Measure a review and repair cycle

`cycle_score.py` scores controller decisions, delivery receipts, independent checks and fresh-thread usage. It runs offline. Keep the raw prompts, answers, patches and provider logs out of the input. Use a separate plan for each model, resolved effort and runtime configuration. Freeze the plan before starting, then run all arms of each case and trial in alternating order.

```json
{
  "model": "example",
  "effort": "low",
  "arms": ["A", "B"],
  "cases": [
    {"id": "queue", "trial": 1, "head": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "truth": "defect"}
  ]
}
```

Write one JSON line per scheduled `id`, `trial`, and `arm`, including `model`, `effort`, and an ordered `stages` array. Use a fresh thread for each stage attempt. Record retries in the same array. Use `review` on the initial head, `repair` on the reviewed head and `re_review` on each newly delivered head. A failed attempt can retry the same role and head. A failure with evidence of delivery or an accepted review is ambiguous and cannot count as a success.

Each stage includes `role`, `head`, `state` (`completed` or `failed`), `elapsedMs`, `toolCalls`, `complete` and `usage`. Set `complete` only when independent end-of-turn evidence confirms coverage of every request, including failed attempts. Count individual tool calls separately from inference requests. The usage array holds ordered CLI updates like this one.

```json
{
  "last": {"inputTokens": 100, "cachedInputTokens": 70, "outputTokens": 20, "reasoningOutputTokens": 5, "totalTokens": 120},
  "total": {"inputTokens": 100, "cachedInputTokens": 70, "outputTokens": 20, "reasoningOutputTokens": 5, "totalTokens": 120}
}
```

The scorer reconciles each request with the running thread total and ignores duplicate notifications. An equally sized request that advances the cumulative counters counts again. Cache reads are a subset of input, and reasoning is a subset of output. Gaps, resets and prior context invalidate the trace. For missing usage, provide only the verified prefix (possibly empty) and set `complete` to false.

For completed reviews, take `recordHead`, `verdict`, `blocking` (count of open blockers) and `repairable` from Orka's accepted record. Check the finding against the fixture independently before setting `matched`. For a repair, take `deliveredHead` from the verified delivery receipt. Use the following success criteria.

| Truth | Evidence required |
| --- | --- |
| `clean` | The unchanged head passes with zero blockers and no repair. Nonblocking suggestions are allowed. |
| `human` | The reviewer identifies the decision needed (`matched`), and Orka records `needs_changes` with blockers or `needs_human`. Repair stays disabled for that head. |
| `defect` | A matching, repairable blocker leads to a distinct head and an accepted passing re-review. Confirm closure of the earlier findings in the ledger (`priorResolved`). Supply `checks` on the final review with its `head` and independent booleans `visible`, `frozen`, and `hidden` for the submitted tests, the original tests preserved outside the agent workspace and the withheld regression suite. |

```sh
python3 "$replay/cycle_score.py" "$work/plan.json" "$work/attempts.jsonl"
```

The report separates results by arm, truth and stage. Each arm's `perCorrect` divides all observed usage, including failures and retries, by successful cases. It reports requests, attempts, failed attempts, tool calls, fresh input, cached input, output and total tokens. `tokensPerCorrect` is the same token ratio. Missing runs, incomplete accounting or zero successes leave these ratios unset for the affected group.

The first planned arm is the `baseline`. Each other arm is paired with it by case ID and trial. In `paired`, `delta` is the candidate total minus the baseline total over all scheduled cases. A negative request count means fewer model requests. Check `outcomes` even when overall accuracy is unchanged. `bothCorrect` includes successful retries, `gained` means only the candidate succeeded, `lost` means only the baseline succeeded and `neitherCorrect` means both failed. `deltaByOutcome` shows which groups contributed to the total. These groups depend on the results and cannot substitute for the full comparison.

A missing run prevents pairing. A pair with incomplete usage still contributes to outcomes. Either condition withholds both deltas for the affected group. Compare overall ratios only when `comparable` is true, and inspect correctness and escalation counts before interpreting savings. Counts alone do not establish billing cost.

### Count usage from superseded reviews

If two Tasks ran for one review, include both attempts in `stages`, in launch order. Keep the normal outcome evidence on the Task Orka accepted. Give each attempt a distinct opaque `task` ID within the run. Use a new ID for a recreated Task, even if its name stayed the same.

Use `--launches` to check this against an independent list of Tasks. Build the list from the controller's launch records and Task identities, then check for recorded reviews after the cycle settles. Never derive the list from the usage rows being checked.

```sh
python3 "$replay/cycle_score.py" "$work/plan.json" "$work/attempts.jsonl" \
  --launches "$work/launches.jsonl"
```

Supply one JSON line per observed run with `id`, `trial`, `arm` and a `launches` array. Every launch specifies `task`, `role` and `head`. For each reviewer, set `recorded` to whether Orka stored a review. Include failures and repairs in the same order. Missing, repeated or mismatched entries stop the comparison. The report includes `launchesChecked` when this check runs. A scheduled run missing from both files remains missing.

For a completed reviewer whose answer was discarded, set `supersededBy` on its launch to the ID of the next recorded reviewer. Keep all its superseded attempts together immediately before it. Both launches need the same review role and head. For both launches, use Task inputs and independently captured responses to supply two lowercase SHA-256 digests with the `sha256:` prefix.

* `inputDigest` covers the same comparison, full rendered prompt, checkout and resolved model settings. A mismatch stops the comparison.
* `decisionDigest` covers the normalized decision including verdict, repairability, findings and closure evidence. A disagreement prevents credit for an otherwise correct run (`conflicting_reviews`).

Count only an unrecorded review with a direct recorded replacement this way. A second accepted review, a repair, a failed attempt or a chain of replacements cannot be discarded. All observed calls, tools and tokens still count. The `observed` totals and per-stage totals include `supersededAttempts`, `supersededRequests` and `supersededTokens` for these reviews. Missing usage still blocks cost comparisons. These subtotals measure observed work. They do not predict the cost or outcome of rerunning a different scheduler.

## Replay scheduling and delivery

### Check scheduling in CI

Run `make repository-monitor-eval` from the repository root. The Repository Monitor Smoke workflow runs the same target on matching pull requests and pushes to main. You can also start it manually. It uses Go, Git and Python 3.11 or later. Once the Go dependencies are available, the eval needs only loopback networking. It requires no provider credentials, Docker or Kubernetes cluster.

This target makes zero model requests. Scripted answers keep the agent's decisions fixed while the controller handles the same changes in different orders. For example, once a passing review is accepted, a late delivery notification must not start another review of the same change. The Task counts measure scheduling. They cannot predict how often a model will miss a defect, make tool calls or repair a change correctly.

For a prompt or model evaluation, run a separate paired experiment. Use the same cases, checkout access and verification for each arm. Retain all attempts, run the hidden tests on the delivered commits and [score the complete cycles](#measure-a-review-and-repair-cycle) before comparing requests or tokens. A model can spend fewer input tokens on the first review and still need another repair.

The target runs the Python checks and focused controller regressions, then replays 19 scripted paths with the original prompts. Each path has an uninterrupted control, a failed write of the queued review, a lost acknowledgement after a committed write and a failed write during result ingestion. Eight paths also interrupt repair queueing, identity recording, push recording, delivery and follow-up queueing.

At each applicable stage, three more cases interrupt attribution before the write, lose its acknowledgement after the write or interrupt the launch receipt. Each interruption restarts the controller with the same SQLite store and fake Kubernetes objects. The Task controller also saves its regular usage snapshot. A Task can have a row without a link to the PR, so the eval checks both.

A base merge can keep a previous review when the pull request has no changes of its own. The retry tests interrupt both Task receipts and inventory writes. A retry must recover any full review that already started, even if the forge now confirms the merge. Validation still runs when required. Carrying a review without validation must produce no new Task or launch receipt.

One controller regression interrupts the queued item write twice with a change of base commit, source branch, source repository or author between writes. The old run must reject the changed comparison. A later run must start one review of the new comparison and recover it without another launch.

The controller tests also replay a contributor push followed by an older PR response while the review is pending, running or already complete. They check both scheduled and workflow polls, including the branch lookup and the later poll on the current commit. Ten timestamp-only polls must produce no extra item writes or skip events. A title change must still be recorded. The omitted-PR cases remove a PR from the full inventory during a review. Only an eligible, open PR with the same branch and commits can keep its queued review. They cover closed, retargeted, excluded and protected PRs and failed lookups. These tests are separate from the cycle counts below.

A stop command must survive cancellation of an automatic reviewer. The controller tests exercise an unchanged head and a new commit, a failed item write, an empty or stale Task cache and a late result after resume. The cancelled job must leave no review failure or retry delay. An explicit stop must cancel a newly created reviewer even before it appears in the cache. Validation cleanup must still finish. After a resume, one fresh reviewer must start on the current head. These checks also run separately from the cycle counts.

Of 46 overlapping cycles, 19 poll three times while each Task is active and queue a workflow poll at delivery. In eight more, the PR shows the new commit while the repair Task is still pending. The controller accepts an incremental review, restarts and only then receives the delivery confirmation. The review ID, verdict and commit must survive. A partial fix still needs its second repair and one review of each new commit.

In the remaining 19 overlaps, CI turns red while each review is pending. A person requests another review. The controller records the blocked request and its reason without attaching a Task to that request. The original review must remain queued. After a restart and a green check, the next scheduled or workflow poll must keep the original Task. This applies to the initial review and every follow-up, including both follow-ups after a partial fix.

Another 19 cycles omit the PR from the full listing during each review and follow-up, verify one detail read, then restart the controller and list the PR again. The 26 delayed-head cases exercise PR visibility. Eight poll after a successful push, eight poll in the same reconciliation that accepts delivery, and two replay the original commit after two repairs. Those two cover both the period before the final review and the stable state after it passes.

The other eight cases add a contributor commit after the first repair. The PR still reports the pre-repair head while the branch points at the new contributor commit. Both scheduled and workflow polls must wait. When the PR catches up, the stored push receipt must still identify the repair commit and the reviewer must see the contributor commit and the combined diff. A partial fix must still trigger the second repair. Each stale poll checks the branch once. The fake forge rejects unnecessary branch reads on ordinary paths.

The fake client records every accepted Task separately from the controller's counters. The eval checks the agent, Task name and commit against each consumed answer. It matches each accepted UID to a single usage row with the expected name, namespace, monitor, repository, PR and role. On steady and overlapping paths, it checks that the monitor records each repair once. It verifies the original review record, the blocking findings, the repair job, the push receipt and the head of the next review. A partial repair must leave the original finding open through another repair. Three more inventory polls must complete without replacing the final review or launching work.

The final JSON line reports the scheduling counts below. It also reports six [repair evidence comparisons](#check-what-reaches-the-repairer) and nine inspections at the evidence limit. Those runs are counted separately.

| Cycles | Write faults | Overlaps | Omissions | Delayed heads | Initial reviews | Repairs | Follow-up reviews | Total Tasks | Attributed Tasks | Post-completion polls |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 312 | 202 | 46 | 19 | 26 | 312 | 229 | 229 | 770 | 770 | 936 |

The target fails on a missed injection, extra or missing Task, incorrect attribution, incorrect decision, delivery mismatch or late launch. Each failure identifies the fixture, expected outcome and fault. These are scheduling checks with scripted answers. Use the separate cycle scorer for provider requests, token consumption and model quality.

### Count repeat reviews after a repair

Use `incidence.py` to check how often a review finishes before Orka records a successful repair and how often the next review repeats that comparison. The reader runs offline and prints aggregate JSON. Use a trusted, authorized, standalone SQLite backup with complete records for the observation period. Keep it local. Never point this at a live database or copy the main file away from an active journal. The reader opens the snapshot read-only and rejects journal sidecars.

Set the UTC cutoff to the last time you know the snapshot covers. Pick the follow-up interval before comparing versions. This example allows 15 minutes after each repair. Substitute the actual cutoff and file.

```sh
python3 -B test/modeleval/review_replay/incidence.py "$SNAPSHOT" \
  --observed-through 2026-01-01T00:00:00Z --followup-seconds 900
```

Report all three counts together. An absent category has zero observations.

1. `successfulAutomaticFixes` counts successful controller-initiated fix jobs. Each job appears once in `deliveries`. This includes invalid receipts, reused destination commits, incomplete observation windows, other triggers and uncertain ordering. Keep these categories visible.
2. `deliveries.accepted_early` counts jobs whose pushed commit had a new automatic review accepted before the delivery event. The reader checks the launch, run, stored verdict and ingestion event. `acceptanceToCompletion` groups the time from acceptance to job completion. `no_early_review_observed` can include gaps in retained history.
3. `nextReview.same_comparison` counts early acceptances followed by a distinct automatic review selected after completion and accepted within the window. Both selections must identify the same base, head, branches, source repository and author via the comparison digest. Recorded validation must also match. Only the first later launch counts. A contributor push, an explicit request or another repair can change what happens next. Older snapshots without comparison evidence can show `same_head_only`.

Show the fraction of automatic fixes with early acceptance and the fraction of early acceptances with matching repeats. Leave a fraction undefined if its denominator is zero. `repeatVerdicts` separates changed verdicts from agreements. `repeatUsage.linked` counts matching Task and work records. It does not establish provider usage or cost.

Use separate snapshots for each controller version and policy. The records cannot establish that policy, freshness requirements and authorization were unchanged, or that a second reviewer would miss or find the same defects. Treat repeats as candidates for investigation. Use [paired cycles](#measure-a-review-and-repair-cycle) to measure cost per correct outcome.

### Replay a single prompt variant

Run the offline controller smoke test with scripted agents. It creates temporary Git histories, serves PRs on loopback and reconciles a RepositoryMonitor against the test SQLite store. It exercises the production review parser, repair decision, branch and SHA checks, and incremental review of a new commit. A test helper supplies the delivery receipt. Nothing is pushed.

```sh
replay=test/modeleval/review_replay
python3 -B "$replay/cycle.py"
python3 -B "$replay/cycle.py" --arm P
python3 -B "$replay/cycle.py" --arm S
```

Each synthetic change has a clean counterpart. Defects require review, repair and re-review. Conflicting requirements require a blocking decision without automatic repair. Clean revisions should pass on the first review. The original arm passes the Task prompt through unchanged. P defines when a finding is repairable. S adds review and repair guidance about evidence, reads, edits and testing. The variants project only the worker's copy. The controller keeps the original prompt and its evidence. Check which details are visible in the prompt. In particular, the PR body is available to the test forge but the review prompt can omit it. The inclusive-stay fixture puts its ordered-input guarantee in that body. Treat findings about reversed spans as a contract-visibility diagnostic.

Two controls probe the risk of skipping evidence.

- The ticket store has identical PR titles and patches against two different bases. Only one unchanged caller depends on insertion order. Require evidence that the reviewer inspected the affected caller before crediting a correct guess. Compare the diff independently of commit IDs.
- The partial stay fix corrects conflict detection while leaving clipping broken. The scripted agent keeps the same blocking finding open, accepts a second repair, and closes it only on the third distinct head. When substituting a scripted partial fix for a real repair, report the remaining stages separately from fully live cycles.

The scripted answers check controller behavior. They cannot measure model quality, usage or actual publication. To replay independently collected answers, call `cycle.replay(binary, case, clean, arm, run)`. The callback receives `role, head, prompt, files` for each scheduled Task. It returns the raw review JSON string for a review, a map of changed filenames to complete contents for a repair, or `None` for a failed attempt. Bind answers to the exact role, commit and prompt digest. The resulting sequence contains head SHAs, prompt digests and controller receipts. A live runner must independently check findings, verify the delivered workspace, record usage and account for unsuccessful runs before scoring.

To check the trusted fixture sources, first make the pinned image in `cycle_checks.py` available locally. The command uses a disposable container with networking disabled and no host mounts.

```sh
python3 -B "$replay/cycle_checks.py"
```

The broken revisions should pass visible tests and fail withheld checks. The partial revision should retain one failure. Rerunning both suites with the contributor's extra Go file must preserve that failure on the partial repair and pass on the completed repair. Clean revisions should pass both suites. Keep withheld files out of the workspace and agent inputs. Evaluate actual repairs in isolation against the submitted tests, the frozen original tests and the withheld tests in three separate packages. A new test can legitimately share a name with a withheld test.

## Check what reaches the repairer

Run `python3 -B test/modeleval/review_replay/evidence.py` from the repository root. Six pairs cover two finding orders, short and long reports about twelve fees, and a separate set of twelve independent product rules. The fee script changes only functions with visible titles. The policy script needs the complete explanation because the exact contract appears in its final sentence. The initial review supplies the findings. Neither the hidden tests nor the reference fixes enter the checkout.

The original arm passes through Orka's repair input. The experimental arm changes only the simulated worker's copy when Orka clips the evidence. It verifies that the accepted review reproduces the original input, applies the controller's sanitizer to the complete text and groups identical fields once. A JSON header holds the summary and shared fields. Each remaining finding occupies one tab-separated row under named columns. Cells retain JSON escapes for embedded tabs, line breaks and quotes. A separate decoder checks every value against the source findings, accepted IDs, review ID and commit, including the original order and the complete bodies. The stored review and Task stay unchanged.

| Report | Usable targets on first repair with the original input | Usable targets with the table experiment | Original Tasks | Experimental Tasks |
| --- | ---: | ---: | ---: | ---: |
| Short fees | 12 | 12 | 3 | 3 |
| Long fees | 9 | 12 | 5 | 3 |
| Independent rules | 10 | 12 | 5 | 3 |

These are scripted outcomes with the controller at `75330b6b9`. Both orders produced the same counts. The original long input hid the highest priority rule when it came last. Short inputs stayed byte-identical at every stage. After each simulated repair the controller must accept a new commit, associate each previous finding with the correct status and reach a passing review. Run `cycle_checks.py` as described above to test both partial revisions and the complete repairs independently.

The experiment leaves the original prompt untouched if redaction changes the source, fields differ in shape, IDs are missing or repeated, or the complete table would exceed 8,192 Unicode code points. An unchanged fallback can still contain clipped evidence. The limit checks in `make repository-monitor-eval` stop before repair and report these cases separately. They exercise a late correction, Unicode and escaped text, exactly 8,192 and 8,193 code points, redaction, a long summary, a long finding and a 45-finding ledger in both orders. Shortening every body to 240 code points can drop a decisive correction even when the title remains visible.

For a live comparison, pass the same accepted review to both arms and supply a fresh worker for each subsequent stage. Verify the actual delivered changes against visible, frozen and withheld tests. Count every retry and record an unresolved outcome even if no further Task is scheduled. Exclude the seeded initial answer from model usage. Scripted Task counts alone cannot establish model performance or production savings.

## Replay historical prompt sizes

Use a full clone with the revisions from `testdata/heads.txt` already present. Each row contains a public PR number and the pinned head SHA, in descending PR order. The manifest contains 300 public Orka PR tips through PR 1837. Branches can be rewritten or removed. The replay fails on missing Git objects and never fetches them implicitly.

```sh
python3 "$replay/history.py" "$replay/testdata/heads.txt" \
  bafa22ec0ca75b9afb1c9997083afcd4b3b6d708 --binary "$work/bin/render" \
  --rows "$work/history.json"
```

The default output measures bytes. Add `--o200k` for input-token estimates with the optional `tiktoken` package (tested with 0.12.0). Its first use can download the public `o200k_base` vocabulary. Tokenization runs locally. The estimates exclude runtime instructions, tools, model output and cache pricing.

The script compares each eligible tip with its first parent above the pinned upstream, or the first unmerged first-parent commit with `--first-to-last`. It uses Git diffs and synthetic PR metadata. Actual pushes, forge truncation, prior discussions, findings and deployment settings can differ. Merge, stack and base-drift groups can overlap. All eligible no-ops and full fallback reviews remain in the aggregate.

With the pinned inputs, 209 tips have a comparison. Of those, 131 render an incremental prompt and 78 fall back to a full prompt. The aggregate is 36,655,171 bytes and 10,902,399 estimated input tokens. Compact JSON plus a shorter prefix saves 201,238 tokens (1.85%). Strict references alone save 8,084 tokens (0.074%) and change nine prompts. These are offline measurements of the rendered text.

The separate reference experiment in `project.py` replaces only identical full and incremental patches at the same path. It refuses missing or ambiguous evidence and checks byte-exact restoration before counting a size reduction. The JSON compaction and instruction changes are measured separately. The no-HTML-escaping result is a sensitivity check only.

### Compare diff layouts

With `--o200k`, compare `o200k.framed` to `o200k.compact`. Both use the original review instructions. The `framedVsCompact` counts include unchanged prompts. On the pinned first-parent comparisons, 188 inputs shrink and 21 stay the same. The totals are 10,175,406 and 10,746,514 estimated input tokens respectively, a 5.31% reduction. Different tokenizers and future inputs can increase the count.

`diff_view.py` tests a worker-only representation. Each block can keep compact JSON or use a header and one JSON record per file. A numeric patch length counts UTF-8 bytes immediately after the record. Only complete hunks can move out of the JSON string. Omitted, redacted, incomplete and ambiguous patches keep their JSON representation. The experiment preserves escaping for HTML-sensitive characters, checks the block size in bytes and requires exact reconstruction of the original prompt. If the prompt cannot be verified it is left untouched. Production Tasks and controller parsing are unchanged.

A reversible layout can still confuse a reviewer. Test near-identical files with just one defect and require a finding at the correct path and line. A correct final edit does not excuse a false accusation against a clean file. Measure the entire review, repair and follow-up, including any extra reads, before drawing conclusions about inference cost.

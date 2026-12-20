# ACP control-store measurements

For the optional reuse mode, see [reusing a Lease between batches](#reusing-a-lease-between-batches).
The initial results below measure batching with immediate release.

At the default [four dispatch workers](../../internal/controller/acp_dispatcher.go),
the [prompt benchmark](../../internal/store/kube/controller_epoch_bench_test.go)
went from 9.13 to 44.4 successful mutations per second. Mutation p95
fell from 624 ms to 133 ms. The [turn benchmark](../../internal/store/kube/session_turn_bench_test.go)
went from 0.84 to 3.15 completed turns per second on existing
sessions. These local measurements cover the storage portion of an ACP turn.
They exclude inference, pod startup, network calls to a real runtime, Git
and publication.

The worker counts are concurrent callers of the storage methods. The
[dispatcher setting](../../cmd/main.go) accepts 1 to 1,000 in this checkout.
[Task reconciliation](../../internal/controller/task_controller.go) has
its own limit of 64. Both default to four. These experiments leave both
settings unchanged. Cluster capacity also depends on runtime slots, pod
startup, workspace I/O and model throughput.

## What to optimize

1. Protect correctness first. Count failed or incomplete operations,
   conflicts on the wrong record, duplicate submissions, stale commits,
   takeover time and how long a hold takes to stop writers.
2. For users, measure p95 and p99 queue-to-submission and time to terminal
   projection. In the fixture the nearest equivalents are time to Running
   and time through projection activation. A full turn includes the
   session lease, two persisted transcript entries and the outbox.
3. For capacity, count successful starts and turns per second. Separate
   fence requests from record requests, count namespace scans and measure
   time spent waiting for a first record request. A fast failed operation
   must never improve the success rate.

## Prompt startup

Each short run requests 256 independent starts across the indicated number of
workers, or 1,792 mutations. Rates count completed mutations. Latency is
per successful mutation. The original run exhausted the local 30-second
wait budget at 256 workers. That row is a partial result.

| Workers | Original /s | Candidate /s | Original p95 | Candidate p50 | Candidate p95 | Candidate p99 | Candidate API calls per mutation |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 4 | 9.13 | 44.4 | 624 ms | 100 ms | 133 ms | 143 ms | 2.93 |
| 64 | 8.61 | 691 | 11.78 s | 98 ms | 144 ms | 175 ms | 1.79 |
| 256 | 8.60 incomplete | 1,907 | 26.53 s | 127 ms | 231 ms | 253 ms | 1.74 |

At 256 workers, 106 original operations failed and later steps on those
attempts were skipped. Only 1,050 of 1,792 mutations completed. All
candidate runs completed every step. No run in this comparison reported a
remote Lease contention error. The baseline failures were local queue
timeouts. The original successful runs averaged 6.71 API calls, including
four fence calls per mutation. The candidate averaged 1, 0.0625 and 0.0156 fence calls
per mutation at 4, 64 and 256 workers. Task namespace lists fell from 512
per complete run to zero. The number of prompt lists for 1,536 state
transitions fell from 1,536 to 384, 24 and 24 respectively.

| Workers | Candidate starts/s | Candidate start p95 | Candidate with 5 ms extra per HTTP request, mutations/s | Record-only reference, mutations/s |
| ---: | ---: | ---: | ---: | ---: |
| 4 | 6.35 | 661 ms | 40.2 | 703 |
| 64 | 98.7 | 688 ms | 514 | 796 |
| 256 | 273 | 937 ms | 905 | 592 on two complete runs |

One 256-worker reference run lost a connection on an owner GET. It
completed 1,785 of 1,792 mutations. This diagnostic preceded the handoff window. It
removed remote fencing and gave each worker an independent store. It has a different read pattern
and cannot establish a safe upper bound.

At 256 workers each worker starts just one prompt in this comparison.
Load on the host changed substantially during these experiments. The
candidate at 256 workers ranged from 1,832 to 1,938 mutations/s
without injected latency. Use request counts and correctness tests for
regression checks. Retest on dedicated hardware with the expected task mix before setting
production concurrency.

### Longer runs

The same binary ran 2,048 starts per sample with no added delay. Each
of three envtest processes ran both worker counts. The 64-worker
case ran first. Each worker started 32 prompts at 64 workers or eight
prompts at 256. All 86,016 mutations succeeded across the six samples.
These figures provide a better estimate of throughput across repeated
waves. They leave long-term growth and real task mix unmeasured.

| Workers | Mutations/s | Range, mutations/s | Mutation p95 | Starts/s | Start p95 | API calls per mutation |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 64 | 518 | 517–606 | 235 ms | 74.0 | 1.04 s | 1.79 |
| 256 | 945 | 844–1,039 | 597 ms | 135.0 | 2.39 s | 1.74 |

### Different arrival times

A paired repeat varied how callers arrived at the store. A stable hash
of Task name, attempt number and step selected 0 to 20 ms of work before
each mutation. At four workers the three-run median fell from 43.6 to
31.3 mutations/s and mutation p95 rose from 132 to 206 ms. Mean group
size fell from 4 to 2.45. The mutation timer excludes the simulated work.
Throughput includes it. All starts completed. Adding a deliberate pause
to gather peers helped in some tests but lost 26% of throughput in one
test with a faster API server. The candidate retains no such pause.

### API server sensitivity

Before adding the handoff window, the median of the first three runs'
mean prompt list times at four workers was 68 ms. The corresponding
reference was 1.5 ms with the fence in memory. On an isolated API server
with `--watch-cache=false`, the same fenced implementation measured
20 ms per list and 124 mutations/s with
the same 2.93 requests per mutation. This is consistent with a cost for
fresh reads between writes to different resources. It does not isolate
every source of delay. Leave production cache settings unchanged. This
flag affects the whole API server and the experiment did not measure
effects on other tenants.

A separate instrumented run read the disposable API server's
`apiserver_watch_cache_read_wait_seconds` counters around each timed
workload. With four workers, each of three samples had 384 prompt lists
and 384 recorded waits. Median summed cache wait was 30.08 seconds in
40.27 seconds of wall time. Each list averaged 79.6 ms, including 78.3 ms
of cache wait. These grouped prompt lists did not overlap. Concurrent
reads in a complete turn can overlap, so their aggregate wait cannot be
used as a fraction of elapsed time.

### A single-name lookup experiment

A test-only variant kept the live Lease and read a PromptAttempt by its
deterministic name in one watched namespace, checking the exact ID and
hash label. With a second object under a different name, the list found
the conflict and the named read missed it. The [admission experiment](acp-control-storage.md)
therefore tested a stronger precondition. It required each object's name
to be `prompt-attempt-` plus its hash label, with an audit of prior records.
This is not enabled in the candidate.

On a new API server with the test policy, eight iterations per sample
and three samples per setting, the four-worker median was 905 mutations/s
at 6.91 ms p95 and 9.86 ms p99. At 64 workers it was 1,725/s at 88 ms p95.
At 256 it was 1,649/s at 328 ms p95. At four workers, each of the 2,048
prompt starts per sample used an average of 3.57 API calls per mutation,
above the grouped list's 2.93. The direct reads eliminated prompt list
waits despite the extra requests. In the existing-session fixture the
median at four workers was 18.44 storage turns/s, 285 ms p95 over 32
turns per sample. At 64 workers the median was 96.88 turns/s and p95
was 790 ms over 512 turns per sample. All 129,024 prompt mutations and
1,632 storage turns completed. These are local experiments with four Go
processors and a separate control-plane setup. They do not predict deployed speeds.

All twelve same-version takeover and hold trials with the admission
fixture passed under the race detector. All 408 previous writer instances
were refused. The slowest takeover was 8.21 seconds. The slowest hold was
1.74 seconds. A production transition would still need mixed-version and
failure testing.

## Session turns

The active-session fixture prepares the Task and session before timing.
The new-session fixture includes creation of the Kubernetes session
control. Both prepare the provider's session record outside the timer.
The simulated successful path goes from Queued through Running and
Settling to Succeeded. After timing, the benchmark checks lease release,
exactly two transcript entries and an active outbox projection.

| Existing sessions | Original turns/s | Candidate turns/s | Original p95 | Candidate p95 | Candidate p95 to Running | API requests per turn, before → after |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 0.54 | 0.87 | 1.84 s | 1.15 s | 740 ms | 96 → 89.00 |
| 4 | 0.84 | 3.15 | 4.75 s | 1.27 s | 761 ms | 96 → 47.75 |
| 64 | 0.81 | 35.44 | 78.81 s | 1.76 s | 1.10 s | 96 → 31.22 |
| 256 | — | 52.98 | — | 4.80 s | 2.37 s | 30.48 |

| New sessions | Candidate turns/s | Session control creation p95 | Turn p95 | API requests per turn |
| ---: | ---: | ---: | ---: | ---: |
| 4 | 2.47 | 22 ms | 1.62 s | 56.75 |
| 64 | 31.85 | 173 ms | 1.99 s | 36.28 |
| 256 | 45.92 | 993 ms | 5.50 s | 35.50 |

These figures use Kubernetes 1.37.0 envtest and etcd on an Apple M5, one
watched namespace, an unthrottled client and for session turns the storage
test client backed by SQLite. Figures are medians of three one-iteration
runs per scenario, including the per-run percentiles, except where noted.
At one and four turns the p95 is the slowest turn in that wave. Baseline
numbers come from corresponding runs against `fbae3fb82` with the same
state sequence. The session fixture reproduces the original dispatcher's
extra read before a transition on the baseline. The prompt-only fixture
passes the previous version directly on both builds. There is no original
256-session result. Use these figures for local comparison only.

## What changed

The unit here is one completed Orka operation. A prompt start creates
an attempt and advances it through six states to Running. This is seven
mutations. A mutation can involve several HTTP requests, writes to multiple
Kubernetes objects and waits for ownership.

* The controller still acquires the Kubernetes mutation Lease with a live
  read of the controller epoch and a resource-version check. Independent
  records with the same normalized epoch and holder can share that
  acquisition. A repeated key, a different fence or reaching 256 keys
  starts another group. Once the acquisition finishes, membership closes.
  Up to 32 operations run at once. The last participant releases the
  token by default. A group never waits to fill.
* With reuse off, under continuous load, after 800 ms of back-to-back work the next
  batch waits until 120 ms have elapsed since release before requesting
  the Lease again. Natural gaps count toward this time. Callers
  still validate the live fence after waiting. Exclusive operations and
  recovery never initiate a pause, though they can queue behind a
  batch already waiting locally. This gives a competing controller a
  chance to acquire the Lease without bounding takeover latency.
* The 30-second local wait limit remains. Every batch has a 20-second work
  deadline, including a single writer. Cancellation stops admission, and a live
  follower can retry if the leader was canceled. The deadline bounds
  cooperative work. An HTTP timeout cannot revoke a request already
  accepted by the server.
* If the acquisition response is lost, the batch fails without starting
  its writes. The store checks the live Lease and removes only the token
  it attempted to acquire. If the read fails or sees the original version,
  the store retains each unresolved acquisition until the Lease changes
  or the token expires. At 256 unresolved attempts it returns contention
  instead of issuing more writes. Shutdown checks outstanding attempts
  and reports an error if it cannot confirm release before its deadline.
* A named Task lookup still verifies the UID, owner state and deletion
  markers before and after creation. Callers with only a UID retain the
  namespace scan. The Task name stays out of stored records and digests.
  An existing attempt is loaded and checked on a create collision.
* The dispatcher can derive the operation digest and expected version
  from one fenced read. Other stores keep the original two-step path.
  Participating records share live label queries in chunks of at most
  64 IDs. Results are filtered by both the ID and label. Duplicate
  matches still fail closed. No result survives its group.
* Session creation reserves both UID and namespaced name. Turn writes run
  in a separate group behind the same exclusive slot. Ordinary finalization
  reserves both session and projection. New post-commit requests wait for
  a list started after they arrived, separate from the preflight list.
  A mismatched commit receipt cannot release a session or activate the
  wrong projection.

| Operation | Local serialization boundary |
| --- | --- |
| Attempt create, pre-submission recovery, execution and delivery | Attempt ID |
| Session control create, session Lease operations and runtime generation commit | Session UID, plus namespaced name for create |
| Branch create and compare-and-swap | Claim ID |
| Publication intent, receipt and transition | Publication ID |
| External effect reservation and transition | Effect ID |
| Turn create and ordinary finalization | Separate group, session UID and applicable projection ID |
| Holds, cleanup, reclamation, arbitrary epoch callbacks, publication creation, native or publication-bearing settlement, resume and standalone outbox mutations | Exclusive as before |

The separate groups share the original semaphore and the same Kubernetes
Lease. They cannot overlap. Batching changes local scheduling. It provides no
atomic transaction across Kubernetes objects. Existing resource-version,
recovery and idempotency checks still matter. A delayed write after a
controller crash or uncertain response remains a distributed failure mode.
See [the storage design investigation](acp-control-storage.md) for the
transactional alternative and mixed-version takeover requirements.

## Takeover under sustained writes

The initial batching implementation released its token immediately after
each batch. A continuously busy writer could reacquire it before another
controller finished reading and comparing the Lease. The rollback
[experiment on interlock reuse](https://github.com/orka-agents/orka/pull/1218#issuecomment-7033680011)
motivated testing this case before adding optional reuse.

In the [handoff benchmark](../../internal/store/kube/controller_epoch_handoff_bench_test.go),
one client keeps starting new attempts while a second tries to advance
the epoch or assert a hold. The original contender in the tuning trials
below reread on conflict and backed off in 10 ms increments up to one
second. Hold requests use the real hold path. The old client keeps
running until its writes are refused.
After takeover, the benchmark checks in-flight requests, new writes,
the old fence, and every attempt's resource version. These are two stores
using the same code. Mixed binaries still need their own upgrade test.

| Continuous work / opportunity to acquire | Epoch attempts over 15 s | Slowest completed takeover | Slowest hold | Four-worker mutations/s | Four-worker p95 |
| --- | ---: | ---: | ---: | ---: | ---: |
| Immediate reacquisition | 6 of 6 | None within budget | 22.31 s | 45.3 | 122 ms |
| 400 ms / 40 ms | 0 of 6 | 5.93 s | 2.90 s | 46.2 | 110 ms |
| 800 ms / 120 ms | 0 of 6 | 3.39 s | 1.83 s | 44.8 | 129 ms |
| 1,400 ms / 220 ms | 0 of 6 | 3.87 s | 1.57 s | 42.2 | 227 ms |

These are tuning trials using the race detector for the handoffs, three
epoch attempts and three holds each at four and 64 workers. The sustained
throughput column uses a separate prompt run per trial configuration,
with the initial version's three-run median as a reference. The 120 ms
window balanced takeover time and tail latency. The timeout is an
experiment cutoff. A takeover on a live installation can have different
retry timing and the active process can stop voluntarily.

A separate run of the selected implementation passed all twelve checks
with the race detector enabled. All 408 previous writer instances were
refused. No in-flight or subsequently applied old attempt write was
observed at the barrier. In this run the slowest takeover took 2.63 s and
the slowest hold 5.89 s. The window improves access for a contender.
It cannot guarantee a particular latency. These tuning trials predate explicit handoff requests.

### Retries under continuous load

In a later run with the original retry schedule, one of twelve trials
missed the 15-second cutoff with four writers. It never reached the
post-takeover checks. In a separate trace the writer released its Lease
for 135 ms without a takeover attempt during that interval. A retry can
also start too late in a window to finish the reads and update in time.

The controller still rereads after a conflict. When the store reports
an active mutation and the authoritative predecessor is unchanged, the
first 32 retries cap the sleep at 40 ms, one third of the writer's 120 ms
window. This can increase the number of reads during takeover. After
that initial budget the usual backoff applies even if the writer crashed
and the Lease has to expire. The three-minute acquisition deadline, CAS
intent checks, hold path and writer schedule are unchanged.

Three independent race-enabled runs with the revised schedule passed
all twelve trials. The slowest epoch change took 8.85 s and the slowest
hold took 1.69 s. All 408 writers were fenced. This is a sample under
local load. A cooperative drain is still necessary for a predictable
handoff.

### Upgrade and rollback

A second harness compiled the Kubernetes store from `fbae3fb82` next to
the candidate using a Go overlay. The two stores used independent clients
of the same disposable API server. The parent store types, test process and
controller retry simulation were shared. This isolates the interlock
protocol. Neither side contains the idle-reuse changes in PR #1218. A real
mixed-binary rollout remains untested.

With no voluntary drain, the original code took over from the patched
writer in all six trials within 1.88 seconds. Each of the six holds took
at most 1.44 seconds. In the other direction the first epoch attempt at
both 4 and 64 workers exceeded the 15-second cutoff. Those two failed
sub-benchmarks stopped before the remaining repetitions. All six holds
completed, with the slowest taking 36.13 seconds. HoldStorage can wait
inside a single call beyond the outer retry cutoff.

The follow-up kept three samples each at four and 64 workers for every
pair and request type. After 15 seconds it stopped issuing new mutations
if the request was still pending, and let outstanding mutations finish.
The last column starts when that stop was requested. It includes any
queue drain, contender backoff and the final request. These are maxima
over the observed trials.

| Active writer → contender | Request | Needed drain | Longest total | Longest after stop |
| --- | --- | ---: | ---: | ---: |
| Candidate → Original | Epoch | 0 / 6 | 0.92 s | — |
| Candidate → Original | Hold | 0 / 6 | 2.70 s | — |
| Original → Candidate | Epoch | 6 / 6 | 21.77 s | 6.77 s |
| Original → Candidate | Hold | 1 / 6 | 17.18 s | 2.18 s |
| Original → Original | Epoch | 6 / 6 | 21.98 s | 6.98 s |
| Original → Original | Hold | 2 / 6 | 17.17 s | 2.17 s |

Every completed handoff checked for in-flight writes, changes to the set
of attempt resource versions and writes submitted after the barrier. All
1,224 fresh attempts under an obsolete epoch or active hold were rejected.
A worker that stopped voluntarily counts separately from a rejected write.

Drain the original controller before enabling a successor. Confirm that
queued mutations have finished and obtain a fresh fence before dispatch.
Use an actual upgrade and rollback test with both binaries before rollout.
An older writer does not implement the candidate's handoff schedule.

## Reusing a Lease between batches

The batching results above describe the original immediate-release
implementation. [Draft #1218](https://github.com/orka-agents/orka/pull/1218)
explores saving a pair of Lease writes between consecutive mutations.
This implementation applies that idea to a group of independent writes
and adds a way to ask a busy writer to stop. It keeps the existing
Kubernetes authority, duplicate checks and exclusive recovery operations.

### What runs by default

The last participant releases the mutation lock. The 800 ms burst and
120 ms handoff window still apply. The controller can request and
recognize a handoff even when reuse is off. Install the current Lease
admission policy before upgrading. It reserves takeover requests for the
controller, including requests created with a generated name.

With `--controller-epoch-interlock-hold` enabled, a successful eligible
group can keep its acquisition across at most 500 ms of inactivity.
A new group cannot reuse the acquisition once it is five seconds old.
These limits govern admission. They do not shorten the two-minute crash
expiry or interrupt a write that has already started.

* The store requires an explicit uncached API reader. Each group checks
  the live Lease, the epoch mirror and any storage hold. Reuse requires
  the same fence, Lease UID, resource version and mutation value with
  enough lifetime remaining. A timer can release only its own acquisition.
* All groups eligible for reuse have a 20-second work budget, including
  a single participant. A canceled active participant disables reuse.
  An uncertain release is retried with ownership checks. It cannot supply
  an acquisition for another group.
* Exclusive operations, holds and recovery never reuse a parked lock.
  Shutdown disables parking and attempts to release the lock after
  in-flight work has finished.

### Handoff under load

A contender can write a separate `controller-epoch-takeover-*` Lease
targeting the predecessor's UID and epoch. A request only asks a writer
to yield. Only a successful update of the authoritative Lease can confer
ownership. A busy writer normally probes between groups at 250 ms
intervals. An observed request revision stops admitting writes for at
most 1.75 seconds on the writer's local clock. A caller can renew it.
The writer ignores renewals older than that window plus 30 seconds
for clock skew. With reuse off and no parked token, a failed advisory
probe still permits a fresh conditional update of the authoritative Lease.
A failed probe cannot authorize reuse.

A contender renews at most every 500 ms. If the authoritative revision
stays unchanged through the five-second reuse window and the 1.75-second
request lifetime, it checks the request every five seconds and repairs
a missing request. Progress restores the shorter interval. Clearing a
request requires the exact UID and resource version that the contender
wrote. No change to an advisory record extends the authoritative expiry.

In a local two-process crash test, continuous renewal caused 134 advisory
writes while the real controller manager waited for two minutes. With
the quiet period it made 10 writes and 31 advisory reads. Both runs
made 173 epoch acquisition attempts, waited until expiry, recovered
the same four records by UID and rejected the obsolete fence.
`TestEpochRequestStalledLeaseBudget` limits a more frequent simulated
contender to 14 writes.

### Matched storage work

These local measurements compare the draft at `9e50d654f` with reuse
enabled, batching at `552b85c4d`, and this implementation with reuse
enabled. Each cell is the median wall time in **seconds for the whole
group**, including final release. Lower is better. Each group starts
one turn on each of four existing sessions.

| Workload | Added delay per request | Draft | Batching | Combined |
| --- | ---: | ---: | ---: | ---: |
| Simultaneous | 0 ms | 0.819 | 1.929 | 0.155 |
| Simultaneous | 5 ms | 2.236 | 2.208 | 0.645 |
| Staggered with pause | 0 ms | 1.712 | 2.936 | 1.142 |
| Staggered with pause | 5 ms | 2.911 | 2.515 | 1.589 |

The comparison used three fresh local Kubernetes 1.37 API servers per
configuration, SQLite, Go 1.27.4 and four Go schedulers on Apple silicon.
It rotated implementation order and the order of 1, 4 and 16 workers.
All three used the same versioned transition calls, including an attempt
read before every transition, with owner lookup by UID. Each turn had
to finish with a released session lease, exactly two transcript entries
and an available outbox projection. The staggered run started workers
25 ms apart and waited 750 ms after Running. Its wall times include
that wait.

A single staggered turn with 5 ms added per request took 1.456 s on the
draft and 1.475 s on the combined implementation. Independent workers
create the opportunity to share work. The fixture says little about
total task latency when inference dominates. It makes no model calls.

### Rollout and rollback

Keep reuse off until all active controllers and rollback targets support
this handoff protocol. Do not stack a second reuse implementation. Test
both upgrade directions with production binaries and realistic load.
Stop new admissions, drain old writers, reconcile uncertain writes,
confirm release or expiry and obtain a fresh fence before resuming.
A contender running older code cannot request a cooperative handoff.
For a rollback to such a version, turn reuse off and drain before
starting it.

In two local runs of the five writer and contender pairings at four
and 64 writers, plus a repeat of the same-version cases, all 44 barriers
completed. The 12 same-version takeovers and holds took 161–341 ms
without voluntary drain. The two-second drain timer fired in all eight
trials with an original writer and in all 16 rollbacks to older code.
The slowest original writer case took 23.326 s including the drain.
All 1,496 writes submitted after the barrier with obsolete authority
were rejected. Process tests use separate race-enabled Go test binaries
with the controller manager and store on loopback. A real rolling
deployment remains a separate gate.

## What moving the decision into PostgreSQL might buy

An isolated PostgreSQL 17.12 container ran a prepared SQL statement over
a Unix socket. Each client owned a different record. The statement locked
the dataset guard, checked generation, holder and hold state, conditionally
advanced one version and wrote a synthetic JSON receipt with a unique
record/version key. Both modes did the same work. The exclusive mode used
`SELECT ... FOR UPDATE` for the guard. The shared mode used
`SELECT ... FOR SHARE` for ordinary writes. Both require an incompatible
lock to advance the generation or assert a hold.

| Clients | Exclusive guard, transactions/s | Shared guard, transactions/s | Exclusive p95 | Shared p95 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 797 | 1,265 | 5.04 ms | 1.99 ms |
| 4 | 874 | 2,075 | 12.43 ms | 4.72 ms |
| 64 | 861 | 13,664 | 194.12 ms | 13.54 ms |

The figures are medians of three 3-second samples per mode, alternating
which mode ran first between rounds. The test used at most four pgbench
threads, 64 MiB of shared buffers, a 128 MiB WAL target, fsync, full page
writes and synchronous commit. At 64 clients the shared result ranged
from 10,116 to 16,650 transactions/s. Variation at one client illustrates
the amount of timing noise. The transaction count matched the receipts and
sum of version advances in every run. An advance blocked behind an active
writer, and attempts after an epoch change and while held produced no
additional mutation or receipt.

This isolates the guard and one versioned update. It omits the Orka
provider, network transport, real digest calculation, authentication,
all higher-level transition rules, contested sessions and external actions.
Throughput cannot be converted into Orka turns per second. The design
lesson is to keep unrelated writes compatible while requiring a takeover
to wait for in-flight transactions. Benchmark the complete provider path
before committing to a migration.

### Existing PostgreSQL provider

A second experiment used the actual [PostgreSQL provider at 007fd2e09021](https://github.com/orka-agents/orka-storage-postgres/tree/007fd2e0902151008fcd26462dc32e9fedd51502)
with its vendored contract. Seven calls covered the part of a turn the
provider already owns. They checked for an existing turn, opened it, read
it back, queried usage, committed two messages with a deferred projection,
read the projection and activated it. The three writes used digests and
receipts. The test bypassed gRPC. It did not implement the additional
ACP control operations or measure a deployed adapter.

In a network-disabled PostgreSQL 17.12 container with 16 main connections,
four callers completed 1,077 such sequences/s at 6.46 ms p95. At 64 callers,
1,127 sequences/s came with 244 ms p95 and 1,435 internal transaction retries
per 512 sequences. These are three-run medians on fresh schemas. In a
separate comparison at 64 callers, limiting concurrency to four reduced
p95 including queue time from 228 to 79 ms, while p50 rose from 6.8 to
49 ms. With 1,024 prior turns and fresh table statistics the same p95s
were 66 and 44 ms. Measure retries and queue time under realistic load
before choosing a concurrency limit.

## Reproduction

Run from the repository root with the project's Go and Kubernetes tools.
The test environment explicitly starts local API servers and etcd.
Each prompt benchmark iteration starts 256 prompts. Each session iteration
runs one concurrent wave. Use one iteration for the short comparison and
eight for the longer samples.

```sh
make ensure-ui-embed setup-envtest
export KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.37 --bin-dir "$PWD/bin/k8s" -p path)"
go test -race -count=1 ./internal/store/kube
go test -count=1 -run '^TestPromptAttemptStepPreservesDispatcherIdentity$' ./internal/controller
go test -run '^$' -bench '^BenchmarkACPControlStore$/^guarded$/^delay=(0s|5ms)$/^tasks=(4|64|256)$' -benchtime=1x -count=3 -timeout=40m ./internal/store/kube
go test -run '^$' -bench '^BenchmarkACPControlStore$/^reference$/^delay=0s$/^tasks=(4|64|256)$' -benchtime=1x -count=3 -timeout=40m ./internal/store/kube
go test -race -count=1 -run '^TestControllerEpochManagerBoundsMutationRetries$' ./internal/controller
for sample in 1 2 3; do
  go test -race -count=1 -run '^TestACPControllerHandoff(UnderLoad|WithReuse)$' -timeout=8m ./internal/store/kube || exit 1
  go test -race -run '^$' -bench '^BenchmarkACPControllerHandoff(WithReuse)?$' -benchtime=1x -count=1 -timeout=8m ./internal/store/kube || exit 1
done
go test -run '^$' -bench '^BenchmarkACPSessionInterlock(Spaced)?$/^reuse=(false|true)$/^delay=(0s|5ms)$/^tasks=(1|4|16)$' -count=1 -benchtime=1x -timeout=8m ./internal/store/kube
go test -run '^$' -bench '^BenchmarkACP(New)?SessionTurns$/^tasks=(1|4|64|256)$' -benchtime=1x -count=3 -timeout=40m ./internal/store/kube
for sample in 1 2 3; do
  go test -run '^$' -bench '^BenchmarkACPControlStore$/^guarded$/^delay=0s$/^tasks=(64|256)$' -benchtime=8x -count=1 -timeout=40m ./internal/store/kube
done
```

The session interlock benchmarks compare both settings in this checkout,
using the native transition methods and the owner name. The spaced
variant includes the 25 ms stagger and 750 ms pause. The matched-call
comparison above used a common test driver across revisions. For that
comparison, omit `OwnerTaskName`, read the attempt before each transition
and call `TransitionPromptAttemptExecution` with its version and state.
Keep the session identity and generation on the starting transition.
Release parked locks before timing and include the final release.

The `reference` fixture gives each worker an independent store and
answers the epoch RPCs in memory. Record writes still use the real API.
It omits inter-worker read sharing, which is why a properly grouped run
can outperform it. This test fixture is unsafe for actual controllers.

Run [the request-budget test](../../internal/store/kube/controller_epoch_batch_test.go)
to check the path without host timing noise. It advances a virtual clock
by 5 ms per client operation. Four simultaneous starts must retain seven
complete acquisition and release cycles, use at most 82 calls in total and
finish within 230 ms. With reuse enabled, the four-start test requires
16 fence requests, at most 70 total calls and at most 170 ms including
final release. A single original start required 47 calls, including
28 for the epoch, or 235 ms on the same model. This explains why multiplying
a simple five-call estimate across the whole lifecycle is misleading.

## Validation and boundaries

Use the race suite, request budget and interlock tests together. They
exercise separate clients, a held status write, cancellation of a group
leader and a follower, the admission deadline, a same-record retry, name
and UID collisions, stale ownership, a wrong projection on one member of
a committed pair and a successful recovery without a second transcript.
With envtest installed, `TestACPControllerHandoffUnderLoad` and
`TestACPControllerHandoffWithReuse` run the same four scenarios as their
respective benchmarks in the ordinary store suite.
Check that each benchmark invocation reports both epoch and hold rows
at four and 64 writers. A failed sub-benchmark invalidates the run even
if a test runner reports success. The original mixed-store experiment
runs two implementations in one process. The subsequent crash and
rollback checks use separate test binaries. No production cluster or
rolling upgrade was involved.

The changes keep Kubernetes as the authority. The
[provider design](acp-control-storage.md) and transaction measurement
inform a separate decision. Keep reuse off until deployed upgrade and
rollback tests pass and every potential successor understands the
handoff protocol.

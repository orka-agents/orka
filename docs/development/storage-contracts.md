# Storage ownership and bootstrap

This inventory describes the production wiring in `cmd/main.go` for
[#512](https://github.com/orka-agents/orka/issues/512). Application consumers
reach storage through one storage client over the public provider contract
described below. SQLite remains the only application database and artifact
store, with one active controller; there is no network adapter or backend
selection.

## Dataset metadata

`store_dataset` contains exactly one canonical, nonzero UUID, an origin (`new` or
`adopted`), a bootstrap-completion flag and the dataset's installation binding:
the installation that owns it (recorded by `BindDataset`, or by the first
controller epoch advance until the installation binds it itself), the record
UID and storage switch generation that bound it, the snapshot key fingerprint,
whether the installation has detached it, and when the binding last changed,
and the dataset's write watermark with the time it last advanced.
`PRAGMA user_version = 10` identifies this layout, which adds the write
watermark columns to the version 9 layout of the GitHub sign-in session table
and the version 8 Agent Host Protocol tables. Opening a database
still validates every table and index definition: a version marker alone cannot
establish compatibility.

Fresh schema creation, identity creation and version recording commit together.
Exact supported historical layouts are backed up and upgraded under the existing
process lock and one `BEGIN IMMEDIATE` transaction. The 167-to-168 transition
adds the metadata table, the 168-to-169 transition adds operation receipts and
the epoch advance columns, the 169-to-170 transition adds the binding columns,
the 170-to-171 transition makes a `retry_pending` work action own its dedupe
key, the 171-to-172 transition adds the write stamp columns of results and
artifacts, the 172-to-173 transition adds memory generations and consolidation
proposal targets, the 173-to-174 transition adds memory consolidation runs, the
174-to-175 transition adds the empty Agent Host Protocol tables, the
175-to-176 transition adds the empty GitHub sign-in session table, the
176-to-177 transition adds the write watermark columns, and the
upgrade records an adopted identity. A store at an earlier schema version
upgrades through numbered version steps under the same lock, backup and
transaction: a version-1 store (the 159-object layout) gains the 168-to-169,
169-to-170 and 170-to-171 objects and every later step, a version-2 store gains
the 169-to-170 columns and every later step, a version-3 store gains the
170-to-171 index and every later step, a version-4 store gains the 171-to-172
columns and every later step, a version-5 store gains the 172-to-173 columns
and every later step, a version-6 store gains the 173-to-174 table and every
later step, a version-7 store gains the empty 174-to-175 and 175-to-176
tables and the 176-to-177 columns, a version-8 store gains the empty
175-to-176 table and the 176-to-177 columns, a version-9 store gains the
176-to-177 columns, and all
keep their identity row, records and bootstrap state unchanged. Before the
170-to-171 index is rebuilt, a `retry_pending` work action that shares its
dedupe key with a queued, leased or running action, or with a newer
`retry_pending` one, is cancelled with reason `dedupe_superseded`. Existing
results and artifacts get the write stamp (0, 0), and the write watermark
starts at zero.
An installation a version-2 store's epoch advance recorded stays its owner, at
switch generation 0 with no record. Missing or malformed
metadata in an established versioned dataset is an error, never a repair request.
Startup synchronizes a full WAL checkpoint after schema/identity initialization
and after bootstrap completion, before key decisions or consumer access. A busy
or failed checkpoint fails startup; ordinary writes use the configured
synchronous mode, `synchronous=NORMAL` by default (see "Durability, switch
detection and recovery holds").
The frozen historical fingerprints, migration SQL and unsupported #700 layout
remain unchanged. See [the upgrade procedure](../../website/docs/operations/upgrading.md).

Production startup calls `openControllerSQLiteStore`, which holds the process
lock before opening/upgrading SQLite or loading the snapshot key. A missing
managed Secret key may be generated only when the durable origin is `new`,
bootstrap is unfinished, and every application table is empty. An adopted
database, completed bootstrap, or any retained application/artifact/control row
requires an existing key. Operator key-file mode always requires a supplied key.

Key activation authenticates retained execution snapshots, native sessions and
every connector custody family before recording bootstrap completion and
exposing the store to consumers. The storage client performs it (see "Key
custody and sealing"). Failure closes SQLite and releases the lock. An interrupted fresh
start can resume with the same identity; an API-committed Secret key is reused
after a lost response or an update conflict. Clearing ordinary records does not
reopen permission to mint a key after completion. Existing key-rotation rules
remain, including authentication of protected retained ciphertext and the
existing expiry handling for connector consents.

This is dataset-local history. The store-side binding records which
installation owns the dataset, but Orka does not yet keep the matching
Kubernetes installation record or check the two against each other at
startup: replacing the whole database also replaces its history. A UUID does
not detect rollback or establish that a replacement empty database belongs to
an installation. Backup/restore and the installation record require additional
protocols.

## Application persistence

The `state.v1` ownership below means all database-owned application state
other than public artifacts. `artifacts.v1` owns artifact bytes and their
metadata together. Both are interfaces of the `orka.storage.v1` contract in
`pkg/storage/v1` (see "Storage client and provider contract"), which stays
unstable until a release advertises storage extension support. Backend
selection is not enabled. The current SQLite database contains both.
Kubernetes authority remains separate from either boundary.

| Production interfaces | Records and ownership | Main consumers and constraints |
| --- | --- | --- |
| `ResultStore`, `PromptResultReceiptStore` | Results and immutable attempt-bound result receipts; state. | Task reconciler, ACP dispatch/recovery, worker API and result API. A result receipt precedes prompt settling. |
| `SessionStore`, `SessionTurnCommitter`, `FencedSessionWriteStore` | Sessions, transcript messages, token counters and Task/chat ownership locks; state. | Session manager, chat, compatibility APIs and transcript tools. Turn commit groups messages with usage; fenced writes require the exact owner. `GetSessionType` and `GetSessionCreatedAt` are also consumed through narrow local readers; the creation time pins one Session incarnation for Delegated Agent identity calls. |
| `AgentExecutionSnapshotStore`, `AgentExecutionSnapshotLifecycleStore` | Immutable snapshots keyed by Task UID/digest, sealed by the storage client, with metadata and retention operations; state. | Task admission/dispatch, internal APIs and reference-aware retention. Kubernetes Task bindings are separate. |
| `SessionLineageStore` | Payload projection of Kubernetes-authoritative Session lineage; state. | Session continuity and dispatch. Projection failure may block dispatch but never changes Kubernetes lineage authority. |
| `NativeSessionStore`, `NativeSessionImportStore` | Private native session records sealed by the storage client, import/capture receipts, finalization receipts and deleted-name tombstones; state. | ACP continuity/finalization and migration APIs. Native state is not a public Task artifact; reads validate canonical Session UID and transcript boundary. |
| `ConnectorCredentialStore`, `ConnectorConsentStore` | Credentials, consents and parked completions sealed by the storage client, grants, retired custody, versions, sequences and disconnect tombstones; state. | Connector APIs, credential source and linked-account tool execution. Kubernetes Connection resources carry authority/metadata; secret custody stays in the database and is authenticated by the snapshot key. `GetConnectorCredentialGrant` opens the sealed credential to authenticate the held grant sequence and scopes, then drops the material; it never returns it. |
| `SessionTurnPersistenceStore` | Turn records, transcript additions and deferred terminal outbox projections; state. | Kubernetes composite control store. `CommitSessionTurnFinalization` groups these records (and applicable sealed native state) atomically; projection activates after Kubernetes finalization. |
| `OutboxPersistenceStore` | Projection payloads, claims and completion receipts; state. | Kubernetes composite control store and projection reconciler. Database persistence does not choose controller ownership. |
| `SessionCleanupPersistenceStore`, `SessionTurnCleanupReceiptStore` | Cleanup identity, durable intents, completion tombstones and retained turn receipts; state. | Kubernetes composite and cleanup recovery. These close crash windows across Kubernetes deletion and transcript deletion. |
| `GatewayEventStore`, `GatewayDeliveryStore` | Ingress deduplication/claims, canonical transcript projection, deliveries, budgets, retries and event tombstones; state. | Gateway service, adapters, task reconciliation and conversation reply tools. Existing grouped admission/projection and delivery idempotency must survive a future adapter. |
| `GatewayTaskCleanupReceiptStore`, `GatewayTaskCleanupReceiptMaintenanceStore`, `GatewaySessionCleanupCandidateStore` | Compaction ownership evidence and retained transcript candidates; state. | Gateway retention/recovery. Live uncached Kubernetes absence checks precede receipt deletion. |
| `MemoryConsolidationStore` | Memory consolidation runs: one per Task UID, the window of Sessions each reads, its report, and the namespace cursor that only completed runs move; state. | Internal memory consolidation routes. Completion creates the run's proposals in the same transaction; Orka redacts them and the report first. |
| `MemoryStore`, `MemoryProposalStore` | Durable namespace memories and governance proposals/review/application history; state. | Memory APIs and worker tools. Proposal review does not apply a memory. `CreateMemoryProposal` checks a Task data fence, including revoked Jobs, in the transaction of its insert. Redaction and authorization remain Orka responsibilities. |
| `PlanStore`, `ExecutionEventStore`, `DeduplicatingExecutionEventStore`, `AtomicExecutionEventPlanStore` | Plan state, ordered event streams, sequence projections and deduplication; state. | Task reconciliation, runtime event capture, SSE/API and worker tools. Plan-aware append groups event and plan update. Existing event retention is preserved. |
| `MessageStore` | Inter-agent messages and read state; state. | Worker APIs, task message tools and Task cleanup. A consuming read is a write that marks exactly the messages it returns, and its replay returns the same messages (see "Messages, counters and chat turns"). |
| `SecurityStore` | Scan runs, ingestion receipts, slices, threat models, findings, dropped findings and patch proposals; state. | RepositoryScan reconciler and security APIs. Ingestion groups result application, run changes and receipt. Kubernetes RepositoryScan/Task identity remains authoritative. |
| `RepositoryMonitorStore`, `tools.RepositoryValidationBindingStore` | Monitor snapshots/runs/items, actions, review/publication records, commands, implementation/repair jobs, GitHub mutation records and monitor events; state. | RepositoryMonitor reconciler, APIs and repository validation tools. The narrow binding interface uses monitor-event persistence; it is not a separate database. |
| `UsageStore` | Immutable work ownership, Task observations, PR links/outcomes, each Task's requester and AHP turn mark, and retention watermark; state. | Usage reconciler, monitor workflows, event ingestion and usage API. Observation retries are idempotent; usage retention is independent of transcript cleanup. |
| `AHPStore` | Agent Host Protocol connection tokens (hashes only), client bindings, and each user's sequence, replay journal, channel states, session catalog and session backend records; state. | AHP host and its Orka session backend. Everything but tokens and clients is keyed by an opaque user key; a journal append is refused unless it continues the user's sequence. |
| `AuthSessionStore` | GitHub sign-in sessions (token hashes only) with the person's issuer, subject, login and namespace, and their expiry and revocation; state. | GitHub sign-in (ADR 0037). Each write drops sessions that ended and keeps a person's `MaxAuthSessionsPerSubject` most recently issued ones; a session renews once, revoking itself and storing its successor in one write. |
| `TaskJobAuthorityStore`, `TaskDataFenceStore` | Job revocations and Task/namespace cleanup generations; state, also fencing colocated artifact writes. | Worker API and brokered tool access, Task finalization and cleanup. Authorization is checked against live Kubernetes identity with no store transaction open; each fenced data call then checks the cleanup generation and authorized Jobs in its own transaction. |
| `ControllerEpochMirror` | A subordinate copy of the Kubernetes-acquired epoch for payload transaction fences; state. | Controller epoch manager and SQLite turn/outbox persistence. A mirror cannot elect or advance controller ownership. |
| `ArtifactStore` | Public Task artifact bytes, filename, content type, size and timestamps in one record; artifacts. | Worker uploads/downloads, task APIs, scan workflows and cleanup. Metadata cannot be detached into state when selecting a future artifact backend. |
| `HealthChecker`, store lifecycle and retention configuration | Reachability, process lock, schema/bootstrap and scheduled retention. | Manager startup/shutdown and health checks. These are operational responsibilities rather than application record families. |

Narrow tool views (`MemoryReader`, `MemoryProposalWriter`, `TranscriptSearcher`,
`TaskMessageStore`) and API wrappers delegate to the corresponding production
families; they do not create new persistence owners.

ACP workspace transport is a separate existing filesystem surface under
`ORKA_ACP_ARTIFACT_ROOT` (default `/data/acp-artifacts`). The artifact API uses
`artifactcap.FileObjectStore` for content-addressed bytes/metadata and
`artifactcap.FileLedger` for operation replay. `CapabilityReservationRecorder`
and `IdentityRetirer` persist reservations/retirements used by the collector;
`cmd/main.go` wires these into runtime capabilities and Task cleanup. These are
not SQLite `ArtifactStore` rows or private native-session snapshots. A future
artifact contract must account for their ownership and receipt lifetime rather
than assuming every durable byte lives in the database.

Kubernetes workspaces/checkpoints and publication resources are also separate.
Keeping artifact bytes and metadata together does not make deletion across
those resources a database transaction.

## Storage client and provider contract

`pkg/storage/v1` is the public storage extension contract, version
`orka.storage.v1`. It defines the provider-facing records, errors, execution
event vocabulary and two provider interfaces:

- `StateProvider` serves `state.v1`: results and prompt result receipts, plans,
  messages, Sessions and transcripts (including turn commits, owner-fenced
  writes, soul pinning and lineage), Session cleanup persistence, the
  controller epoch mirror, outbox persistence, Task Job revocations and task
  data fences, execution events (including grouped appends), gateway records,
  security records (including scan Task ingestion), repository monitors,
  usage, memories with their proposals (creation, review, archiving and
  application), Agent Host Protocol state, SessionTurn records with their
  finalization, and sealed execution snapshots, native session records and
  connector custody (see "Key custody and sealing").
- `ArtifactProvider` serves `artifacts.v1`: artifact bytes and metadata.

`internal/store` keeps aliases for the moved names, so Orka callers keep their
existing types. The contract and its test suite do not import Orka's internal
packages.

### Provider obligations

These rules are part of the contract. The package documentation in
`pkg/storage/v1` states them for provider authors, and the shared suite checks
the observable parts.

- **Execution.** Each provider method is atomic, so a write commits all of its
  changes or none, and is linearizable with respect to every other call on the
  same dataset, as if calls ran one at a time. SQLite's single writer gives
  this for free, so a serial suite cannot
  tell a correct provider from one running at a weaker isolation level. A
  PostgreSQL provider at the default `READ COMMITTED` isolation could pass a
  serial suite and still let two dispatchers claim one gateway event, because
  claims, chat-turn reservations and terminal approvals read and then write.
  A method that returns several records, such as a Session with its
  transcript, reads them from one snapshot; SQLite does this for `GetSession`,
  `LoadTranscriptThrough`, `ReadSessionSoul`, `GetGatewayQueueStats`,
  `ListPatchProposals`, `GetLatestExecutionEventSeqs`,
  `ListSessionExecutionEvents` and `HasSessionCleanupFenceForUID`, the read
  methods found issuing more than one query. A write method that returns or
  compares the record it changed reads it in the same transaction as the
  change; SQLite does this for `RenewGatewayEventClaim`,
  `FreezeGatewayEventTaskRuntimeAllowedTools`, `RetryGatewayDelivery` and
  `SavePromptResultReceipt`. A write method that reads after a failed update
  to tell a missing record from a conflict also reads in the update's
  transaction; SQLite does this for `UpdateScanRun`,
  `RequestScanRunCancellation`, `CompleteScanRunCancellation`,
  `BindSessionCleanupIdentity` and `UpdatePatchProposal`. A write method that
  checks state before changing it makes the checks in the transaction of the
  change; SQLite's `AcquireLock` checks that the Session exists, its gateway
  ownership and its deletion fence in the transaction of its update, and
  `RecordUsage` compares a replayed observation in the transaction of its
  deduplicating insert. The suite's concurrency cases release eight callers at
  once against Session creation, chat-turn reservation, deduplicated event
  appends, terminal approvals and gateway claims, and require exactly one
  winner (or one claim per event). Eight more cases read while writes run, and
  every write waits for a read to start: one requires a Session's message
  count to match the messages returned, one requires stream heads read in
  several batches to come from one snapshot, one requires a Session events
  page and its latest sequence to come from one snapshot while streams are
  appended to and deleted, one requires a Session UID to stay fenced while its
  cleanup intent is replaced by a completion, one requires a successful
  gateway claim renewal to return the event still dispatching under its owner
  while claims are retried, one requires lock acquisition during deletion of
  the same Session to succeed or report it missing and deletion to fail once a
  lock was granted, one requires an identical usage observation replayed while
  retention removes it to be recorded, and one requires binding a cleanup
  identity to a Session created during the call to succeed or report it
  missing, never a conflict.
- **Durability.** A nil error means the change and its operation receipt,
  which commit together, survive what the provider's `DurabilityClass`
  promises: a provider restart, and any failover the provider declares
  automatic. `Describe` reports the class so Orka can refuse automatic
  continuation after a failover that may lose acknowledged writes (see
  "Durability, switch detection and recovery holds" below). The embedded
  SQLite store runs in WAL mode. By default it uses `synchronous=NORMAL` and
  reports `local-buffered`: a commit survives a process restart, but the most
  recent commits can be lost if the host fails before the WAL is synced. With
  `--store-sqlite-synchronous=full` (chart value `store.sqliteSynchronous`) it
  syncs every commit and reports `local-fsync`; `Describe` reads the mode the
  connection actually uses.
- **No cross-contract transactions.** No operation or transaction spans
  `state.v1` and `artifacts.v1`. A fenced `SaveArtifact` checks the cleanup
  generation and Job revocations in the artifact provider's own transaction,
  against the generations of the store the fence was resolved from. Orka
  resolves every fence from `state.v1`, so while it does, the client keeps both
  contracts on one store. Binding artifacts to a separate provider also needs
  artifact-side cleanup generations and Job revocations.
- **No callbacks or held transactions.** Provider methods take no Go
  functions, and no provider transaction stays open while Orka authorizes,
  validates against Kubernetes or computes. Where Orka must check something
  between a read and a write, the contract splits the operation into a
  resolve step and a conditional command, described in "Conditional commands"
  below and, for the sealed families, in "Key custody and sealing".
- **Errors.** A provider reports each refusal with its sentinel error:
  `ErrNotFound`, `ErrConflict` (including a reused identifier or a duplicate
  dedupe key), `ErrFenced`, `ErrPreconditionFailed` (a conditional command's
  target or version changed), `ErrValidation` (including an invalid cursor),
  `ErrTooLarge`, `ErrCapacity`, `ErrNotReady`, or a family error such as
  `ErrDuplicateMismatch`, `ErrTaskDataCleanupChanged`, `ErrTaskJobRevoked` or
  `ErrGatewaySessionCleanupPending` (gateway
  admission deferred while the target Session is being cleaned up; the
  gateway answers 503 and the event is retried, unlike `ErrConflict`, which
  rejects it). A provider that could not run an operation returns
  `ErrUnavailable` only when nothing was committed; when a write may have
  committed, it returns `ErrOutcomeUnknown` and never success. `ErrFenced`
  marks a stale controller epoch or owner: the caller must stop rather than
  retry. Providers build it with `FencedErrorf`, which also matches
  `ErrConflict` so Orka callers written before `ErrFenced` existed keep their
  behavior. The embedded SQLite store reports controller epoch fence failures
  and owner-fenced Session writes this way; gateway claim and outbox lease
  owner mismatches still report `ErrConflict` or `ErrNotFound`. As an
  in-process store, SQLite returns its driver's errors for infrastructure
  failures; no commit outcome can be lost in transit. A provider reached over
  a network returns `ErrUnauthenticated` when it rejects the caller's
  credentials (missing, expired, invalid or not permitted for the dataset);
  retrying with the same credentials fails again, so Orka reloads them first.
  `ErrIncompatible` means the provider cannot serve the contract revision a
  call needs or the dataset's schema; retrying cannot succeed until the
  provider or the dataset is replaced. Neither commits anything.
- **Write envelope.** `WriteEnvelope{DatasetID, Fence, OperationID,
  RequestDigest, IssuedAt, Sequence}` travels in the context
  (`WithWriteEnvelope`, `WriteEnvelopeFrom`). The storage client attaches it
  to every write, and a provider refuses a write without one with
  `ErrValidation`. The checks it carries, operation
  receipts and forward-only controller ownership are described in "Write
  envelopes, operation receipts and controller ownership" below. Only the
  outbox family takes a `ControllerEpochFence` today, as an explicit parameter
  that stays authoritative for it and must equal the envelope fence; the
  envelope reaches every other write family without another change to each of
  the contract's roughly 200 context-taking methods. Operation-specific
  preconditions, such as an expected version or message count, stay explicit
  parameters.
- **Provider description.** `Describe(ctx)` on both providers returns
  `ProviderInfo`: the contract version and parts served, the dataset ID and
  its origin (`new`, `adopted` or `migrated`), the provider's schema version,
  optional capabilities beyond the contract parts (`export.v1`, see
  "Migration export and import"), size limits and the durability class. An
  imported dataset also names its source (`Source`), and a dataset whose
  contract parts moved lists its migration markers (`MigratedTo`). It is
  there for startup validation (step 4), installation binding (step 5) and
  migration, and the controller epoch
  manager reads the dataset ID, state, incarnation and durability class at
  takeover and once a minute (see "Durability, switch detection and recovery
  holds").
  It also reports the contract revision the provider implements, the
  dataset's state, an `Incarnation` that changes when the serving database
  may have restarted or switched and stays the same otherwise, the provider
  clock when `Describe` ran (`ObservedAt`, in UTC), how far the dataset is
  through its first start (`Bootstrap`: whether it completed, and whether the
  dataset holds no application record, which a provider may report as false
  when it cannot prove it cheaply), and optionally the dataset's size
  (`Usage`). The operation receipt retention and result limit stay zero until
  providers keep receipts. `Describe` is read-only, may take up to about a
  second, and answers for a dataset Orka has not yet bound, bootstrapped or
  advanced to a controller epoch, so it carries no envelope and is never
  fenced. It returns `ErrUnavailable` when the dataset cannot be reached,
  `ErrUnauthenticated` when credentials are rejected, and `ErrIncompatible`
  when the provider cannot report on the dataset at all, for example because
  it does not recognize the dataset's schema version. The embedded
  SQLite store reports the current revision, `ready` (it upgrades its schema when it
  opens, under the process lock), an incarnation generated each time it
  opens, its bootstrap flag and a scan of its tables, and the size of its
  file plus the write-ahead log. A schema version it does not support returns
  `ErrIncompatible`.
- **Contract revisions and schema verdicts.** `ContractRevision` counts the
  additions to `orka.storage.v1` that every provider must implement; a
  provider reports the highest revision whose obligations it meets, and
  revisions are additive. A change that adds such an obligation increments
  `storagev1.ContractRevision`, so startup validation can refuse an older
  provider with one precise reason instead of failing at the first missing
  method; an optional family is announced as a capability instead. Revision
  2 requires operation receipts and controller epoch advancement on both
  provider contracts. Revision 3 added dataset binding (see "Installation
  binding"). Revision 4 requires a valid write envelope on every write and
  `ErrValidation` when it is missing; revision 3 still required accepting
  writes without one during the transition. Revision 5 adds
  `MarkWorkActionRetryPending`, which parks an active work action for retry
  and leaves a finished one unchanged in one step, and defines the work-action
  statuses and which of them are active (`WorkActionStatus*`,
  `IsWorkActionActive`). Revision 6 requires `GetSessionCreatedAt` on
  `state.v1`. Revision 7 split the inbox read into
  `ListUnreadMessages` and `ConsumeMessages`, made `SendMessage` write the
  assigned ID and creation time back, and made every Session lease
  decision, and the claim check in
  `FreezeGatewayEventTaskRuntimeAllowedTools`, use the time the request
  carries (see "Messages, counters and chat turns" and "Lease clocks").
  Revision 8 orders the replacement of a whole result or artifact file by
  write stamp and limits results to `MaxResultBytes` (see "Result and
  artifact replacement order"). Revision 9 adds `RecordMemoryRecall`, which
  counts an agent recall of memories without updating them. Revision 10
  gives every memory a `Generation` and adds the consolidation proposal
  types `memory_merge`, `memory_supersede` and `memory_retire`, which apply
  only while every target memory is at the generation the proposal names.
  Revision 11 adds `MemoryConsolidationStore`, which records memory
  consolidation runs and creates a run's proposals with its report. Its
  begin, complete, get and session-list methods check a Task data fence;
  begin refuses a window whose mode's cursor has since moved; and the
  controller releases the run of a Task that ended, which abandons an
  unfinished run and clears its transcripts, and, once the Task is
  deleted, clears its report and removes the runs no cursor needs.
  Revision 12 adds the Agent Host Protocol family (`AHPStore`) to `state.v1`.
  Revision 13 adds `ListUsageTasksInSessions` and the requester and AHP turn
  mark a usage Task keeps.
  Revision 14 adds the GitHub sign-in session family (`AuthSessionStore`) to
  `state.v1`.
  Revision 15 requires the write watermark, `AdvanceWriteWatermark` and
  `GetWriteWatermark`, on both provider contracts (see "Durability, switch
  detection and recovery holds").
  Revision 16 bounds inter-agent messages by bytes: `SendMessage` refuses
  content over `MaxMessageContentBytes` and a namespace or task name over
  `MaxControlIdentifierBytes`, a message batch stops before its
  content passes `MaxMessageBatchBytes`, and the limit is reported in
  `ProviderLimits.MaxMessageContentBytes` (see "Messages, counters and chat
  turns").
  Revision 17 bounds outbox claims so a claim always fits one response:
  `EnqueueOutboxProjectionRecord` refuses a payload over
  `MaxOutboxPayloadBytes` (4 MiB) with `ErrTooLarge`, and
  `ClaimOutboxProjectionRecords` leases at most `MaxOutboxClaim` (500)
  records, refuses a limit outside 0 to 500 with `ErrValidation` (zero
  selects 500), and stops before the record that would take the claim past
  `MaxOutboxClaimBytes` (12 MiB, see "P3. Outbox projection delivery").
  Revision 18 requires accepting a sealed native session whose ciphertext
  is up to `MaxSealedNativeSessionBytes`: the base64 form of a
  `MaxNativeSessionBundleBytes` (64 MiB) bundle, the agent runtime's
  ceiling, plus 2 MiB for the sealed record's other fields (about 87 MiB).
  Orka never seals a larger one.
  Revision 19 adds the text rules: a string holding U+0000 is stored and
  returned unchanged or refused with `ErrValidation`, and case-insensitive
  matching folds ASCII letters only and treats a query as a literal
  substring (see "U+0000" and "Text matching" under "Provider obligations").
  It also makes a nil tool policy passed to
  `FreezeGatewayEventTaskRuntimeAllowedTools` the same policy as an empty
  one, which allows no tools.
  Revision 20 adds `ListGatewayEventsForTasks`, which returns, in one call,
  the gateway event `GetGatewayEventForTask` returns for each of up to
  `MaxGatewayTaskKeys` (500) Task keys: one event for each distinct key that
  has one, in the order of the keys, leaving out keys without one. It refuses
  more keys, or a key without a namespace, Task name or Task UID, with
  `ErrValidation` (`ValidateGatewayTaskKeys`), and checks a Task data fence
  as `GetGatewayEventForTask` does. The API reads the gateway ownership of a
  page of Tasks with it, for `GET /tasks` and the attention scan, instead of
  one lookup per Task; when the batch fails, it looks each Task up on its
  own as before, so a Task whose ownership cannot be read is refused as
  before.
  Revision 21 adds the reply policy of a gateway event. A provider stores
  `GatewayEvent.ExplicitRepliesOnly` and `RoomLinkDigest` from the first
  admission, keeps them through every later write and returns them from every
  method that returns the stored event. Orka derives both; they are never in the
  event's JSON, and `GatewayEventEnvelopeDigest` leaves them out, so a
  redelivery after the binding changed is still the same event and keeps the
  first values. Once retention deletes the event, a duplicate matched by a
  tombstone or a retained message is only a terminal acknowledgement. It
  returns the original identity, completed state, Session and transcript order.
  Its reply policy fields are unspecified. They must never authorize a new
  turn, Task or delivery.
  `ProjectGatewayTerminal` with `SuppressDelivery` appends the
  message, completes the event and frees the Session as before, but creates no
  delivery, leaves the event's `DeliveryID` empty and returns a nil delivery,
  also when it is repeated. The projection's `Delivery` still names the event
  it belongs to. Providers must consult the stored event even when the
  caller omits the flag. For a pinned explicit-only event, reject an
  unsuppressed successful final projection and direct creation of a final
  delivery with `ErrConflict`, including after completion. Leave the event,
  Session and deliveries unchanged on refusal. This protects a pinned turn
  if an older controller takes over. Ordinary unpinned events retain their
  previous behavior.
  Revision 22 adds `GitHubMutationRecord.ProvenanceJSON`, an opaque string
  that only `CreateGitHubMutationRecord` sets. A provider stores it unchanged
  and returns it from every read. `UpdateGitHubMutationRecord` ignores the
  value the caller sends, keeps the stored one and writes it back into the
  caller's record. It is never in the record's JSON. The request digest covers
  it, and a record without provenance keeps the digest it had.
  Revision 23 adds `ScanRun.RepositoryScanSpecDigest`, an opaque string that
  only `CreateScanRun` sets. A provider stores it unchanged and returns it from
  every read, including `CommitScanTaskIngestion`'s comparison of the stored
  run. `UpdateScanRun` never changes it. A run created without one keeps the
  request digest it had.
  Revision 23 also adds `ProjectFindingPatchIfCurrent`, which writes a patch
  proposal's ID, state and pull request onto a finding in one atomic step. It
  applies only while the finding is canonical and either names that proposal,
  or names none and still has the given scan run ID, and reports whether it
  applied. It never changes a dismissed, suppressed, false positive, fixed or
  resolved state, and otherwise never lowers the workflow state except from
  `patch_pending` to `open`.
  A Gateway Session that continues a reclaimed one must be named by
  `GatewaySessionSuccessorName` in `pkg/storage/v1`, because the checked reply
  route derives the same name to prove the continuation. Room Sessions keep their
  `gateway-room-v1-` prefix.
  The revision Orka requires for each part belongs to Orka, not to the
  contract.
  Orka never interprets a provider's `SchemaVersion` beyond equality: a
  provider gives its own verdict on its schema. One that can still read the
  identity of a dataset it cannot serve reports the state `incompatible`;
  such a dataset answers `Describe` and returns `ErrIncompatible` from every
  other call, committing nothing, until an operator replaces the provider or
  the dataset. One that cannot read the identity answers `Describe` with
  `ErrIncompatible`. Orka treats both as the same verdict.
- **Health checks.** `HealthCheck` reaches the dataset, not only the provider
  process, takes no write lock and is cheap: Orka probes every few seconds
  with a short deadline, so it should finish in tens of milliseconds. It
  works before binding and before the controller epoch is advanced. It
  returns nil, `ErrUnavailable` (unreachable), `ErrNotReady` (`migrating` or
  `importing`), `ErrUnauthenticated` or `ErrIncompatible`. SQLite, whose
  database the controller process holds open, runs `SELECT 1` on that
  connection.
- **Call classes.** The method catalog gives every method a call class, which
  a storage client uses to choose its deadline, retries and concurrency limit
  and a network transport uses to carry bulk transfers on their own
  connection: `control` for `HealthCheck`, `Describe` and the controller epoch,
  write watermark and operation resolution methods, which must get through
  when everything else is saturated; `background` for retention, receipt pruning and recovery
  scans; `bulk` for results, prompt result receipts, artifacts, sealed
  execution snapshots and native session records (including the turn
  finalization that carries one), which move whole bodies of up to several
  megabytes; and `interactive` for everything
  else. A fifth class, `stream`, is never assigned by the catalog: a poller,
  such as an event stream, chooses it for its reads so the number of open
  streams cannot use up the interactive limit.
- **Times.** A provider preserves every caller-supplied time exactly, to the
  nanosecond, and returns stored times in UTC. Connector consent and
  completion encryption bind `ExpiresAt.UTC().UnixNano()` into associated
  data, and usage pull-request observations key on a nanosecond time, so a
  provider that rounds to microseconds (PostgreSQL `timestamptz`, for example)
  must store the nanoseconds separately. The suite round-trips nanosecond
  times given in a non-UTC zone through Sessions, transcripts, gateway events,
  outbox projections, usage records, monitor runs, scan runs and the workflow
  families. SQLite opens its database with the driver's `_timezone=UTC`
  option, so every time column is written and read in UTC. Its queries compare
  times as text, which is correct only while every row uses one zone. The
  option does not rewrite stored rows: a database written by an earlier
  release on a host whose local zone was not UTC keeps those rows' offsets,
  and they can sort or pass a cutoff incorrectly against newer rows. Orka's
  container images run in UTC unless `TZ` is set, so this affects such
  databases only, such as local development files. Usage records are stored
  as JSON, so SQLite converts their times to UTC when it writes and reads them.
- **Records are not the wire format.** Records carry JSON tags for Orka's API.
  Persisted fields such as gateway claim ownership, lease expiry, the frozen
  Task tool policy, usage phase history, scan-run cancellation state and
  finding decision times are tagged `json:"-"`, so a provider that sends these
  structs as JSON loses them. The wire protocol (see "Wire protocol" below)
  defines its own wire records, carries every field including the `json:"-"`
  ones, and round-trips every record type in a test. `ExecutionEvent.Usage` is
  also tagged `json:"-"`: it carries the usage observation Orka derived from
  the event (see "Orka policy above the client").
- **What the wire preserves.** Nil and empty slices and maps are equivalent,
  so a caller must not tell a nil result apart from an empty one. Strings are
  valid UTF-8, and a request's strings contain no U+0000, though a response
  can carry one a provider stored (see below). Times are within 0001-01-01 and
  9999-12-31 UTC; the zero `time.Time` means "no time", and a `*time.Time`
  keeps nil apart from a pointer to the zero time.
- **U+0000.** The wire client refuses a request whose string holds U+0000
  with `ErrValidation` before sending it, and the server refuses one it
  receives, so neither reaches a provider. A provider that cannot store
  U+0000 returns `ErrValidation` and commits nothing; a provider that stores
  it returns it unchanged and never truncates. A response carries what the
  provider stored. The storage client replaces U+0000 with U+FFFD in the free
  text it stores (see "Orka policy above the client"), for every provider, so
  only an identifier can still hold it.
- **Text matching.** Case-insensitive matching folds the ASCII letters A-Z to
  a-z and nothing else: every other character, including a non-ASCII letter,
  matches only itself. A query matches as a literal substring; `%` and `_`
  have no special meaning. This holds for `SearchTranscript`, the `Query` and
  `Tags` of `ListMemories`, the `Query` of `ListMemoryProposals` and the
  `ReasonContains` filter of `ListDroppedFindings`. `ListMemories` matches
  `Query` against the content and each tag, and each of `Tags` against an
  equal tag, after trimming leading and trailing whitespace from each of
  `Tags`, dropping blank ones and counting tags equal under the fold once.
  The `Query` of `ListMemories` and `ListMemoryProposals` is
  matched without its leading and trailing whitespace. `SearchTranscript`
  splits its query into terms at whitespace outside quotes; a `'` or `"`
  starts a new term even without whitespace before it, text up to the
  matching quote is one term, and an unclosed quote runs to the end. Each
  term is matched without its leading and trailing whitespace, blank terms
  are dropped, terms equal under the fold count once, and a message matches
  when its content holds every term. SQLite folds memory tags the same way when it stores them; tags
  stored by an earlier release keep the form they were stored in.
- **Artifacts.** Requests carry an `ArtifactOwner` (namespace, Task name and
  Task UID) so the identity can grow with a Job and cleanup generation without
  another signature change. The Task UID is reserved: Orka passes it where it
  has the Task, and providers may ignore it until artifact identity is
  enforced, when an old retry must not overwrite or delete a newer Task's
  artifacts. Every provider accepts artifacts up to `MaxArtifactBytes`
  (10 MiB) and rejects larger ones with `ErrTooLarge`. `ListArtifacts`
  returns filenames in byte order. `ArtifactMetadata.CreatedAt` and
  `Message.CreatedAt` are `time.Time`; the API's JSON output keeps the format
  it had when they were strings.

### Write envelopes, operation receipts and controller ownership

These rules make retried writes safe and keep a replaced controller from
writing (#512 step 3). The types are in `pkg/storage/v1`: `WriteEnvelope`,
`RequestDigest`, the method catalog (`LookupMethod`, `Methods`),
`OperationReceiptStore`, `ControllerEpochAdvancer`, `WriteWatermarkStore`,
the errors `ErrDatasetMismatch`, `ErrOperationExpired`, `ErrOperationAborted`
and `ErrClockSkew`, and the new `ProviderInfo` fields. Both providers implement
`OperationReceiptStore`, `ControllerEpochAdvancer` and `WriteWatermarkStore`,
and check every write when it commits. SQLite does, and the shared suite's
write catalog (`storagetest`) runs the dataset, receipt, age, fence and
resolution checks for every write method, the sealed families, Task data
fences and conditional commands included.
The storage client attaches an envelope to every write (see "Envelopes in the
storage client" below), and a provider refuses a write without one with
`ErrValidation`. Production SQLite does; SQLite's package tests may still
write without one.

- **Method catalog.** Every provider method is a read, a write or an
  administrative method. Reads carry no envelope and need no stored receipt.
  Every write carries an envelope and leaves an operation receipt.
  `AdvanceControllerEpoch`, `ResolveOperation`, `PruneOperationReceipts`, the
  dataset binding writes (`BindDataset`, `DetachDatasetBinding`,
  `UpdateBindingKeyFingerprint`, `CompleteDatasetBootstrap`) and, until it is
  replaced, `SyncControllerEpochMirror` are administrative: they carry no
  envelope and are not checked against the current fence.
  Reading an inbox is two methods, the plain read `ListUnreadMessages` and
  the consuming write `ConsumeMessages`, so each is classified once.
  `IsLocked` counts as a write, because SQLite clears an expired Task lock
  when it finds one. `AdvanceWriteWatermark` is a write that both contract
  parts serve, so its catalog entry names no contract; it carries the
  envelope of the dataset that serves the provider it is called on. A contract
  test fails when a provider interface method is missing from the catalog, so
  no new method can ship unclassified. A write may also name its natural key:
  request values, such as a dedupe key or a cleanup operation ID, by which the
  provider recognizes a repeat, so running it again as a new operation
  returns the stored outcome or fails, but never repeats its effect.
- **Envelope.** `WriteEnvelope` names the dataset as `Describe` reports it,
  the issuing controller's fence for that dataset, an operation ID of at most
  256 bytes, the request digest, the controller time the operation was
  created (`IssuedAt`) and its issue order within the fence (`Sequence`).
  Every retry of an operation reuses the whole envelope. `Validate` checks the
  fields; a write without a valid envelope returns `ErrValidation`. A method
  that already takes an explicit `ControllerEpochFence` keeps it
  authoritative, and it must equal the envelope fence.
- **Checks at commit.** In the transaction that commits a write, a provider
  checks, in this order:
  1. the dataset, or `ErrDatasetMismatch`;
  2. the operation receipt. A committed receipt with the same method and
     digest returns the original outcome without the later checks, so a
     retry reads the original result even under a stale controller fence and
     changes nothing. A Task data fence carried in the context is still
     checked before the outcome is returned, so a replay after the cleanup or
     Job revocation that fence guards returns `ErrTaskDataCleanupChanged` or
     `ErrTaskJobRevoked` instead. A different method or digest returns
     `ErrDuplicateMismatch`, and an aborted operation returns
     `ErrOperationAborted`;
  3. the operation's age: `IssuedAt` more than `MaxOperationAge` (15 minutes)
     before the provider clock returns `ErrOperationExpired`, and more than
     `MaxClockSkew` (30 seconds) after it returns `ErrClockSkew`;
  4. the dataset state: `migrating` or `importing` returns `ErrNotReady`
     (an `incompatible` dataset refuses every call with `ErrIncompatible`),
     a dataset its installation has detached returns `ErrDatasetDetached`,
     and a write to a contract part migrated to another dataset returns
     `ErrDatasetMigrated`; both match `ErrNotReady`;
  5. the fence, which must equal the dataset's stored controller epoch, or
     `ErrFenced`. The provider reads it under a lock that conflicts with an
     epoch advance;
  6. the method's own preconditions.

  It then writes the change and its receipt together. A refusal commits
  nothing and records no receipt, so a later attempt is evaluated again.
- **Request digests.** `RequestDigest(method, args...)` hashes the method and
  the arguments after the context. It walks Go values, not JSON, so fields
  tagged `json:"-"` are covered outside dynamic values. It stays stable
  across additive changes and
  across a process boundary, so a network server can recompute it from the
  request it decoded: zero struct fields are left out, so a field added later
  and left unset does not change the digest; a non-nil pointer counts even
  when it points to a zero value; maps are sorted; times are UTC seconds and
  nanoseconds; and dynamic values (`any`, non-empty maps of `any` and
  `json.RawMessage`) are canonical JSON with sorted keys and every number
  kept exactly as written, so distinct numbers, such as
  `1152921504606846976` and `1152921504606847000`, never share a digest. A
  JSON null counts as absent; an empty JSON array or object is a value. A
  server that recomputes the digest must decode dynamic values losslessly,
  with `UseNumber` or as `json.RawMessage` bytes, as it must anyway to store
  them unchanged; a copy decoded into float64 is only guaranteed to match a
  typed value's floating-point numbers and integers up to 2^53, and where it
  rewrote a number it fails the digest check rather than matching another
  request.
- **Receipts.** A receipt commits with its change. A replay returns the
  original outcome and changes nothing; a provider either keeps the typed
  result with the receipt, up to `MaxReceiptResultBytes` (1 MiB) in its own
  encoding, or reads it again from the records the write made, so the replay
  carries the original result, including any identifiers the write assigned.
  Outputs the records do not hold, such as a created flag or a count, are
  always kept with the receipt. A result read again reflects records that
  changed or were deleted since, and a method whose replay can differ that
  way says so. `ResolveOperation` reports only the
  state; a caller reads a committed result by retrying with the same
  envelope. A successful write that changed nothing is a
  committed outcome and gets a receipt, so a delayed duplicate cannot act
  later, for example by releasing a lock the same Task acquired again. A
  receipt never holds plaintext protected data. A receipt may hold a sealed
  result, such as the connector credential, consent or completion a custody
  write returns; deleting, shredding or tombstoning that Connection's custody,
  or deleting its consents, clears those results in the same transaction, and
  a replay of such a write then returns `ErrConflict` without running it
  again. A provider keeps receipts for
  at least `MinReceiptRetention` (1 hour) on its own clock, which is longer
  than `MaxOperationAge` plus `MaxClockSkew`, so every retry it can still
  accept finds its receipt. `PruneOperationReceipts` removes older receipts in
  bounded batches, and `Describe` reports the retention and the result limit.
  SQLite measures receipt ages on the host's wall clock, which time
  synchronization can step back, so it keeps receipts for
  `MinReceiptRetention` plus 15 minutes and assumes cumulative clock regression
  between pruning and every later resolution never exceeds that allowance,
  including repeated steps, process restarts and host failovers. The allowance
  does not reset at each step or restart. Beyond it, `ResolveOperation`
  could report an operation whose receipt was already pruned as aborted.
- **Unknown outcomes.** When a write's outcome is unknown (`ErrOutcomeUnknown`,
  or a transport failure after the request was sent), the storage client
  retries the same envelope until its deadline and then calls
  `ResolveOperation` with the operation's `IssuedAt`. That returns the
  committed outcome, or durably records the operation as aborted so it can
  never commit later. Any controller may resolve an operation, including one
  whose fence is stale, because resolution can only prevent a change. A
  missing receipt proves nothing committed only while any receipt the
  operation could have left is still kept, so for an operation older than
  `MinReceiptRetention` minus `MaxClockSkew`, `ResolveOperation`
  records nothing and returns `ErrOperationExpired`: the outcome stays unknown
  for good, and the affected work is held for recovery. The bound uses the
  contract's minimum retention, so raising a provider's retention never
  turns a receipt pruned earlier into a false abort. Retention and operation
  ages use a durable non-regressing provider clock, or retention is extended
  by a bound on cumulative clock regression between pruning and every later
  resolution, including repeated backward steps, restarts and failovers.
  A bound on the largest individual step does not suffice. While an outcome
  cannot be settled, the client refuses new writes to that dataset with
  `ErrNotReady` and keeps trying to resolve it; an outcome found to be
  permanently unknown moves to a recovery hold on the affected work and stops
  blocking the dataset. A refusal of a retry settles only that attempt: the
  earlier attempt whose outcome was unknown may have committed and had its
  receipt pruned since, or may still commit, for example after a migration
  finishes. The operation is settled only by a replay, by
  `ErrOperationAborted` or by a `ResolveOperation` result. For one operation
  ID, a provider makes the receipt check and commit of each attempt and an
  abort recorded by `ResolveOperation` atomic with respect to one another,
  for example by claiming the operation ID first, so an operation never both
  commits and aborts. `ErrOutcomeUnknown` is
  neither success nor failure: an API handler answers 409 without a retry hint
  and tells the caller not to repeat the request, while a reconciler requeues
  using its durable operation identity. Neither reports success. An operation
  ID names one operation instance and is never derived from a durable
  identity, so an aborted instance does not block a later one. A durable
  operation run again after a restart is a new operation. Its natural key, or
  for a write such as a delete the state it changes, makes that safe; a write
  with neither, such as a send or a counter update, must not be run again
  unless the caller can observe whether the first one committed.
- **Messages, counters and chat turns.** Receipts make these retries safe: a
  replayed `SendMessage` writes back the assigned ID and creation time
  without a second message, a replayed counter update adds nothing, and a
  replayed chat-turn reservation or commit returns its original outcome.
  `ListUnreadMessages` returns the oldest unread messages of a Task's inbox,
  ordered by ID, and changes nothing. `ConsumeMessages` returns them and
  marks exactly those messages read, by ID, so a message the selection did
  not return is never marked at any isolation level; its replay returns the
  same messages, without any that Task cleanup deleted in between. Both
  return at most `MaxMessageBatch` (500) messages per call, so a longer
  backlog is read over several calls. Messages are also bounded by bytes.
  `SendMessage` refuses content over `MaxMessageContentBytes` (1 MiB) with a
  `TooLargeError` and stores nothing, and a state.v1 provider reports exactly
  that limit in `ProviderLimits.MaxMessageContentBytes`. It also refuses a
  `Namespace`, `FromTask`, `ToTask` or `ParentTask` over
  `MaxControlIdentifierBytes` (1 KiB) with `ErrValidation`, so a full batch
  carries at most 2 MiB of identifiers. A batch stops before
  the message that would take its total content past `MaxMessageBatchBytes`
  (4 MiB), and a non-empty inbox always yields at least one message. The
  batch is sized before `ConsumeMessages` marks anything, so a message left
  out stays unread for the next call, and a consumed batch with its metadata
  always fits one wire response. Orka's own message store keeps one
  `GetMessages(markRead)`, which the client maps onto the two. SQLite keeps
  the consumed IDs with the receipt and reads the messages again on replay,
  which is why a provider never reuses a message ID.
- **Client-assigned identities and times.** Before computing a write's
  digest, the storage client gives a transcript message without an ID a
  UUIDv7 (in `AppendMessages`, `AppendMessagesWithLock` and
  `CommitSessionTurn`), a memory or memory proposal without an ID one in the
  `mem-` or `mprop-` form, and a dropped finding without an ID a `drop_`
  hash, and fills their zero creation times, and a message's, with the
  operation's `IssuedAt`. Every retry therefore sends the same request, and
  no provider clock or ID generator decides what Orka stores. A transcript
  message that already has an ID is the caller's natural key and keeps a zero
  timestamp, because a provider matches a repeat of it without comparing a
  zero timestamp. Finding IDs are already derived from fingerprints. A
  provider still fills a value that a caller bypassing the client leaves
  empty.
- **Result and artifact replacement order.** A whole result or artifact file
  is replaced in issue order, not commit order. A write's order stamp is the
  `(Fence.Epoch, Sequence)` of its envelope, and `SaveResult` or
  `SaveArtifact` replaces the stored object only when its stamp is greater.
  An older write still succeeds and leaves its receipt but changes nothing,
  so a delayed retry never restores older bytes, such as an unsanitized patch
  over its sanitized replacement. A delete removes the stored stamp with the
  object, so a later save stores a new object whatever its stamp; a
  Task-scoped writer is kept from writing after the Task's cleanup by the
  Task data fence. Identity is unchanged: a result is keyed by namespace and
  Task name, and an artifact by namespace, Task name and filename, whatever
  the Task UID. Results are limited to `MaxResultBytes`, the API's 10 MiB,
  which a state.v1 provider reports in `ProviderLimits.MaxResultBytes`, and
  so is the data of a prompt result receipt. SQLite stores the stamp with
  each result and artifact; rows written before schema version 5 have the
  stamp (0, 0), which every enveloped write exceeds.
- **Controller ownership.** Kubernetes decides which controller may act. Each
  dataset holds its own controller epoch, which `AdvanceControllerEpoch`
  moves to the exact record the Kubernetes compare-and-swap produced. The
  request also carries the installation identity (`InstallationID`); Orka
  passes the UID of the installation's ControllerEpoch object. The advance
  only moves forward. A lower epoch or another installation returns
  `ErrFenced`, a repeat of the stored epoch with the same holder and request
  digest succeeds, any other record at the same epoch returns `ErrConflict`,
  and forward jumps are allowed. A detached dataset returns
  `ErrDatasetDetached`. A refused advance commits nothing. A dataset that
  belongs to no installation records the installation of its first successful
  advance, including a repeat of the stored epoch; that installation owns the
  dataset at switch generation 0 until it binds the dataset itself (see
  "Installation binding"). The advance
  waits for fenced writes in progress, and once it returns, no write with an
  older fence commits, however long it was delayed. At takeover Orka
  acquires the epoch in Kubernetes. The full protocol, including acknowledgement
  tracking, for each storage contract is:
  1. stops for recovery if the contract is served by another dataset than the
     one that acknowledged it before, because that is a storage switch;
  2. reads the write watermark the dataset holds, once per distinct dataset,
     and stops for recovery if it is lower than any contract acknowledged on
     that dataset, because the store lost acknowledged writes or was restored
     from an older copy;
  3. advances the dataset, once per distinct dataset, with the exact record
     the compare-and-swap produced, the ControllerEpoch UID and
     `AcknowledgedEpoch` set to the last durable acknowledgement. The provider
     checks its stored epoch against this floor atomically with the advance,
     before changing any epoch or installation. An absent epoch counts as
     zero. A lower stored epoch returns `ErrNotReady` without changing
     anything, and Orka stops for recovery. Every later takeover supplies the
     same acknowledgement until a new one is recorded, so a controller crash
     cannot erase the rollback evidence; checking only `Previous` after an
     advance would lose that evidence on the next advance;
  4. records the new acknowledgement in Kubernetes, in the ControllerEpoch
     status until an installation record exists;
  5. opens that contract's fence for writes.

  A dataset whose advance is refused for any other reason stops the manager.
  "Durability, switch detection and recovery holds" below describes the
  record and the holds.

  Each dataset's fence opens independently, and a write waits only for the
  fence of the contract that serves it (`MethodInfo.Contract`), so an
  artifacts outage at takeover does not stop state writes. This is safe
  because no transaction spans the two contracts and each store checks its
  own fence at commit. Until a store's own advance, the replaced controller's
  delayed writes can still commit there, but the successor does not write
  that store until then, so each store has one writing controller at a time.
  `CurrentFence`, which Kubernetes mutations and the explicit-fence store
  methods use, opens with the state dataset's fence. Kubernetes-only
  mutations keep using the Kubernetes fence.
- **Single writer and schema migration.** A store refuses writes under any
  fence but its current one, and a dataset bound to one installation refuses
  another installation's advance. A schema change moves the dataset to
  `migrating` under the same lock as an epoch advance, so writes in progress
  finish first and later new writes return `ErrNotReady` until the dataset is
  `ready` again; a replay of a committed operation is still served. A crash
  during migration leaves the dataset `migrating`. While the dataset is not
  ready, `ResolveOperation` returns an outcome it already holds and otherwise
  returns `ErrNotReady`, recording nothing. A provider that imports a dataset
  either carries its operation receipts and aborted records with it or gives
  the imported dataset a new dataset ID, so a resolution can never report a
  committed operation as aborted. `Describe` reports the state. SQLite keeps
  its process lock as well. "Writer exclusivity and schema migration for
  adapters" below lists what a network provider does instead.
- **Lease clocks.** A provider decides a lease only by comparing times passed
  in the same request with stored times that came from requests. It never
  compares a caller's time with its own clock. Leases are therefore decided on
  the controller clock, and the commit-time fence makes an early reclaim after
  a takeover harmless: a new controller whose clock is ahead may reclaim a
  lease early, but the old holder can no longer commit, and one whose clock
  is behind resumes the work up to twice `MaxClockSkew` later. A request's
  times are fixed for the operation and covered by its digest, so a retry is
  judged at the original request time, even when it arrives after the lease
  has expired. That is harmless because the write is checked against the
  owner's identity as well as the expiry: if another owner has taken the
  lease in the meantime, the retry is still refused. Gateway claims, outbox
  claims and gateway message admission carry the request time and lease they
  need, and
  `FreezeGatewayEventTaskRuntimeAllowedTools` refuses a zero request time
  with `ErrValidation` rather than judging the claim on its own clock. Chat
  turns and Session locks carry them too: `AcquireChatTurnRequest` and
  `CommitSessionTurnRequest` have `Now` (and the reservation's `ExpiresAt`);
  `AppendMessagesWithLock`, `UpdateTokenCountsWithLock`,
  `ReleaseLockWithTokenUsage` and `EnsureSessionSoulWithLock` take a
  `SessionOwnerWrite` with the lock owner and `Now`; and `AcquireLock`,
  `IsLocked` and `DeleteSession`, which reclaim or respect an expired chat
  turn or transient lock, take `now`. A zero request time returns
  `ErrValidation`. `PrepareSessionCleanup` and `CompleteSessionCleanup` judge
  the locks at the intent's `PreparedAt`. Session mutation leases and prompt
  attempts are Kubernetes resources and keep the controller clock there. The
  shared suite decides every lease at request times months away from the
  wall clock, so a provider that consults its own clock fails it.
- **Provider clock and skew.** The provider clock is used only for operation
  age and the future-skew check, receipt and tombstone retention,
  `ObservedAt`, and informational times the provider assigns when a caller
  leaves them zero, plus connector completion expiry checked inside
  `CommitSealedConnectorCompletion` at commit time. That expiry is a
  redemption deadline, not a controller-owned lease: both the request time
  and the provider's current time must precede it, so a stalled commit
  cannot redeem an expired completion. In SQLite the provider clock is the
  controller's, so the two never differ. For a separate store, the storage
  client estimates the offset from `ObservedAt` as
  `ObservedAt - (sent + received) / 2`, uncertain by half the round trip,
  when the leader starts and every minute after
  (`ClockMonitor`). While the offset exceeds `MaxClockSkew` (30 seconds) even
  at the edge of that uncertainty, it refuses new writes to that dataset with
  `ErrNotReady` and logs it, and it resumes them when a later check finds the
  clocks back within bounds; it never restarts the controller over skew. A
  provider that does not report `ObservedAt` is not checked. A provider also
  refuses an `IssuedAt` more than `MaxClockSkew` in its future with
  `ErrClockSkew`, which catches a fast controller clock without the check.
  Which clock owns each time:

  | Time | Clock |
  | --- | --- |
  | Chat turn reservations, Session locks, gateway and outbox claims, gateway message expiry | Controller, in the request |
  | Session mutation leases and prompt attempts | Controller, in Kubernetes |
  | Operation age, future skew, receipt and tombstone retention, `ObservedAt` | Provider |
  | Connector completion expiry, at commit | Both: the request time and the provider's current time must precede it |
  | Creation times of messages, transcript messages, memories, proposals and dropped findings; execution event times | Controller, filled by the storage client |
  | Other record times a caller leaves zero, such as artifact, result, monitor and security times | Provider, informational only |
- **Durability and lost writes.** A nil error means the change and its
  receipt survive what the provider's `DurabilityClass` promises: an
  automatic switch loses no acknowledged write under `synchronous-replicated`;
  `local-fsync` survives a host crash; `local-buffered`, the SQLite default,
  may lose the latest writes in a host crash; and `async-replicated` may lose
  acknowledged writes in a switch. `Describe` reports an `Incarnation` that
  changes when the database may have restarted or switched. After a change,
  Orka validates the dataset again and checks that the store still holds the
  current epoch. After a potentially lossy switch, an `async-replicated`
  provider itself refuses new writes and missing-receipt resolution with
  `ErrNotReady`, recording no abort, from the moment the new incarnation can
  serve requests until an operator explicitly acknowledges that incarnation
  after recovering or holding the affected work. The provider enforces this
  gate atomically with write commits and missing-receipt checks; an Orka
  `Describe` check, even immediately before resolution, cannot close the race.
  A retained receipt may still return its known outcome. Acknowledgement
  permits new work but does not prove that a pre-switch operation aborted:
  a missing pre-switch outcome remains unknown unless independently recovered,
  even after the gate opens. Orka stops affected work until recovery and never
  repeats it as a new operation merely because the switch was acknowledged.
  Orka also checks each dataset's write watermark after every change and
  holds the installation when the dataset lost acknowledged writes, and it
  holds the installation when it sees an `async-replicated` dataset's
  incarnation change; that hold adds to the provider's gate and does not
  replace it. See "Durability, switch detection and recovery holds" below.
- **Detection and recovery holds.** Orka detects missing or conflicting
  records at three levels. At the dataset level, a store's epoch is below its
  Kubernetes acknowledgement, or its write watermark is below the value
  Kubernetes recorded, which also catches a restore from an older copy with
  the same identity; such a signal places a recovery hold on the whole
  installation. At the operation level, an outcome cannot be settled, and the
  storage client refuses new writes to that dataset until it is. At the
  record level, a Kubernetes record requires a store record that is missing
  or different, such as a settling prompt attempt without its result receipt;
  such a signal holds only the affected Task, with a
  `StorageRecoveryRequired` condition (see "Record holds" below). Held work
  makes no side effects, is never retried as a new operation and never
  reports success. An operator releases a hold explicitly after recovery.
- **Store halves of the Kubernetes control protocols.** Session turn
  creation, finalization and projection activation, outbox enqueue, claim and
  completion, Session cleanup preparation and completion, prompt result
  receipts and gateway Task cleanup receipts are store writes inside protocols
  that Kubernetes drives. Each commits only under the current fence, so a
  delayed step from a replaced controller is refused. A step whose response
  was lost is retried safely through its operation receipt. A step run again
  by a successor controller as a new operation is safe only where the
  catalog names a natural key for it or the step is idempotent by the state
  it changes, as an outbox claim or a receipt deletion is; Session cleanup
  preparation has no natural key, because after completion it records a new
  intent. Session turn creation and finalization are recognized by the turn
  key, and projection activation is idempotent by the state it changes. SQLite
  also checks the fence each Session turn step carries against the dataset's
  controller epoch when it commits. "Kubernetes control protocols" below lists
  each protocol step by step.
- **Execution event dedupe keys.** A repeated dedupe key returns the stored
  event only for a request with the same Task, Session and tool call;
  anything else returns `ErrDuplicateMismatch`, so a reused key is not
  dropped silently. A field left empty on either side matches. The key is
  scoped to the stream, so the stream needs no comparison. The type, content and summary may differ: competing outcomes
  of one step, such as a completion and a failure, share one key so the first
  durable outcome wins, and an event derived again after a restart may be
  redacted differently.

### Installation binding

Each dataset records the one installation that owns it, written once, so a
second installation can never claim a dataset another one bound and a dataset
the installation has left refuses writes (#512 step 5). The types are in
`pkg/storage/v1`: `DatasetBindingStore`, `DatasetBinding`, `BindMode`, the
request types, `BindingConflictError` and `ErrDatasetDetached`. Both providers
implement it, `Describe` reports the binding, and the shared suite checks it.
Orka calls only `CompleteDatasetBootstrap` so far, at SQLite startup, and does
not bind datasets yet: the Kubernetes installation record that names each
dataset, the create-once startup protocol and the checks on every restart come
later.

- **State.** A dataset is unbound, bound or detached. `BindDataset` records the
  installation ID, the UID of the installation record that bound it, the
  storage switch generation and the snapshot key fingerprint (an equality-only
  identifier Orka derives from the key; never key material). The first
  controller epoch advance on an unbound dataset records its installation too,
  without a record, at switch generation 0, so a dataset an installation
  already advanced stays that installation's and is bound by it later.
- **Create once.** Moving a dataset from unbound to bound is atomic and
  linearizable with every other call on it. A repeat with the same
  installation, record UID, generation and key fingerprint returns the stored
  binding, whatever the mode. A dataset that belongs to another installation
  returns a `BindingConflictError`, which matches `ErrConflict` and carries the
  stored binding, so the caller can tell another installation, another record
  and a detached dataset apart without another read.
- **Modes.** `fresh` needs a new dataset (origin `new`) holding no record of
  any kind, including control records such as a controller epoch, whose
  bootstrap has not completed; a dataset an advance has reached is never
  fresh. `embedded` is accepted only by an embedded
  provider that opened the dataset under its process lock, in any bootstrap
  state; others return `ErrValidation`. `migrated` needs an imported dataset
  whose import finished. Those three need the dataset unclaimed: unbound, or
  recorded only by the same installation's advance. `adopt` also accepts a
  dataset the same installation detached at a lower generation, and `rebind`
  moves a dataset the installation already owns (bound, detached or recorded
  by its advance) to a higher generation. The generation never moves backward for a dataset.
- **Detach.** `DetachDatasetBinding` records that the installation left the
  dataset at a higher generation, keeping its installation and key
  fingerprint. A detached dataset refuses every write that carries an
  envelope, and the controller epoch advance, with `ErrDatasetDetached`.
  Reads, replays of committed operations, `ResolveOperation` and receipt
  pruning still work, because none of them can make a new change, and only
  `adopt` or `rebind` binds it again.
- **Key fingerprint.** `UpdateBindingKeyFingerprint` is a compare-and-swap on
  a bound dataset's fingerprint, for a key rotation Orka has already proved by
  authenticating the dataset's sealed records under the new key.
- **Bootstrap.** `CompleteDatasetBootstrap` records that the dataset finished
  its first start, and `Describe` reports it in `Bootstrap.Complete`. It
  never reverts, so a completed dataset is never bound `fresh` and never
  receives a newly minted key. SQLite startup calls it with the dataset ID
  once the storage client has activated the snapshot key.
- **Authority.** The binding writes are administrative and `GetDatasetBinding`
  is a read: no envelope and no fence. `BindDataset` establishes identity
  before any fence exists. A delayed detach cannot undo a later change,
  because the switch generation only increases. The key fingerprint changes
  by compare-and-swap on the fingerprint itself, so a delayed key update is
  refused only while the binding does not hold that update's expected
  fingerprint again; a caller therefore never returns a binding to a
  fingerprint it held before under the same record and generation, and
  rotates to a new key or rebinds at a higher generation instead. A later
  layer replaces the fingerprint comparison with a key revision before any
  caller rotates keys. Binding a
  dataset records its installation as the advance does, so the advance then
  accepts only that installation and `SyncControllerEpochMirror` is refused.
- **SQLite.** The binding lives in the `store_dataset` row (schema version 3 and later).
  Every binding method runs in one transaction that reserves the writer, and a
  successful call checkpoints the WAL before it returns, as dataset identity
  does. A checkpoint that fails after the commit returns `ErrOutcomeUnknown`,
  and repeating the identical request synchronizes again. A row whose binding columns contradict one another is refused when the
  store opens, never repaired.

### Durability, switch detection and recovery holds

A nil error means the change and its operation receipt survive the failures
the provider's `DurabilityClass` promises. What Orka does after it sees the
serving database restart or switch depends on the class:

| Class | Provider or controller restart | Database restart | Host or disk loss | Automatic database switch | After a detected restart or switch, Orka |
| --- | --- | --- | --- | --- | --- |
| `synchronous-replicated` | Survives | Survives | Survives on the replica | Loses no acknowledged write | Checks the dataset again and continues |
| `local-fsync` | Survives | Survives | Survives a host crash, not a disk loss | None | Checks the dataset again and continues |
| `local-buffered` | Survives | Survives | A host crash may lose the latest acknowledged writes | None | Checks the dataset again and continues |
| `async-replicated` | Survives | Survives | May lose recent acknowledged writes | May lose acknowledged writes | Holds the installation until an operator acknowledges it |

**Settings behind each class.**

- SQLite: WAL with `synchronous=NORMAL`, the default, is `local-buffered`;
  `synchronous=FULL` is `local-fsync`. A sync on every commit can slow the
  single writer on network-attached volumes, so the default is unchanged.
- PostgreSQL: `synchronous-replicated` needs `fsync = on`,
  `full_page_writes = on`, `synchronous_commit = on` (or `remote_apply`) for
  every adapter transaction, which the adapter sets per transaction, and a
  synchronous standby (`synchronous_standby_names`, or a managed service's
  documented synchronous high availability). An adapter checks the settings
  it can see at startup (`SHOW synchronous_commit`, `fsync`,
  `full_page_writes`, `synchronous_standby_names`) and never declares
  `synchronous-replicated` when one of them fails. High availability its role
  cannot observe is operator-declared configuration.
- Azure Database for PostgreSQL flexible server with zone-redundant or
  same-zone high availability acknowledges a commit once the standby has
  persisted its log, which matches `synchronous_commit = on`, so it is
  `synchronous-replicated`. Its server admin is not a superuser and cannot see
  replication details, so the class follows the server's documented
  high-availability setting. A server without high availability (including
  Burstable) has no automatic switch and is `local-fsync`.
- CloudNativePG is `synchronous-replicated` with
  `.spec.postgresql.synchronous` and `dataDurability: required`, and
  `async-replicated` otherwise.
- Read replicas never serve `state.v1` reads. Point-in-time restore and
  geo-restore create a server with older content and the same dataset
  identity, so they are never an automatic path; the checks below hold the
  installation after one.
- Under synchronous replication, a commit can be visible to other sessions
  before the standby confirms it. An adapter therefore answers a replay or a
  `ResolveOperation` call from a transaction that writes, so its answer is
  never an outcome a failover could still lose.

**Write watermark.** `WriteWatermarkStore` gives every dataset a counter that
only fenced writes increase: `AdvanceWriteWatermark` adds one and returns the
new value, and `GetWriteWatermark` reads it. SQLite keeps it in the dataset's
identity row, so a copy of the file keeps the value it had when it was taken.

**What Kubernetes records.** The ControllerEpoch status holds, for each
storage contract, the dataset that serves it, the controller epoch that
dataset acknowledged and the highest write watermark it acknowledged
(`status.storageEpochs`). Orka writes an entry only after the dataset returned
success, never lowers an epoch or watermark for the same dataset, and refuses
every write to the record under a fence other than the epoch the object
holds. The status sync of a later epoch carries the record across. It moves
into the installation record once that exists.

**Checks.** At takeover, the epoch manager compares each dataset with the
record before it advances the dataset or opens the contract's fence (see
"Controller ownership" above). From then on, about once a minute, it
describes each dataset that has passed, without waiting for datasets that
are still unreachable, and compares its incarnation with the last one
checked, starting with the one described before the takeover advanced it. When the
dataset's incarnation changed, the manager closes the fences of the
contracts it serves until it has been checked again, and a passed check
reopens only those whose acknowledgement is recorded; once it is ready, the
manager checks that the dataset still holds this controller's epoch and at
least its acknowledged watermark, and holds the installation for an `async-replicated`
dataset whatever it holds. It then advances the watermark with a fenced
write through the storage client and records the new value once the dataset
returned it. A value that is not above the recorded one also means the
dataset lost writes. SQLite runs in the controller process, so its
incarnation changes only when the controller restarts, and a host crash
looks like a restart; the takeover checks against the recorded epoch and
watermark are what detect such a loss, and a restore from an older copy.

**Startup order.** The controller opens SQLite under its process lock,
activates the snapshot key and completes the dataset bootstrap before the
controller epoch manager takes over. Activating the key only reads: it
authenticates every retained sealed record. Completing the bootstrap is an
administrative flag that never reverts. Neither waits for a write fence or is
stopped by a recorded hold, so a restored dataset is bootstrapped first and
then held by the takeover, and no other write reaches a dataset before its
fence opens.

**Installation hold.** A check that fails closes every fence at once and
then records a hold in `status.storageRecovery`, with its ID, reason (`EpochRegressed`,
`WatermarkRegressed`, `DatasetChanged` or `UnsafeSwitch`), contract, dataset
and the acknowledged and stored values, and sets the `StorageRecoveryRequired`
condition. While it is recorded, every contract's write fence and
`CurrentFence` refuse with an error that matches `ErrNotReady` (and
`store.ErrStorageRecoveryRequired`), so the storage client refuses every
write, control-store changes stop, no Task Job is created and no Task reports
success; reads continue. A Task reports success in its phase, in the workload
outcome it records, and in the state or outcome of its ACP execution, which a
Task whose delivery failed or was cancelled keeps under a failed or cancelled
phase; every status write that newly reports success on any of these waits
for the hold. The storage client checks the fence again before
each retry, so a write whose first attempt came before the hold is not
retried into the held dataset: it is refused, or resolved when its outcome
is unknown. A call or retry horizon that ends while a retry waits for the
fence ends the retries as it does between attempts: the write returns the
last attempt's error, or is resolved when an attempt's outcome was unknown.
The hold is recorded under the controller epoch mutation
interlock that control-store changes take, and that interlock refuses every
change while a hold is recorded, so a change in progress finishes before the
hold and none commits after it, also under a fence obtained before the hold.
Task Jobs also
wait while any contract's fence is closed, so a restarted controller starts no
work before every dataset passed its takeover checks, and `CurrentFence` waits
whenever the state fence is closed. The `orka_storage_recovery_hold` metric is 1 with the reason.
A restarted controller reads the hold and stays held: it checks and opens
nothing, and only advances each dataset that still serves the contract it
acknowledged, so a replaced controller cannot write to it. Each such advance
supplies the dataset's acknowledged epoch as `AcknowledgedEpoch`, so a
dataset that lost that epoch refuses it and keeps the evidence until the
hold is released. An advance that fails with an error a retry may fix, such
as a dataset that does not answer yet, is tried again while the hold lasts. A check after a
restart or switch that cannot read the dataset is not a pass: the fences of
the contracts the dataset serves stay closed until a later check finishes. An operator releases the hold,
after the recovery procedure, by setting the
`storage.orka.ai/recovery-acknowledged` annotation of the ControllerEpoch to
the hold's ID. The controller then records the epoch and watermark each
dataset holds now as acknowledged and clears the hold in the same update,
without advancing anything first, so every advance keeps supplying the
recorded acknowledgement as its floor; each contract's fence opens again once
its dataset passes the takeover checks against the new record. An annotation naming another hold releases
nothing. A hold removed from `status.storageRecovery` without that
annotation is recorded again with the same ID, because the takeover checks
cannot detect again a switch of an `async-replicated` dataset that kept its
epoch and watermark; a controller that restarts before it records the hold
again no longer knows it (see **Not yet covered**). Meanwhile every fence
stays closed, and each held dataset is still fenced: an advance the dataset
has not answered yet is tried again. A hold that leaves the record after the annotation
named it, without the controller releasing it, opens no fence before the
takeover checks pass. A release retried after its update committed but its response was
lost succeeds when the record, under the same controller epoch, shows
exactly that release: no hold, the acknowledgement of that hold, the
condition the release set and the acknowledgements it recorded; any other
record still refuses it. A dataset that passed its own checks opens its fence without
waiting for the others, so another dataset's hold can close a fence that was
already open.

**Record holds.** A Kubernetes record that requires a store record the
store no longer holds, or holds with other content, holds only the affected
object. Recovery does this for a settling prompt attempt whose result
receipt is missing or conflicts (P5 in "Kubernetes control protocols"
below): the Task gets `StorageRecoveryRequired=True` with reason
`MissingRecord` or `ConflictingRecord`, and the message names the record,
its key, the digest Kubernetes recorded and a hold ID derived from them.
Recovery writes the condition under its controller epoch, and only while the
PromptAttempt is as recovery read it and still `Settling`. A write from a
replaced controller that the API server applies late carries the Task's
earlier resourceVersion, so it lands only before that resourceVersion next
changes. The successor's terminal epoch write releases such a hold once
recovery settled the attempt from its record: after it recorded success from
the restored receipt, or recorded the outcome as unknown while the store
holds a receipt matching the attempt's own settling operation, as for an
attempt in workspace validation whose receipt recovery found but whose
completion the journal no longer showed. While held, the prompt is not run
again, the attempt stays `Settling`, the outcome is not guessed, success is
not reported and nothing is deleted.
When the record is found again, after a restore, the condition becomes
`False` with reason `RecordFound` and recovery settles the Task from it. An
operator who cannot restore it sets the Task's
`storage.orka.ai/recovery-acknowledged` annotation to the hold ID; recovery
then records the outcome as unknown, as it did before record holds existed,
and the condition becomes `False` with reason `RecoveryAcknowledged`. An
annotation naming another hold releases nothing. The Gateway Task admission
policy admits an update of a Gateway-owned Task that changes only this
annotation, from a user who may also update that Task's status. A recovery
pass that starts while the installation is held acts on no Task, and one
already under way changes a Task's record hold condition only through the
same admission as Job creation, so record holds are placed and released once
the installation hold clears. Recovery keeps acting on a held Task that is
marked for deletion, without replaying its prompt, so the deletion completes
once the hold is released.

**Not yet covered.** Record holds for a finalized turn without its store
record and for reclamation without the turn cleanup receipt come with the
Session turn protocols (P2 and P6). Once workspace validation records a
delivery transition, the PromptAttempt no longer carries the settling
digest, so a receipt is checked only against its own settling operation: a
receipt replaced with another result and a matching digest is not detected.
That needs the settling digest kept on the PromptAttempt across delivery
transitions. Such a late hold write is not yet released on a Task restored
under a new UID, or when the store loses the receipt again after recovery
found it and before its terminal epoch write; there the Task reports the
hold while its outcome stays the one recovery settled. Detecting a restart
or switch of an `async-replicated` dataset that happened while no controller
ran needs the incarnation recorded with the acknowledgement, and so does
keeping an installation hold across a controller restart when it was
removed from `status.storageRecovery` without being acknowledged.

**Shared suite.** `storagetest.WithDurability(DurabilityHarness{Restart,
Failovers, HoldWrites})` checks, for every write in the write catalog, that after a
restart and after each declared failover the change, its receipt, the
dataset's identity, controller epoch, installation and watermark survive, and
a replay changes nothing. The receipt is resolved before the replay, so a
receipt the switch lost fails the case before a replay can record it again. Each failover must change the incarnation. Before
each failover, `HoldWrites` keeps watermark writes waiting inside the
database, and the suite checks that they were in flight when the switch
began. Each must then settle through `ResolveOperation` as its error said.
A write that returned nil survives. One refused with `ErrUnavailable` or
`ErrNotReady` settles as aborted, because those errors tell the caller
nothing committed and it may repeat the action as a new operation. A
provider that cannot rule out the commit returns `ErrOutcomeUnknown`, and
only such a write may settle as committed or aborted. The watermark counts
exactly the committed writes, and an aborted write that arrives late is
refused. A `local-fsync` or `local-buffered` provider declares no
failover, and a `synchronous-replicated` one declares at least one. An
`async-replicated` provider declares none either: its switch may lose
acknowledged writes, which these cases do not allow, and Orka holds the
installation after one. SQLite supplies `Restart` by closing and reopening its file.

### Kubernetes control protocols

The Kubernetes control store (`store/kube`) runs four protocols whose store
half is a `state.v1` family: outbox delivery (P3), Session cleanup (P4),
prompt result receipts (P5) and Gateway Task cleanup receipts (P7).
Controller ownership (P1) is the takeover sequence in "Controller ownership"
above. Session turn open and finalization (P2) and Task reclamation barriers
(P6) are not written up here yet.

In the tables, K is a Kubernetes step and S a store step. Every store step
is a write with an envelope, so it commits only under the current fence, and
a replay of the same operation returns its original outcome. The idempotency
key says how a step run again as a new operation, for example by a successor
controller, is recognized; where a step has none, its protocol says why
running it again is safe or why Orka does not. When the storage client cannot
settle a step's outcome, the protocol's caller sees `ErrOutcomeUnknown`,
reports no success and goes on as each protocol says below. The shared
suite's `protocols` family drives each store half step by step: it loses
store steps' responses and retries them, runs them again as new operations,
replaces the controller between steps, and delivers steps the replaced
controller issued after the takeover.

**P3. Outbox projection delivery.** The ACP outbox projector delivers Task
status projections. `store/kube` checks the Kubernetes controller epoch
around each store step.

| Step | Side | Operation | Idempotency key |
| --- | --- | --- | --- |
| 1 | S | `EnqueueOutboxProjectionRecord`, alone or inside Session turn finalization | Projection ID and payload digest |
| 2 | S | `ClaimOutboxProjectionRecords(fence, worker, lease, now)` | The state it changes: a claim leases only due or expired records |
| 3 | K | Apply the projection's terminal phase, execution and delivery status to the Task | None; applying it again writes the same terminal status |
| 4 | S | `CompleteOutboxProjectionRecord(id, expected version, lease owner, operation ID and digest, new state)` | Operation ID and digest |

A claim is bounded so its leased records always come back in one response. A
record counts its payload, last error and every identifier, digest and state
it carries (`OutboxProjectionClaimBytes`) as the claim returns it. Enqueue
bounds the payload by `MaxOutboxPayloadBytes`, identifiers by
`MaxControlIdentifierBytes` and completion bounds the last error by
`MaxControlReasonBytes`, so a record counts at most about 4.03 MiB and always
fits a claim of its own. A claim stops before the record that would take it
past `MaxOutboxClaimBytes` and leases nothing beyond it, and it always leases
at least one due record when one exists. The remaining fields of a record are
fixed-size, so a full claim of 500 records stays under the wire's 16 MiB
message limit.

- A lost claim response is retried with the same operation and returns the
  same claim. A claim whose outcome stays unknown only delays its records
  until the lease expires; a new claim before then finds nothing due.
- The projector claims again on its next pass, so a claim or completion
  whose outcome stays unknown is settled then: a completed projection is no
  longer due, and an uncompleted one is claimed again once its lease expired.
- A controller that stops after step 3 leaves the claim to expire; the
  successor claims again, applies the projection again, which rewrites the
  same terminal status with a new transition time, and completes.
- A delayed step 4 from the replaced controller returns `ErrFenced`, and the
  successor's claim and completion stand.
- Store obligations: a claim returns only due or expired records; a
  completion requires the exact version, lease owner, operation ID and
  digest; a completion run again returns the stored projection.

**P4. Session cleanup, including Gateway retention cleanup.** Session
deletion and Gateway transcript retention reclaim a Session.

| Step | Side | Operation | Idempotency key |
| --- | --- | --- | --- |
| 1 | S | Read the intent, or the completion; a completion for the same operation means: verify the Kubernetes records are absent and stop | — |
| 2 | S | `PrepareSessionCleanup(intent)`: the operation ID and digest, the expected Kubernetes versions and UIDs, and the BranchClaim expectations | Namespace, Session and operation, while the intent is pending |
| 3 | local | Retire the resident runtime, outside the epoch interlock | — |
| 4 | K | Delete the BranchClaims, the Session Lease and the RuntimeSessionControl with exact UID and version preconditions, and check they are gone | Exact UIDs and versions |
| 5 | S | `CompleteSessionCleanup`: delete the transcript, Session row and intent, write the completion and archive turn cleanup receipts, in one transaction | Namespace, Session, operation ID and digest |

- From step 2 on, the intent refuses new work on the Session in the
  transaction of each write: transcript appends, Task locks, chat turns and
  turn commits return `ErrConflict`, and Gateway admission returns
  `ErrGatewaySessionCleanupPending`. `HasSessionCleanupFenceForUID` fences the
  Session UID.
- The intent covers the crash window between the Kubernetes deletes (step 4)
  and the transcript delete (step 5): a successor's `ResumeSessionCleanups`
  runs every intent again under its own fence, with the operation ID the
  intent holds.
- A lost step 5 response is retried; once the intent is gone, the next run
  finds the completion for the same operation in step 1 and stops.
- A delayed step 2 or step 5 from the replaced controller returns
  `ErrFenced`. Step 2 depends on this: once the cleanup completed it has no
  natural key, and only step 1 keeps Orka from preparing it again.
- Store obligations: preparation returns the pending intent for the same
  operation and refuses another operation while one is pending; completion
  is idempotent; the intent check runs in the transaction of every write it
  blocks; a completion keeps fencing the Session UID and reserves the name of
  a Session with a Kubernetes identity. A transcript-only Session, which has
  none, may be created again, which removes its completion.
- A Kubernetes record that reappears after a completion, such as a
  RuntimeSessionControl, fails the cleanup with `ErrConflict` and deletes
  nothing.

**P5. Prompt result receipt before settling.** The ACP dispatcher settles a
completed prompt.

| Step | Side | Operation | Idempotency key |
| --- | --- | --- | --- |
| 1 | S | `SavePromptResultReceipt(attempt ID, operation ID and digest, result)` | Attempt ID; a receipt is immutable |
| 2 | K | Move the PromptAttempt from `Running` to `Settling`, recording the same operation ID and digest | The attempt's expected version, operation ID and digest |
| 3 | S | `SaveResult` | The Task; a write replaces the result only with a later issue stamp |
| 4 | K | Settle the attempt, then deliver | The attempt's expected version, operation ID and digest |

- A successor repairs a result write interrupted after step 2 by reading the
  receipt and running step 3 again.
- The dispatcher does not run step 1 or step 3 again itself when its outcome
  stays unknown, and reports no success. A Session Task's prompt is recorded
  as unknown at once; a standalone Task waits for recovery after the next
  takeover, which records an attempt still `Running` as unknown and repairs
  step 3 from the receipt for one already `Settling`. An attempt whose
  workspace validation had started is settled only when the journal records
  the prompt's completion, and otherwise its outcome is recorded as unknown;
  either way the validation, which recovery cannot finish, ends as a
  delivery conflict.
- A delayed step 1 or step 3 from the replaced controller returns
  `ErrFenced`.
- Step 2 moves a PromptAttempt to `Settling` only after its receipt was
  stored, so a missing receipt, with no result that matches the recorded
  digest, or a receipt that differs from the recorded digest, holds the Task
  (see "Record holds" above), also when the journal already records the
  prompt's completion. Workspace validation starts while the attempt is still
  `Settling` and records a later operation on it; from then on the receipt is
  checked against its own settling operation, and a missing one holds the
  Task whatever result is stored. An attempt that reached `Settling` another
  way never had a receipt, and its recovery is unchanged. Recovery reads the
  receipt record itself: a step 1 replay answered from its operation receipt
  does not show that the record is still stored.
- A repair whose result write ends with its outcome unknown ends that
  recovery pass without success; the next pass writes the receipt's result
  again as a new operation, which replaces the result with the same bytes.

**P7. Gateway Task cleanup receipts.** Gateway retention removes the Tasks
of compacted events.

| Step | Side | Operation | Idempotency key |
| --- | --- | --- | --- |
| 1 | S | `MaintainGatewayRecords` compacts terminal events past retention and writes a `GatewayTaskCleanupReceipt` for each event's Task | The state it changes: compaction run again finds nothing left to compact |
| 2 | K | Request ordinary deletion of the exact Task UID the receipt names, and prove with an uncached read that it is gone | Task UID precondition |
| 3 | S | `DeleteGatewayTaskCleanupReceipt` | The state it changes: deleting a missing receipt succeeds |

- A delayed step 1 from the replaced controller returns `ErrFenced` and
  leaves the event, so the successor's own compaction writes the receipt.
- A delayed step 3 returns `ErrFenced`; the successor deletes the receipt
  itself once it proved the Task gone.
- A Task with no event, tombstone, receipt or archive is never deleted.

**Grouped writes.** Each grouped write commits all of its parts or none. The
shared suite's `grouped-writes` family makes the part a provider would write
last fail and checks that no part is visible: an execution event and plan
update whose usage observation reuses a stored observation ID, a chat turn
whose last message reuses a stored message ID with other content, and a
Gateway terminal projection and expiry whose delivery ID belongs to another
delivery. The ACP dispatcher writes a plan update only together with its
execution event, through `AppendExecutionEventWithPlanIfAbsent`.

### Writer exclusivity and schema migration for adapters

| Property | Embedded SQLite | Network provider |
| --- | --- | --- |
| One active writer | Process file lock, leader election and one replica | Leader election and the epoch compare-and-swap pick the controller; the store refuses writes under any other fence, and a dataset bound to one installation refuses another installation's advance. |
| A second controller opening the dataset | Cannot take the file lock | May read (`Describe`, validation); cannot write until it wins the compare-and-swap and advances the store. |
| Schema migration | At open, under the file lock and `BEGIN IMMEDIATE` | Adapter-owned, by one migrator that holds a dataset-wide lock for the whole migration, with the dataset `migrating` so writes are refused. |

A network adapter migrates its schema in three steps: it enters `migrating`
in a transaction that takes the same lock as an epoch advance, so writes in
progress finish first and later new writes return `ErrNotReady`; applies the
change and records the new schema version; and returns to `ready`. One
migrator owns the whole migration, from before it reads the schema version
until the dataset is `ready` again, so concurrent migrators serialize, and
the second finds the target version and does nothing. A crash leaves the
dataset `migrating`, refusing writes, until the migration runs again. For
PostgreSQL:

- Run the migration on one direct connection (port 5432 on Azure), never
  through a transaction-pooling PgBouncer (port 6432), which does not keep a
  session for one client.
- Make that session the owner. Take `SELECT pg_advisory_lock(<constant>)` on
  it before reading the schema version, run every step on the same
  connection, including steps outside a transaction, and release the lock
  with `pg_advisory_unlock` only once the dataset is `ready` again. A
  transaction-level lock (`pg_advisory_xact_lock`) is not enough: it ends
  when the transaction that enters `migrating` commits, before steps such as
  `CREATE INDEX CONCURRENTLY` run. The lock belongs to the session that runs
  the steps, so it is held while any of them runs, and PostgreSQL releases
  it when that session ends, also after the migrator crashes.
- Enter `migrating` in one transaction that locks the controller epoch row
  (`SELECT ... FROM orka_controller_epoch FOR UPDATE`) and then sets
  `orka_dataset.state` to `migrating`.
- Use transactional DDL where possible. Steps that cannot run in a
  transaction, such as `CREATE INDEX CONCURRENTLY`, run only while the state
  is `migrating`, and can run again: a concurrent index build that failed
  leaves an invalid index, which the next owner drops and builds again.
- Set `lock_timeout` on DDL, so a migration cannot stall behind a long reader.

Orka treats `migrating` as a temporary storage outage: writes answer 503 and
reconcilers retry, and nothing restarts the controller. The shared suite's
`storagetest.WithMaintenance(MaintenanceHarness{Enter, Exit})` checks, for
every write in the write catalog, that while the dataset is migrating the
write is refused with `ErrNotReady` and changes nothing, a replay and reads
are still served, `Describe` reports `migrating`, and `ResolveOperation`
records nothing new; and that the refused operation commits once the dataset
is ready. The suite observes Sessions through `IsLocked`, which the catalog
lists as a write because it clears an expired lock; a provider that refuses
it while migrating sets `RefusesReadingWrites`, and those cases are then
compared through their reads alone while migrating. SQLite migrates only while it
opens, so its harness holds the dataset in `migrating` through a test hook,
and sets `RefusesReadingWrites`. The `installations` cases check, for both
contracts, that a second installation can neither advance a dataset bound to
the first, with an equal or newer epoch and the same or another holder, nor
move its write watermark, and that the first keeps writing and advancing; the SQLite package
also checks that a second `OpenLockedStore` on the same file is refused.

### Migration export and import

An existing installation moves its data to another provider, for example from
embedded SQLite to a network backend, by copying the dataset while writes are
stopped. Behavioral methods cannot copy a dataset: they assign sequences, IDs
and times, apply quotas and deduplication, and some records have no public
writer. `pkg/storage/v1` therefore defines a raw record surface that a
provider reporting the `export.v1` capability implements for every contract
part it serves: `DatasetExporter`, `DatasetImporter` and
`MigrationMarkerStore`. Backup can reuse it. Nothing in Orka calls it yet,
and no provider implements it yet; the SQLite exporter and importer, the
migration Job with its verification, and rollback come later. The surface
has no wire RPCs yet either: export and import run in process until the
migration Job needs them over the network. `export.v1` is an optional
capability, so it does not raise `ContractRevision`.

- **Families.** `ExportSchemas` lists every family of `state.v1` and
  `artifacts.v1`, in the order an import copies them, Sessions before the
  records that belong to a Session. A family's schema names its fields, their
  kinds (string, int, bool, time or bytes), whether each may be absent, and
  the key fields that identify a record. A family holds what the contract
  requires a provider to keep for one kind of record, field for field,
  including provider-assigned values (IDs, sequences, versions and
  generations), domain tombstones, natural-key receipts, cleanup intents and
  completions, usage watermarks and every time to the nanosecond. Field names
  are the embedded store's column names, which also serve as the canonical
  names; other providers map their own layout to them. `sequence_heads` holds
  the last value each provider-assigned sequence issued, which can be higher
  than the largest value still stored after records were deleted, so an import
  never issues a value a client may have seen. Agent Host Protocol
  connection tokens and sign-in sessions are copied with their token hashes,
  so one issued before a migration stays valid after it; no family holds a
  raw token. Three fields carry an order a
  provider may keep implicitly, so a copy keeps it even when keys sort
  differently. `security_scan_runs.admission_seq` is the order runs were
  admitted in, which `ListScanRuns` and the newer-run guard of
  `UpdateScanRun` follow; the embedded store keeps it as the rowid. An import
  keeps that order, and a run admitted later is newer than every imported
  run. `auth_sessions.issued_seq` is the order sign-in sessions were
  issued in, which `CreateAuthSession` follows to keep a person's most
  recently issued sessions when creation times are equal; the embedded store
  keeps it as the rowid, and a session issued after an import is newer than
  every imported one. `execution_events.session_seq` is the effective session sequence, so
  an event stored before session sequences existed exports the sequence it
  is listed under. A test pins the families to
  SQLite's layout: every table is a family with the same columns and primary
  key, or is excluded with a reason.
- **What is not copied.** Operation receipts: writes are stopped and
  retries drained before the export, so no operation is unresolved, and the
  imported dataset has a new dataset ID, so a late request naming the old one
  is refused with `ErrDatasetMismatch` and `ResolveOperation` on the target
  cannot resolve an operation sent to the source. The write stamps of
  results and artifacts (`write_epoch`, `write_seq`): they are relative to
  the source's controller epochs, which are not copied either, so the target
  stores (0, 0), as the schema upgrade does for existing rows, and every
  enveloped write is above it. The controller epoch mirror and the write
  watermark, which start over on the target. The dataset
  identity and binding, which the import mints and an explicit storage switch
  creates. The duplicate SQL control tables (see "Kubernetes control
  authority and retained SQL compatibility"). The harness-v1 wrapper ledger
  and the ACP artifact transport are outside both contracts.
- **Encoding.** A `RawRecord` carries its family, its key, the encoding name
  `orka.storage.v1/export/<family>/v<version>` and the canonical body: the
  field count, then each field in schema order as a tag byte and its value
  (strings and bytes length-prefixed and byte for byte, integers as varints,
  times as Unix seconds and nanoseconds). A record has exactly one encoding,
  and `ExportFamilySchema.Decode` refuses any other, including a key that
  does not match the key fields. The encoding does not use the records' JSON
  tags.
- **Sealed records move as they are.** Snapshot, native session and
  connector ciphertext, nonces and the fields bound into their associated
  data are copied byte for byte. Associated data binds row identity, never
  the dataset or the backend, so every copied record still authenticates
  under the installation's key, and the providers never receive key
  material.
- **Digests.** `FamilyDigester` computes a family's count and an
  order-independent digest: SHA-256 over the family's encoding, the count and
  the sorted digests of the records. `ExportDigest` returns it from the
  provider, and `ManifestDigest` summarizes the digests of every copied
  family.
- **Schema versions.** Each provider numbers its own schemas, so
  `DatasetSource.SchemaVersion` is informational and never compared with the
  target's. Whether a record can be copied rests on its family's encoding
  name and record version. `gateway_events` is at version 2, which adds
  `explicit_replies_only` and `room_link_digest`, so an importer refuses a
  version 1 record instead of dropping the reply policy.
  `github_mutation_records` is at version 2, which adds `provenance_json`,
  and `security_scan_runs` is at version 2, which adds
  `repository_scan_spec_digest`, for the same reason.
- **Import.** `BeginImport` requires a dataset whose `Describe` reports
  origin `new`, `ready`, `Bootstrap.Complete` false and `Bootstrap.Empty`
  true, no binding and no marker, and that holds no controller epoch, write
  watermark or record of any kind.
  It records the source dataset, its schema version and the manifest digest,
  mints a new dataset ID and moves the dataset to `importing`, where every
  write, the controller epoch advance, `BindDataset` and
  `MarkDatasetMigrated` return `ErrNotReady`, so an aborted import leaves no
  marker.
  `ImportRecords` commits one batch atomically; batches are numbered per
  family, a repeated batch is accepted only when the family already holds its
  records unchanged, and a record whose key is held with another body, or
  that appears twice in the batch with two bodies, returns `ErrConflict`. A
  record beyond the target's `ProviderLimits`, such as a result over
  `MaxResultBytes` or message content over `MaxMessageContentBytes`, returns
  a `TooLargeError`, so a target with lower limits
  refuses the import instead of truncating it. A message with an identifier
  over `MaxControlIdentifierBytes` returns `ErrValidation`, as `SendMessage`
  does, so an imported inbox still fits a consumed batch in one response. References
  between families can be circular, so a provider
  never refuses a record because a record it refers to has not arrived yet; it
  checks references, if it does, when the import completes. `CompleteImport`
  compares every family with the manifest (`ImportVerificationError` names the
  first that differs), moves every provider-assigned sequence past both its
  imported head and the largest imported value, and leaves the dataset
  `ready`, unbound, with origin `migrated`, `ProviderInfo.Source` naming
  the source, no controller epoch and a write watermark of zero, until an
  explicit storage switch binds it with the `migrated` bind mode. `AbortImport` discards the import and leaves an empty dataset
  under another new dataset ID.
- **Markers.** After the copy, the source records a write-once
  `MigrationMarker` for each moved contract part, naming the dataset it moved
  to. While a contract part is marked, its writes return `ErrDatasetMigrated`
  (which matches `ErrNotReady`), with or without a write envelope; reads,
  exports, the replay of an operation that committed before the marker and
  the other contract part are unaffected, so a retry whose response was lost
  still gets its committed outcome, and state can move while artifacts stay.
  A marker does not block that replay, but a Task data fence carried in the
  context is still checked first, so a replay after the cleanup or Job
  revocation it guards returns `ErrTaskDataCleanupChanged` or
  `ErrTaskJobRevoked`. `AdvanceWriteWatermark`, which both parts serve, is refused
  only once every part the provider serves is marked. Writing or clearing a
  marker does not advance the watermark. Only an explicit rollback clears a
  marker. A target is marked at most once: an import fills only a dataset
  with origin `new`, so a rolled-back target is never filled again and a later
  migration copies into a new dataset. The caller never marks a contract part
  again for a target whose marker it cleared, so a retried clear whose first
  outcome was unknown cannot remove a newer marker. `Describe` reports markers in `ProviderInfo.MigratedTo`, and the
  wire carries a refused write as `DATASET_MIGRATED`.
- **Switch detection.** Kubernetes records, per contract part, the dataset
  that serves it with its acknowledged controller epoch and write watermark
  (see "Durability, switch detection and recovery holds"). The migrated
  target has another dataset ID, a fresh controller epoch and watermark zero,
  so the storage switch that binds it must replace that record in the same
  step; otherwise the next takeover treats the target as a dataset that lost
  writes and holds the installation.
- **Suite.** `storagetest.RunExportImport` copies a seeded dataset between two
  providers and checks the families, canonical records and digests, the
  import's lifecycle and refusals, completion, abort and markers. `RunState`
  and `RunArtifacts` run it for a provider that reports `export.v1`, with
  seeds whose highest message ID and session event sequences were deleted
  before the export, and check that the imported dataset continues message
  IDs, transcript order and event sequences past them, serves a security
  finding with its evidence and scan run unchanged, refuses writes while it
  imports and refuses writes to a marked contract part. The state seed
  also consumes one message and leaves one unread, and the suite checks that
  both keep their read state and that the Session keeps its creation time,
  which identifies its incarnation. A target that reports a result limit
  must refuse a larger imported result. For results and artifacts, the suite
  checks that an object written at a high stamp on the source is replaced by
  the target's first write under its own fence, that a writer whose envelope
  names the source dataset is refused with `ErrDatasetMismatch`, and that a
  writer whose fence the target's next takeover superseded is refused with
  `ErrFenced`. Sequences the
  contract does not expose, such as usage accounting order, are left to a
  provider's own tests. An in-memory reference provider in the suite's own
  tests runs the shared cases today.

### Rules reserved for later steps

The contract states these now so later slices build on them; code follows in
the named step.

- **Cursors and order.** Cursors are opaque, provider-issued keyset tokens.
  Each list method states its sort key, pages have no duplicates or gaps under
  concurrent inserts, and an invalid cursor returns `ErrValidation`. SQLite's
  monitor and security cursors are still numeric offsets, and their sort keys
  live in SQL (one is `rowid`). Keyset paging comes with startup validation
  (step 4) or earlier if SQLite moves first.
- **Provider-assigned sequences.** `Message.ID`, transcript message order,
  `TranscriptSearchResult.MessageID`, `ExecutionEvent.Seq`,
  `SessionExecutionEvent.SessionSeq` and the accounting order of usage
  observations are assigned by the provider, monotonic within their scope,
  and become visible in commit order: a poller reading after a sequence must
  never later see a lower one commit. Database sequences alone do not give
  that, so a provider serializes allocation per stream. Migration preserves
  these values.
- **Clock ownership.** Callers supply lease times (`now` and lease durations)
  and most record times; the storage client fills the creation times of
  messages, transcript messages, memories, memory proposals and dropped
  findings. The provider still assigns some informational times: artifact
  creation times, Task result timestamps, a plan's creation and update times
  (`SavePlan` ignores the caller's), and in SQLite the repository monitor,
  security and usage times it fills when a caller leaves them zero or always
  sets, such as in `UpsertRepositoryMonitor` and `CancelWorkActions`. None of
  them decides a lease (see "Lease clocks" above); moving them to the client
  follows the same pattern.
- **Bounded lists.** `ListSessions`, `ListSessionCleanupIntents` and
  `ListActiveScanRuns` return
  every match. They gain limits and cursors in the same signature sweep as the
  write envelope.
- **`state.v1` is a relational contract.** Several methods push joins and
  reports into the provider: `LoadUsage` (an as-of multi-CTE report),
  `SearchTranscript` (ASCII-folded substring search with history bounds),
  `CountImplementationJobs` with excluded statuses, the gateway
  `MissingDelivery` and `SessionHeadOnly` filters, and `ReasonContains`.
  `state.v1` targets a transactional database with secondary indexes; a
  key-value provider is not a goal. Moving these methods above the client onto
  primitive reads is needed only if that changes.
- **Suite isolation.** A suite factory may return a fresh isolated dataset on
  a shared provider (a schema or key prefix) instead of a new provider per
  case, so the suite stays practical against a managed database.
- **Change feed.** While one controller is the only writer, the storage
  client knows every committed change, so pollers can be woken in process and
  a poll budget can bound what they read. Standby controllers or writers
  outside Orka would need a contract-level change feed instead. Its reserved
  shape is a read, `ListChanges(ctx, ChangesRequest{AfterCursor, Families,
  Limit})`, that returns the keys changed after an opaque, provider-issued
  cursor in commit order, under the same visibility rule as
  provider-assigned sequences. It is not part of the contract yet.

`cmd/main.go` builds one `internal/storageclient.Client` over the SQLite store,
activates the snapshot key on it, and passes it to every application consumer.
Outside the client, it uses the SQLite store directly only for its process lock,
bootstrap history, configuration and manager lifecycle. The client composes
the state and artifact providers. Every application family is part of the
provider contract, so no family remains embedded and `storageclient.Embedded`
has no methods.

State and artifact records live in the same SQLite database, and fenced
artifact writes rely on the cleanup generations held with state, so the
client refuses a configuration that would place them on different stores.
That sharing is an embedded-store behavior, not a provider
obligation; see "No cross-contract transactions" above.

`pkg/storage/v1/storagetest` is the reusable behavioral suite. `RunState` and
`RunArtifacts` exercise each provider family through the public interfaces.
The suite attaches a write envelope to every write it sends without one,
naming the dataset `Describe` reports and the epoch the dataset holds, so a
provider that refuses writes without an envelope passes it; the cases that
test envelopes send their own. The options `WithMaintenance` and
`WithDurability` add the cases that need a harness only the provider's own
tests can supply; a harness is given the provider the factory returned. The
SQLite provider runs it directly with both options, refusing writes without
an envelope as in production, and again over the wire loopback (see "Wire
protocol"), and the storage client runs it over SQLite with
`ProviderAttachesEnvelopes`, so the client attaches the envelopes. The
`Parallel` option runs every family, the harness families included, in
parallel for a factory that returns isolated datasets concurrently. A harness
that restarts or fails over a database the other families share would
disconnect them, so a suite with one omits `Parallel`.

`internal/storageclient/storagefault` injects storage faults for Orka's own
tests. It wraps a state provider, an artifact provider or the embedded store
(`NewEmbeddedClient` builds a complete storage client over one), so a test
can take state or artifact storage down and bring it back separately, fail
chosen methods or kinds with any error (such as `ErrUnauthenticated` or
`ErrNotReady`), delay calls, hold them until released, let a write commit
and then lose its response (`ErrOutcomeUnknown`), or change what `Describe`
reports, such as a new incarnation or another dataset ID. It counts every
call it receives and every call that reached the provider. On the embedded
store, `Describe` and `HealthCheck` are state calls; a binding check for
artifacts wraps the same store as an artifact provider, which shares the
faults. Its wrappers are generated from the provider interfaces, and tests
fail when they are out of date or miss a catalog method the embedded store
serves.

SQLite also implements the duplicate SQL control-record methods described in
"Kubernetes control authority and retained SQL compatibility" below. They are
not part of the provider contract or the client. A client test fails if any
other SQLite method is missing from the client, so a consumer's type assertion
cannot silently lose a capability.

### Wire protocol

`pkg/storage` is its own Go module, `github.com/orka-agents/orka/pkg/storage`,
so a separately built provider imports the contract, the suite and the wire
library without Orka's module graph. Its only direct requirements are gRPC,
protobuf, the `google.rpc` status types and the assertion library the suite
uses, and no package in it imports Orka's internal packages. The root module
requires it through a `replace` directive, so Dockerfiles copy
`pkg/storage/go.mod` and `go.sum` before downloading modules, and root `./...`
patterns do not include it: `make fmt`, `vet`, `test` and `lint` run it
separately. Each release also tags the module as `pkg/storage/<version>`.

The protocol is gRPC with protobuf. The hand-written `.proto`
files under `pkg/storage/proto/orka/storage/v1` are the wire source of truth:
one service per contract family, one RPC per contract method, named after it,
and wire records named after the Go records, with fields in snake case.
`make generate-storage` (part of `make generate`) compiles them with a pinned
buf and protoc plugins into `pkg/storage/v1/wire/storagepb`, then runs
`wiregen`, which reads the Go contract and the descriptors and writes the
mapping in `pkg/storage/v1/wire`. Parameters map to request fields by name and
results to response fields by position. A method whose only parameter is the
record named after its request message, such as `ConsumeMessagesRequest`,
sends that record as the whole request. A response field marked `write_back`
carries back the record a pointer parameter of the same name points to, so
the ID `SendMessage` assigns reaches the caller's `Message`, the defaults
`CreateGatewayDelivery` fills in reach the caller's `GatewayDelivery`, and the
key `UpsertMonitorItem` derives reaches the caller's `MonitorItem`, as they do
in process. The server refuses a request that omits that record with
`ErrValidation` before it calls the provider. Each RPC declares its kind
(`READ`, `WRITE` or `ADMIN`), which must
be the kind and contract part the method catalog (`storagev1.LookupMethod`)
gives it; an RPC that streams a blob must be in the catalog's `CallBulk`
class, an upload a write and a download or list stream a read. Generation fails when a method of a Go interface a service names
(`go_interface`) has no RPC or an RPC no method, when an RPC's kind or contract
part differs from the catalog, when any parameter, result or record field,
including a `json:"-"` field, has no wire field or the reverse, when two Go
fields claim one wire field, or when a pair of types is outside the mapping
table. The table pairs `encoding/json.RawMessage`, `any` and `map[string]any`
with `JSONValue`, a map from string to a scalar with a wire map of the same
scalar, and a contract record embedded in another, such as the
`ExecutionEvent` in `SessionExecutionEvent`, with a message field named after
it. A family whose service does not exist yet is not checked.
CI regenerates the code and fails on a difference.

The wire currently serves `Describe` and `HealthCheck`, inter-agent messages,
plan state, Task results, prompt result receipts, execution events (with their
deduplicated, grouped and plan-carrying appends), the `Ownership` service,
Session cleanup (intents, completions, identities and turn receipts), the
controller epoch mirror, Task Job authority, Task data fences, the outbox,
Sessions (records, transcripts, locks, chat turns, fenced writes, souls,
lineage and turn records), the `Gateway` service (ingress events, deliveries,
message budgets, retention maintenance, Task cleanup receipts and Session
cleanup candidates), usage accounting (monitor work, Task rows, counter
observations, pull request links and observations, the as-of report and
retention), sealed execution snapshots with their retention view, sealed
native session records, repository monitors (monitors, runs, items, work
actions, action, review and review publish records, command events,
implementation and repair jobs, GitHub mutation records and monitor events)
and the `artifacts.v1` artifact store. `Ownership` carries operation receipts, the
controller epoch, the dataset binding and the write watermark, which both
contract parts require; a server that serves both parts serves one dataset,
so its state provider answers `Ownership` for both, as it answers `Describe`.
The other families stay in process until their RPCs land.
`wiretest.State` serves a provider over an in-memory loopback with TLS 1.3 and
bearer authentication, sending each family that has RPCs through the server
library and the generated client, and `wiretest.Artifacts` does the same for
an artifacts provider, keeping its export family in process. The SQLite provider passes the suite's state and
artifacts families that way; its maintenance and durability harnesses and the
artifact-fence cases run only in process.

- **Call metadata.** Every request names `orka-storage-contract`
  (`orka.storage.v1`) and its `orka-storage-revision`; the server refuses a
  call without them (`CONTRACT_MISMATCH`). Every call except `Describe` and
  `HealthCheck` names the dataset it expects in the binary header
  `orka-storage-dataset-bin`, as a dataset ID may hold any UTF-8 text. Before
  the provider runs, the server refuses a call that leaves it out or names it
  twice (`VALIDATION`) or names another dataset (`DATASET_MISMATCH`), and,
  when its provider's `Describe` fails, a call that names one (the
  `UNAVAILABLE`, `UNAUTHENTICATED` or `INCOMPATIBLE` that `Describe` may
  return, or `UNAVAILABLE` for any other error). The server describes the
  provider again before every administrative call that names a dataset and,
  by default, before every read. An adapter whose dataset can't change while
  it serves may set `ServerConfig.DescriptionMaxAge`
  (`adapterkit.Config.DescriptionMaxAge`): a read then reuses the last
  description while it names the same dataset, didn't fail and is younger
  than that age. `Refresh`, which `adapterkit` runs on its readiness
  interval, and every `Describe` renew it. Within that age, a read after the
  provider's dataset switched can carry records from the new dataset under
  the dataset it named, so the age is off unless an adapter sets it. A
  server whose two contract parts share one provider describes it once. From
  the first description after a provider's dataset changed, the server
  refuses calls for the dataset it served before. A read is refused
  (`UNAVAILABLE`) when a description that started after its own failed or
  found no single dataset, even if a later one recovered. A read the provider is
  running when the dataset switches can still carry records from the new
  dataset under the dataset the check named. Closing that window is open in
  the provider contract, either by a provider serving one dataset for its
  lifetime or by each read checking the dataset it reads. A write is compared against
  the dataset the provider last described, on the first call that names a
  dataset or on any later `Describe` or read, and is still checked by its
  envelope's dataset. A
  client without a dataset can call only `Describe` and `HealthCheck`, and a bound client
  leaves the dataset off those two, so its `Describe` reports whichever
  dataset the server serves, as in process. Responses name the contract, the
  server's revision and, once the server knows it, the serving dataset; a
  bound client refuses any other response for another dataset, as
  `ErrOutcomeUnknown` for a write or an administrative call and
  `ErrDatasetMismatch` for a read. It refuses an error for another dataset the
  same way, unless the server can send that error before its dataset check
  (`UNAUTHENTICATED`, `CONTRACT_MISMATCH`, `UNSUPPORTED_FIELD`,
  `DATASET_MISMATCH`, `UNAVAILABLE`, `INCOMPATIBLE` or `OVERLOADED`), so another dataset's
  `NOT_FOUND` or refused write is never taken as an answer for its own. A
  write's `WriteEnvelope` travels as the binary header
  `orka-storage-envelope-bin`, and the server puts it in the
  provider's context with `WithWriteEnvelope`. A read or an administrative
  call never carries one: the client leaves it off, and the server refuses one
  (`VALIDATION`). A write's envelope names the dataset its call names: the
  bound client refuses one for another dataset before sending, and the server
  refuses it before the provider runs (`DATASET_MISMATCH`), so a write never
  commits to a dataset other than the one its response names. A call made under a Task data fence carries the
  `TaskDataFence` as the binary header `orka-storage-task-data-fence-bin`, and
  the server puts it in the provider's context with `WithTaskDataFence`.
- **Request digests.** Before the provider runs a write that carries an
  envelope, the server recomputes `RequestDigest` from the decoded arguments
  and refuses a mismatch with `VALIDATION`, so an operation ID is never bound
  to a request other than the one its client digested. The server decodes the
  numbers in dynamic values as `json.Number`, so the provider stores and the
  digest covers them exactly as the caller wrote them; the client decodes a
  response's dynamic values as `encoding/json` does by default, as an
  in-process provider returns them.
- **Blob framing.** Task results, prompt result receipts, artifacts, sealed
  execution snapshots and sealed native session records, including the one a
  turn's finalization basis and sealed commit carry, move on streaming RPCs.
  The request or response field marked with
  the `blob` option, directly or in a message held through singular fields,
  crosses in messages of at most 1 MiB: the first message carries every
  other field and the first part of the blob, and each later message only the
  next part. The items of a streamed list may each carry one instead (see
  "Item blobs" below). The headers `orka-storage-blob-size` and
  `orka-storage-blob-sha256` describe the whole blob, so the receiver refuses
  an oversized blob before reading it. The server calls the provider once,
  after the client ends the stream and the reassembled blob matches its size
  and digest; a stream that ends early or fails its digest is refused as
  `UNAVAILABLE`, one over the server's limit (64 MiB by default, the
  provider's `MaxArtifactBytes` for an artifact, and
  `MaxSealedNativeSessionBytes` for a sealed native session's ciphertext,
  whatever the configured limit) as `TOO_LARGE`, and one that
  breaks the framing as `VALIDATION`, so a refused upload never reaches the
  provider. The client refuses a blob over its own limit, an artifact over
  the provider's described limit, or a sealed native session over
  `MaxSealedNativeSessionBytes`, without sending it, and refuses a download
  over the same limit before reading it. A server refuses a blob
  limit below `MaxResultBytes` with a state provider and below
  `MaxArtifactBytes` with an artifacts provider, the sizes the contract
  requires, and describes the smaller of its limit and each provider's. Given a second
  connection (`ClientConfig.Bulk`), the client sends blob streams over it,
  so a large transfer has its own HTTP/2 flow-control window. Protobuf cannot
  tell empty bytes from absent ones, so decoded bytes are never nil: a
  provider receives an empty result, receipt or artifact as an empty slice,
  as it would in process.
- **List streaming.** `ListArtifacts`, `ListExecutionEvents`, the Session
  cleanup lists, `ListSessions`, `LoadTranscript`, `LoadTranscriptThrough`,
  `ListAgentExecutionSnapshotMetadataBefore`, `GetSession`,
  `ListTaskCounterObservations`, `ListGatewayEvents`, `ListGatewayDeliveries`,
  `ListGatewayEventsForTasks`, `ListGatewayTaskCleanupReceipts` and
  `ListGatewaySessionCleanupCandidates` return lists the contract does not
  bound in length (or, for the gateway Task lookups of at most 500 events
  and the gateway cleanup pages of at most 100 records, in size), `LoadUsage` and
  `ListUsageTasksInSessions` lists bounded only by a caller's record limit
  (none for a zero `MaxRecords`) whose records, such as a usage Task's
  phase history, it does not bound in size, and the repository monitor
  `List` methods pages it bounds neither in length nor in record size, such
  as an item's body, so each is a server-streaming
  read whose field marked with the `list` option crosses in parts of at most
  1 MiB of encoded items (a single larger item travels alone). The field sits
  in the response or, like `GetSession`'s Session messages and a gateway
  cleanup page's candidates, in a message the response holds through singular
  fields. A response may mark several lists, such as the five of `LoadUsage`'s
  report,
  which cross one after another in field order, so a part may end one list
  and start the next. The header
  `orka-storage-list-count` declares the number of items of all its lists in
  all parts; the
  first message carries every other field, such as a monitor page's next
  cursor, and the first part, and each later
  message only the next part, with at least one item, and the singular
  fields that lead to it. A record whose own field is marked, such as
  `SessionRecord`, travels whole in a unary message such as `CreateSession`. The client
  joins the parts of each list in order and refuses, as `ErrIncompatible`, a stream that
  carries more or fewer items than it declared or breaks the framing; a
  stream that ends with an error fails the call. A partial list is never
  returned. A list stream keeps its method's call class.
- **Item blobs.** The items of a streamed list may each carry a blob: the
  field marked with the `blob` option in the item, directly or in a message
  the item holds through singular fields. A record may be larger than one
  message, so its blob crosses with it in parts of at most 1 MiB, as a blob
  stream's does. The headers then repeat `orka-storage-blob-size` and
  `orka-storage-blob-sha256` once for each item of every list, in the order
  the items cross, describing each item's whole blob; the blob of an item
  whose list's items carry none, like an absent blob, is empty. Items share
  a message while their blobs fit in 1 MiB together; every item a message
  carries holds its whole blob except the message's last, which may hold
  only the start of its blob, and the messages that follow each carry only
  that item with the next part of its blob until it is whole. The next item
  starts a new message. Before it reads any item, the client checks every
  declared size against the largest limit of the response's item blobs, and
  it checks each item's declared size against its own limit when it arrives,
  before the rest of its blob: `MaxSealedNativeSessionBytes` for a sealed
  native session's ciphertext and its own blob limit otherwise. It refuses
  one over the limit as `TooLargeError`, and refuses, as `ErrIncompatible`, a
  blob that fails its digest, an item that carries more than it declared, a
  part out of turn and a stream that ends inside an item's blob. A stream
  that fails inside one fails the call with its transport error; a list
  stream is a read, so neither is an unknown outcome. A list stream whose
  items carry blobs is a bulk call and travels on the client's bulk
  connection. The framing does not depend on the record type, so a stream of
  records that each carry an optional opaque payload, such as an export of a
  dataset's records, crosses the same way. The sealed listings,
  `ListSealedAgentExecutionSnapshots` and `ListSealedNativeSessions`, carry
  their records' ciphertext this way.
- **Unknown fields.** The server refuses a request with a field it does not
  know anywhere in its message tree, including any message of a stream
  (`UNSUPPORTED_FIELD`), so an older server
  never ignores a newer precondition. The protocol revision starts at 1, is 2
  since the result, receipt and artifact RPCs, 3 since the execution event
  RPCs, 4 since the `Ownership` RPCs, 5 since the first `Control` RPCs and 6
  since the Session cleanup, Task data fence and outbox RPCs, 7 since
  the Session RPCs, 8 since the Session turn record RPCs, 9 since the
  usage RPCs, 10 since the sealed execution snapshot and native session
  RPCs, 11 since the repository monitor RPCs, 12 since the `Gateway`
  RPCs, 13 since `ListGatewayEventsForTasks`, 14 since the optional Teammate
  inbox, 15 since the gateway reply policy fields and 16 since the GitHub
  mutation provenance field; a release raises it when it adds RPCs or request fields, and the client calls
  an RPC only on a server of at least the revision that introduced it. A
  newer field of a read or an administrative call is sent only to such a
  server; on an older one the client refuses a call that sets it
  (`ErrIncompatible`) and sends one that leaves it unset. Generation refuses
  a newer field on a write's request, whose digest would then differ between
  revisions.
- **Server limits.** A server can cap the calls it runs at once per call
  class of the method catalog (`CallControl` for `Describe` and
  `HealthCheck`, `CallInteractive`, `CallBackground`, and `CallBulk` for
  results, receipts, artifact transfers and every blob stream) and how long each class may run. A call over its
  class's limit is refused with `OVERLOADED` before the provider runs, which
  the client returns as `ErrUnavailable`; a revision 1 client, which does not
  know `OVERLOADED`, is refused with `UNAVAILABLE`. The duration limit covers the whole
  call, including the first description of the providers and every message a
  streaming call receives or sends, so an upload or download whose peer stalls,
  or never sends its request, is ended as `UNAVAILABLE` and frees its slot.
  Ending a download frees its slot and handler, not the transport: a message
  the server already queued for a peer that stopped reading stays on its
  HTTP/2 stream, and the peer receives the status behind it, until the peer
  reads, resets the stream or closes the connection. A caller therefore
  bounds a download with its own deadline, on which the client resets the
  stream. A
  write whose response cannot be sent in time after its provider ran is
  `OUTCOME_UNKNOWN`, since the provider may have committed. The limit
  reaches a provider only through its context's cancellation: a call whose
  admission outlasts the limit, such as one whose provider described its
  dataset late, starts no provider work and is refused as `UNAVAILABLE`.
  A successful response names the dataset the call was admitted against.
  A client checks a download's declared size from the response headers before
  it receives any of the blob, and a server describes the artifact limit it
  enforces, which its own blob limit can lower.
- **Errors.** Every status the server library produces for a storage call
  carries a `google.rpc.ErrorInfo` in domain `storage.orka.ai` whose reason
  names the contract error; every contract sentinel has one. The client rebuilds
  the typed error, so `errors.Is` and `errors.As` behave as in process,
  including a `FencedError` or `PreconditionFailedError` that matches
  `ErrConflict` and an `ErrDatasetDetached` that matches `ErrNotReady`. Only
  `VALIDATION`, `FENCED`, `PRECONDITION_FAILED` and `CONFLICT` forward their
  message, bounded and stripped of control characters: the first three the
  message of the typed error, whether the provider wrapped its value or a
  pointer to it, so `errors.As` finds the text it finds in process,
  and `CONFLICT` the error's text as the provider wrote it. `TOO_LARGE` forwards
  its typed fields, and `BINDING_CONFLICT` the `BindingConflictError` itself as
  a second status detail. A server over a class's concurrency limit
  answers `OVERLOADED`, which the client returns as `ErrUnavailable`. A failed authentication is `ErrUnauthenticated`, as
  is any call to a server with an `Authenticator` that reached it through a
  transport that runs no gRPC tap, such as `grpc.Server.ServeHTTP`. An
  `Authenticator` that cannot decide, because the service that verifies
  credentials is unavailable, returns an error that wraps `ErrUnavailable`, and
  the server refuses the call as `UNAVAILABLE`, which the client returns as
  `ErrUnavailable`; either refusal comes before the provider runs, so a
  refused write committed nothing. A
  call the server refuses for its contract headers or an unknown field, or an
  RPC it does not serve, is `ErrIncompatible`. Any other provider error, and a
  provider panic, is reported without its text as `PROVIDER_ERROR` with a
  correlation ID the server logs; the client returns it as `ErrOutcomeUnknown`
  for a write or an administrative call and a plain error for a read. An error
  that matches several sentinels crosses as the first of them in the codec's
  order, so only that sentinel matches on the client.
- **Send evidence.** A status without that ErrorInfo came from the gRPC
  library or a proxy. On a connection built with `wire.Dial`, which takes TLS
  credentials, per-call credentials and a dialer but no interceptors, and
  given to the client directly rather than wrapped, the client's stats
  handler records whether a call's request headers could have left the
  process: a call that never sent them is `ErrUnavailable`, and a write or an
  administrative call that may have been sent is `ErrOutcomeUnknown`. On any other connection, a
  write's transport failure is `ErrOutcomeUnknown`. Storage connections disable gRPC's configured retries;
  only its transparent retries of attempts the server never processed remain.
  The client refuses invalid UTF-8, a string holding U+0000, out-of-range
  times and requests over the 16 MiB message limit before sending anything,
  and the server refuses a request holding U+0000 that it receives. The server reports a
  response over that limit as `PROVIDER_ERROR`, since gRPC would otherwise
  fail it with a status that reads as a transport failure. The message byte
  budgets and identifier bounds keep a contract-conforming provider's unary
  responses well under it, and a list the contract does not bound, such as
  `ListArtifacts`, streams in parts instead.

`pkg/storage/v1/wire/adapterkit` serves a provider as a separately deployed
adapter. `adapterkit.Serve` requires TLS 1.3 with a serving certificate and
key from files, reloaded when they change, and at least one client
authentication method: bearer tokens from a mounted directory (every file named
`token*` is accepted, so a token rotates by adding a second key, moving clients
to it and removing the first), Kubernetes ServiceAccount tokens, an mTLS client
CA bundle with the client URI or DNS names it allows, or a client CA together
with either kind of token, in which case a call must pass both. The two kinds
of token both read the `authorization` header, so they cannot be combined. Every call
verifies the client certificate again against the current CA bundle and clock,
so removing a CA or a certificate expiring stops a connection already open.
`Config.Validate` runs the configuration checks `Serve` runs first, without
reading any file or opening any connection, so an adapter can refuse a bad
TLS, client authentication or ServiceAccount token setting at startup before
other work such as migrating its database; `Serve` still fails at startup on a
credential file that is missing or invalid.

With `ServiceAccountTokens`, an in-cluster adapter needs no shared secret: a
client presents a projected ServiceAccount token issued for one of the
adapter's `Audiences`, and the adapter creates a `TokenReview`
(`authentication.k8s.io/v1`) for it with the in-cluster configuration (the
`KUBERNETES_SERVICE_HOST` and `KUBERNETES_SERVICE_PORT` address, and the CA
bundle and token mounted in `/var/run/secrets/kubernetes.io/serviceaccount`,
reading its own token again for every review so the kubelet's rotation takes
effect). It accepts the call only when the review authenticates the token,
reports one of the requested audiences and names a user in
`AllowedServiceAccounts` (`system:serviceaccount:<namespace>:<name>`);
anything else is `UNAUTHENTICATED`, without detail. A review that reaches no
decision (the API server is unreachable, times out after five seconds,
answers with an error status or an unreadable response) refuses the call as
`UNAVAILABLE`, before the provider runs. The adapter's ServiceAccount must be
allowed to create `tokenreviews`, for example by a ClusterRoleBinding to the
built-in `system:auth-delegator` ClusterRole, or a ClusterRole of its own:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: storage-adapter-token-review
rules:
  - apiGroups: [authentication.k8s.io]
    resources: [tokenreviews]
    verbs: [create]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: storage-adapter-token-review
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: storage-adapter-token-review
subjects:
  - kind: ServiceAccount
    name: <adapter-service-account>
    namespace: <adapter-namespace>
```

Accepted tokens are cached by their SHA-256, never by value, for `CacheTTL` (60
seconds by default, at most 10 minutes) or until the token expires, whichever
is sooner, so a revoked token stays accepted for up to `CacheTTL`. Refusals are
not cached, concurrent calls with one token share one review, and the cache
holds at most 1024 tokens. Only a cached token is accepted while the API server
is unavailable: with a cold cache, such as after a restart or a token rotation,
every call fails as `UNAVAILABLE` until the API server answers again. The gRPC
transport's tap accepts a cached token and refuses a missing or malformed one
without waiting; a token that needs a review is checked in the server's
interceptors instead, so a review never holds up the other calls on its
connection. Any `Authenticator` can split its work the same way by also
implementing `wire.TapAuthenticator`: the tap settles what
`AuthenticateWithoutWaiting` decides, and the interceptors run `Authenticate`
for the rest. The metrics count
reviews (`orka_storage_server_token_reviews_total`), cache hits
(`orka_storage_server_token_review_cache_hits_total`) and refusals by reason
(`orka_storage_server_token_refusals_total`: `unauthenticated`, `audience`,
`subject` or `unavailable`).

`adapterkit.Serve` also applies
per-class concurrency and duration limits, serves `/healthz`, `/readyz` (the
providers describe a dataset and pass their health checks) and `/metrics` on a
separate plain HTTP port that carries no stored data, and on shutdown reports
not ready and lets calls in progress finish for up to a grace period (30
seconds by default), after which it closes the remaining connections and
returns. `adapterkit.SettleContext` gives a provider a context, bounded by a
settle timeout (10 seconds by default), to finish a commit it has already sent
after the caller's context ends, so the outcome the client reports as unknown
is settled for its retry or resolution; the grace period should exceed the
settle timeout.

### Orka policy above the client

The storage client applies Orka's redaction, sanitization and usage
attribution before a provider sees the data, so a provider, including the
embedded SQLite store, stores only content Orka has already made safe to
persist:

- **Execution events.** The client redacts and bounds each event's summary,
  text and JSON content and stamps the creation time when the caller left it
  unset. A provider only requires structured content to be valid JSON, and
  stores content that is only whitespace as no content.
- **Execution-event metrics.** The client records the execution-event store
  metrics for every provider, with the names and labels the SQLite store
  used: appends (`orka_execution_events_appended_total`,
  `orka_execution_event_append_failures_total` and
  `orka_execution_event_append_duration_seconds`), store reads
  (`orka_execution_event_list_requests_total` and
  `orka_execution_event_list_duration_seconds` with `scope` `task_store` or
  `session_store`), and redaction and truncation once for each newly
  appended event. An event the client refuses before calling the provider
  counts as an append failure, as does a provider error, and a deduplicated
  replay counts as an appended event. An invalid deduplication key or a
  missing plan is rejected before the provider is called and is not counted,
  as SQLite never counted it. A grouped append (`AppendExecutionEventsIfAbsent`)
  counts each of its events as one append attempt with the group's outcome and
  duration, because the provider commits the group in one transaction or not
  at all: a refusal by the client or the provider counts every event of the
  group as failed. A provider records none of these
  metrics, so a provider in another process still reports them in Orka's
  registry and nothing is counted twice. The append duration runs from the
  start of the client call, so it includes Orka's sanitization and, for a
  remote provider, network time. The embedded SQLite store still records
  `orka_store_db_size_bytes` from its database file, its connection pool
  statistics as `go_sql_*{db_name="orka_store_sqlite"}`, and, by method, the
  connection wait and hold time (`orka_store_sqlite_write_wait_seconds`,
  `orka_store_sqlite_write_hold_seconds`) of each contract write that carries
  a write envelope and of receipt pruning. Other users of the connection,
  such as reads, appear only in the pool statistics.
- **Usage from execution events.** The client derives the usage observation
  that a worker usage report or the controller's ACP journal carries and
  sends it as `ExecutionEvent.Usage`, unless Orka code attached an
  observation itself. The provider records it in the event's
  transaction, as `RecordUsage` would, and records nothing when a
  deduplication key returns an existing event. A worker report keeps the
  time it was first received (`KeepFirstObservedAt`). Attribution travels in
  the context (`store.WithUsageAttribution`): the authenticated Task for a
  worker report and the frozen profile model for the journal. It never
  reaches a provider. Invalid journal accounting is dropped without failing
  the append; an invalid worker report fails it, as before.
- **Usage names.** The client redacts and bounds provider and model names in
  `RecordUsage` and in derived observations.
- **Token attribution.** A provider returns the observations of every counter
  a Task observed (`ListTaskCounterObservations`), in accounting order. The
  client applies the usage report's attribution rules for `TaskTokenUsage`
  and for the prompt attempt a Session turn finalizes, and passes that
  attempt's totals in `CommitSessionTurnFinalizationRequest`. The client reads
  the observations just before the finalization commits rather than inside
  its transaction, so usage recorded for the attempt in that interval is not
  added to the Session's counters, as usage recorded after finalization never
  was.
- **Threat models.** The client sanitizes threat model content before
  `SaveThreatModel` and `SaveThreatModelIfVersion`, including threat models a
  scan ingestion records for its commit.
- **Gateway text.** The client redacts, trims and bounds the text Orka and
  adapters attach to gateway records: an event's state message, sender
  display name and metadata (also when it looks up a duplicate), expiry, retry
  and dead-letter reasons, a delivery's last error, provider message ID and
  metadata, and the metadata of a terminal transcript message. It also redacts
  the text of a message enqueued for a Task (`EnqueueGatewayMessage`), and
  refuses text over the interim text limit or not valid UTF-8 instead of
  truncating it, as the Gateway service does. Gateway
  identifiers that the protocol already bounds are stored as received, now
  including the copies in a gateway user message's transcript metadata.
- **Memory.** The client redacts memory content, every free-text proposal
  field, review fields and the applier. Proposal application builds the new
  memory from the stored proposal in Orka and applies the redaction rule
  again, so a proposal stored under an older rule cannot become a memory
  unredacted; the provider receives the redacted memory.
- **U+0000 in free text.** The client replaces U+0000 with U+FFFD in every
  field above that it redacts or sanitizes, in the content and metadata
  values of transcript messages (`AppendMessages`, `AppendMessagesWithLock`,
  `CommitSessionTurn` and a gateway terminal message) and in the content of
  an inter-agent message (`SendMessage`). A `file_read` of a binary file, for
  example, can put U+0000 in a transcript; the turn then stores the same text
  on every provider instead of failing over the wire. Gateway message text
  already drops control characters. Identifiers and names are left as they
  are: the wire refuses them with `ErrValidation`. JSON-valued fields need
  nothing, because JSON escapes U+0000.

Two tests in `internal/storageclient` send secrets through these paths over a
recording SQLite provider and fail if the provider receives any of them:
`TestProviderReceivesOnlySanitizedGatewayText` covers the gateway writes and
`TestProviderReceivesOnlyRedactedContent` covers the others.
`TestClientRecordsTheStoreMetricsSQLiteRecorded` runs a fixed append and
list workload through the client and requires the series and counts that
the SQLite store recorded for it before the client took over.

### Key custody and sealing

The storage client owns the 32-byte snapshot key. Startup loads the key,
calls `Client.ActivateSnapshotKey`, and only then records bootstrap completion
and hands the client to consumers. Activation pages through every retained
sealed snapshot and native session record
(`ListSealedAgentExecutionSnapshots`, `ListSealedNativeSessions`) and
authenticates each one with the candidate key (native records one at a time,
since each can hold a large bundle). It then pages through connector custody
(`ListSealedConnectorCredentials`, `ListSealedRetiredConnectorCredentials`,
`ListSealedConnectorConsents`, `ListSealedConnectorCompletions`) and
authenticates the data keys of current and retired custody, the verifiers of
unexpired pending consents and the payloads of parked completions, so linked
accounts stay usable and revocable. An expired consent holds no token and does
not block a key. A key that cannot open retained data is rejected and not
installed, so one dataset never holds records sealed under different keys.
Until activation succeeds, every sealed operation fails closed with
`ErrSnapshotKeyNotActive`.

The sealing formats live in `internal/storageclient` and are the formats the
embedded store wrote before, so existing datasets open unchanged:

- An execution snapshot body is sealed with AES-256-GCM under a fresh random
  nonce, with associated data
  `orka.agent-execution-snapshot\x00<task UID>\x00<digest>\x00<schema version>`.
  On read the client also checks the body against the digest in its key.
- A native session record is sealed as its whole JSON encoding, with
  associated data
  `orka.native-session.v1\x00<namespace>\x00<Session name>\x00<owner UID>\x00<record digest>`,
  where the record digest is the canonical digest of that encoding. The
  provider stores the owner UID, record and bundle digests, source operation,
  runtime generation and transcript boundary in plain fields so it can enforce
  ownership, boundaries and monotonic history without opening the record. The
  client checks each of those fields against the plaintext when it opens a
  record.
- Connector custody (current and retired) is sealed as JSON under a fresh
  32-byte data key per record, with associated data
  `orka.connector-credential\x00<Connection UID>\x00<namespace>\x00<name>\x00<subject digest>\x00<provider>`.
  The data key is sealed under the snapshot key with associated data
  `orka.connector-data-key\x00<Connection UID>`. The provider stores the grant
  sequence beside the sealed bytes; the client checks it against the sealed
  grant.
- A pending consent seals its PKCE verifier with associated data binding
  every plain field: `orka.connector-consent`, nonce, Connection UID,
  namespace, name, subject digest, provider, mode, authority and revocation
  digests, space-joined scopes, expiry in Unix nanoseconds and consent
  sequence.
- A parked completion seals its tokens, the consent authority and the
  committed marker as JSON, with associated data binding every plain field:
  `orka.connector-completion`, nonce, Connection UID, subject digest,
  namespace, name, provider, mode, expiry in Unix nanoseconds and consent
  sequence.

Providers see only sealed records and the conditional commands of
`state.v1`: `CreateSealedAgentExecutionSnapshot` returns `ErrConflict` for an
existing key and the client then compares the stored snapshot, so a repeated
persist succeeds and different content returns `ErrDuplicateMismatch`.
`SaveSealedNativeSession` and `StageSealedNativeSessionImport` carry the
request digest the client computed from the plaintext.

A turn finalization that carries native state is read, decided and sealed in
the client, then committed conditionally. The embedded store used to append
the terminal messages with IDs it generated and seal the native record against
the boundary it derived, which needs the key inside the transaction. Now the
client reads the turn, the Session's transcript boundary and its stored native
record (`ReadSessionTurnFinalizationBasis`), assigns the IDs of the messages
the finalization appends, and seals the record against the boundary after
them; a carried checkpoint is opened and compared with the stored one first.
`CommitSealedSessionTurnFinalization` commits only if the transcript still has
the boundary the client read and, for a carried checkpoint, the stored record
is the one it opened; otherwise it returns `ErrConflict` and changes nothing.
A finalization without native state appends at the current end of the
transcript, as before. When the turn is already finalized, the client sends no
native state and the provider only compares the recorded finalization.

Connector writes are read, decided and sealed in the client, then committed
conditionally, as turn finalization is. The embedded store used to decide
several of them inside its transaction from plaintext: it opened a parked
completion to read its sealed committed marker, opened the custody a commit
or refresh replaced to compare tokens before retiring it, and assigned grant
and consent sequences that it then sealed into the record. Now the client
reads the Connection's custody (`ReadConnectorCustody`: tombstone, current
and retired custody, parked completions and the grant and consent counters
from one snapshot), opens what it needs, decides and seals, and sends a
command that names what it read:

- `PutSealedConnectorCredential` and `CommitSealedConnectorCompletion` carry
  the next grant sequence, and `CreateSealedConnectorConsent` the next
  consent sequence; another grant or consent since the read returns
  `ErrConflict`.
- `ReplaceSealedConnectorCredential` and `CommitSealedConnectorCompletion`
  carry the custody version the client opened, and say whether that custody
  is retired and until when. The provider copies the stored sealed bytes into
  retirement; it never compares tokens.
- `CreateSealedConnectorCompletion` and `CommitSealedConnectorCompletion`
  carry every parked completion of the Connection as read, each with the
  `SealedValueDigest` of its payload, and the uncommitted ones the client
  chose to replace or drop. The provider commits only if the Connection's
  completions are still exactly those.

A refused command changes nothing. For a grant, a consent or a completion the
client reads again, up to eight times, before it returns `ErrConflict`; a
replacement returns `ErrConflict` at once, because its caller chose the
version it replaces. The provider still enforces the rules
it can decide from plain fields: tombstones, consent order against the
committed consent, expiry at the request's time, pruning of retired material
with nothing left to revoke, and the bounds on retained consent and refresh
grants. Its commit refusals come in a fixed order (`ErrConflict`,
`ErrNotFound` for an expired completion, `ErrConnectorConsentSuperseded`,
`ErrConnectorRetiredLimit`, `ErrConnectorCustodyTombstoned`), so callers keep
the errors they branched on before. SQLite still truncates its write-ahead
log after deleting custody, so a deleted record's sealed bytes do not outlive
it in the log. The truncation runs after the write's operation commits, on a
replay too, and also removes the sealed results the removal cleared from
operation receipts.

SQLite's duplicate SQL control implementation, which tests use in place of
the Kubernetes control store, finalizes turns itself and seals native state through the client's
`store.NativeSessionFinalizationSealer`; production never installs it.

`TestProviderReceivesOnlySealedSnapshotsAndNativeSessions` records every
provider call while snapshots, imports, captures and turn finalizations with
captured and carried native state go through the client, and fails if the
provider receives a snapshot body, a native bundle in raw or base64 form, or
the key. `TestProviderReceivesOnlySealedConnectorCustody` does the same for
every connector path, including key activation, and fails if the provider
receives a token, a PKCE verifier, a per-record data key or the snapshot key
in raw, hex or base64 form. `TestSealedFormatsMatchStoredRecords` seals
records with an independent implementation of the stored formats and reads
them through the client, and the reverse; `TestSealedConnectorFormatsMatchStoredRecords`
does the same for every connector format, and
`TestConnectorCustodySealedByEarlierReleaseOpensUnchanged` opens connector
custody that the embedded store sealed before this change
(`internal/store/sqlite/testdata/connector-custody.sql`). The suite's
`sealed-snapshots`, `sealed-native-sessions`, `session-turn-records` and
`sealed-connector-*` families check that a provider stores opaque bytes
exactly and decides each conditional commit from the plain fields and the
expectations Orka sends.

## Storage configuration

`internal/storageconfig` loads which backend serves each contract before
application storage opens. Both sources produce the same `Config`:

- **Default.** Without `--storage-config`, both contracts bind to embedded
  SQLite at `--store-path`. `--store-backend` accepts only `sqlite`.
- **File.** `--storage-config=<path>` names a YAML file with `bindings`
  (`state` and `artifacts`, each `sqlite` or an adapter name) and `adapters`.
  The Helm chart renders it from `storage.bindings` and `storage.adapters`
  into the `<release>-storage` ConfigMap when a contract names an adapter.
  `--store-backend` cannot be combined with a file, and `--store-path` is the
  database for contracts bound to `sqlite`.

```yaml
bindings:
  state: postgres
  artifacts: blobs
adapters:
  postgres:
    serviceRef: {name: storage-adapter, port: 8443}
    tls:
      serverName: storage-adapter.orka-system.svc     # optional
      caSecretRef: {name: storage-adapter-ca, key: ca.crt}   # optional
    clientAuth:
      serviceAccountToken:
        audience: orka.ai/storage/postgres                  # optional; this is the default
        expirationSeconds: 3600                             # optional; this is the default
        tokenPath: /var/run/secrets/orka.ai/storage/postgres/token
  blobs:
    url: https://blobs.example.com:8443
    clientAuth:
      bearerTokenSecretRef: {name: blobs-client, key: token}
```

The example shows both authentication modes. Loading accepts contracts bound
to different backends, but startup refuses them with `SplitBindingUnsupported`
(see "Connecting to an adapter"), so a running installation binds both
contracts to one backend.

`clientAuth` sets exactly one mode:

- **`serviceAccountToken`** is the recommended mode for an adapter in the
  cluster. The controller presents a projected token for its own
  ServiceAccount, which the adapter verifies with a TokenReview, so no static
  credential exists to leak or rotate. It requires `serviceRef`: a token that
  proves the controller's cluster identity is never sent to a `url`. The file
  names the token file in `tokenPath`, a clean absolute path; the Helm chart
  projects each adapter's token to
  `/var/run/secrets/orka.ai/storage/<adapter>/token` and writes that path.
  Because the kubelet replaces the token before it expires, a client checks
  the file each time it authenticates. `audience` defaults to
  `orka.ai/storage/<adapter>`; an explicit one has at most 253 characters,
  starts with a letter or digit and uses only letters, digits and
  `. _ ~ : / @ + = -`. It must be an audience the adapter accepts and the
  Kubernetes API server does not, so the adapter cannot replay the token
  against the API server, and two adapters cannot share one.
  `expirationSeconds` defaults to 3600 and is bounded the way Kubernetes
  bounds projected tokens, from 600 to 4294967296. An empty audience or zero
  lifetime selects the default.
- **`bearerTokenSecretRef`** names a static token in a Secret. It is the
  mode for a `url` adapter outside the cluster. With `serviceRef` it is
  deprecated in favour of `serviceAccountToken` but still accepted, since
  earlier releases documented it.

Loading rejects more than one YAML document, field names in another case,
unknown and duplicate fields, a binding that names no adapter,
an adapter bound to no contract, an adapter named `sqlite`, an adapter with
both or neither of `serviceRef` and `url`, a URL that is not `https://` or has
credentials, a query or a fragment, an adapter with both or neither
authentication mode, a `serviceAccountToken` with a `url`, and a token
audience, lifetime or path out of bounds. The file has no namespace fields:
Services and Secrets resolve in the installation namespace.

The configuration digest is `sha256:` followed by the hex SHA-256 of
`orka.storage.configuration.v1`, a NUL byte and the compact JSON of the
bindings in contract order, with the token defaults filled in. It covers each
binding's backend, SQLite path, endpoint, TLS settings and authentication:
the Secret references, or the token mode with its audience, lifetime and path.
It never covers Secret or token values, and does not depend on the source:
the default flags and a file binding both contracts to the same SQLite path
have the same digest. Startup logs the source, digest and backends.

`Config.Resolve` reads the referenced Secrets with the manager's direct API
reader, so it does not wait for the cache. A configuration that uses only
SQLite reads nothing, and a `serviceAccountToken` adapter reads only its CA
Secret, if any. A bearer token must have at least 32 bytes of visible ASCII,
and a CA bundle at least one PEM certificate.

After the Secrets resolve, `Config.Plan` picks the one backend that serves
both contracts: embedded SQLite or one adapter. Contracts bound to different
backends stop startup with `SplitBindingUnsupported`; nothing falls back to
SQLite. Every failure carries a stable reason for later status reporting:
`InvalidConfiguration`, `SecretNotFound`, `SecretKeyMissing`, `InvalidSecret`,
`SecretUnavailable`, `SplitBindingUnsupported`, or one of the adapter reasons
below.

### Connecting to an adapter

`internal/storageclient/remote` connects the controller to an adapter.
`remote.Open` dials a control connection and a bulk connection with
`wire.Dial`: TLS 1.3 with the resolved CA bundle (system roots without one) and
the server name, `<service>.<namespace>.svc` for a `serviceRef` unless
`tls.serverName` overrides it. All per-call credentials require
transport security. `remote.StaticToken` holds a resolved
`bearerTokenSecretRef`. For a `serviceAccountToken`, the client opens the
projected `tokenPath` on every call and checks the file identity, size and
modification time on that handle. It reads the contents again when any of
those change, when the last read was within two seconds of a modification,
and at least every 30 seconds. Replace the file atomically for immediate
rotation. An in-place rewrite that preserves both size and modification time
can take up to 30 seconds to take effect.

If the client cannot open or read the file, or detects a change during the
read, it drops the cached credential and returns `ErrUnavailable` before
sending the call.

A ServiceAccount token is sent only to a `serviceRef`. In addition to the
configuration check, `remote.NewOptions` refuses a `url` for it and `Open`
refuses any target other than
`dns:///<service>.<namespace>.svc:<port>`. `Open`
then calls `DescribeServer` and builds `wire.NewClient` bound to the described
dataset, the server's protocol revision, the bulk connection and the
provider's limits. The checks run in this order, each with a stable reason:

| Reason | Condition | Retried |
| --- | --- | --- |
| `AdapterUnavailable` | No answer to `Describe` before `--storage-adapter-connect-timeout` (default two minutes) | With backoff until the timeout; each retry also resets gRPC's reconnect backoff |
| `AdapterTLSFailed` | The handshake failed on certificate verification, a TLS alert or a non-TLS peer | No |
| `AdapterAuthRefused` | `Describe` returned `ErrUnauthenticated` | No |
| `AdapterIncompatible` | `Describe` returned `ErrIncompatible`; another `ContractVersion`; a `ContractRevision` below this client's; a protocol revision below `wire.ProtocolRevision` (on a partial wire, one that does not serve every required family); `DatasetIncompatible`; no dataset ID; or no declared families | No |
| `AdapterContractMissing` | `Describe.Contracts` lacks a contract part bound to the adapter | No |
| `AdapterWireIncomplete` | The adapter does not declare a required family; or, with the partial wire off, the wire does not carry a family or the adapter does not declare one | No |

The connection serves both contracts through one `wire.Provider`, which the
storage client takes as `State`, `Artifacts` and `Embedded`, so the same-store
check of `storageclient.New` holds. `Provider` embeds the `*wire.Client`, so
every method with an RPC is the client's own method; wiregen writes
`zz_generated.provider.go` with a stub for every contract method without one,
returning `wire.UnservedFamilyError` (which matches `ErrIncompatible`, so callers
treat it as permanent, never as a temporary `ErrUnavailable` they would requeue
forever) and the tables behind `wire.UnservedFamilies(serverRevision)`. Wiring a
family removes its stubs on the next generation. A client bound to an older
server refuses a method newer than the server's revision with the same error.

`Describe` also lists the families the adapter implements, so an adapter on the
current revision that stubs part of the contract is refused at startup rather
than when a stubbed method is first called. `wire.NewServer` declares each
family on the wire whose methods its providers all implement. A provider that
stubs methods implements `wire.PartialProvider`, whose `UnimplementedMethods`
names them; one stubbed method withholds its whole family, and a name that is
not a contract method fails `NewServer`. A provider's list counts only for the
methods the server sends it: state methods go to the state provider, artifact
methods to the artifacts provider, dataset and ownership methods to the state
provider when there is one, and `HealthCheck` and `Describe` to both.
`adapterkit.Serve` hands its providers to `NewServer`, so an adapter names the
methods it stubs and never maintains a family list. A server built before the list declares
nothing, and the controller refuses it with `AdapterIncompatible`, since it
cannot tell what such an adapter stubs. This breaks no released adapter: every released library
serves a protocol revision the controller already refuses. Unserved families
are those newer than the server's revision plus those the server does not
declare. Every family on the wire is required (`remote.RequiredFamilies`)
except the gateway's delivery and cleanup families (`remote.OptionalFamilies`),
which only `--gateway-enabled` uses; a family added to the wire is required
until it is listed as optional and mapped to the feature flag that uses it.
The client refuses a method of an undeclared family with an
`UnservedFamilyError` without sending it.

Startup on an adapter (`openControllerAdapterStore`) then:

1. On a partial wire, refuses each enabled feature flag whose families are not
   served (`--enable-ahp-api`, `--github-sign-in-enabled`,
   `--connectors-enabled`, `--gateway-enabled`) with `AdapterWireIncomplete`.
2. Loads the snapshot key. The managed Secret may mint one only when
   `Describe` reports origin `new`, state `ready`, an incomplete bootstrap and
   an empty dataset; any other dataset without a key fails closed.
3. Activates the key. With `storageclient.Options.PartialWire`,
   `ActivateSnapshotKey` skips and logs a sealed family the provider refuses
   with `UnservedFamilyError`; Orka cannot have written to or read from it.
   Without it nothing is skipped.
4. Calls `CompleteDatasetBootstrap` over the wire when `Describe` reported the
   bootstrap incomplete, retrying temporary failures and unknown outcomes
   briefly, as repeating it is safe.
5. Adds the connection as a runnable that does not need leader election. It
   sets `orka_storage_adapter_up{contract,backend}` from a periodic health check
   and closes both connections when the manager stops.

Orka does not call `BindDataset` yet. A dataset's owning installation comes
from `AdvanceControllerEpoch`, which records the installation on an unbound
dataset and refuses any other installation with `ErrFenced`. The takeover's
dataset identity, `DatasetChanged` hold and incarnation checks are unchanged.

Fails closed: contracts on different backends, SQLite with an adapter, an
incomplete wire without the flag, an adapter that declares no families or
lacks a required one, an enabled feature whose families are missing, a dataset
that needs a key the Secret lacks, and every refusal in the table. In the API,
`storageHTTPError` is the one mapping from storage errors: `ErrNotReady` and
`ErrUnavailable` answer `503` with `Retry-After`, `ErrOutcomeUnknown` answers
`409` without one, and `UnservedFamilyError` answers `501` naming the family.

### Envelopes in the storage client

Below the policy layer and the sealing step, so a digest covers exactly what
the provider receives, the client runs every write through generated
decorators of the two providers (`internal/storageclient/envelope_gen.go`, written by
`go generate ./internal/storageclient` from the provider interfaces and the
method catalog; `make generate` runs it and a test fails if it is stale).
Reads and administrative methods reach the provider unchanged.

- **Fence.** A write first waits for the fence of the dataset that serves its
  contract. The controller epoch manager is the fence source: it opens a
  contract's fence once that contract's dataset has advanced to the acquired
  epoch. A write waits up to ten seconds for a fence source to be bound and
  for that fence to open, and is then refused with `ErrNotReady`.
- **Envelope.** The client creates one operation per write: the dataset ID
  and fence the fence source gives, a new UUIDv7 operation ID, the digest of
  the arguments as they are when the write is issued, the issue time and the
  next sequence. A method that takes its own fence, such as the outbox
  family, carries that fence in its envelope, so a caller holding a replaced
  fence is still refused with `ErrFenced`. A context that already carries an
  envelope belongs to a caller that owns the operation, such as the shared
  suite, and the write runs once with it. That caller owns the request too:
  the client sends it unchanged and assigns no identity or time, so a caller
  that supplies a write envelope must stamp identity and time before
  computing its digest, and the client refuses a request that lacks them
  with `ErrValidation`. The same holds for what the client would redact,
  bound or otherwise prepare (memory and proposal text, gateway text and
  metadata, threat models, usage names and execution events): a caller that
  supplies a write envelope must send an already redacted and truncated
  request, the client refuses one it would change, and one it would not
  change is sent as it is. No production caller supplies its own envelope.
- **Retries.** After `ErrUnavailable` (nothing committed) or
  `ErrOutcomeUnknown` (it may have), the client retries the same envelope with
  the same arguments, with backoff, for at most thirty seconds after that
  first failure, and never once the operation is `MaxOperationAge` old, less
  `MaxClockSkew`. Every retry runs under that bound, so a provider call that
  stalls cannot hold the write past it; a retry the bound ends in flight may
  have committed and goes to resolution. When the call's deadline comes
  first, it ends the retries instead. A retry it ends returns the context
  error without resolution, as any call its caller abandons does, so its
  outcome is unknown to the caller, unless an earlier attempt's outcome was
  already unknown: the client then resolves the operation, as above. The
  first attempt runs under the call's deadline alone, so a long write is not
  cut short. A replay of a committed operation returns its original result.
  `ErrClockSkew` is returned as `ErrNotReady`.
- **Resolution.** When retrying cannot settle an unknown outcome, or a later
  attempt is refused, the client calls `ResolveOperation` once. A committed
  operation is attempted once more to read its result as a replay. Any
  refusal of that replay, including a moved Task data fence or a sealed
  connector result cleared when its custody was removed, leaves the result
  unreadable and the write returns `ErrOutcomeUnknown`. Task data access
  preserves that uncertainty even if a handler translates the error, and
  never substitutes a cleanup refusal that would trigger reauthorization
  and a new operation. The API returns 409 without a retry hint. An aborted one
  returns `ErrOperationAborted`, joined with the refusal when a
  refusal ended the attempts, or with `ErrUnavailable` when only transient
  failures did, because nothing committed and running it again is safe. An
  error that leaves the outcome unknown matches only `ErrOutcomeUnknown`. An
  operation the client cannot settle, because the store is
  unreachable, returns `ErrOutcomeUnknown` and joins the dataset's unresolved
  set: new writes to that dataset are refused with `ErrNotReady` while the
  client keeps resolving the set in the background. An operation that
  `ResolveOperation` finds too old to settle leaves the set with its outcome
  permanently unknown. A Kubernetes protocol step in that state goes on as
  its protocol says in "Kubernetes control protocols" above. Holding the work
  that other writes affect is not covered yet.
- **Sealed writes and callback protocols.** The client seals a record, or
  computes a conditional command, once per write, and every retry resends the
  same request with the same envelope. A seal uses a fresh nonce, so a
  resealed retry would have another digest and be refused with
  `ErrDuplicateMismatch`. A retry the client makes after its own conflict,
  such as a connector custody commit that lost a race, seals again and is a
  new operation.
- **Identities and clocks.** Above the decorators, the client fills the IDs
  and creation times described in "Client-assigned identities and times",
  and the write's envelope is issued at that same time. While the last clock
  check found a dataset's clock more than `MaxClockSkew` away (see "Provider
  clock and skew"), new writes to it are refused with `ErrNotReady`.
- **Callers.** `store.IsTemporaryStorageError` matches `ErrNotReady`,
  `ErrUnavailable` and `ErrOutcomeUnknown`. The API answers `ErrNotReady` and
  `ErrUnavailable` with 503 and a `Retry-After` hint, in its shared error
  handler, the gateway ingress,
  gateway store and internal task-data paths, the worker message and
  execution event routes, and the memory routes. `ErrOutcomeUnknown` answers
  409 without `Retry-After`: HTTP retries do not preserve the storage operation
  ID, so resubmitting may consume a new message batch or create another
  provider-assigned record. The response tells callers not to retry this
  request; HTTP result recovery requires a future request-level idempotency
  protocol. Task result collection
  requeues the Task instead of completing it without its result, repository
  monitor implementations retry an artifact the store has not accepted
  instead of blocking, and gateway admission no longer reads a fenced write
  as a Session ownership conflict.
  The SQLite in-process store never returns `ErrUnavailable` or
  `ErrOutcomeUnknown`; those paths matter once a provider runs out of process.

## Kubernetes control authority and retained SQL compatibility

`store/kube.NewComposite` receives precisely `SessionTurnPersistenceStore`,
`OutboxPersistenceStore` and `SessionCleanupPersistenceStore` through
`kube.SQLitePersistence`. It implements
the production `DurableControlStore` using Kubernetes resources and Leases.

| Interface | Production owner |
| --- | --- |
| `ControllerEpochStore`, `ControllerEpochMutationStore` | ControllerEpoch resource, resource versions and epoch Lease interlock. |
| `PromptAttemptStore`, `PromptAttemptRetentionStore` | PromptAttempt resources and durable Task finalization evidence. Both `PreparePromptAttemptReclamation` and `ReclaimPromptAttempts` route through the Kubernetes control store. |
| `SessionControlStore` | RuntimeSessionControl resources and mutation Leases; delegates turn payload persistence to SQLite. |
| `BranchClaimStore`, `PublicationStore` | BranchClaim and Publication resources, with immutable identity and resource-version preconditions. |
| `ExternalEffectIdentityReader`, `ExternalEffectStore` | ExternalEffect resources and operation identity/receipts. |
| `OutboxProjectionStore` | Kubernetes epoch validation around SQLite `OutboxPersistenceStore`. |
| `SessionCleanupStore`, `SessionCleanupRecoveryStore`, `GatewaySessionCleanupStore` | Kubernetes/runtime deletion coordination, delegating durable intents and transcript cleanup to SQLite. |

The SQL tables `prompt_attempts`, `prompt_attempt_reclamations`,
`session_controls`, `branch_claims`, `publications` and `external_effects` remain
in the validated on-disk layout for compatibility and test fixtures. Their
duplicate SQL control-authority implementations are not production provider
requirements. `controller_epochs` also supplies the real subordinate mirror;
`session_turns` and `outbox_projections` contain real production persistence and
must not be discarded with the duplicate control implementation.

[#613](https://github.com/orka-agents/orka/issues/613) owns retiring or isolating
the test-only control implementation. [#620](https://github.com/orka-agents/orka/issues/620)
owns misleading snapshot reference counts: the current SQL count includes both
duplicate prompt attempts and real persisted SessionTurns. This inventory does
not redefine those counts. [PR #574](https://github.com/orka-agents/orka/pull/574)
removed harness v1 and its `harness_v1_attempts` and `runtime_sessions` tables.

## Conditional commands

Provider methods take no Go callbacks. Each operation that used to run an
Orka callback inside a database transaction is now a protocol with the same
three steps: the provider resolves the target without returning its content,
Orka authorizes or computes with no provider transaction open, and a
conditional command applies only while the target and its version still
match. A changed target or version returns `ErrPreconditionFailed` (which
also matches `ErrConflict`) with nothing applied or disclosed. The storage
client runs Orka's side, so callers keep their interfaces. The shared suite
covers each protocol, including competing callers. The sealed families' read,
decide and commit steps (turn finalization with native state and connector
custody, described in "Key custody and sealing") follow the same shape but
report a changed target with `ErrConflict`.

| Operation | Protocol |
| --- | --- |
| Memory proposal application (`ApplyMemoryProposal`, `AuthorizeExistingMemory`, `AuthorizeMemoryChange`) | `ResolveMemoryProposalApplication` returns the memory ID the application would return (the applied memory, or one already created from the proposal) and the proposal status and applied ID it read, but no memory content. Orka authorizes that exact memory for an external caller; a new memory is covered by the caller's create permission, and Orka builds and redacts it from the stored proposal. `CommitMemoryProposalApplication` applies only if the proposal still resolves to the same target. Competing applications create one memory: the losers' retries resolve, authorize and return the winner's memory. A consolidation proposal also needs `update` on every memory it targets; the provider changes those targets in the same transaction, and only while each is at the generation the proposal names, otherwise it returns `ErrConflict` and changes nothing. |
| Task data access (`WithAuthorizedTaskDataAccess`, `WithTaskDataAccess`, which replace the task-data transaction methods) | `ResolveTaskDataFence` returns the namespace or Task cleanup generation. A Task is registered (`RegisterTaskDataFence`) only after a first successful authorization, and the registration is released when the access it was created for fails. Orka authorizes against live Kubernetes state, then sends the fence, with the authorized Job identities, in the context of each data call. Trusted controller access (`WithTaskDataAccess`) registers a Task only for the duration of the access, so it leaves nothing behind for a Task that may already be finalized. Every fence-checking method listed on `TaskDataFenceStore` refuses a moved generation with `ErrTaskDataCleanupChanged` or a revoked Job with `ErrTaskJobRevoked` in the same transaction as its own reads and writes. The calls of one access are separate operations: each either completes before an invalidating cleanup, which then removes its effect, or is refused, and callers retry with fresh authorization. A definitely uncommitted refusal that a caller turned into its own error is still reported as the fence error. An uncertain write or an unreadable committed result remains `ErrOutcomeUnknown`, even after handler error translation or a joined cleanup error, and is never automatically repeated under fresh authorization. A parent's request to cancel a child first commits a deduplicated `TaskCancellationRequested` execution event, bound to both Task UIDs, under the parent Job and cleanup fence. That commit orders cancellation against revocation: revocation before the intent refuses the action, while an intent committed first may finish publishing its Kubernetes annotation after revocation. Publication retains the child's UID and resourceVersion preconditions and never holds a provider transaction open. Evidence that must not be recorded in part, such as a recovered approval decision and its execution outcome, uses one grouped append (`AppendExecutionEventsIfAbsent`). |
| Scan Task ingestion (`SecurityStore.ApplyScanTaskIngestion`) | Orka reads the receipt and the run, validates the live RepositoryScan identity before applying and again before committing, and runs the application logic against a store that records its reads, with the results it saw, and its writes. A read of records an earlier recorded write may have changed is answered by `PreviewScanTaskIngestion`, which runs the steps so far with the provider's own write semantics and keeps nothing. `CommitScanTaskIngestion` applies the writes, the run update and the receipt in one transaction only while the stored run equals the run Orka read and every recorded read still returns what Orka saw, compared field by field with an empty list equal to an absent one and times compared as instants (`ScanRunsEqual`, `ScanIngestionReadsEqual`); a step's provider-assigned times come from the commit's time, so a preview and its commit agree. A changed run or read returns `ErrPreconditionFailed` with nothing changed, and the reconciler repeats the ingestion from fresh state. |

Two callback-shaped interfaces stay in Orka because they are not storage
provider operations:

| Operation | Why it stays in Orka |
| --- | --- |
| `ControllerEpochMutationStore.WithControllerEpochMutation` | A Kubernetes Lease interlock around a short Kubernetes mutation, implemented by the Kubernetes control store. It is not a cross-resource transaction; UID/resourceVersion checks and ambiguous-outcome handling remain necessary. |
| `SessionRuntimeCleanupFunc` / `kube.WithSessionRuntimeCleanup` | The local dispatcher retires the exact resident runtime after the durable cleanup intent fences new work, before authority deletion. It runs outside the epoch mutation lock, and mutations and short receipt writes revalidate their fences. |

### SQLite-only behavior at the seam

The contract and the storage client contain no SQL. Some SQLite behavior is
not a contract obligation, and a remote backend may differ:

- The embedded store sets `PRAGMA secure_delete=ON`, so deleted content is
  overwritten in the database file. The contract does not require it: a
  remote backend may keep deleted bytes in its storage, logs or backups until
  its own retention removes them.
- Monitor and security list cursors are SQLite offsets; see "Rules reserved
  for later steps".
- `UpdateScanRun` decides whether a newer run of the same RepositoryScan was
  admitted by `rowid` order. The contract does not yet define that admission
  order for other backends.

Typed turn finalization, deferred outbox activation, gateway projection,
deduplicated event/plan append, native-session finalization and cleanup intents
already express grouped workflows. Future work should preserve these guarantees
before introducing new protocol names, lost-response receipts, transport or
backend selection. Encryption/sealing and memory protections must remain owned
by Orka above an eventual external adapter; the storage client already owns
snapshot, native session and connector custody sealing, and their stored
formats are unchanged.

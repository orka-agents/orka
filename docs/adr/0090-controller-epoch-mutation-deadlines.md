# 90. Bound control-store mutations by the age of the controller epoch token

Date: 2026-12-20

## Status

Proposed. Extends the interlock in [#1901](https://github.com/orka-agents/orka/pull/1901)
with the token-relative deadline and failure cases proposed by Sertaç Özercan in
[#1218](https://github.com/orka-agents/orka/pull/1218).

## Context

A controller can lose leadership between checking its epoch and writing a record.
The epoch Lease carries a mutation token so that a successor must wait for the
current writer. The token expires after two minutes to allow recovery after a
crash. A slow acquisition response consumes some of that time before the writer
can start. Starting a fresh timeout on receipt would give a delayed writer a
longer budget than the Lease allows.

## Decision

Start the work budget immediately before sending the token update. Give exclusive
operations, including storage holds, a context ending at most 60 seconds later.
Preserve earlier caller deadlines and the 20-second limit on mutation callbacks
and batches. Reject expired work before admission. Cancel the work context on
release. Give token removal an independent five-second budget per attempt so a
cancelled caller can still release the Lease.

Disjoint records can share one acquisition. By default the last participant
releases it. Writers yield for 120 ms after an 800 ms burst. A successor can
request a handoff through a separate Lease. That request conveys no authority.
Only a successful conditional update of the authoritative Lease moves the epoch.

With explicit opt-in, eligible batches may reuse a token for up to five seconds
from acquisition, with at most 500 ms idle between batches. Reuse requires a live
read matching the Lease UID, opaque resource version, token, epoch and holder,
with sufficient lifetime left. Reuse never resets the work budget. Shutdown
stops parking tokens and attempts to release any held token.

## Consequences

Cancellation cannot retract an API request already accepted by the server.
Scheduling pauses and clock skew can consume the remaining margin. The Lease
and a record do not form an atomic transaction. Keep record version checks and
idempotent recovery. After an ambiguous response, reconcile against live state
before assuming a write failed. Release only the matching token.

Keep reuse disabled until every controller and rollback target supports handoff.
For transitions involving older writers, stop admission, drain outstanding work,
reconcile uncertain outcomes and obtain a fresh fence. Simulating missing
handoff signals cannot establish compatibility between deployed binaries.
See the [handoff measurements and rollout procedure](../development/acp-control-benchmarks.md).

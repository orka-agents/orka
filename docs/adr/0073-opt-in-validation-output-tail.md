# ADR 0073: Keep repository monitor validation output only on opt-in

Date: 2026-12-08

## Status

Proposed. Supersedes the validation-output entry for
`TaskReconciler.collectResult` in [ADR 0064](0064-code-comment-decisions-controller.md)
if accepted.

## Context

Validation commands may process source or fixtures containing credentials.
Excluding command output by default limits disclosure, but an exit code alone
does not give reviewers or repair Tasks enough information to diagnose failures.

## Decision

Keep excluding validation output by default. A repository monitor can bind a
nonzero `spec.validation.outputTailBytes` when it starts a validation command.
In that case, collect only bounded, line-aligned evidence, with best-effort
redaction in both the worker and controller. Discard the captured text if the
worker loses its redaction context. The Task outcome, not the evidence, still
determines validation status.

## Consequences

The captured text is untrusted and may contain values the redactor misses. The
option is only suitable where the operator would accept the command's output in
a review comment. Before accepting this decision, make the worker's evidence
channel inaccessible to the validation command so raw output cannot bypass
supervisor redaction and reach Pod status through that channel.

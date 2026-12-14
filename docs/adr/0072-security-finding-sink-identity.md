# 72. Keep security findings with different sinks separate

Date: 2026-12-03

## Status

Accepted. Narrows the semantic finding match in `controller.findingIdentityMatchScore`. The
same-run grouping by a shared broken control in `controller.findingWithSharedAnchor`
([ADR 0064](0064-code-comment-decisions-controller.md), "Findings merge when they share a
broken-control anchor") is unchanged.

## Context

A RepositoryScan reports the same bug many times: from several review slices, and again on
every later run. Orka merges these reports into one finding so that its validation, triage
decision, and patch carry over. The semantic match treats two findings as the same when they
have the same category, the same primary file, and nearby evidence lines. The primary
location is the first evidence a reviewer cites.

That match breaks when two different bugs pass through shared code. Reviewers often cite the
first place an attack enters, such as a request dispatcher or an auth middleware. On a real
scan, a token leak through a service proxy and a password leak through repository settings
both used the category "Credential disclosure", and both cited the same dispatcher lines first.
Orka merged them. The first bug disappeared, and the merged finding kept the first bug's
validation result, so a claim nobody had checked showed as validated.

Review results already mark each evidence location with a role. The `sink` role is where the
harm happens. Two reports of one bug reach the same sink. Two bugs behind one dispatcher reach
different sinks.

## Decision

- Two findings whose sink evidence points at different code are different findings, whatever
  else they share (`controller.findingSinkEvidenceConflicts`).
- If either finding names no sink, the semantic match works as before. Older reviews that do not
  mark roles keep their existing behavior.
- Two sinks are the same code (`controller.findingSinksAgree`) when all of these hold:
  - They are in the same file.
  - Their line ranges overlap or are at most 5 lines apart, measured between the ranges rather
    than between their first lines, or one of them has no line number. This allows for small
    edits between runs.
  - Their symbols do not conflict.
- Symbols are free text written by the reviewer and are not checked against the source
  (`controller.findingSinkSymbolsConflict`):
  - Symbols compare as identifiers. Case and underscores count, so `proxyGet`, `ProxyGet`,
    `proxyget`, and `proxy_get` are four different names. Surrounding spaces and a trailing `()`
    are ignored.
  - A qualified name matches its unqualified form, so `Service.proxyGet`, `Service::proxyGet`,
    `Service#proxyGet`, and `svc->proxyGet` all match `proxyGet`. Only these qualifier separators
    count; an underscore is not one, so `proxy_get` does not match `get`.
  - Different names conflict even when the lines overlap, so `proxyGet` and `proxyPut` are
    different sinks. A name that only shares a suffix, like `doProxyGet`, conflicts with
    `proxyGet`.

## Consequences

- A bug reported behind shared code keeps its own finding, validation, and triage state.
- Two reports of the same bug that disagree about where the harm happens now stay separate. This
  makes duplicate findings more likely, which is easier to notice than a missing bug.
- Findings merged before this change stay merged. A later run can still match into such a
  finding through any sink it has absorbed.
- The Security Scan E2E fixture reports two findings that share a dispatcher but have different
  sinks, and the E2E script checks that both are stored.

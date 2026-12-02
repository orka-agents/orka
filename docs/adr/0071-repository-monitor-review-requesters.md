# 71. Gate repository monitor review requests on code owners or named teams

Date: 2026-12-02

## Status

Accepted. Adds `spec.review.requesters` and lets an admitted account request a
re-review by applying a review label again. A `review` comment command and GitHub
review requests are later changes that reuse the same gate.

## Context

`spec.targets.pullRequests.includeLabels` puts a pull request into review scope
when it carries a label. GitHub lets any account with the Triage role add labels,
so on many repositories a much wider group than the maintainers can start model
runs and published reviews. Repair labels already check the labeller's repository
permission, but that check only separates write access from triage. It cannot
express "the people who own this code".

A monitor can run without a webhook, on a schedule only. Any gate therefore has to
work from data the controller can read on its own. Webhook payloads only add speed,
and GitHub documents that a webhook `sender` is not always the account that caused
the event.

With `trigger: open`, a pull request is reviewed once. Later heads are reviewed
only on an API `review` command, so maintainers working in GitHub have no way to
ask for another review.

## Decision

- `spec.review.requesters` names who may request a review: `codeOwners: Repository`
  and/or `teams: [org/slug]`. An account is admitted if any configured source
  admits it. CEL rejects an empty block. Leaving the field unset keeps the current
  label-only selection and adds no GitHub calls.
- The requester is the account behind the latest `labeled` event, still standing,
  of a review label (`targets.pullRequests.includeLabels` or
  `repair.includeLabels`), as read from the issue events API. Poll runs and webhook
  runs share this path, and the webhook sender is never consulted. If several
  review labels are present, one admitted labeller is enough.
- `Repository` CODEOWNERS scope admits an account named on any rule line, or an
  active member of a team named on any rule line. The file is read from the pull
  request's base branch, never the head, in GitHub's search order: `.github/`, the
  root, then `docs/`. Owner teams in another organization are ignored, as are email
  owners. Only active team memberships count; pending ones do not. Matching
  CODEOWNERS rules against changed paths is deliberately left out, and the enum
  leaves room for a `ChangedPaths` value later. A single catch-all rule, the common
  case, gives the same answer either way. Path matching would need the changed
  files list and a faithful CODEOWNERS glob matcher, and its answer would move as
  heads change.
- Everything fails closed. In each of these cases nobody is admitted, the pull
  request is skipped with `review_requesters_unavailable`, and the
  `ReviewRequestersReady` condition names the reason:
  - a 403 (`GitHubPermissionMissing`);
  - no CODEOWNERS file on the base branch (`CodeOwnersUnavailable`);
  - a team the credential cannot see (`TeamNotVisible`);
  - label history longer than Orka reads (`EventHistoryIncomplete`).
  Rate limits and server errors fail the run so it is retried. An account that is
  not admitted gives `review_requester_not_authorized`. Each skip emits one
  `item_skipped` event when the item enters that state, not one per run.
- Repair labels that cause reviews (`repair.includeLabels`) must pass both the
  existing permission check and the requester gate. `repair.ciOnlyLabels` do not
  review, so only the permission check applies to them.
- Re-label: an admitted `labeled` event is a fresh request when it is newer than
  the PR's last review start and has not been consumed. "Last review start" is the
  later of the newest review record and the last review Task's creation. A fresh
  request reviews the current head once, even if that head is already reviewed or
  `trigger: open` would skip it. Selecting the head records a
  `review_request_accepted` monitor event whose deterministic ID marks the request
  consumed. Labels that predate the last review do not trigger anything, so
  enabling the field does not re-review existing pull requests.
- Publication is unchanged. A re-review of an unchanged head follows
  `review.publish.sameHeadPolicy`, so under `skip` it is recorded but not
  republished. Monitors that want a visible re-review set `update`.
- Admission is re-checked on every run, with lookups cached only for that run. With
  `trigger: push`, every-head review therefore continues only while an admitted
  account's label stands, and revoking membership takes effect on the next run.
- GitHub cannot request a third-party GitHub App as a pull request reviewer: the
  review request API accepts user logins and team slugs only. Requesting Orka from
  the reviewer menu will therefore use a dedicated organization team. Orka will
  handle `review_requested` for that team, gate the requester the same way, and
  clear the request after publishing. It will not use a machine user, which would
  need a stored personal token and would move published reviews off the App
  identity.

## Consequences

- Credentials need organization Members read permission for team checks and
  Contents read permission for CODEOWNERS. A missing permission blocks gated reviews
  and is reported; it is never ignored.
- Each labelled pull request costs an issue events read per run, plus cached team
  and CODEOWNERS reads, while the field is set.
- The gate covers who can start a review, not how many reviews a pull request
  gets. With `trigger: push`, an author can still push many heads after one
  admitted label; `review.maxRounds` bounds that.
- An account with triage access can remove and re-add a label to take the pull
  request out of scope. It fails closed and shows as a skip reason.
- Readiness status publication is unchanged and still follows the labels alone.

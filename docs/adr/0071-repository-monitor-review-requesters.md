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
  active member of a team named on any rule line, provided the account has write,
  maintain or admin permission on the repository. GitHub ignores code owners
  without write access, and a CODEOWNERS entry can outlive the access it was
  written for. An owner team counts only if it is visible rather than secret and
  has write access to the repository itself, as GitHub requires of team code
  owners. Teams named in `teams` are admitted as configured, with no
  repository-role check. The file is read from the pull
  request's base branch, never the head, in GitHub's search order: `.github/`, the
  root, then `docs/`. Owner teams in another organization are ignored, as are email
  owners. Only active team memberships count; pending ones do not. A backslash
  escape in a pattern stays part of the pattern, so an escaped space never turns
  path text into an owner. Every `#` starts a comment, escaped or not; GitHub
  documents that escaping a leading `#` does not work, and treating every `#` the
  same way is stricter. A line with a malformed owner token, or a `!` or `[`
  pattern, is skipped whole. If the Contents API omits inline content, Orka reads
  the selected file as raw content and applies the same size limit. Logins may
  contain `_` for Enterprise Managed Users. Matching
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
  - label history longer than Orka reads, or a review label on the pull request
    with no `labeled` event naming who added it (`EventHistoryIncomplete`).
  Rate limits and server errors fail the run so it is retried. A 403 counts as a
  rate limit when its body says so, when `X-RateLimit-Remaining` is 0, or when it
  carries `Retry-After`. An account that is
  not admitted gives `review_requester_not_authorized`. Each skip emits one
  `item_skipped` event when the item enters that state, not one per run.
- The team lookup and the membership lookup need the same organization Members
  permission. A credential that can read the team can therefore read its
  memberships, and a 404 from the membership endpoint means "not a member".
- A problem in any run sets the condition to False. Only a run over the full
  inventory sets it to True, or to Unknown (`NoRequestsChecked`) when no labelled
  pull request needed a check. This stops a targeted run from overwriting a
  problem found elsewhere, and lets a fixed credential clear the condition.
  `requesters` is rejected at admission unless
  `targets.pullRequests.includeLabels` is set. Without review labels every pull
  request is reviewed, so the field would gate nothing while claiming to. Repair
  labels alone do not satisfy the rule, because they do not narrow review
  selection. A later `review` comment command may relax the rule. The controller
  still reports `NoReviewLabels` as defence in depth, in case an object reaches it
  without the rule.
- A review already queued when its label changes hands runs to completion while
  its Task is pending, running or awaiting ingestion. It was admitted when it was
  queued. The item is still refreshed, and later heads follow the new labeller. If
  that Task is gone or failed, the pull request is refused like any other.
- Repair labels that cause reviews (`repair.includeLabels`) must pass both the
  existing permission check and the requester gate, including a label that is
  also listed in `targets.pullRequests.includeLabels`. `repair.ciOnlyLabels` do not
  review, so only the permission check applies to them. When automatic repair
  covers a pull request only because of its review label, the requester gate
  runs before any repair is considered, and again before a queued repair runs. A
  refused labeller therefore cannot start repairs either. Repair limited to CI by
  a `repair.ciOnlyLabels` label is unaffected by a refused review label.
- A refusal does not overwrite the verdict of a head that was already reviewed.
  The verdict stays as it was, so readiness and automerge are unchanged, and
  only the skip reason records the refusal. If a queued re-review of that head
  lost its Task, the refusal restores the head's newest review record, both its
  verdict and its ID, so readiness and automerge validation can still use it.
- The gate is evaluated only when it decides something. API commands are
  dispatched before any requester lookup. Pull requests that cannot be reviewed
  this run, such as drafts, blocked or over-limit pull requests and ones with a
  review in flight, are skipped without lookups; automatic repair has its own
  guards for each of those cases. Otherwise the gate runs before automatic repair
  when a review label puts the pull request in full repair scope, and before
  review selection. A refused permission lookup for a repair label is reported
  without blocking a review that an ordinary review label admits.
- A fresh request defers automatic repair that has not been queued, so the
  requested review runs first. A repair already queued runs first, and the
  request then reviews the repaired head. When `review.requireGreenCI` would
  hold that review back, only a CI repair may run, so a red head does not stall
  both.
- Re-label: an admitted `labeled` event is a fresh request when it is newer than
  the start of the PR's last review and has not been consumed. The start is the
  creation time of the last review Task. The newest review record's time is used
  only when that Task no longer exists, because a record is written when the
  review finishes. A fresh request reviews the current head once, even if that
  head is already reviewed or `trigger: open` would skip it. Once its Task is
  created or recovered, Orka records a `review_failures_reset` monitor event for
  that head, dated at the Task's creation, which starts the head's
  `review.maxFailedAttempts` count again. A request whose Task was never created
  resets nothing. Only that event resets the count for a label request, and only
  for the head it names, so consuming an older standing label or a request on
  another head leaves the count alone. When the requested review of a later head
  fails, `trigger: open` does not stop its retries while an admitted label
  stands; they follow `review.failedAttemptBackoff` like any other failed review.
  A later head with no such event stays skipped under `trigger: open`. Every
  gated review Orka starts records a `review_request_accepted` monitor event,
  written after the item records the review. The event's ID is derived from the
  admitted label event,
  so that label is consumed, the first label included. A cluster clock running
  behind GitHub therefore cannot make the label that caused a review look like a
  new request. Labels that predate the last review do not trigger anything, so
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
- While the field is set, each labelled pull request costs an issue events read
  of up to ten pages per run. A pull request that is also a full-repair candidate
  reads the events and the labeller's permission once more, in the existing repair
  label check. Team, membership, CODEOWNERS and code-owner permission reads are
  cached for the run. A rate limit fails the run, which is then retried, so a
  large labelled backlog spends its rate budget before it skips anything.
- The gate covers who can start a review, not how many reviews a pull request
  gets. With `trigger: push`, an author can still push many heads after one
  admitted label; `review.maxRounds` bounds that.
- An account with triage access can remove and re-add a label to take the pull
  request out of scope. It fails closed and shows as a skip reason.
- Readiness status publication is unchanged and still follows the labels alone.

# Teammate wiki proposals

This is a draft proposal. It changes no production behavior.
[ADR 0091](../adr/0091-teammates.md) still governs Teammates. It keeps turns
read-only, replies in the owner's inbox and publication out of scope. Native proposal
writes would need a reviewed amendment to that decision.

A Teammate may suggest an edit to a shared wiki page. Its owner decides whether
the suggestion leaves the private inbox. A separate editor decides whether it
enters the wiki. The Teammate does neither.

## What the prototype does

The [pilot walkthrough](../../examples/adaptive-retrieval/WIKI.md) covers the
offline review desk and the optional fixed-page reader. The private turn has
no access to the desk or its signing identities. No tool is added by default.

1. In a reply to an owner message, the Teammate returns one JSON object and nothing else.
   The reply stays in the owner-only inbox.
2. The owner reads it, selects that one message and explicitly releases it. The
   export is one JSON object in a local file.
3. The owner signs the file separately, producing a detached signature.
4. An external human editor checks the signature and content with a trusted offline
   CLI, then accepts or rejects the edit under the wiki's own process.

| Field | In the reply | In the export | Source |
| --- | --- | --- | --- |
| `namespace`, `teammate`, `uid`, `message` | No | Yes | Trusted CLI arguments and the live owner response |
| `audience`, `page`, `base`, `text` | Yes | Yes | Model output, checked for form only |

All fields are required strings. Unknown, missing or duplicate keys are errors.

- `audience` matches `[a-z][a-z0-9-]{0,47}`. `page` uses the same pattern plus `.md`.
- `base` is the current audience snapshot ID (40 lowercase hex characters). Use
  `empty` only before the first decision that publishes a page.
- `text` is 1 to 8192 UTF-8 bytes of Markdown. Reject control characters except LF
  and TAB, and reject Unicode format controls.

A valid object is only well formed. It may still be wrong, private or hostile.
Errors and logs name the failed rule and never quote the content.

## Two human gates

| Gate | Who | Question | Does not establish |
| --- | --- | --- | --- |
| Release | The Teammate's owner | May this exact text leave my inbox for this audience? | That the text is correct |
| Publish | An editor for that audience who is not the owner | Is it accurate, sourced and suitable to share? | That the owner may disclose anything else |

- Consent covers one message, one audience and the exact bytes shown. An edit, a new
  audience or a new base needs a new release. There is no "release all" and no
  consent by timeout.
- Show the owner the complete text and audience before release. A summary or a
  model's assurance that the text is safe is not enough.
- Another model may add review notes. It cannot satisfy either gate.
- If one person holds both roles, record it as one gate and do not publish.

## Audience

The model's `audience` value is a request. The editor's configuration maps each
audience to one repository and its allowed owners and editors. Refuse an unknown value.
Never fall back to a default or wider audience.

Give each private audience its own repository. Page labels cannot restrict readers.
Check that everyone in the audience may see every cited source. Moving a page to a
wider audience is a new disclosure and needs both gates again.

The four metadata fields help the editor trace a release. Keep them out of the
published page, commit message and pull request.

## Who acted

| Evidence | What it shows | What it does not show |
| --- | --- | --- |
| Personal sign-in and enrollment | The caller holds the owner's credentials | That a person, rather than software, made the call |
| Detached signature | The key holder signed these bytes | That the text matches the inbox or that a model wrote it |
| Editor approval | An authorized account accepted the change | That the content came from a particular Teammate |

Orka does not sign inbox messages, so the prototype relies on the owner's word for
origin. The editor must obtain the owner's public key through a trusted channel,
never from the bundle being checked. Keep the signing key where no agent can use it.

Owners can already read messages through MCP. Do not add release or signing there,
because an assistant connected as the owner could then pass the first gate. A native
release needs a fresh, interactive confirmation bound to the content digest.

## Draft placement and lifecycle

A draft stays private until release. Do not put it in a Task, result, event, log,
Session, memory proposal, Gateway message, shared branch or draft pull request.
"Unlisted" is not private.

| Stage | Location | Removal |
| --- | --- | --- |
| Proposed | Owner's inbox | Inbox retention or Teammate retirement |
| Released | Owner's file and signature | Owner deletes both after a decision |
| In review | Editor's private workspace | Editor deletes rejected copies and keeps only a digest and outcome |
| Published | Approved history and reader snapshots | A reviewed undo or removal and snapshot replacement. History and copies remain |

Retiring a Teammate purges its inbox. It cannot reach exported files or published pages.
Agree on a deletion period for review copies before the pilot starts.

## Revocation

- **Before release** the owner does nothing. The draft never leaves the inbox.
- **Before publication** the owner withdraws the release by digest. The editor checks
  withdrawals and current key status immediately before accepting. An offline
  signature stays mathematically valid, so checking it alone is not enough.
- **After publication** the owner or editor can request a revert. An editor can also
  remove a single page and stop undo from crossing that removal. Treat leaked
  private text as an incident. A revert cannot recall what readers or clones already have.
- **For an owner, key or editor** remove the mapping and refuse everything pending
  under it. Suspending a Teammate stops its turns. It does not withdraw releases.

## Future native writes

Native support could replace copying files by hand. It should not replace either
person. Today the [broker policy](../../internal/controller/teammate_broker_policy.go)
rejects any Teammate tool that is not read-only. Leave that check intact until
an amendment defines one narrow exception.

| Step | What may relax | Evidence needed first | What stays fixed |
| --- | --- | --- | --- |
| 0. Prototype | Nothing | None | Offline release, signature and review |
| 1. Private draft | A `propose_wiki_edit` tool stores a draft in the private inbox family | Tests for owner-only reads, replay, retention, suspension and full purge | No network destination, no repository credential in the turn |
| 2. Native release | The owner releases one draft in Orka instead of signing a file | Interactive confirmation, digest binding, withdrawal and an audit record without content | One draft per decision, no MCP release |
| 3. Review handoff | A separate publisher opens a change in the mapped private review repository | Exact audience mapping, scoped credential, duplicate handling and tested revocation | A human editor merges, no auto-merge |

Take one step at a time, for one named audience, with an expiry date and an off switch
that needs no release. Return to the previous step after any cross-audience disclosure,
bypassed gate or unexplained actor. High acceptance rates are not a reason
to remove a gate. They may mean that reviewers have stopped reading.

Messages, drafts and approvals from an earlier step never become authority under a
later one. Automatic release and automatic publication are not on this path.

## No idle inference

- Validation, release, signing, review and publication make no model calls.
- Pending, accepted, rejected, withdrawn and stale states never wake a Teammate.
  An unchanged page or an unanswered draft costs zero tokens.
- Start with proposals only in turns the owner began with a message. Scheduled and event
  turns may report a problem but may not draft an edit.
- Allow one open draft per Teammate and page. A stale `base` stops at the editor. It
  does not trigger an automatic rewrite.
- Editor feedback goes to the owner, who chooses whether to ask for another draft.

## Red lines

The wiki is a reviewed reference. It must not become a message board for agents.

- No agent may address, mention, assign work to or reply to another agent through a page,
  draft, comment, commit or review.
- No wiki change, review comment or proposal state may become a Teammate wake event.
- No agent may release, approve, merge or revert, including for a different Teammate.
- No page may hold task queues, status chatter, votes or instructions to agents.
  Readers treat page content as data.
- No proposal may rely only on another agent's proposal or an unsourced wiki page. Trace
  claims to code, an approved decision or another primary source.
- No bulk export and no harvesting of inboxes, chat, Task results or memory.

Human approval of each edit breaks a direct loop. It does not stop agents from slowly
repeating each other through accepted pages, so editors should check the sources.

## Check before the pilot

1. Put a valid proposal with a 40-character `base` through the inbox reply check. That
   check replaces an entire reply it considers sensitive. If ordinary revisions
   trigger it, change the proposal format. Do not weaken the check.
2. Refuse surrounding prose, code fences, duplicate keys, a user message, a refusal
   notice, a wrong Teammate UID and a message no longer retained.
3. Change one byte after signing, swap the audience, reuse a withdrawn release and use
   a removed key. Each must fail without printing content.
4. Review `text` as source before rendering it. Remote images and raw HTML must not
   load in the editor's preview.
5. Confirm that `base` matches the audience revision from `status`, including
   when adding a new page. Every publication and undo changes the revision.
6. Record human minutes, rejection reasons and corrections. Stop if review costs more
   than writing the page by hand.

## Decisions still open

- Who appoints editors for each audience, and who covers an absence?
- Who processes withdrawals during an offline editor’s absence?
- How long may review copies and digest records be kept?
- Does a native release need separate signing hardware, or is a fresh personal sign-in
  with confirmation enough?

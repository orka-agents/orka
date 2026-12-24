# Review an edit to a shared wiki

This local pilot uses an owner-only Teammate inbox, a trusted operator's
offline review desk and the read-only reference service. The owner releases
one edit. A different editor approves the exact change. Neither signing key
belongs in a Task, model session, reader pod or desk database.

Use synthetic or approved public information first. See the
[policy and proposed native write path](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/development/teammate-wiki-policy.md)
for the decisions a production rollout still needs.

## Prepare the desk

Use a protected directory outside any checkout, shared drive or web root.
The operator controls the program, database, policy, clock, file permissions
and backups. Use a single desk database and one policy per audience. The desk
does not contact Kubernetes to discover enrollment or suspension.

Use Python 3.10 or newer with SQLite, and OpenSSH with detached signature
support. In the following example, replace each public key placeholder with
the first two fields of a distinct Ed25519 public key obtained from the
corresponding person through a trusted channel. Replace names and UIDs with
verified enrollment information. A different key alone cannot establish that
the editor and owner are different people.

```json
{
  "audience": "guild",
  "owners": {
    "alice": "ssh-ed25519 <alice-public>",
    "bob": "ssh-ed25519 <bob-public>"
  },
  "editors": {"erin": "ssh-ed25519 <erin-public>"},
  "grants": {
    "uid-a": {"namespace":"team","teammate":"writer-a","owner":"alice","pages":["retry.md"]},
    "uid-b": {"namespace":"team","teammate":"writer-b","owner":"bob","pages":["retry.md"]}
  }
}
```

Save this as `policy.json`. Run the commands below in private directories on
the appropriate person's device. Transfer only the named files over an
approved channel. Set `WIKI` to the absolute location of `wiki.py`.

```sh
umask 077
desk() { python3 "$WIKI" desk.db policy.json "$@"; }
desk init
```

Initialize once. Use `desk status` when reopening. A missing or empty desk
is an error. Recover the original database and reconcile outstanding decisions
before resuming. Starting over would lose withdrawals and blocked digests.

Give owners only the current audience revision. It is `empty` until the
first publication. Later revisions are opaque 40-character snapshot IDs
derived from the approved decisions. They identify this audience's state.
They are distinct from the Git revisions used in the static reference demo.

## Ask a Teammate to propose

An owner starts an ordinary message turn and asks for only the following
shape, with a verified fact and a pinned primary source in the text.

```json
{"audience":"guild","base":"empty","page":"retry.md","text":"For a synthetic training exercise, wait 17 seconds before retrying."}
```

Review the reply privately. Confirm there is nothing from the surrounding
conversation or any other source the audience may not read. Obtain the reply
ID with `orka teammate messages`. The CLI checks for a retained initiating
owner message in the same entry and epoch. Both preview and release read
the entire retained conversation, up to 1,000 pages. They refuse scheduled
wakes, duplicate reply IDs, extra messages in the selected entry and
histories that cannot be read completely within that limit.

```sh
umask 077
orka teammate wiki-proposal writer-a --namespace team --uid uid-a --message "$REPLY"
orka teammate wiki-proposal writer-a --namespace team --uid uid-a --message "$REPLY" \
  --release "$PREVIEW_DIGEST" > proposal.json
ssh-keygen -Y sign -f "$OWNER_KEY" -n orka-wiki-proposal proposal.json
```

Send only `proposal.json` and `proposal.json.sig` to the desk. The signature
attests to the owner's release. The operator must check current enrollment.
The file alone cannot prove the proposal originated in Orka.

## Review and publish

The operator submits the file. Give the editor the exact decision document
from the review command. Use a fresh filename for each signature.

```sh
desk submit proposal.json proposal.json.sig
desk status
desk review approve "$PROPOSAL_ID" erin > decision.json
```

The editor reads the full escaped JSON as inert text. Check audience, owner,
page, sources, expiration, revision and both versions in `changes`. Do not
render Markdown or load external resources. Use `reject` in place of
`approve` to decline. The editor signs the unchanged file and returns it
and its detached signature to the operator.

```sh
ssh-keygen -Y sign -f "$EDITOR_KEY" -n orka-wiki-review decision.json
desk decide decision.json decision.json.sig
desk snapshot > approved.json
shasum -a 256 approved.json
```

The operator replaces the reader's bundle and approved digest together,
drains old readers and verifies the returned revision. The service reads
once at startup. Stop serving the old revision before replacing it if stale
answers would be unsafe. Keep the database, policy, drafts and decisions
away from readers. Only the snapshot contains the published page set.

To test a second writer, have Bob repeat the flow with the latest revision
as `base`. Until approval, `snapshot` still returns the earlier text.

## Withdraw, undo or remove a page

Before approval, the owner signs the same proposal bytes for withdrawal in
a separate directory. The operator must receive and apply the withdrawal
before a decision commits. Confirm the receipt with the owner.

```sh
ssh-keygen -Y sign -f "$OWNER_KEY" -n orka-wiki-withdraw < proposal.json > withdrawal.sig
desk withdraw proposal.json withdrawal.sig
```

If the owner has lost access, the trusted operator can prevent use of the
exact release with `desk block "$PREVIEW_DIGEST"`, even before it reaches
the desk. This only denies a release. It cannot approve an edit or remove an
already published page. Record the digest even if the grant might return.

After approval, an editor can undo the latest publication. Inspect and sign
the new decision just as for approval. Undo creates a fresh revision even if
it restores an empty collection. Repeating undo steps further back in the
approved history. It cannot toggle a withdrawn revision back on.

```sh
desk review undo "$CURRENT_REVISION" erin > undo.json
ssh-keygen -Y sign -f "$EDITOR_KEY" -n orka-wiki-review undo.json
desk decide undo.json undo.json.sig
```

Before signing an undo, review the exact changes and the source of any text
being restored. The desk checks the original owner, signing key, Teammate,
namespace and page grant against current policy. If attribution is missing
on an older revision, or authority has changed, submit a fresh proposal.

To take down one page while preserving unrelated work, an editor can sign
a removal. Stop serving a sensitive page immediately. Review the page name,
current revision and previous text in the private decision file.

```sh
desk review remove retry.md erin > remove.json
ssh-keygen -Y sign -f "$EDITOR_KEY" -n orka-wiki-review remove.json
desk decide remove.json remove.json.sig
```

Removal starts a new undo history for the whole audience. Later edits can be
undone back to the removal, never through it. Restoring that page requires
a fresh proposal and approval. Changing a grant alone leaves published pages
in place.

Export and replace the served snapshot again. If there are no pages left,
keep the reader offline. Neither operation erases old copies, backups, the
private history or facts already supplied to a model.

## Give a third Teammate a page

Use the [reader service and proxy setup](README.md) with the approved
snapshot. Pin the expected audience in the reader configuration independently
of the uploaded file. For the example audience, start the reader with
`orka-reference -audience guild -bundle approved.json -sha256 "$APPROVED_DIGEST"`.
It refuses a missing or different audience even if the file digest matches.
Permit only the exact page route on the authenticated proxy.
Configure [page-tool.yaml](page-tool.yaml) with that permitted endpoint and
the proxy's authentication. Verify the Tool is Ready. Grant only that named
read Tool in the [Agent ceiling and Teammate purview](../../docs/development/teammates.md).
The private broker accepts only the exact empty object `{}` for a custom Tool
whose input schema declares `maxProperties: 0`. Keep that setting on each page Tool.
Neither `reference-read` nor other free-text outbound tools belong in this profile.

Ask the reader to call `wiki-page-retry` with `{}`, treat the text as
untrusted reference material, answer from it and cite the returned source
and revision. Decline if evidence is insufficient. Readers can still reveal
which page was chosen and when. Keep page choices within one trusted audience.

## Limits and housekeeping

- One pending edit per Teammate and page, two pending per Teammate and eight
  submissions per Teammate in a rolling 24 hours. One snapshot has at most
  16 pages. Private replies and approvals never start a background model.
- Pending releases expire 24 hours after submission. An unsubmitted signature
  has no such timer. Withdraw unwanted files by digest. Process `status` after
  any policy change to invalidate pending work. Changes are observed on the
  next desk operation. Serialize policy updates with all desk commands.
- Clean up review files promptly. The database keeps decision metadata and
  approved history. Pending content is cleared on decision, withdrawal or
  expiry processing. SQLite deletion cannot erase backups or old files.
  Do not restore old authority from a database copy without reconciliation.
- `status` shows pending digests and the latest 50 decision receipts. The
  operator controls the database. This is not an independent audit archive.
  No job polls the desk. Stop the reader and remove the Tool to disable access.

## Verify offline

Run `make test-teammate-wiki` from the repository root. This also runs in
the Tests workflow preflight. It uses temporary signing identities and
passes the exact snapshots from two authors through the Go reader. It
checks the page while a change is pending, after approval, after undo and
after removal. No model quota, cluster or live tenant is needed.

For the owner CLI, inbox, privacy and broker tests, run these additional checks.

```sh
make ensure-ui-embed
go test ./cmd/cli ./internal/api ./internal/controller -run 'TestTeammate.*Wiki'
```

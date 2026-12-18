---
sidebar_label: Pull request comments
slug: /publication-comments
description: Keep one GitHub pull request comment up to date across agent Tasks in a Session.
---

# Publish a review brief on a pull request

Use `spec.workspace.publication.comment` to publish an agent Task's final result
as a GitHub pull request comment. The Workspace Publisher performs this step
after it verifies the branch push or confirms the workspace has no changes.
Omit `comment` to keep the result private to Orka.

## Target an existing pull request

This example reviews pull request 42 in `example/project`. Replace the repository,
branch, head SHA, Agent and Secret names with your own. The Task has write
intent, so it can also publish edits to the branch. Choose a Task whose entire
result is suitable for public readers. Keep internal notes, tool output and
structured instructions out of its final message.

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Task
metadata:
  generateName: review-brief-
spec:
  type: agent
  agentRef:
    name: codex-reviewer
  sessionRef:
    name: project-pr-42
    create: true
    append: false
  prompt: Review the change without editing files. Return a short public review brief.
  workspace:
    intent: write
    gitRepo: https://github.com/example/project.git
    branch: feature
    pushBranch: feature
    expectedRemoteSHA: "1111111111111111111111111111111111111111"
    readCredentialRef:
      name: project-read
    publicationReadCredentialRef:
      name: project-publication-read
    publicationCredentialRef:
      name: project-publish
    forgeCredentialRef:
      name: project-forge
    publication:
      comment:
        source: TaskResult
        pullRequestNumber: 42
        maxBytes: 4096
```

Enable GitHub reconciliation on the Workspace Publisher with `ORKA_PUBLISHER_GITHUB_PR_ENABLED=true`.
Use a GitHub user credential that can identify its account through `GET /user`,
read the pull request and comments, and write issue comments. Credentials
that cannot identify the account, including installation tokens without user
access, cannot publish a brief. Only the publisher receives the Forge credential,
through the broker for that exact comment operation. The agent receives no
forge or Git credentials.

The publisher checks that the pull request is open in `gitRepo` and that its
head repository, branch and SHA match the publication target. For a fork,
`publicationGitRepo` identifies the fork and `pushBranch` identifies its branch.
For a new pull request, omit `pullRequestNumber` and set `createPR: true` and
`prBaseBranch` under `workspace`. On a no-change run with `createPR: true`, a
single open pull request must already match that head and base.

## Keep the same comment current

The publisher adds a hidden marker derived from the repository, pull request
number and Session UID. A continuation in the same Session edits the marked
comment under the same GitHub account. Identical text needs no edit.
Without `sessionRef` the marker uses the Task UID, so separate Tasks get
separate comments. A Session that published a branch also retains its verified
branch baseline. A later manual push can prevent that Session from continuing
on a different head.

Orka checks the stored result against the prompt receipt, applies status
redaction, neutralizes embedded markers and mentions, and truncates at a
UTF-8 boundary. For a Session run with `NoChange`, Orka adds the first 12
characters of the checked head SHA and states that it pushed no changes.
The text below that heading comes from the Task. Check the delivery receipt
before acting on any claim about a push.

`maxBytes` defaults to 65,536 and includes the marker and any heading.
Orka skips the comment if the remaining space cannot fit any result text.
Redaction does not guarantee that private business information is safe to post.

## Check delivery

Inspect `status.delivery.comment` independently of the branch outcome.

| State | Meaning |
| --- | --- |
| `Posted`, `Updated`, `Unchanged` | The receipt includes `commentID`, `url`, `pullRequestNumber` and the marker's `identity` digest. |
| `Skipped` | The result was unavailable, the byte limit was too small, or publication was cancelled or unavailable. |
| `Refused` | The target changed, the marker was ambiguous, or GitHub or the publisher denied the operation. |
| `OutcomeUnknown` | The write could not be confirmed. Check the pull request before retrying. |

A controller restart can recover a committed comment receipt even after
the Task result has expired. If only the publisher saved the receipt and the
original result is still available, the controller can look up that exact
request without writing to GitHub. A missing receipt leaves an uncertain
write as `OutcomeUnknown`.

The publisher stores comment records in `.comment-journal` under its publication
artifact root. Keep this directory on durable storage alongside the regular
journal. Both directories count toward the publisher journal size limit.
Older publishers can read the regular journal after a rollback. They cannot
publish comments or recover comment receipts.

A failed comment leaves the verified branch outcome intact. If the publisher
does not advertise `pull-request.comment`, Orka rejects an opted-in Task before
the prompt with `PublicationCapabilityUnavailable`. See the
[workspace field reference](../reference/resources.md#workspace) for the
credential roles.

# 89. Check frozen workspace credentials against their authority

Date: 2026-12-11

## Status

Accepted. Supersedes the [ADR 0064](0064-code-comment-decisions-controller.md) entry
"Workspace credential Secret versions are frozen at reservation". Implements
[#1672](https://github.com/orka-agents/orka/issues/1672).

## Context

An ACP Task freezes its workspace credential Secrets when it is queued, so that the authority it
was queued with cannot change before it starts or publishes. The ADR 0064 entry records that
freeze as the Secret's `resourceVersion`, and the credential broker required that exact version
on every release.

A `resourceVersion` changes on any write. Token minters rotate short-lived tokens on a schedule
and often re-apply a Secret with the same value, so every Task queued across a rotation failed
before it started, and a finished Task lost its result at publication, although its authority
had not changed.

## Decision

When an attempt is queued, the controller freezes each credential Secret into the PromptAttempt
as a versioned binding:

- the Secret's UID;
- a keyed, non-reversible fingerprint of the value, under a key derived from the controller's
  snapshot key;
- the `orka.ai/credential-authority` annotation, only when the Secret's
  `orka-credential-binding` data key verifies it as an HMAC-SHA256, keyed by the value, of
  `<Secret UID>\n<data key>\n<annotation>`.

Before the prompt starts, and at every credential release, Orka accepts the current Secret only
if the UID is unchanged, any frozen authority annotation is unchanged, and either the value is
unchanged or, for a bearer role (every role except commit signing), the new value is bound to the
frozen authority. A versioned binding without a fingerprint, because no fingerprint key is
configured or the value was empty, falls back to the exact `resourceVersion` apart from that
bearer rule. Bindings without a scheme, written before this change, still require the exact
`resourceVersion`. A reference to the `orka-credential-binding` key itself is refused.

Anything else fails closed with a specific code: `credential_secret_missing`,
`credential_secret_replaced`, `credential_authority_changed` or
`credential_authority_unverified`, and `credential_broker_unavailable` when the Secret cannot be
read.

## Consequences

- Same-value re-applies and authority-preserving token rotations no longer fail queued, running
  or finished Tasks.
- The annotation is the writer's own claim. Orka cannot check it against what the token can
  do, so write access to the Secret is the trust boundary.
- Replacing the snapshot key changes the fingerprint key, so attempts queued before the change
  fail unless an authority binding applies.
- The other ADR 0064 entries are unchanged.

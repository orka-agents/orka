# Orka admission runtime

This opt-in production base deploys the stateless `orka-admission` process
independently from the controller. It intentionally does not install the
fail-closed webhook configuration; apply `../orka-admission-webhooks` only
after both replicas are ready and an AdmissionReview smoke test succeeds.

Before applying this base:

1. Replace `controller:latest` with the exact digest-pinned Orka controller
   image that contains `/orka-admission`.
2. Create `orka-admission-tls` in `orka-system` with `tls.crt`, `tls.key`, and
   `ca.crt`. When using cert-manager direct CA injection, annotate the Secret
   with `cert-manager.io/allow-direct-injection: "true"`.
3. Patch any trusted controller or worker identities used by the execution
   authority, attachment Secret, and provenance handlers. The checked-in
   example matches the canonical direct-Kustomize controller in `orka-system`, plus Helm releases
   `orka-v1` in `orka-v1-system` and `orka-v2` in `orka-v2-system`. If any
   release namespace, release name, or ServiceAccount name differs,
   patch `--controller-usernames`, `--task-provenance-trusted-users`,
   `--task-provenance-trusted-service-accounts`, and
   `--worker-service-accounts`. List every worker ServiceAccount in
   `--worker-service-accounts`, even one the trusted list leaves out, so the
   identity-bound Agent rule still applies to it. Patch the exact same
   controller usernames in every `route-unless-controller-cleanup-safe`
   condition in `../orka-admission-webhooks/validating_webhook.yaml`.

The dedicated ServiceAccount reads namespace mode claims and the resource
references listed in [its role](rbac.yaml). It can create SubjectAccessReviews.
It has no direct inbox, Lease, SQLite, runtime credential or reconciliation access.
Static harness mode and namespace ownership are controller startup
contracts; this service does not provide dynamic backend-mode,
classification, or adjudication APIs.

Install this base once in the platform-owned `orka-system` namespace. Neither
the v1 nor v2 release owns these cluster-scoped RBAC objects or the shared
`ValidatingWebhookConfiguration`.

Before uninstalling, disable `--task-provenance-admission-external` on every
controller that trusts this runtime and wait for those rollouts to complete.
Then delete the webhook configuration and remove the runtime base after API
server propagation is complete.


## Teammate admission in a separate process

Keep provenance and dedication protection installed even when Teammates are
disabled. When enabled, admissions must check a pending turn against the
controller that owns the namespace. Use one endpoint per controller installation.
A shared process spanning unrelated stores cannot route those checks.

1. On the controller set `ORKA_TEAMMATE_EVIDENCE_CALLERS` to the exact admission
   ServiceAccount username. Grant that account only `get` on
   `teammates/evidence` in the managed namespace in API group `core.orka.ai`.
2. In admission project a bound ServiceAccount token with audience
   `orka.ai/teammate-evidence` at
   `/var/run/secrets/orka.ai/teammate-evidence/token`. Use a projected volume
   that Kubernetes can rotate. Allow the admission process to read it.
3. Set `ORKA_TEAMMATE_EVIDENCE_URL` to the trusted controller API origin.
   Protect that connection with TLS. Allow DNS and the required connection
   in both network policies. Never send these requests through a public proxy.
4. Configure the same `ORKA_TEAMMATE_OWNERS` on both processes and enable
   `ORKA_TEAMMATES_ENABLED`. Confirm that a legitimate owner can send and
   that a missing evidence service blocks new turn creation.

The evidence routes expose only the claim and turn metadata needed by admission.
Message bodies, replies and owner subjects stay outside the response.

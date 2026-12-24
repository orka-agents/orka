# Orka fail-closed admission webhooks

This is the second admission installation wave for the immutable namespace
mode, Agent and AgentRuntime contracts, Task execution authority,
Task-provenance, workspace-class authorization, and workspace attachment
Secret integrity boundaries. Apply it only
after:

- `../orka-admission` has at least two ready Service endpoints;
- `orka-admission-tls` contains a valid serving certificate for
  `orka-admission.orka-system.svc` and a `ca.crt` bundle;
- the Secret is annotated `cert-manager.io/allow-direct-injection: "true"`;
- an AdmissionReview smoke test has reached every enabled handler.

Trusted identities embedded in `validating_webhook.yaml` must exactly match the
corresponding admission-runtime arguments. The checked-in example authorizes
the canonical direct-Kustomize controller in `orka-system`, plus the exact
controller identities for Helm releases `orka-v1` in `orka-v1-system` and
`orka-v2` in `orka-v2-system`. If any identity differs, patch the shared runtime
and all three `route-unless-controller-cleanup-safe` conditions as one reviewed
platform change before enabling the webhooks.

The namespace webhook permits a Namespace to be created with one valid
`orka.ai/controller-mode` claim and then makes that claim immutable. It rejects
adding a claim to an existing unlabeled Namespace. The resource webhooks require
contracts and new Task bindings to match that claim. The static harness
architecture does not install admission policies for dynamic backend modes,
cross-protocol binding, migration classification, or adjudication. Each
controller accepts one startup mode and one labeled watch namespace; the two
releases do not share a Task population.

The four `teammate*` webhooks and the Task provenance webhook enforce
[ADR 0091](https://github.com/orka-agents/orka/blob/9de3aaa7dbc2bc442f1a648ebd111cb5b9b49677/docs/adr/0091-teammates.md). They stay installed while
`--teammates-enabled` is off. Before installing them:

- list every Agent and ServiceAccount that already carries
  `orka.ai/teammate-only` and replace those objects, because the guards only
  trust a mark made at creation;
- let the `orka-admission` ServiceAccount `get` ServiceAccounts, ConfigMaps,
  Teammates, RepositoryMonitors, and Tools;
- if any controller identity differs from the canonical ones, patch
  `caller-is-an-untrusted-serviceaccount` together with the conditions above.

`teammateidentity.core.orka.ai` reads the calling ServiceAccount on each write
to `core.orka.ai` and `gateway.orka.ai`, so worker writes need a reachable
admission runtime. The shared runtime verifies claimed entries through the
[evidence service](../orka-admission/README.md). It refuses new turn Tasks
when the service is unavailable.

All retained webhook entries use `failurePolicy: Fail`. Enable a controller's
`--task-provenance-admission-external` flag only after this configuration is
installed and an unauthorized Task provenance change is rejected. Disable
that flag on all affected controllers and finish their rollouts before deleting
the webhook configuration. Delete the configuration before removing the last
admission endpoint or its TLS Secret.
The platform owner installs this `ValidatingWebhookConfiguration` exactly
once; neither controller release owns a second copy.

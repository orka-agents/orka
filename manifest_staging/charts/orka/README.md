# Orka Helm chart

## Install

Follow [Install Orka](https://orka-agents.github.io/orka/docs/installation) for a
complete Helm installation. Published charts are available from
[GitHub Releases](https://github.com/orka-agents/orka/releases) and the Helm
repository at `https://orka-agents.github.io/orka/charts`.

For development, use `manifest_staging/charts/orka`. It selects `0.0.0-dev`, the
latest validated `main` image set published by the Development Images workflow.
Tagged controller, publisher, and native worker images pull on each Pod start;
republishing a tag does not restart existing Pods. Coding-runtime tags resolve
to digests at controller startup.

For a feature branch or older checkout, override every image with a matching
commit-specific tag or digest. The workflow publishes `sha-<full-commit>` tags
and a `development-images-<full-commit>` artifact containing `images.json` and
`values.json`. Pass the latter with `--values` to pin all nine images together.
See [Build from source](https://orka-agents.github.io/orka/docs/build-from-source).

## Single-node installation

Set `singleNode.enabled` for a cluster with one node.

```yaml
singleNode:
  enabled: true
```

The controller, Publisher and SCM proxy check readiness every second. The
controller starts probing without the normal readiness delay and checks startup
every second for up to 600 failures. Changing the default startup period or
failure count keeps the explicit settings. Liveness and admission stay enabled.

## Values

[values.yaml](values.yaml) contains the chart defaults. Pass your settings to
Helm with `--values <file>` or `--set-string`.

A published release chart needs no image overrides. The chart generates its own encryption key
and webhook certificate. The settings you are most likely to change later:

| Setting | Notes |
| --- | --- |
| `controller.image`, `publisher.image`, `workers.*.image` | Published charts default to the release tag; development charts use `0.0.0-dev`. Set `tag` or `digest`; a digest takes precedence. |
| `controller.acpRuntime.*Image` | Published charts default to release tags; development charts use `0.0.0-dev`. Set a full tagged or digest reference, or an empty string to disable a provider. |
| `controller.agentExecutionSnapshot.existingSecret` | Empty by default; the chart generates the snapshot encryption Secret once and keeps it on uninstall. Set only to bring your own key. Immutable after install. |
| `webhooks.tls.existingSecret`, `.caBundle`, `.caInjectionAnnotations` | Empty by default; the controller issues and renews a self-signed webhook certificate. Set to bring your own certificate or use cert-manager. |
| `providerProxy.enabled`, `.upstreamBaseURL` | Off by default. Enable and name your model gateway's in-cluster Service to connect built-in coding agents; the chart derives the egress rule from that Service. Set `.egress` yourself for anything else. See [Provider proxy](https://orka-agents.github.io/orka/docs/provider-proxy). |
| `controller.watchNamespace` | The one namespace Orka watches. Defaults to the Helm namespace and cannot change after installation. |
| `controller.namespaceIsolation.observers` | Empty by default. Exact `<namespace>/<serviceaccount>` observers, such as an audit collector, that may read the Task record and its evidence in the watched namespace from their own namespace, as a RoleBinding there grants them. The RoleBinding also lets them read every Task object directly through the Kubernetes API. See [Namespace isolation observers](https://orka-agents.github.io/orka/docs/api-authorization#namespace-isolation-observers). |
| `controller.mcp.enabled` | Enables the controller's `/mcp` endpoint. Defaults to `false`. |
| `controller.extraEnv` | Appends Kubernetes `EnvVar` entries to the controller container. Duplicate and chart-owned names are rejected, even when the owning feature is disabled. |
| `controller.extraArgs` | Appends controller flags in order. Duplicate and chart-owned flags are rejected, even when the owning feature is disabled. |

Write each extra argument as one `--name=value` token (use `=true` for boolean
switches), not as separate flag and value entries. Chart-owned environment names
include the `ORKA_*` forms of reserved flags. Use `valueFrom.secretKeyRef` in `extraEnv` for
sensitive values instead of putting them in Helm values or command-line arguments.

Use a distinct Helm release name and namespace for each installation in a cluster.
Each installation also needs its own `controller.acpRuntime.namespace`.
`service.port` sets the controller Service port; `controller.apiPort` sets its
container listener and Service target port.

See the [Helm values reference](https://orka-agents.github.io/orka/docs/configuration#helm-chart)
for all settings and Secret rotation, and [Security](https://orka-agents.github.io/orka/docs/security#scm-proxy-networkpolicy-limits)
for NetworkPolicy limits.

The chart does not install or choose a model gateway. AI-worker tasks use
Provider resources you create after installation. Built-in coding agents need
the provider proxy connected to a gateway you manage.

Runtime tags are resolved to digests at controller startup. This requires HTTPS
access to a registry that allows anonymous pulls. Use digest references for
private registries or installations without registry access from the controller.

## Restricted AI worker permissions

Set `workers.ai.rbacProfile: restricted` to replace the AI worker's Kubernetes
role with read-only ConfigMap, Tool, OutboundAccessPolicy, Agent, AgentRuntime
and Task lookups. The default profile and vendor/container workers are unchanged.
The profile requires `rbac.create: true`. Unknown profile names fail rendering.

Restricted workers receive no Secret access, Task or Agent writes, Job or
ServiceAccount mutation, Pod access, port-forwarding or RBAC grants. Direct
coordination writes, credential lookup and the Kubernetes `code_exec` backend
therefore fail rather than using a more privileged fallback.

This also sets **controller-wide** context-token authorization to `enforce`,
including for callers other than workers. Explicit `off` or `audit` conflicts
fail chart rendering. Existing context-token callers must supply the scopes
and transaction context their operations require; an upgrade can now return HTTP 403
for requests that previously relied on disabled or audit-only authorization.

**This is not a workload sandbox or a complete credential-isolation claim.**
Kubernetes grants are additive: review every effective binding for the worker.
Context tokens are separate issuer grants, not ServiceAccount identities;
their scope/context checks do not intersect with the worker's Kubernetes role.
A forwarded token with an explicit Task-create grant can still authorize a
matching Task through the controller. Narrow those grants at the issuer.
Allowed OIDC identities are also separate authority, unchanged by this profile.

The profile does not prevent controller-supplied Secret environment variables
or mounts, constrain every Task payload or external tool, or establish process,
network or gateway-response isolation. Review those paths independently before
putting credentials beside untrusted workers. It does not change Kustomize
worker roles or remove permissions granted outside this chart.

## Teammates

Teammates are off by default. Configure `controller.oidc` with an issuer, an
audience and the allowed owner subjects. In `controller.extraEnv`, set
`ORKA_TEAMMATE_OWNERS` to the enrolled `issuer#subject` pairs and set
`ORKA_OIDC_PERSONAL_SIGN_IN_CLAIM` and `ORKA_OIDC_PERSONAL_SIGN_IN_VALUE` to a
claim and value the issuer supplies only for personal sign-ins. Set
`ORKA_TEAMMATES_ENABLED` to the string `"true"` once enrollment, storage and
the dedicated runtime are ready.

The chart installs the Teammate admission guards whether or not the feature is
on. They trust an `orka.ai/teammate-only` mark only when it was made at creation.
Before the first upgrade to a chart with these guards, replace every Agent and
ServiceAccount in the release namespace that already carries the mark. The chart
does not check for them.

## CRDs and Helm lifecycle

- The chart packages core and shared workspace CRDs under `crds/`. Provider
  configuration CRDs and compute controllers are installed separately.
- Helm creates these CRDs during installation, but does not update them during
  `helm upgrade` or delete them during `helm uninstall`.
- Drain every legacy ACP allocation under the old release before applying the
  RuntimePool schema or upgrading the controller. Retained legacy objects block
  startup even after their native settings are pruned.
- Use `--skip-crds` only when another workflow manages compatible Orka CRDs.
- Uninstall removes chart-managed PVCs. Depending on the volume reclaim policy,
  this can delete stored data. Back up before uninstalling.

See [Upgrading](https://orka-agents.github.io/orka/docs/upgrading) for upgrade
support, CRD updates, and uninstall instructions.

## Chart development

Edit chart inputs under `cmd/build/helmify/static`, then run this from the
repository root:

```bash
make manifests
```

This regenerates `manifest_staging/charts/orka`. Do not edit generated chart
copies directly. Release preparation promotes the staged chart to `charts/orka`.
See the [generator README](https://github.com/orka-agents/orka/blob/main/cmd/build/helmify/README.md)
for the generation process.

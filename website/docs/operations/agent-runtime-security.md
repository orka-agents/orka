---
description: "The trust boundary around an external agent runtime, and what it is never allowed to do."
---

# AgentRuntime security operations

AgentRuntime integrations preserve one invariant: runtimes may request work,
but Orka owns authorization, durable effects, and delivery.

## Trust boundaries

| Zone | Trust | Notes |
| --- | --- | --- |
| Orka control plane | trusted for policy, approvals, idempotency, audit | owns Tool execution and credentials |
| AgentRuntime adapter | least-privileged `orka.harness.v2` adapter | must not store downstream Tool, provider, Git, or forge secrets |
| Remote execution backend | untrusted/semi-trusted workload runtime | may be prompt-injected or compromised |
| Downstream tools | protected systems | reached only through Orka Tool execution |

## Required controls

- Keep credentials out of `AgentRuntime.spec.deployment.endpoint`.
- Bind runtime bearer Secrets with `orka.ai/agent-runtime-auth=true`, optional `orka.ai/agent-runtime-name`, and required `orka.ai/agent-runtime-endpoint`.
- Use namespace-local facades unless and until a tenant runtime catalog is intentionally designed.
- Materialize the exact brokered policy in `AgentRuntime.spec.capabilities.mcpPolicy`, and make `Task.spec.agentRuntime.allowedTools` equal its allowlist. Brokered mode does not imply access to all Tools.
- Classify remote-exposed Tools with `spec.brokeredToolClass`.
- Use write-class Tools for consequential actions so approval and exact-argument digest checks run before execution.
- Require the per-session loopback MCP proxy to present the active Task,
  attempt, prompt, lease, RuntimeSession, RuntimePool, runtime-instance, and
  controller fences on every call.
- Reserve a durable `ExternalEffect` identity before consequential execution;
  replay only a committed matching response.
- Treat `WaitingForApproval=True` as an intentional parked state, not a failure.
- Investigate `tool_execution_outcome_unknown` before retrying a write; Orka failed closed to avoid duplicate side effects.

## Production hardening checklist

- Prefer HTTPS, mTLS, private networking, and the v2 bearer plus
  operation-capability scheme for external adapters.
- Rotate runtime bearer Secrets and ensure the `AgentRuntime` observes the new Secret resourceVersion before use.
- Keep built-in provider credentials behind the central provider proxy; do not
  add `Agent.spec.secretRef` to Codex, Claude, Copilot, or OpenCode Agents.
- Use `config/acp-production` for direct Kustomize deployments so Vekil accepts
  ingress only from the authenticated provider proxy.
- Keep source-read, target-read, target-write, and forge credentials in
  separate Task workspace references. They are delivered only through the
  controller credential broker to the clean-room Publisher.
- Ensure the Publisher uses the controller artifact authorization broker and
  does not mount the artifact capability signing key.
- Ensure downstream tools honor `Idempotency-Key` for write requests.
- Keep large artifacts in artifact storage and return safe references rather than huge summaries.
- Redact auth headers, tokens, TxTokens, and raw transcripts from adapter logs.

## Dedicated nodes for built-in runtime Pods

Built-in runtime Pods run coding agents on untrusted repository content. To keep
them off the nodes that run the controller, the provider proxy, and other
credential holders, taint a dedicated node pool and point the runtime Pods at it.
The pool must run no credential holders: use a fresh node pool, or first move
the controller, the provider proxy, and any other workload that holds
credentials off the nodes you repurpose. A `NoSchedule` taint does not evict
Pods that already run there, and a node selector does not keep other workloads
off those nodes.

```yaml
controller:
  acpRuntime:
    nodeSelector:
      orka.example.com/pool: agent-runtimes
    tolerations:
      - key: orka.example.com/pool
        operator: Equal
        value: agent-runtimes
        effect: NoSchedule
    runtimeClassName: ""
```

- Before enabling runtime placement, list the Pods on the dedicated nodes and
  confirm that none is a credential holder. Also confirm that no credential
  holder tolerates the taint or selects the pool, so none can schedule onto it
  later.
- `nodeSelector` is merged with `kubernetes.io/os: linux`. That label always
  stays, and any other value for it is rejected.
- `tolerations` are added to every built-in RuntimePool Pod. Taint the
  dedicated nodes yourself; Orka sets no default taints, labels, or tolerations.
- `runtimeClassName` names an existing RuntimeClass, such as one for VM
  isolation. Empty uses the cluster default.
- At startup, the controller checks syntax and local constraints. A node
  selector key that also appears in `controller.acpRuntime.toolboxes.nodeSelector`
  must have the same value. The controller does not check that the RuntimeClass
  exists or that the replacement Pods can be admitted and scheduled. Before
  upgrading, verify that any configured RuntimeClass exists and is compatible
  with the target node pool.
- They are part of each pool's Pod template revision, so changing them replaces
  running pools through the normal authenticated drain.
- Workspace-backed `acp-ws-*` pools are placed by their execution workspace
  provider and class, not by these values.

Direct deployments use `--acp-runtime-node-selector`, `--acp-runtime-tolerations`
(a JSON array), and `--acp-runtime-class-name`; see
[Configuration](../reference/configuration.md).

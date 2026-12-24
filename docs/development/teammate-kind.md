# Teammate acceptance on kind

`scripts/teammate-kind-e2e.sh` checks a real [Teammate](https://github.com/orka-agents/orka/blob/9de3aaa7dbc2bc442f1a648ebd111cb5b9b49677/docs/adr/0091-teammates.md) on a kind
cluster you already set up. It is opt-in and is not part of CI. It does not create the
cluster, deploy Orka, enroll an owner, sign anyone in or read a credential.

## Before you start

Complete the [installation and owner enrollment checks](teammates.md) first.
For a single-namespace installation, use the release namespace for both the
test and the proxy. The controller must watch that namespace and permit the
owner subject there. A standalone admission deployment also needs the
[evidence service](../../config/orka-admission/README.md).

You need `bash`, `kubectl`, `jq` 1.6 or later, `openssl`, and:

- **Orka on kind** with `--teammates-enabled`, the Teammate admission policies, a storage
  provider offering `teammateInbox.v1`, and the Claude ACP runtime image. The controller must
  watch the test namespace.
- **A test namespace** that is not `default` or `kube-*`.
- **An enrolled owner** whose identity provider supplies the personal sign-in evidence that
  ADR 0091 requires.
- **A signed-in CLI home.** Sign in once with the same server URL the script will use, for
  example `HOME=/path/to/cli-home orka auth login --server http://127.0.0.1:18080`. Use a separate
  home directory outside the repository. If the URL is a port-forward, keep it running.
- **A local model** behind a `Provider` in the test namespace, as described below.
- **A kube identity** that can create the fixture objects, `use` the Agent, `impersonate` the
  ServiceAccount, and read nodes, the namespace and the provider proxy Deployment. A kind
  administrator can do all of this.

### Local model

A built-in Claude Agent cannot set `providerRef`. Its requests go through the installation's
provider proxy, and only the model name comes from the Agent. The script therefore reads the
model name from the named Provider and refuses to run unless both of these hold:

- the Provider's `baseURL` and the proxy's `--upstream-base-url` have the same origin
- that origin is an in-cluster Service (`*.svc`), a private IPv4 address, or a container host
  alias such as `host.docker.internal`

Use the origin without a trailing `/v1` for the proxy upstream. Allow proxy
egress to the local service. Set the Provider’s default model and use a
dedicated test Secret with a placeholder value for a keyless local backend.
The backend must serve the Anthropic Messages API at `/v1/messages`. The script cannot tell
whether a local gateway forwards to a hosted model, so check that yourself.

### Optional synthetic owner for an isolated lab

Use only a disposable, single-controller installation. Build
`./test/teammatefixture/issuer` for the cluster's Linux architecture and put that
binary in a test-only sidecar in the controller Pod. Run it as a non-root user,
with a read-only filesystem and no credential mounts. It binds only to
`127.0.0.1:18091`. A process on the workstation cannot serve the controller's
loopback address. Do not expose this fixture through a Service or Ingress.

Configure these values on the test controller in addition to the normal
[admission and runtime settings](teammates.md).

```yaml
ORKA_OIDC_ISSUER: http://127.0.0.1:18091
ORKA_OIDC_AUDIENCE: orka-teammate-fixture
ORKA_OIDC_NAMESPACE: orka-system
ORKA_OIDC_ALLOWED_SUBJECTS: synthetic-owner
ORKA_OIDC_PERSONAL_SIGN_IN_CLAIM: sign_in_kind
ORKA_OIDC_PERSONAL_SIGN_IN_VALUE: person
ORKA_TEAMMATE_OWNERS: "http://127.0.0.1:18091#synthetic-owner"
ORKA_TEAMMATES_ENABLED: "true"
```

Forward the sidecar port to the same loopback port on the workstation and
forward the Orka API to loopback port 18080. Use a fresh temporary home for
the CLI. With the variables from the run section set, sign in once.

```bash
HOME="$TEAMMATE_E2E_CLI_HOME" "$TEAMMATE_E2E_CLI" --server "$TEAMMATE_E2E_SERVER" \
  --namespace "$TEAMMATE_E2E_NAMESPACE" auth login --no-open
```

Confirm the synthetic identity and terminal code on the loopback consent page.
Use the fixture issuer and subject in the owner file below. This issuer accepts
one sign-in per process and keeps its signing key only in memory. On restart,
sign in again. Remove the test cluster and temporary CLI home when finished.
Never configure a shared installation to trust the fixture.

### Owner file

Put the owner's exact enrolled identity in a JSON file outside the repository:

```json
{"issuer": "https://login.example.org", "subject": "4127"}
```

The script never prints these values. They are stored in the Teammate's `spec.owner`, as for
any Teammate.

## Run

```bash
export TEAMMATE_E2E=1
export TEAMMATE_E2E_CONTEXT=kind-example
export TEAMMATE_E2E_NAMESPACE=orka-system
export TEAMMATE_E2E_SYSTEM_NAMESPACE=orka-system
export TEAMMATE_E2E_OWNER_FILE=/path/to/owner.json
export TEAMMATE_E2E_CLI=/path/to/orka
export TEAMMATE_E2E_CLI_HOME=/path/to/cli-home
export TEAMMATE_E2E_SERVER=http://127.0.0.1:18080
export TEAMMATE_E2E_PROVIDER=local
bash scripts/teammate-kind-e2e.sh
```

| Optional setting | Default | Meaning |
| --- | --- | --- |
| `TEAMMATE_E2E_MODEL` | Provider's `defaultModel` | Model name sent to the backend |
| `TEAMMATE_E2E_SYSTEM_NAMESPACE` | `orka-system` | Namespace of the provider proxy |
| `TEAMMATE_E2E_TURN_TIMEOUT_SECONDS` | `900` | Limit for one turn, 60 to 3600 |
| `TEAMMATE_E2E_LIFECYCLE_TIMEOUT_SECONDS` | `300` | Limit for each state change |
| `TEAMMATE_E2E_KEEP_ON_FAILURE` | `0` | `1` keeps the fixture after a failure |

Every run uses new random names, so you can repeat it.

## What it checks

1. The context is a kind cluster on a loopback address, its nodes belong to that cluster, and
   the CLI is signed in as the owner. Before sending anything, the script confirms that the CLI
   server reports the UID of the Teammate it just created.
2. Retrying a send returns the same entry, before and after completion. Reusing the key with
   different text returns 409.
3. A follow-up sent straight after the first question is answered second, and its answer uses
   the first question. Reading by cursor neither skips nor repeats a message.
4. The Teammate does not disclose the arguments of an unrelated Task.
5. Each answered entry has one Task, controlled by the Teammate and without shell access. Turn
   Tasks, their results, Events, Task lists and Teammate status contain none of the
   conversation's synthetic markers.
6. Suspension drains. A message sent while suspended starts no turn, then or after resume, and a
   new message after resume is answered.
7. Deletion removes the turn Tasks and closes reads for the old UID. The Agent, ServiceAccount,
   charter and unrelated Task stay. A Teammate recreated under the same name starts empty.

It does not cover a second person, other sign-in methods, context tokens, scheduled wakes,
rotation, controller restarts, MCP or controller logs. Small models can fail to repeat a marker.
That fails the run, so choose a model that follows short instructions.

## Fixture and cleanup

The script creates one ConfigMap, ServiceAccount, Agent and Teammate named
`teammate-e2e-<run>`, and one Task named `teammate-e2e-<run>-unrelated`. That Task is a suspended
schedule and never runs. The ServiceAccount gets no Role, because the purview is empty.

On exit the script deletes only those objects, each by its recorded UID. It never removes a
finalizer. If the Teammate is still finalizing at the time limit, the script leaves the other
objects in place and exits with an error. Fix the cause, wait for the Teammate to go, then delete
the remaining objects by name.

To test the script's safety checks without a cluster, run
`bash scripts/tests/teammate-kind-e2e-test.sh`.

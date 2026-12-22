# Teammate delivery plan

The first release gives an enrolled person one private conversation with a
dedicated Agent. A scheduled wake and a message enter the same ordered queue.
Only one turn can run at a time. [ADR 0091](../adr/0091-teammates.md) defines
the boundaries. Enable the feature only after the following checks pass on
the same release.

## Delivery sequence

| Area | Exit check |
| --- | --- |
| Scheduled notes | Verify the [notes example](https://github.com/orka-agents/orka/pull/1905) separately. Its ordinary Session is outside the private inbox. |
| Resource and storage | Install the CRD, verify the schema upgrade and reopen a populated database. Exercise the inbox contract on SQLite and the storage wire protocol. |
| Ownership | Race two claimants for each dedicated object. Reject a replaced UID, a workload identity and a revoked owner. Check the enrollment policy in both admission and the API. |
| Messaging | Send from the CLI and read through MCP, then reverse direction. Retry a key before and after rotation. Confirm the second caller sees neither messages nor linked turns. |
| Scheduling | Queue a message during a wake. Confirm the current prompt excludes the follow-up and the next prompt includes the completed reply. Confirm a skipped wake consumes no turn. |
| Execution | Bind the exact Task UID. Check the runtime profile, owner, charter and tools immediately before execution. Capture the input and terminal result in a synthetic fixture and scan ordinary records for both. |
| Recovery | Restart at each database boundary. Adopt expired work with a fresh fence and reject the stale completion. Deliver at most one reply for each accepted input. |
| Operations | Suspend during a turn, resume, disable and retire. Verify the finalizer waits for outstanding execution and private data removal. Verify a same-name replacement starts empty. |
| Deployment | Run [the deployed acceptance suite](teammate-kind.md) with an enrolled synthetic owner and a local open model. Keep the ordinary Orka admission rules active. |

## Test environments

Run the focused suites before the repository gates.

```sh
make ensure-ui-embed
go test -count=1 ./internal/store/sqlite ./internal/teammate ./internal/controller ./internal/api ./internal/admission ./internal/storageclient/... ./cmd/... -run 'Teammate|Eligibility|PersonalSignIn|VerifiedPersonalOwner|ProviderHostedTools'
go -C pkg/storage test -count=1 ./...
bash scripts/tests/teammate-kind-e2e-test.sh
go test -run '^$' -bench '^BenchmarkTeammate' -benchmem -benchtime=50x ./internal/store/sqlite
```

The opt-in controller integration suite uses an isolated kind API server with
the Orka CRDs installed. Its test process drives reconciliation and supplies
synthetic execution status. Use a disposable API server reserved for tests.
An installed Orka admission controller should refuse that status write from
a test client. Keep those installations for the deployed acceptance suite.

```sh
kindctl=.agents/skills/kindctl/bin/kindctl
"$kindctl" create --tag inbox-e2e
"$kindctl" kubectl --tag inbox-e2e apply --server-side -f config/crd/bases
"$kindctl" exec --tag inbox-e2e -- sh -ec '
  export ORKA_TEAMMATE_E2E_KUBECONFIG="$KUBECONFIG"
  export ORKA_TEAMMATE_E2E_CONTEXT="$(kubectl config current-context)"
  go test -v -count=1 ./internal/controller -run "^TestTeammateKind"
'
```

To include inference, set `ORKA_TEAMMATE_LOCAL_TEST_URL` to a loopback OpenAI
compatible base URL ending in `/v1` and `ORKA_TEAMMATE_LOCAL_TEST_MODEL` to a
local model name. The test uses a fixed synthetic conversation. Check the test
output for skips before reporting results. The integration suite exercises
prompt construction and private storage. Only the deployed suite verifies
runtime pod selection, admission and the complete owner sign-in flow together.

With those same model settings, run the dispatcher test without kind. It uses a
test runtime with real SQLite and model inference. The storage benchmarks above
do not make model calls.

```sh
go test -count=1 -v ./internal/controller -run '^TestACPDispatcherLocalModelRecallsTeammateReplyWithSQLite$'
```

## Follow-up decisions

Rotation currently uses the journal-only path in ADR 0091. No model generates a
handover summary. A turn can request retained messages and journal entries through
`teammate_read`. Check the reported availability before relying on prior context.
A future summary needs its own work budget and restart tests.


Keep outbound delivery, delegated ownership, command execution and changes to
repositories outside this first release. Each needs an explicit authority and
delivery design. Do not extend the read-only broker to grant them implicitly.

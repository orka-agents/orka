# Storage adapter fixture

A test-only storage adapter for `scripts/storage-adapter-e2e.sh`. It serves
Orka's embedded SQLite store as both `orka.storage.v1` contracts through
`adapterkit.Serve`, with TLS from a mounted serving certificate and
ServiceAccount token authentication: the controller presents a projected token
for the adapter's audience, and the fixture verifies it with a TokenReview, so
its ServiceAccount needs `system:auth-delegator`.

**It is not a supported way to run SQLite over the network.** The image is
never published. One process serves one database file on a single
ReadWriteOnce volume, and nothing replicates it. To run Orka on SQLite, keep the
default `sqlite` storage bindings.

- `cmd/` is the adapter binary. `--database`, `--tls-cert`, `--tls-key`,
  `--audience` and `--allowed-service-account` are required.
- `manifest.yaml` deploys it; the script fills in its `@NAME@`-style
  placeholders.
- `e2ehelper/` runs on the host during the E2E: it renders the deterministic
  runtime's `AgentRuntime` and dials an adapter the way the controller does, to
  check that a token for another audience is refused.

Build the image with:

```bash
docker build -f test/fixtures/storageadapter/Dockerfile -t storage-adapter-fixture:dev .
```

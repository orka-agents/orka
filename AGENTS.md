# AGENTS.md

Orka is a Kubernetes-native task execution platform.

## Non-negotiables

- Never commit, log, or print credentials, API keys, tokens, or secrets. Use Kubernetes Secrets or env vars.
- Never push to `main` or merge/enable auto-merge unless asked. Sign off commits with `git commit -s`.
- Never edit generated files (`make verify-generated`); `deploy/**` and `charts/orka/**` are release snapshots and `manifest_staging/` is generated, so edit `config/` or `cmd/build/helmify/`. Preserve kubebuilder scaffold markers (`go test -count=1 ./hack/repocheck`).
- No code comments ([ADR 0062](docs/adr/0062-code-carries-no-comments.md)); enforced by `go test -count=1 ./hack/repocheck` and `cd ui && bun run lint`.
- UI follows the tokens in `ui/src/index.css` and primitives in `ui/src/components/ui/`; don't introduce new colors, fonts, or visual styles.

## Verification

- `make ensure-ui-embed` before raw `go build`/`go vet`/`go test` in a fresh checkout.
- `make manifests generate` after `*_types.go` or marker edits; `make verify-generated` before pushing.
- `make lint-fix && make test` after Go edits (`go test ./internal/tools -run TestToolEvalSchemaLimitsEnforced` after tool schema edits); `cd ui && bun run lint && bun run test` after UI edits.
- Use `orka.ai`/`ai.orka.*` domains; `go test -count=1 ./hack/repocheck` also enforces no binaries and skill symlinks.
- Run `$autoreview` before landing non-trivial code changes unless the human opts out.

## Pull requests

- Read checks, review threads and readiness with `.agents/skills/pr-closeout/scripts/pr_snapshot.sh --pr <number> --summary --comments`, not with your own `gh` queries.
- Any push to a PR takes on the whole PR, even when the request names one check or one comment. Follow `$pr-closeout`: run the snapshot after the push, fix or answer every open thread, reply before resolving, and repeat until nothing is open or failing.

## High-risk areas

- Before editing execution workspace admission, RBAC, runtime auth, checkpoints, or cleanup, read `docs/adr/README.md`, ADRs 0024–0031, and 0049.
- Transaction-token integration is fail-closed ([ADR 0011](docs/adr/0011-vendor-neutral-transaction-and-outbound-access.md)): never store raw TxTokens in Task specs/status/logs; use owner-referenced Secrets for child tokens and subset checks for child scopes.
- When `$vekil-reverse-proxy-deploy` or `$agent-sandbox-deploy` falls back to GitHub Copilot device-code login, surface the URL and code to the user and wait — never complete login on their behalf.

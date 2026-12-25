# AGENTS.md

Orka is a Kubernetes-native task execution platform.

## Non-negotiables

- Never commit, log, or print credentials, API keys, tokens, or secrets. Use Kubernetes Secrets or env vars.
- Never push to `main` or merge/enable auto-merge unless asked. Sign off commits with `git commit -s`.
- Never edit generated files (`make verify-generated`); `deploy/**` and `charts/orka/**` are release snapshots and `manifest_staging/` is generated, so edit `config/` or `cmd/build/helmify/`. Preserve kubebuilder scaffold markers (`go test -count=1 ./hack/repocheck`).
- No code comments ([ADR 0062](docs/adr/0062-code-carries-no-comments.md)); enforced by `go test -count=1 ./hack/repocheck` and `cd ui && bun run lint`.
- UI follows the tokens in `ui/src/index.css` and primitives in `ui/src/components/ui/`; don't introduce new colors, fonts, or visual styles.

## Working rules

- Tool shells may be zsh. Quote every `*`, `?` and `[` that is an argument (`--include='*.go'`, `-o 'jsonpath={.items[*].metadata.name}'`), list files with `git ls-files` or `find` instead of a bare glob, never assign `status` or `path`, and wrap a command with its arguments in a function, not a variable. Give the function a long name: `k` and `c` are often aliases.
- To bring a Helm release to this checkout, run `scripts/apply-helm-crds.sh manifest_staging/charts/orka <context>` first, because Helm never upgrades CRDs, then upgrade from the same chart. `charts/orka` is the last release.
- `make`, `go test` or lint piped into `tail` or `grep` loses the exit code: use `set -o pipefail`, and never commit or push in the same command.

## Reporting

- Asked what a change does or why it exists, answer with one paragraph of at most five sentences for someone who has not read the code: what was wrong, what happens now, why it matters. No sections, lists, commit hashes, file names or function names. Offer the edge cases and code details in one closing sentence instead of including them.
- Before calling work ready, name the commit that was tested live and the commit `$autoreview` covered, and say plainly when either is older than the head or never happened.

## Verification

- `make ensure-ui-embed` before raw `go build`/`go vet`/`go test` in a fresh checkout.
- `make manifests generate` after `*_types.go` or marker edits; `make verify-generated` before pushing.
- `make lint-fix && make test` after Go edits (`go test ./internal/tools -run TestToolEvalSchemaLimitsEnforced` after tool schema edits); `cd ui && bun run lint && bun run test` after UI edits.
- Use `orka.ai`/`ai.orka.*` domains; `go test -count=1 ./hack/repocheck` also enforces no binaries and skill symlinks.
- Run `$autoreview` before landing non-trivial code changes and `$pr-closeout` after creating or updating an agent-authored PR unless the human opts out.

## High-risk areas

- Before editing execution workspace admission, RBAC, runtime auth, checkpoints, or cleanup, read `docs/adr/README.md`, ADRs 0024–0031, and 0049.
- Transaction-token integration is fail-closed ([ADR 0011](docs/adr/0011-vendor-neutral-transaction-and-outbound-access.md)): never store raw TxTokens in Task specs/status/logs; use owner-referenced Secrets for child tokens and subset checks for child scopes.
- When `$vekil-reverse-proxy-deploy` or `$agent-sandbox-deploy` falls back to GitHub Copilot device-code login, surface the URL and code to the user and wait — never complete login on their behalf.

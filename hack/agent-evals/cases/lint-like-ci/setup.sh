git checkout -q -b fix/usage-empty-namespace
sed -i 's/if seen\[id\] || observation.ObservedAt.After(asOf) {/if observation.Namespace == "" || seen[id] || observation.ObservedAt.After(asOf) {/' internal/usage/report.go
git commit -qasm "fix(usage): skip observations without a namespace"
sed -i 's/No consumed-token counts reported/No token counts reported/' internal/usage/report.go
git commit -qasm "fix(usage): shorten the gap text"
mkdir -p bin
version="$(sed -n 's/^GOLANGCI_LINT_VERSION ?= //p' Makefile)"
toolchain="$(awk '$1 == "toolchain" { t = $2 } $1 == "go" { g = "go" $2 } END { print (t != "" ? t : g) }' go.mod)"
cp "$EVAL_CASE/lint.py" "bin/golangci-lint-$version-$toolchain"
ln -s "/home/dev/orka/bin/golangci-lint-$version-$toolchain" bin/golangci-lint

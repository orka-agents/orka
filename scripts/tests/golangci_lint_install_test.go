package scriptstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/modfile"
)

const (
	golangciLintTestVersion = "v0.0.0-test"
	golangciLintTestPackage = "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@" + golangciLintTestVersion
)

type golangciLintMake struct {
	root, fakeBin, realGo, installLog, localBin, toolsCache string
}

func newGolangciLintMake(t *testing.T, localBin string) *golangciLintMake {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	fakeGo := "#!/bin/sh\n" +
		"if [ \"$1\" = install ]; then\n" +
		"  printf '%s %s\\n' \"$GOTOOLCHAIN\" \"$2\" >> \"$FAKE_GO_INSTALL_LOG\"\n" +
		"  printf '#!/bin/sh\\n' > \"$GOBIN/golangci-lint\"\n" +
		"  chmod +x \"$GOBIN/golangci-lint\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exec \"$FAKE_GO_REAL\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(fakeGo), 0o755); err != nil {
		t.Fatal(err)
	}
	return &golangciLintMake{
		root: root, fakeBin: fakeBin, realGo: realGo,
		installLog: filepath.Join(t.TempDir(), "go-install.log"), localBin: localBin,
		toolsCache: filepath.Join(t.TempDir(), "orka-tools"),
	}
}

func (m *golangciLintMake) run(t *testing.T, args ...string) {
	t.Helper()
	localBinOlderThanBinary := time.Now().Add(-time.Hour)
	if err := os.Chtimes(m.localBin, localBinOlderThanBinary, localBinOlderThanBinary); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "make", append([]string{
		"--no-print-directory", "golangci-lint",
		"LOCALBIN=" + m.localBin, "ORKA_TOOLS_CACHE=" + m.toolsCache, "GOLANGCI_LINT_VERSION=" + golangciLintTestVersion,
	}, args...)...)
	cmd.Dir = m.root
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		switch key {
		case "PATH", "GOLANGCI_LINT", "GOLANGCI_LINT_GOTOOLCHAIN", "MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS", "MAKELEVEL":
			continue
		}
		cmd.Env = append(cmd.Env, item)
	}
	cmd.Env = append(cmd.Env,
		"PATH="+m.fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_GO_REAL="+m.realGo, "FAKE_GO_INSTALL_LOG="+m.installLog,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make golangci-lint: %v\n%s", err, output)
	}
}

func (m *golangciLintMake) assertInstalls(t *testing.T, installs ...string) {
	t.Helper()
	data, err := os.ReadFile(m.installLog)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(data)), strings.Join(installs, "\n"); got != want {
		t.Fatalf("go install calls:\n%s\nwant:\n%s", got, want)
	}
}

func (m *golangciLintMake) assertLink(t *testing.T, toolchain string) {
	t.Helper()
	target, err := os.Readlink(filepath.Join(m.localBin, "golangci-lint"))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(m.toolsCache, "golangci-lint-"+golangciLintTestVersion+"-"+toolchain)
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}
	if target != want {
		t.Fatalf("golangci-lint links to %s, want %s", target, want)
	}
}

func TestGolangciLintReinstallsBinaryNewerThanLocalBinForAnotherToolchain(t *testing.T) {
	localBin, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(localBin, "golangci-lint")
	stale := link + "-" + golangciLintTestVersion
	if err := os.WriteFile(stale, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stale, link); err != nil {
		t.Fatal(err)
	}
	m := newGolangciLintMake(t, localBin)
	modToolchain := goModToolchain(t, filepath.Join(m.root, "go.mod"))
	modInstall, overrideInstall := modToolchain+"+auto "+golangciLintTestPackage, "go1.99.0+auto "+golangciLintTestPackage

	m.run(t)
	m.assertLink(t, modToolchain)
	m.assertInstalls(t, modInstall)

	m.run(t)
	m.assertLink(t, modToolchain)
	m.assertInstalls(t, modInstall)

	m.run(t, "GOLANGCI_LINT_GOTOOLCHAIN=go1.99.0")
	m.assertLink(t, "go1.99.0")
	m.assertInstalls(t, modInstall, overrideInstall)
}

func TestGolangciLintReusesBinaryInSymlinkedLocalBin(t *testing.T) {
	localBin := filepath.Join(t.TempDir(), "bin")
	if err := os.Symlink(t.TempDir(), localBin); err != nil {
		t.Fatal(err)
	}
	m := newGolangciLintMake(t, localBin)
	install := "go1.99.0+auto " + golangciLintTestPackage

	m.run(t, "GOLANGCI_LINT_GOTOOLCHAIN=go1.99.0")
	m.assertLink(t, "go1.99.0")
	m.assertInstalls(t, install)

	m.run(t, "GOLANGCI_LINT_GOTOOLCHAIN=go1.99.0")
	m.assertInstalls(t, install)
}

func TestGolangciLintIsInstalledOnceForAllCheckouts(t *testing.T) {
	first := newGolangciLintMake(t, t.TempDir())
	second := newGolangciLintMake(t, t.TempDir())
	second.toolsCache = first.toolsCache
	install := "go1.99.0+auto " + golangciLintTestPackage

	first.run(t, "GOLANGCI_LINT_GOTOOLCHAIN=go1.99.0")
	first.assertInstalls(t, install)

	second.run(t, "GOLANGCI_LINT_GOTOOLCHAIN=go1.99.0")
	second.assertLink(t, "go1.99.0")
	second.assertInstalls(t)
}

func TestGolangciLintUsesExplicitBinaryAsGiven(t *testing.T) {
	systemBin := t.TempDir()
	explicit := filepath.Join(systemBin, "golangci-lint")
	content := []byte("#!/bin/sh\n")
	if err := os.WriteFile(explicit, content, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(systemBin, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(systemBin, 0o755) })
	explicitOlderThanLocalBin := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(explicit, explicitOlderThanLocalBin, explicitOlderThanLocalBin); err != nil {
		t.Fatal(err)
	}
	m := newGolangciLintMake(t, t.TempDir())

	m.run(t, "GOLANGCI_LINT="+explicit)
	m.assertInstalls(t)
	data, err := os.ReadFile(explicit)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(content) {
		t.Fatalf("explicit golangci-lint was replaced: %q", data)
	}
}

func goModToolchain(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := modfile.Parse(path, data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if file.Toolchain != nil {
		return file.Toolchain.Name
	}
	return "go" + file.Go.Version
}

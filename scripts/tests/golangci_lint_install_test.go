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

const golangciLintTestVersion = "v0.0.0-test"

func TestGolangciLintReinstallsBinaryNewerThanLocalBinForAnotherToolchain(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	modToolchain := goModToolchain(t, filepath.Join(root, "go.mod"))

	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	installLog := filepath.Join(t.TempDir(), "go-install.log")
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

	runMake := func(t *testing.T, args ...string) {
		t.Helper()
		localBinOlderThanBinary := time.Now().Add(-time.Hour)
		if err := os.Chtimes(localBin, localBinOlderThanBinary, localBinOlderThanBinary); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "make", append([]string{
			"--no-print-directory", "golangci-lint",
			"LOCALBIN=" + localBin, "GOLANGCI_LINT_VERSION=" + golangciLintTestVersion,
		}, args...)...)
		cmd.Dir = root
		for _, item := range os.Environ() {
			key, _, _ := strings.Cut(item, "=")
			switch key {
			case "PATH", "GOLANGCI_LINT_GOTOOLCHAIN", "MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS", "MAKELEVEL":
				continue
			}
			cmd.Env = append(cmd.Env, item)
		}
		cmd.Env = append(cmd.Env,
			"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"FAKE_GO_REAL="+realGo, "FAKE_GO_INSTALL_LOG="+installLog,
		)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("make golangci-lint: %v\n%s", err, output)
		}
	}
	assertInstalled := func(t *testing.T, toolchain string, installs []string) {
		t.Helper()
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatal(err)
		}
		if want := link + "-" + golangciLintTestVersion + "-" + toolchain; target != want {
			t.Fatalf("golangci-lint links to %s, want %s", target, want)
		}
		data, err := os.ReadFile(installLog)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.TrimSpace(string(data)), strings.Join(installs, "\n"); got != want {
			t.Fatalf("go install calls:\n%s\nwant:\n%s", got, want)
		}
	}

	pkg := "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@" + golangciLintTestVersion
	modInstall, overrideInstall := modToolchain+"+auto "+pkg, "go1.99.0+auto "+pkg
	runMake(t)
	assertInstalled(t, modToolchain, []string{modInstall})

	runMake(t)
	assertInstalled(t, modToolchain, []string{modInstall})

	runMake(t, "GOLANGCI_LINT_GOTOOLCHAIN=go1.99.0")
	assertInstalled(t, "go1.99.0", []string{modInstall, overrideInstall})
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

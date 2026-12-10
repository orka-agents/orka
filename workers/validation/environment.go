//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	prewarmedGoModCacheDir = "/opt/orka-go-mod"
	sharedGoCacheDir       = "/work/shared/gocache"
)

func childEnvironment(variables map[string]string, privateDirectory string, fixture bool) ([]string, error) {
	return childEnvironmentWithOptions(variables, privateDirectory, privateDirectory, fixture, false)
}

func childEnvironmentWithOptions(
	variables map[string]string, workDirectory, privateDirectory string, fixture, fullCheckout bool,
) ([]string, error) {
	if workDirectory == "" {
		workDirectory = privateDirectory
	}
	goModCache := filepath.Join(workDirectory, "go-mod")
	if fullCheckout && validPrewarmedCache(prewarmedGoModCacheDir) {
		goModCache = prewarmedGoModCacheDir
	}
	values := map[string]string{
		"PATH": "/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin",
		"HOME": privateDirectory, "TMPDIR": privateDirectory,
		"LANG": "C", "LC_ALL": "C",
		"GOCACHE":     filepath.Join(workDirectory, "go-build"),
		"GOMODCACHE":  goModCache,
		"GOPATH":      filepath.Join(workDirectory, "go"),
		"GOMAXPROCS":  "2",
		"GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off",
		"PYTHONDONTWRITEBYTECODE": "1", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null",
	}
	if fullCheckout {
		values["ORKA_SHARED_WORK"] = "/work/shared"
		if validPrewarmedCache(sharedGoCacheDir) {
			values["ORKA_SHARED_GOCACHE"] = sharedGoCacheDir
		}
		if assetsDir := detectKubebuilderAssets(); assetsDir != "" {
			values["KUBEBUILDER_ASSETS"] = assetsDir
		}
	}
	for name, value := range variables {
		switch name {
		case "CGO_ENABLED", "GOEXPERIMENT", "GOMAXPROCS", "TZ", "LANG", "LC_ALL":
		case "KUBEBUILDER_ASSETS":
			if !fullCheckout || !validToolAssetPath(value) {
				return nil, errors.New("unsupported frozen environment variable")
			}
		default:
			return nil, errors.New("unsupported frozen environment variable")
		}
		if len(value) > 1024 || strings.ContainsRune(value, 0) {
			return nil, errors.New("invalid frozen environment variable")
		}
		values[name] = value
	}
	if fixture {
		values["ORKA_LISTEN_FD"] = "3"
	}
	keys := make([]string, 0, len(values))
	for name := range values {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	result := make([]string, 0, len(values))
	for _, name := range keys {
		result = append(result, name+"="+values[name])
	}
	return result, nil
}

func detectKubebuilderAssets() string {
	for _, candidate := range []string{
		os.Getenv("KUBEBUILDER_ASSETS"),
		"/opt/orka-kubebuilder/bin",
		"/usr/local/kubebuilder/bin",
	} {
		if validToolAssetPath(candidate) && validPrewarmedCache(candidate) {
			return candidate
		}
	}
	return ""
}

func validToolAssetPath(path string) bool {
	if path == "" || filepath.Clean(path) != path {
		return false
	}
	return strings.HasPrefix(path, "/opt/") || strings.HasPrefix(path, "/usr/local/")
}

func validPrewarmedCache(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 || stat.Gid != 0 {
		return false
	}
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

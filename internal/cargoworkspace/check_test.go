/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package cargoworkspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	cleanLock  = "version = 4\n\n[[package]]\nname = \"itoa\"\nversion = \"1.0.0\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n"
	rootMember = "[workspace]\nmembers = [\"a\", \"b\"]\n"
	packageA   = "[package]\nname = \"a\"\nversion = \"0.1.0\"\n"
	packageB   = "[package]\nname = \"b\"\nversion = \"0.1.0\"\n"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, contents := range files {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}
}

func TestCheckAcceptsOrdinaryWorkspaces(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"sibling path dependency":   {"a/Cargo.toml": packageA + "[dependencies]\nb = { path = \"../b\" }\nitoa = \"1\"\n"},
		"readme above the member":   {"a/Cargo.toml": packageA + "readme = \"../README.md\"\n"},
		"absolute include patterns": {"a/Cargo.toml": packageA + "include = [\n  \"/src\",\n]\nexclude = [\"/.github\"]\n"},
		"multi-line description":    {"a/Cargo.toml": packageA + "description = \"\"\"\nSee ../b and /docs\n\"\"\"\n"},
		"glob members":              {"Cargo.toml": "[workspace]\nmembers = [\"*\", \"crates/**\"]\n"},
		"excluded broken fixture": {
			"Cargo.toml":                 "[workspace]\nmembers = [\"crates/*\", \"a\", \"b\"]\nexclude = [\"crates/fixture\"]\n",
			"crates/fixture/Cargo.toml":  "not toml [",
			"crates/fixture2/Cargo.toml": packageB,
		},
		"broken fixture below a class match": {
			"Cargo.toml":                          "[workspace]\nmembers = [\"[ab]\"]\n",
			"a/tests/fixtures/invalid/Cargo.toml": "not toml [",
		},
		"broken fixture beside a recursive match": {
			"Cargo.toml":                     "[workspace]\nmembers = [\"a\", \"b\", \"crates/**/lib\"]\n",
			"crates/x/lib/Cargo.toml":        packageA,
			"crates/x/lib/broken/Cargo.toml": "not toml [",
		},
		"explicit in-tree root": {"a/Cargo.toml": packageA + "workspace = \"..\"\n"},
		"unreachable broken fixture": {
			"a/tests/fixtures/broken/Cargo.toml": "not toml [",
			"a/tests/fixtures/git/Cargo.toml":    packageB + "[dependencies]\nx = { git = \"https://x.example/x\" }\n",
		},
		"git text in metadata": {"a/Cargo.toml": packageA + "[package.metadata.docs]\ngit = \"https://x.example\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTree(t, root, map[string]string{"Cargo.toml": rootMember, "Cargo.lock": cleanLock, "a/Cargo.toml": packageA, "b/Cargo.toml": packageB})
			writeTree(t, root, files)
			require.NoError(t, os.Symlink(artifactsTarget, filepath.Join(root, artifactsLink)))
			require.NoError(t, Check(root, root))
		})
	}
}

func TestCheckRejectsWhatCargoCouldLoadElsewhere(t *testing.T) {
	git := "x = { git = \"https://x.example/x\" }\n"
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"path outside the workspace":       {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\ns = { path = \"../../shared\" }\n"}, "leaves the scanned"},
		"dependency named include":         {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\ninclude = { path = \"../../shared\" }\n"}, "leaves the scanned"},
		"triple-quoted path":               {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\ns = { path = '''../../shared''' }\n"}, "leaves the scanned"},
		"escaped path key":                 {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\ns = { \"p\\u0061th\" = \"../../shared\" }\n"}, "leaves the scanned"},
		"absolute path":                    {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\ns = { path = \"/workspace/shared\" }\n"}, "absolute path"},
		"package.workspace outside":        {map[string]string{"app/a/Cargo.toml": packageA + "workspace = \"../../shared\"\n"}, "leaves the scanned"},
		"member outside":                   {map[string]string{"app/Cargo.toml": "[workspace]\nmembers = [\"\"\"\n../shared\"\"\"]\n"}, "leaves the scanned"},
		"double-slash member":              {map[string]string{"app/Cargo.toml": "[workspace]\nmembers = [\"//workspace/shared\"]\n"}, "absolute path"},
		"glob member outside":              {map[string]string{"app/Cargo.toml": "[workspace]\nmembers = [\"../*\"]\n"}, "leaves the scanned"},
		"glob climbing after the wildcard": {map[string]string{"app/Cargo.toml": "[workspace]\nmembers = [\"*/../../shared\"]\n"}, "can leave"},
		"git dependency":                   {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\n" + git}, "git"},
		"escaped git key":                  {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\nx = { \"g\\u0069t\" = \"https://x.example/x\" }\n"}, "git"},
		"git dev alias":                    {map[string]string{"app/a/Cargo.toml": packageA + "[dev_dependencies]\n" + git}, "git"},
		"git target dependency":            {map[string]string{"app/a/Cargo.toml": packageA + "[target.'cfg(unix)'.build-dependencies]\n" + git}, "git"},
		"git patch":                        {map[string]string{"app/Cargo.toml": rootMember + "[patch.crates-io]\n" + git}, "git"},
		"git workspace dependency":         {map[string]string{"app/Cargo.toml": rootMember + "[workspace.dependencies]\n" + git}, "git"},
		"alternate registry":               {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\nx = { version = \"1\", registry = \"other\" }\n"}, "registry"},
		"git behind a path dependency":     {map[string]string{"app/a/Cargo.toml": packageA + "[dependencies]\nn = { path = \"nested\" }\n", "app/a/nested/Cargo.toml": packageB + "[dependencies]\n" + git}, "git"},
		"git in a negated glob member":     {map[string]string{"app/Cargo.toml": "[workspace]\nmembers = [\"crates/[!x]\"]\n", "app/crates/y/Cargo.toml": packageB + "[dependencies]\n" + git}, "git"},
		"excluded crate used by a path": {map[string]string{
			"app/Cargo.toml":    "[workspace]\nmembers = [\"*\"]\nexclude = [\"ex\"]\n",
			"app/a/Cargo.toml":  packageA + "[dependencies]\ne = { path = \"../ex\" }\n",
			"app/ex/Cargo.toml": packageB + "[dependencies]\n" + git,
		}, "git"},
		"excluded but named member": {map[string]string{
			"app/Cargo.toml":    "[workspace]\nmembers = [\"*\", \"ex\"]\nexclude = [\"ex\"]\n",
			"app/ex/Cargo.toml": packageB + "[dependencies]\n" + git,
		}, "git"},
		"exclusion Cargo does not match": {map[string]string{
			"app/Cargo.toml":   "[workspace]\nmembers = [\"*\"]\nexclude = [\"a/../a\"]\n",
			"app/a/Cargo.toml": packageA + "[dependencies]\n" + git,
		}, "git"},
		"git in a recursive member": {map[string]string{
			"app/Cargo.toml":              "[workspace]\nmembers = [\"crates/**\"]\n",
			"app/crates/x/y/z/Cargo.toml": packageB + "[dependencies]\n" + git,
		}, "git"},
		"git in a literal bracket directory": {map[string]string{
			"app/Cargo.toml":             "[workspace]\nmembers = [\"crates/[ab]\"]\n",
			"app/crates/[ab]/Cargo.toml": packageB + "[dependencies]\n" + git,
		}, "git"},
		"unclosed class":             {map[string]string{"app/Cargo.toml": "[workspace]\nmembers = [\"crates/[ab\"]\n"}, "unclosed"},
		"git lockfile source":        {map[string]string{"app/Cargo.lock": "[[package]]\nname = \"x\"\n\"sour\\u0063e\" = \"git\\u002bhttps://x.example/x#a\"\n"}, "in Cargo.lock is not crates.io"},
		"git in an old lockfile":     {map[string]string{"app/Cargo.lock": "[root]\nname = \"a\"\ndependencies = [\"x 1.0.0 (git+https://x.example/x)\"]\n"}, "other than crates.io"},
		"nested cargo config":        {map[string]string{"app/a/.cargo/config.toml": "[net]\n"}, "registry or toolchain"},
		"toolchain override":         {map[string]string{"app/rust-toolchain": "nightly"}, "registry or toolchain"},
		"manifest above subPath":     {map[string]string{"Cargo.toml": rootMember}, "above the scanned subPath"},
		"cargo config above subPath": {map[string]string{".cargo/config": ""}, "above the scanned subPath"},
		"reachable broken manifest":  {map[string]string{"app/a/Cargo.toml": "["}, "parse"},
	} {
		t.Run(name, func(t *testing.T) {
			checkout := t.TempDir()
			writeTree(t, checkout, map[string]string{
				"app/Cargo.toml": rootMember, "app/Cargo.lock": cleanLock, "app/a/Cargo.toml": packageA, "app/b/Cargo.toml": packageB,
				"shared/Cargo.toml": packageB,
			})
			writeTree(t, checkout, tc.files)
			require.ErrorContains(t, Check(checkout, filepath.Join(checkout, "app")), tc.want)
		})
	}
}

func TestCheckRejectsSymlinksExceptTheWorkerArtifactsLink(t *testing.T) {
	for name, tc := range map[string]struct{ link, target string }{
		"wrong artifacts target": {artifactsLink, "/etc"},
		"other link":             {"evil", artifactsTarget},
		"nested artifacts link":  {filepath.Join("a", artifactsLink), artifactsTarget},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTree(t, root, map[string]string{"Cargo.toml": packageA, "Cargo.lock": cleanLock, "a/x": ""})
			require.NoError(t, os.Symlink(tc.target, filepath.Join(root, tc.link)))
			require.ErrorContains(t, Check(root, root), "symlink")
		})
	}
}

func TestCheckRejectsAWorkspaceOutsideTheCheckout(t *testing.T) {
	root := t.TempDir()
	require.ErrorContains(t, Check(filepath.Join(root, "checkout"), root), "outside the checkout")
}

func TestMemberSegmentMatchesLikeCargo(t *testing.T) {
	for pattern, names := range map[string]map[string]bool{
		"*":        {"a": true, ".hidden": true},
		"lib-*":    {"lib-": true, "lib-a": true, "lib": false},
		"*-core":   {"a-core": true, "a-core-b": false},
		"a?c":      {"abc": true, "ac": false, "a\u00e9c": true},
		"[a-c]x":   {"bx": true, "dx": false},
		"[!a-c]x":  {"dx": true, "ax": false},
		"[]a]":     {"]": true, "a": true, "b": false},
		"[a-]":     {"a": true, "-": true, "b": false},
		"[^a]":     {"^": true, "a": true, "b": false},
		"a\\*":     {"a\\b": true, "a*": false},
		"v1.[0-9]": {"v1.2": true, "v1x2": false},
	} {
		segment, err := parseMemberSegment(pattern)
		require.NoError(t, err)
		for name, want := range names {
			require.Equal(t, want, segment.matches(name), "%s against %s", pattern, name)
		}
	}
}

func TestCheckRejectsASymlinkedSubPath(t *testing.T) {
	files := map[string]string{"app/Cargo.toml": packageA, "app/Cargo.lock": cleanLock}
	checkout, outside := t.TempDir(), t.TempDir()
	writeTree(t, checkout, files)
	writeTree(t, outside, files)
	require.NoError(t, os.Symlink(outside, filepath.Join(checkout, "parent")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "app"), filepath.Join(checkout, "leaf")))

	require.NoError(t, Check(checkout, filepath.Join(checkout, "app")))
	require.ErrorContains(t, Check(checkout, filepath.Join(checkout, "parent", "app")), "not a symlink")
	require.ErrorContains(t, Check(checkout, filepath.Join(checkout, "leaf")), "not a symlink")
}

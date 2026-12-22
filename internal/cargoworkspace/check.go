/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package cargoworkspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	cratesIOSource   = "registry+https://github.com/rust-lang/crates.io-index"
	manifestName     = "Cargo.toml"
	lockfileName     = "Cargo.lock"
	artifactsLink    = ".orka-artifacts"
	artifactsTarget  = "/tmp/artifacts"
	maxManifestBytes = 4 << 20
	maxLockfileBytes = 64 << 20
)

var overrideFiles = []string{
	filepath.Join(".cargo", "config"),
	filepath.Join(".cargo", "config.toml"),
	"rust-toolchain",
	"rust-toolchain.toml",
}

type checker struct {
	root    string
	queue   []string
	visited map[string]bool
}

func Check(checkoutRoot, workspaceDir string) error {
	checkout := filepath.Clean(checkoutRoot)
	root := filepath.Clean(workspaceDir)
	if !within(checkout, root) {
		return fmt.Errorf("cargo workspace %q is outside the checkout", workspaceDir)
	}
	if err := checkAncestors(checkout, root); err != nil {
		return err
	}
	if err := checkTree(root); err != nil {
		return err
	}
	if err := checkLockfile(filepath.Join(root, lockfileName)); err != nil {
		return err
	}
	c := &checker{root: root, visited: map[string]bool{}}
	if err := c.enqueue(root); err != nil {
		return err
	}
	for len(c.queue) > 0 {
		dir := c.queue[0]
		c.queue = c.queue[1:]
		if err := c.checkManifest(dir); err != nil {
			return err
		}
	}
	return nil
}

func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func checkAncestors(checkout, root string) error {
	forbidden := append([]string{manifestName, lockfileName}, overrideFiles...)
	for dir := root; dir != checkout; {
		dir = filepath.Dir(dir)
		for _, name := range forbidden {
			found, err := exists(filepath.Join(dir, name))
			if err != nil {
				return err
			}
			if found {
				return fmt.Errorf("%s above the scanned subPath is not allowed because Cargo would load it", name)
			}
		}
	}
	return nil
}

func checkTree(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			if target, readErr := os.Readlink(path); readErr == nil && rel == artifactsLink && target == artifactsTarget {
				return nil
			}
			return fmt.Errorf("symlink %s is not allowed in a Cargo workspace", rel)
		}
		for _, name := range overrideFiles {
			if rel == name || strings.HasSuffix(rel, string(filepath.Separator)+name) {
				return fmt.Errorf("%s is not allowed because it can change the registry or toolchain", rel)
			}
		}
		return nil
	})
}

func decodeTOML(path string, limit int64) (map[string]any, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s must be a regular file of at most %d bytes", path, limit)
	}
	decoded := map[string]any{}
	if _, err := toml.DecodeFile(path, &decoded); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return decoded, nil
}

func checkLockfile(path string) error {
	lock, err := decodeTOML(path, maxLockfileBytes)
	if err != nil {
		return err
	}
	return checkLockValue(lock)
}

func checkLockValue(value any) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			if source, ok := item.(string); ok && key == "source" && source != cratesIOSource {
				return fmt.Errorf("source %q in Cargo.lock is not crates.io", source)
			}
			if err := checkLockValue(key); err != nil {
				return err
			}
			if err := checkLockValue(item); err != nil {
				return err
			}
		}
	case []map[string]any:
		for _, item := range typed {
			if err := checkLockValue(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range typed {
			if err := checkLockValue(item); err != nil {
				return err
			}
		}
	case string:
		remaining := strings.ReplaceAll(typed, cratesIOSource, "")
		for _, scheme := range []string{"git+", "registry+", "sparse+"} {
			if strings.Contains(remaining, scheme) {
				return fmt.Errorf("entry %q in Cargo.lock names a source other than crates.io", typed)
			}
		}
	}
	return nil
}

func (c *checker) enqueue(dir string) error {
	if !within(c.root, dir) {
		return fmt.Errorf("path %s leaves the scanned Cargo workspace", dir)
	}
	for {
		if !c.visited[dir] {
			c.visited[dir] = true
			found, err := exists(filepath.Join(dir, manifestName))
			if err != nil {
				return err
			}
			if found {
				c.queue = append(c.queue, dir)
			}
		}
		if dir == c.root {
			return nil
		}
		dir = filepath.Dir(dir)
	}
}

func (c *checker) reference(dir, what string, value any) error {
	path, ok := value.(string)
	if !ok {
		return fmt.Errorf("%s in %s must be a string", what, c.name(dir))
	}
	if filepath.IsAbs(path) {
		return fmt.Errorf("%s in %s uses an absolute path", what, c.name(dir))
	}
	if err := c.enqueue(filepath.Join(dir, path)); err != nil {
		return fmt.Errorf("%s in %s: %w", what, c.name(dir), err)
	}
	return nil
}

func (c *checker) name(dir string) string {
	rel, err := filepath.Rel(c.root, filepath.Join(dir, manifestName))
	if err != nil {
		return manifestName
	}
	return rel
}

func (c *checker) checkManifest(dir string) error {
	manifest, err := decodeTOML(filepath.Join(dir, manifestName), maxManifestBytes)
	if err != nil {
		return err
	}
	if err := c.checkDependencySections(dir, manifest); err != nil {
		return err
	}
	for _, name := range []string{"package", "project"} {
		if section, ok := manifest[name].(map[string]any); ok && section["workspace"] != nil {
			if err := c.reference(dir, name+".workspace", section["workspace"]); err != nil {
				return err
			}
		}
	}
	if targets, ok := manifest["target"].(map[string]any); ok {
		for _, target := range targets {
			if section, ok := target.(map[string]any); ok {
				if err := c.checkDependencySections(dir, section); err != nil {
					return err
				}
			}
		}
	}
	if patches, ok := manifest["patch"].(map[string]any); ok {
		for _, patch := range patches {
			if err := c.checkDependencies(dir, "patch", patch); err != nil {
				return err
			}
		}
	}
	if err := c.checkDependencies(dir, "replace", manifest["replace"]); err != nil {
		return err
	}
	workspace, ok := manifest["workspace"].(map[string]any)
	if !ok {
		return nil
	}
	if err := c.checkDependencySections(dir, workspace); err != nil {
		return err
	}
	excluded := excludedMembers(dir, workspace)
	for _, key := range []string{"members", "default-members"} {
		if err := c.checkMembers(dir, key, workspace[key], excluded); err != nil {
			return err
		}
	}
	return nil
}

func (c *checker) checkDependencySections(dir string, section map[string]any) error {
	for _, name := range []string{"dependencies", "dev-dependencies", "dev_dependencies", "build-dependencies", "build_dependencies"} {
		if err := c.checkDependencies(dir, name, section[name]); err != nil {
			return err
		}
	}
	return nil
}

func (c *checker) checkDependencies(dir, section string, value any) error {
	if value == nil {
		return nil
	}
	dependencies, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s in %s must be a table", section, c.name(dir))
	}
	for name, dependency := range dependencies {
		table, ok := dependency.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"git", "registry", "registry-index", "base"} {
			if table[key] != nil {
				return fmt.Errorf("%s.%s in %s uses %q, which the crates.io mirror cannot serve", section, name, c.name(dir), key)
			}
		}
		if table["path"] != nil {
			if err := c.reference(dir, section+"."+name+".path", table["path"]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *checker) checkMembers(dir, key string, value any, excluded func(string) bool) error {
	if value == nil {
		return nil
	}
	members, ok := value.([]any)
	if !ok {
		return fmt.Errorf("workspace.%s in %s must be an array", key, c.name(dir))
	}
	for _, member := range members {
		pattern, ok := member.(string)
		if !ok {
			return fmt.Errorf("workspace.%s in %s must contain only strings", key, c.name(dir))
		}
		segments := strings.Split(filepath.ToSlash(pattern), "/")
		wildcard := slices.IndexFunc(segments, func(segment string) bool { return strings.ContainsAny(segment, "*?[") })
		if wildcard < 0 {
			if err := c.reference(dir, "workspace."+key, pattern); err != nil {
				return err
			}
			continue
		}
		if filepath.IsAbs(pattern) || slices.Contains(segments[wildcard:], "..") {
			return fmt.Errorf("workspace.%s pattern %q in %s can leave the scanned Cargo workspace", key, pattern, c.name(dir))
		}
		base := filepath.Join(dir, filepath.Join(segments[:wildcard]...))
		if !within(c.root, base) {
			return fmt.Errorf("workspace.%s pattern %q in %s leaves the scanned Cargo workspace", key, pattern, c.name(dir))
		}
		if err := c.enqueueMatches(base, strings.Join(segments[wildcard:], "/"), excluded); err != nil {
			return err
		}
	}
	return nil
}

func excludedMembers(dir string, workspace map[string]any) func(string) bool {
	under := func(key string) func(string) bool {
		entries, _ := workspace[key].([]any)
		return func(path string) bool {
			return slices.ContainsFunc(entries, func(entry any) bool {
				name, ok := entry.(string)
				climbs := slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "..")
				return ok && !filepath.IsAbs(name) && !climbs && within(filepath.Join(dir, name), path)
			})
		}
	}
	isExcluded, isMember := under("exclude"), under("members")
	return func(path string) bool { return isExcluded(path) && !isMember(path) }
}

func (c *checker) enqueueMatches(base, pattern string, excluded func(string) bool) error {
	if !strings.Contains(pattern, "**") && !strings.Contains(pattern, "[") {
		matches, err := filepath.Glob(filepath.Join(escapeGlob(base), filepath.FromSlash(pattern)))
		if err != nil {
			return fmt.Errorf("expand workspace member pattern %q: %w", pattern, err)
		}
		for _, match := range matches {
			info, err := os.Lstat(match)
			if err != nil {
				return err
			}
			if !info.IsDir() || excluded(match) {
				continue
			}
			if err := c.enqueue(match); err != nil {
				return err
			}
		}
		return nil
	}
	err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() || excluded(path) {
			return nil
		}
		return c.enqueue(path)
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func escapeGlob(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}

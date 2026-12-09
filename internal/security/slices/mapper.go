package slices

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	riskLevelMedium        = "medium"
	confidenceHigh         = "high"
	titleDirRoot           = "root"
	familyProcessExecution = "process-execution"
	familyService          = "service"
	familySupplyChain      = "supply-chain"
)

type MapperOptions struct {
	RepositoryScan string
	SubPath        string
	Investigations []security.SecurityInvestigation
	BaselineAudit  bool
}

const (
	extGo               = ".go"
	extRust             = ".rs"
	extC                = ".c"
	extHeader           = ".h"
	extCPP              = ".cpp"
	extCC               = ".cc"
	extCXX              = ".cxx"
	extHPP              = ".hpp"
	extHH               = ".hh"
	extHXX              = ".hxx"
	extASM              = ".s"
	extWIT              = ".wit"
	extCSharp           = ".cs"
	extJava             = ".java"
	extKotlin           = ".kt"
	extRuby             = ".rb"
	extPHP              = ".php"
	extSwift            = ".swift"
	extScala            = ".scala"
	extZig              = ".zig"
	extTS               = ".ts"
	extTSX              = ".tsx"
	extJS               = ".js"
	extJSX              = ".jsx"
	extMJS              = ".mjs"
	extCJS              = ".cjs"
	extPython           = ".py"
	extShell            = ".sh"
	extBash             = ".bash"
	extZsh              = ".zsh"
	extYAML             = ".yaml"
	extYML              = ".yml"
	extJSON             = ".json"
	packageJSONFile     = "package.json"
	goModFile           = "go.mod"
	cargoTomlFile       = "Cargo.toml"
	pyprojectFile       = "pyproject.toml"
	requirementsTxtFile = "requirements.txt"

	maxReviewSliceEntrypoints = 4
	maxReviewSliceOwnedFiles  = 24
	maxReviewSliceContext     = 24
	maxReviewSliceTests       = 24
)

func MapRepository(root string, opts MapperOptions) ([]store.ReviewSlice, error) {
	files, err := collectFiles(root)
	if err != nil {
		return nil, err
	}

	builder := newSliceBuilder(opts.RepositoryScan)
	addGoSlices(builder, files)
	addRustSlices(builder, files)
	addNodeSlices(builder, root, files)
	addPythonSlices(builder, files)
	addWorkflowAndScriptSlices(builder, files)
	addConfigSlices(builder, files)
	addGenericFallbackSlices(builder, files)
	addInvestigationSlices(builder, files, opts.Investigations)
	if opts.BaselineAudit {
		addBaselineAuditSlice(builder, files)
	}
	slices := builder.slices()
	annotateGoSliceBlastRadius(root, files, slices)
	return slices, nil
}

type repoFile struct {
	Path string
	Dir  string
	Name string
	Ext  string
}

func collectFiles(root string) ([]repoFile, error) {
	root = filepath.Clean(root)
	var files []repoFile
	err := filepath.WalkDir(root, func(filePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if filePath == root {
			return nil
		}
		rel, err := filepath.Rel(root, filePath)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			if shouldSkipDir(filePath, rel, entry) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || likelySecretPath(rel) {
			return nil
		}
		if !isReviewableFile(rel) {
			return nil
		}
		files = append(files, repoFile{
			Path: rel,
			Dir:  path.Dir(rel),
			Name: path.Base(rel),
			Ext:  strings.ToLower(path.Ext(rel)),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func shouldSkipDir(fullPath, rel string, entry fs.DirEntry) bool {
	if entry.Type()&os.ModeSymlink != 0 {
		return true
	}
	name := path.Base(rel)
	switch name {
	case ".git", ".hg", ".svn", "node_modules", "vendor", "third_party", ".cache", ".turbo", ".venv", "venv",
		"__pycache__", ".pytest_cache", "dist", "coverage", ".next":
		return true
	case "target":
		if !strings.Contains(rel, "/") {
			return true
		}
		_, err := os.Stat(filepath.Join(filepath.Dir(fullPath), cargoTomlFile))
		return err == nil
	case "build", "bin":
		return !strings.Contains(rel, "/")
	default:
		return false
	}
}

func likelySecretPath(rel string) bool {
	name := strings.ToLower(path.Base(rel))
	for segment := range strings.SplitSeq(path.Dir(rel), "/") {
		if likelySecretDirName(segment) && !isSourceCodePath(rel) {
			return true
		}
	}
	if strings.HasPrefix(name, ".env") {
		return true
	}
	switch {
	case strings.HasSuffix(name, ".pem"), strings.HasSuffix(name, ".key"), strings.HasSuffix(name, ".p12"),
		strings.HasSuffix(name, ".pfx"), strings.HasSuffix(name, "id_rsa"), strings.HasSuffix(name, "id_ed25519"):
		return true
	case !isSourceCodePath(rel) && (strings.Contains(name, "secret") ||
		strings.Contains(name, "token") ||
		strings.Contains(name, "credential")):
		return true
	default:
		return false
	}
}

func likelySecretDirName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case ".env", ".secret", ".secrets", "secret", "secrets", "credential", "credentials", "token", "tokens":
		return true
	default:
		return false
	}
}

func isSourceCodePath(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case extGo, extRust, extC, extHeader, extCPP, extCC, extCXX, extHPP, extHH, extHXX,
		extASM, extWIT, extCSharp, extJava, extKotlin, extRuby, extPHP, extSwift, extScala, extZig,
		extTS, extTSX, extJS, extJSX, extMJS, extCJS, extPython, extShell, extBash, extZsh:
		return true
	default:
		return false
	}
}

func isReviewableFile(rel string) bool {
	name := path.Base(rel)
	if name == "package-lock.json" || name == "yarn.lock" || name == "pnpm-lock.yaml" || name == "bun.lock" || name == "Cargo.lock" {
		return false
	}
	if isSourceCodePath(rel) {
		return true
	}
	switch strings.ToLower(path.Ext(rel)) {
	case extYAML, extYML, extJSON, ".toml", ".cfg":
		return true
	}
	switch name {
	case "Dockerfile", "Containerfile", "Makefile", "Taskfile.yml", "Taskfile.yaml", goModFile, "go.sum",
		cargoTomlFile, packageJSONFile, pyprojectFile, "setup.py", "setup.cfg", requirementsTxtFile:
		return true
	default:
		return false
	}
}

type sliceBuilder struct {
	repositoryScan string
	byID           map[string]store.ReviewSlice
	claimed        map[string]struct{}
}

func newSliceBuilder(repositoryScan string) *sliceBuilder {
	return &sliceBuilder{
		repositoryScan: repositoryScan,
		byID:           map[string]store.ReviewSlice{},
		claimed:        map[string]struct{}{},
	}
}

func (b *sliceBuilder) add(slice store.ReviewSlice) {
	if slice.SchemaVersion == 0 {
		slice.SchemaVersion = 1
	}
	if slice.RepositoryScan == "" {
		slice.RepositoryScan = b.repositoryScan
	}
	if slice.Kind == "" {
		slice.Kind = "unknown"
	}
	if slice.Confidence == "" {
		slice.Confidence = riskLevelMedium
	}
	if slice.Status == "" {
		slice.Status = "pending"
	}
	normalizeSliceFiles(&slice)
	for _, bounded := range boundedReviewSlices(slice) {
		if bounded.ID == "" {
			bounded.ID = sliceID(b.repositoryScan, bounded.Source, bounded.Title)
		}
		b.byID[bounded.ID] = bounded
		for _, test := range bounded.Tests {
			b.claimed[test.Path] = struct{}{}
		}
		for _, file := range bounded.OwnedFiles {
			b.claimed[file.Path] = struct{}{}
		}
	}
}

func (b *sliceBuilder) slices() []store.ReviewSlice {
	out := make([]store.ReviewSlice, 0, len(b.byID))
	for _, slice := range b.byID {
		out = append(out, slice)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func normalizeSliceFiles(slice *store.ReviewSlice) {
	sort.Slice(slice.Entrypoints, func(i, j int) bool { return slice.Entrypoints[i].Path < slice.Entrypoints[j].Path })
	sort.Slice(slice.OwnedFiles, func(i, j int) bool { return slice.OwnedFiles[i].Path < slice.OwnedFiles[j].Path })
	sort.Slice(slice.ContextFiles, func(i, j int) bool { return slice.ContextFiles[i].Path < slice.ContextFiles[j].Path })
	sort.Slice(slice.Tests, func(i, j int) bool { return slice.Tests[i].Path < slice.Tests[j].Path })
	sort.Strings(slice.Tags)
	sort.Strings(slice.TrustBoundaries)
}

func boundedReviewSlices(slice store.ReviewSlice) []store.ReviewSlice {
	slice.Entrypoints = capFileRefs(slice.Entrypoints, maxReviewSliceEntrypoints)
	slice.ContextFiles = capFileRefs(slice.ContextFiles, maxReviewSliceContext)
	slice.Tests = capTestRefs(slice.Tests, maxReviewSliceTests)
	if len(slice.OwnedFiles) <= maxReviewSliceOwnedFiles {
		return []store.ReviewSlice{slice}
	}

	total := (len(slice.OwnedFiles) + maxReviewSliceOwnedFiles - 1) / maxReviewSliceOwnedFiles
	out := make([]store.ReviewSlice, 0, total)
	baseID := slice.ID
	for part, start := 0, 0; start < len(slice.OwnedFiles); part, start = part+1, start+maxReviewSliceOwnedFiles {
		end := min(start+maxReviewSliceOwnedFiles, len(slice.OwnedFiles))
		bounded := slice
		bounded.OwnedFiles = append([]store.ReviewSliceFile(nil), slice.OwnedFiles[start:end]...)
		bounded.Entrypoints = entrypointsForOwnedFiles(slice.Entrypoints, bounded.OwnedFiles)
		if len(bounded.Entrypoints) == 0 {
			bounded.Entrypoints = []store.ReviewSliceFile{bounded.OwnedFiles[0]}
		}
		bounded.Title = fmt.Sprintf("%s (part %d/%d)", slice.Title, part+1, total)
		if baseID != "" {
			bounded.ID = fmt.Sprintf("%s_part_%03d", baseID, part+1)
		}
		out = append(out, bounded)
	}
	return out
}

func entrypointsForOwnedFiles(entrypoints, owned []store.ReviewSliceFile) []store.ReviewSliceFile {
	ownedPaths := make(map[string]struct{}, len(owned))
	for _, file := range owned {
		ownedPaths[file.Path] = struct{}{}
	}
	out := make([]store.ReviewSliceFile, 0, len(entrypoints))
	for _, file := range entrypoints {
		if _, ok := ownedPaths[file.Path]; !ok {
			continue
		}
		out = append(out, file)
		if len(out) == maxReviewSliceEntrypoints {
			return out
		}
	}
	return out
}

func capFileRefs(files []store.ReviewSliceFile, max int) []store.ReviewSliceFile {
	if max <= 0 || len(files) <= max {
		return files
	}
	return append([]store.ReviewSliceFile(nil), files[:max]...)
}

func capTestRefs(tests []store.ReviewSliceTest, max int) []store.ReviewSliceTest {
	if max <= 0 || len(tests) <= max {
		return tests
	}
	return append([]store.ReviewSliceTest(nil), tests[:max]...)
}

func sliceID(repositoryScan, source, title string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{repositoryScan, source, title}, "|")))
	return "slice_" + hex.EncodeToString(sum[:])[:16]
}

func fileRef(file repoFile, reason string) store.ReviewSliceFile {
	return store.ReviewSliceFile{Path: file.Path, Reason: reason}
}

func testRef(file repoFile, command string) store.ReviewSliceTest {
	return store.ReviewSliceTest{Path: file.Path, Command: command}
}

func addRustSlices(builder *sliceBuilder, files []repoFile) {
	crateRoots := rustCrateRoots(files)
	byCrate := map[string][]repoFile{}
	for _, file := range files {
		if file.Ext != extRust {
			continue
		}
		crateDir := nearestParentDir(file.Dir, crateRoots)
		if crateDir == "" {
			continue
		}
		byCrate[crateDir] = append(byCrate[crateDir], file)
	}
	for crateDir, crateFiles := range byCrate {
		addRustCrateSlice(builder, crateDir, crateFiles, files)
	}
}

func rustCrateRoots(files []repoFile) map[string]struct{} {
	roots := map[string]struct{}{}
	for _, file := range files {
		if file.Name == cargoTomlFile {
			roots[file.Dir] = struct{}{}
		}
	}
	return roots
}

func nearestParentDir(dir string, candidates map[string]struct{}) string {
	cur := dir
	for {
		if _, ok := candidates[cur]; ok {
			return cur
		}
		if cur == "." || cur == "/" || cur == "" {
			return ""
		}
		parent := path.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func isRustTestFile(crateDir string, file repoFile) bool {
	rel := file.Path
	if crateDir != "." {
		rel = strings.TrimPrefix(file.Path, crateDir+"/")
	}
	if strings.HasPrefix(rel, "tests/") || strings.HasPrefix(rel, "benches/") || strings.HasPrefix(rel, "examples/") {
		return true
	}
	return strings.HasSuffix(file.Name, "_test.rs") || strings.HasSuffix(file.Name, "_tests.rs")
}

func addRustCrateSlice(builder *sliceBuilder, crateDir string, crateFiles, allFiles []repoFile) {
	owned := []store.ReviewSliceFile{}
	entrypoints := []store.ReviewSliceFile{}
	contextFiles := []store.ReviewSliceFile{}
	tests := []store.ReviewSliceTest{}
	testCmd := "cargo test"
	if crateDir != "." {
		testCmd = "cargo test --manifest-path " + shellSingleQuote(path.Join(crateDir, cargoTomlFile))
	}
	for _, file := range crateFiles {
		if isRustTestFile(crateDir, file) {
			contextFiles = append(contextFiles, fileRef(file, "crate test"))
			tests = append(tests, testRef(file, testCmd))
			continue
		}
		ref := fileRef(file, "rust crate source")
		owned = append(owned, ref)
		if file.Name == "lib.rs" || file.Name == "main.rs" || file.Name == "build.rs" {
			entrypoints = append(entrypoints, ref)
		}
	}
	if len(owned) == 0 {
		return
	}
	for _, file := range allFiles {
		if file.Dir == crateDir && file.Name == cargoTomlFile {
			contextFiles = append(contextFiles, fileRef(file, "crate manifest"))
		}
	}
	if len(entrypoints) == 0 {
		entrypoints = []store.ReviewSliceFile{owned[0]}
	}
	builder.add(store.ReviewSlice{
		Source:          "deterministic-rust-crate",
		Title:           "Rust crate " + crateDir,
		Summary:         "Rust crate source, entrypoints, and tests.",
		Kind:            "package",
		Entrypoints:     entrypoints,
		OwnedFiles:      owned,
		ContextFiles:    contextFiles,
		Tests:           dedupeTests(tests),
		Tags:            []string{"language:rust", "project-root:" + crateDir},
		TrustBoundaries: rustTrustBoundaries(crateFiles),
		Confidence:      confidenceHigh,
	})
}

func shellSingleQuote(value string) string {
	if value != "" && !strings.ContainsAny(value, " \t\n\r'\"\\$`!&|;()<>*?[]{}~#") {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func rustTrustBoundaries(files []repoFile) []string {
	boundaries := map[string]struct{}{}
	for _, file := range files {
		lower := strings.ToLower(file.Path)
		if strings.Contains(lower, "hypervisor") || strings.Contains(lower, "sandbox") || strings.Contains(lower, "guest") || strings.Contains(lower, "vm") {
			boundaries["isolation"] = struct{}{}
		}
		if strings.Contains(lower, "ffi") || strings.Contains(lower, "unsafe") || strings.Contains(lower, "mem") || strings.Contains(lower, "snapshot") {
			boundaries["memory-safety"] = struct{}{}
		}
		if strings.Contains(lower, "api") || strings.Contains(lower, "http") || strings.Contains(lower, "net") {
			boundaries["network"] = struct{}{}
		}
	}
	out := make([]string, 0, len(boundaries))
	for boundary := range boundaries {
		out = append(out, boundary)
	}
	sort.Strings(out)
	return out
}

func addGoSlices(builder *sliceBuilder, files []repoFile) {
	byDir := map[string][]repoFile{}
	for _, file := range files {
		if file.Ext != extGo {
			continue
		}
		byDir[file.Dir] = append(byDir[file.Dir], file)
	}
	for dir, dirFiles := range byDir {
		owned := []store.ReviewSliceFile{}
		contextFiles := []store.ReviewSliceFile{}
		tests := []store.ReviewSliceTest{}
		for _, file := range dirFiles {
			if strings.HasSuffix(file.Name, "_test.go") {
				contextFiles = append(contextFiles, fileRef(file, "package test"))
				tests = append(tests, testRef(file, "go test ./"+dir))
			} else {
				owned = append(owned, fileRef(file, "primary package source"))
			}
		}
		if len(owned) == 0 {
			continue
		}
		titleDir := dir
		if titleDir == "." {
			titleDir = titleDirRoot
		}
		builder.add(store.ReviewSlice{
			Source:          "deterministic-go-package",
			Title:           "Go package " + titleDir,
			Summary:         "Go package source and tests.",
			Kind:            "package",
			Entrypoints:     []store.ReviewSliceFile{owned[0]},
			OwnedFiles:      owned,
			ContextFiles:    contextFiles,
			Tests:           dedupeTests(tests),
			Tags:            []string{"language:go", "project-root:."},
			TrustBoundaries: goTrustBoundaries(dirFiles),
			Confidence:      confidenceHigh,
		})
	}
}

func goTrustBoundaries(files []repoFile) []string {
	boundaries := map[string]struct{}{}
	for _, file := range files {
		switch {
		case strings.Contains(file.Path, "api"), strings.Contains(file.Path, "http"), strings.Contains(file.Path, "controller"):
			boundaries["network"] = struct{}{}
		case strings.Contains(file.Path, "store"), strings.Contains(file.Path, "db"):
			boundaries["persistence"] = struct{}{}
		}
	}
	out := make([]string, 0, len(boundaries))
	for boundary := range boundaries {
		out = append(out, boundary)
	}
	return out
}

func dedupeTests(tests []store.ReviewSliceTest) []store.ReviewSliceTest {
	seen := map[string]struct{}{}
	out := []store.ReviewSliceTest{}
	for _, test := range tests {
		key := test.Path + "|" + test.Command
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, test)
	}
	return out
}

func addNodeSlices(builder *sliceBuilder, root string, files []repoFile) {
	for _, file := range files {
		if file.Name != packageJSONFile {
			continue
		}
		scripts := packageScripts(filepath.Join(root, filepath.FromSlash(file.Path)))
		tests := []store.ReviewSliceTest{}
		for _, name := range []string{"test", "lint", "typecheck", "build"} {
			if _, ok := scripts[name]; ok {
				cmd := "npm run " + name
				if file.Dir != "." {
					cmd = fmt.Sprintf("cd %s && npm run %s", file.Dir, name)
				}
				tests = append(tests, store.ReviewSliceTest{Path: file.Path, Command: cmd})
			}
		}
		nodeFiles := nodeFilesForDir(file.Dir, files)
		owned := make([]store.ReviewSliceFile, 0, len(nodeFiles)+1)
		owned = append(owned, fileRef(file, "package manifest"))
		testCommand := ""
		for _, test := range tests {
			if strings.HasSuffix(test.Command, "npm run test") {
				testCommand = test.Command
			}
		}
		for _, candidate := range nodeFiles {
			if isTestFile(candidate) {
				tests = append(tests, store.ReviewSliceTest{Path: candidate.Path, Command: testCommand})
				continue
			}
			owned = append(owned, fileRef(candidate, "node/typescript source"))
		}
		titleDir := file.Dir
		if titleDir == "." {
			titleDir = titleDirRoot
		}
		builder.add(store.ReviewSlice{
			Source:          "deterministic-node-package",
			Title:           "Node package " + titleDir,
			Summary:         "Node or TypeScript package manifest, scripts, and nearby source.",
			Kind:            nodeKind(file.Dir),
			Entrypoints:     []store.ReviewSliceFile{fileRef(file, "package manifest")},
			OwnedFiles:      owned,
			Tests:           tests,
			Tags:            []string{"language:typescript", "language:javascript"},
			TrustBoundaries: []string{familyProcessExecution},
			Confidence:      riskLevelMedium,
		})
	}
	addNodeRouteSlices(builder, files)
}

func packageScripts(filePath string) map[string]string {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil
	}
	var payload struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	return payload.Scripts
}

func nodeFilesForDir(dir string, files []repoFile) []repoFile {
	out := []repoFile{}
	for _, file := range files {
		if file.Ext != extTS && file.Ext != extTSX && file.Ext != extJS && file.Ext != extJSX &&
			file.Ext != extMJS && file.Ext != extCJS {
			continue
		}
		if dir == "." {
			if topLevel(file.Path) == "src" || topLevel(file.Path) == "app" || topLevel(file.Path) == "pages" || topLevel(file.Path) == "server" {
				out = append(out, file)
			}
			continue
		}
		if strings.HasPrefix(file.Path, dir+"/") {
			out = append(out, file)
		}
	}
	return out
}

func nodeKind(dir string) string {
	switch topLevel(dir) {
	case "apps", "services":
		return familyService
	default:
		return "library"
	}
}

func addNodeRouteSlices(builder *sliceBuilder, files []repoFile) {
	for _, root := range []string{"app", "pages"} {
		owned := []store.ReviewSliceFile{}
		for _, file := range files {
			if (file.Ext == extTS || file.Ext == extTSX || file.Ext == extJS || file.Ext == extJSX) &&
				(topLevel(file.Path) == root || strings.Contains(file.Path, "/"+root+"/")) {
				owned = append(owned, fileRef(file, "route source"))
			}
		}
		if len(owned) == 0 {
			continue
		}
		builder.add(store.ReviewSlice{
			Source:          "deterministic-node-routes",
			Title:           "Node routes " + root,
			Summary:         "Frontend or API routes with request handling behavior.",
			Kind:            "route",
			Entrypoints:     []store.ReviewSliceFile{owned[0]},
			OwnedFiles:      owned,
			Tags:            []string{"language:typescript", "route"},
			TrustBoundaries: []string{"network"},
			Confidence:      riskLevelMedium,
		})
	}
}

func addPythonSlices(builder *sliceBuilder, files []repoFile) {
	hasPythonProject := false
	for _, file := range files {
		switch file.Name {
		case pyprojectFile, "setup.cfg", "setup.py", "requirements.txt":
			hasPythonProject = true
		}
	}
	if !hasPythonProject {
		return
	}
	byDir := map[string][]repoFile{}
	for _, file := range files {
		if file.Ext == ".py" {
			byDir[file.Dir] = append(byDir[file.Dir], file)
		}
	}
	for dir, dirFiles := range byDir {
		owned := []store.ReviewSliceFile{}
		contextFiles := []store.ReviewSliceFile{}
		tests := []store.ReviewSliceTest{}
		for _, file := range dirFiles {
			if strings.HasPrefix(file.Name, "test_") || strings.HasSuffix(file.Name, "_test.py") {
				contextFiles = append(contextFiles, fileRef(file, "python test"))
				tests = append(tests, testRef(file, "pytest "+dir))
			} else {
				owned = append(owned, fileRef(file, "python source"))
			}
		}
		if len(owned) == 0 {
			continue
		}
		builder.add(store.ReviewSlice{
			Source:          "deterministic-python-package",
			Title:           "Python module " + dir,
			Summary:         "Python source and tests.",
			Kind:            familyService,
			Entrypoints:     []store.ReviewSliceFile{owned[0]},
			OwnedFiles:      owned,
			ContextFiles:    contextFiles,
			Tests:           dedupeTests(tests),
			Tags:            []string{"language:python"},
			TrustBoundaries: []string{"network"},
			Confidence:      riskLevelMedium,
		})
	}
}

func addWorkflowAndScriptSlices(builder *sliceBuilder, files []repoFile) {
	workflows := []store.ReviewSliceFile{}
	scripts := []store.ReviewSliceFile{}
	for _, file := range files {
		if strings.HasPrefix(file.Path, ".github/workflows/") && (file.Ext == extYML || file.Ext == extYAML) {
			workflows = append(workflows, fileRef(file, "github workflow"))
		}
		if strings.HasPrefix(file.Path, "scripts/") &&
			(file.Ext == extShell || file.Ext == extBash || file.Ext == extZsh) {
			scripts = append(scripts, fileRef(file, "script source"))
		}
	}
	if len(workflows) > 0 {
		builder.add(store.ReviewSlice{
			Source:          "deterministic-workflows",
			Title:           "GitHub Actions workflows",
			Summary:         "CI/CD workflows and shell run blocks.",
			Kind:            "workflow",
			Entrypoints:     []store.ReviewSliceFile{workflows[0]},
			OwnedFiles:      workflows,
			Tags:            []string{"workflow", "ci-cd"},
			TrustBoundaries: []string{familyProcessExecution, familySupplyChain},
			Confidence:      confidenceHigh,
		})
	}
	if len(scripts) > 0 {
		builder.add(store.ReviewSlice{
			Source:          "deterministic-scripts",
			Title:           "Repository scripts",
			Summary:         "Shell scripts and process execution surfaces.",
			Kind:            familyService,
			Entrypoints:     []store.ReviewSliceFile{scripts[0]},
			OwnedFiles:      scripts,
			Tags:            []string{"shell"},
			TrustBoundaries: []string{familyProcessExecution, "filesystem"},
			Confidence:      riskLevelMedium,
		})
	}
}

func addConfigSlices(builder *sliceBuilder, files []repoFile) {
	owned := []store.ReviewSliceFile{}
	for _, file := range files {
		switch file.Name {
		case "Dockerfile", "Containerfile", "Makefile", "go.mod", cargoTomlFile, packageJSONFile, pyprojectFile, requirementsTxtFile:
			owned = append(owned, fileRef(file, "security-relevant config"))
		}
	}
	if len(owned) == 0 {
		return
	}
	builder.add(store.ReviewSlice{
		Source:          "deterministic-config",
		Title:           "Build and dependency configuration",
		Summary:         "Build, dependency, and packaging configuration files.",
		Kind:            "config",
		Entrypoints:     []store.ReviewSliceFile{owned[0]},
		OwnedFiles:      owned,
		Tags:            []string{"config", familySupplyChain},
		TrustBoundaries: []string{familySupplyChain},
		Confidence:      riskLevelMedium,
	})
}

func addGenericFallbackSlices(builder *sliceBuilder, files []repoFile) {
	byTop := map[string][]repoFile{}
	for _, file := range files {
		if _, claimed := builder.claimed[file.Path]; claimed {
			continue
		}
		if !genericSourceExtension(file.Ext) {
			continue
		}
		byTop[topLevel(file.Path)] = append(byTop[topLevel(file.Path)], file)
	}
	for top, topFiles := range byTop {
		if len(topFiles) == 0 {
			continue
		}
		owned := make([]store.ReviewSliceFile, 0, len(topFiles))
		for _, file := range topFiles {
			owned = append(owned, fileRef(file, "generic source"))
		}
		builder.add(store.ReviewSlice{
			Source:      "deterministic-generic-directory",
			Title:       "Source group " + top,
			Summary:     "Fallback bounded source group for reviewable files not covered by language-specific mappers.",
			Kind:        "unknown",
			Entrypoints: []store.ReviewSliceFile{owned[0]},
			OwnedFiles:  owned,
			Tags:        []string{"fallback"},
			Confidence:  "low",
		})
	}
}

func genericSourceExtension(ext string) bool {
	switch ext {
	case extGo, extRust, extC, extHeader, extCPP, extCC, extCXX, extHPP, extHH, extHXX,
		extASM, extWIT, extCSharp, extJava, extKotlin, extRuby, extPHP, extSwift, extScala, extZig,
		extTS, extTSX, extJS, extJSX, extMJS, extCJS, extPython, extShell, extBash, extZsh, extYAML, extYML:
		return true
	default:
		return false
	}
}

func topLevel(p string) string {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" || p == "." {
		return "."
	}
	parts := strings.Split(p, "/")
	return parts[0]
}

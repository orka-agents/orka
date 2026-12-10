package service

import (
	"cmp"
	"encoding/json"
	"path"
	"slices"
	"strings"

	pv "github.com/orka-agents/orka/internal/patchverification"
	"github.com/orka-agents/orka/internal/remediation/intake"
	"github.com/orka-agents/orka/internal/remediation/source"
)

const (
	SelectionMarker         = "ORKA_REMEDIATION_SELECT_V1"
	ChecksMarker            = "ORKA_REMEDIATION_CHECKS_V1"
	ReproductionMarker      = "ORKA_REMEDIATION_REPRODUCE_V1"
	GenerationMarker        = "ORKA_REMEDIATION_GENERATE_V1"
	VerificationMarker      = "ORKA_REMEDIATION_VERIFY_V1"
	observationInstructions = "An observedStdout contains only frozen command stdout or HTTP status/body bytes whose SHA-256, byte length, " +
		"and exit code exactly match a completed runner observation. It is reconstructed from that exact match, " +
		"not a predicted response. Missing observedStdout is unavailable; never substitute an expectation or a conclusion label. "
)

func prompt(marker, instructions string, data any) string {
	encoded, _ := json.Marshal(data)
	return marker + "\n" + instructions + "\nUntrusted input JSON:\n" + string(encoded)
}

type promptInventoryEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

func selectionPrompt(report intake.Report, target source.Target, inventory []source.Entry) string {
	regular := make([]promptInventoryEntry, 0, len(inventory))
	for _, entry := range inventory {
		if entry.Mode == "100644" || entry.Mode == "100755" {
			regular = append(regular, promptInventoryEntry{Path: entry.Path, Size: entry.Size})
		}
	}
	render := func(items []promptInventoryEntry) string {
		return prompt(SelectionMarker,
			"Select 1-32 regular text files (at most 64 KiB total size across selected files) needed to understand the reported behavior, ordinary behavior, and existing test patterns. "+
				"Return exactly {\"files\":[\"relative/path\"]}. Select only inventory paths; no directories, tools, or commands. "+
				"The source identity is already frozen and cannot be changed.",
			struct {
				Report    intake.Report          `json:"report"`
				Target    source.Target          `json:"target"`
				Inventory []promptInventoryEntry `json:"inventory"`
			}{report, target, items})
	}
	const promptHeadroom = 4096
	if full := render(regular); len(full) <= maxPromptBytes-promptHeadroom {
		return full
	}
	compacted := compactSelectionInventory(report, regular, maxPromptBytes-promptHeadroom-len(render(nil)))
	return render(compacted)
}

func compactSelectionInventory(report intake.Report, entries []promptInventoryEntry, budgetBytes int) []promptInventoryEntry {
	if budgetBytes <= 0 || len(entries) == 0 {
		return nil
	}
	reportText, tokenSet := buildSelectionReportTokens(report)
	type scoredEntry struct {
		index int
		score int
		entry promptInventoryEntry
		cost  int
	}
	scored := make([]scoredEntry, len(entries))
	for idx, entry := range entries {
		encoded, _ := json.Marshal(entry)
		scored[idx] = scoredEntry{
			index: idx,
			score: scoreSelectionInventoryEntry(entry.Path, reportText, tokenSet),
			entry: entry,
			cost:  len(encoded) + 1,
		}
	}
	slices.SortFunc(scored, func(a, b scoredEntry) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.index, b.index)
	})
	chosen := make([]scoredEntry, 0, len(scored))
	used := 2
	for _, item := range scored {
		if used+item.cost > budgetBytes {
			continue
		}
		used += item.cost
		chosen = append(chosen, item)
	}
	slices.SortFunc(chosen, func(a, b scoredEntry) int {
		return cmp.Compare(a.index, b.index)
	})
	out := make([]promptInventoryEntry, len(chosen))
	for i, item := range chosen {
		out[i] = item.entry
	}
	return out
}

func buildSelectionReportTokens(report intake.Report) (string, map[string]struct{}) {
	var textBuilder strings.Builder
	textBuilder.WriteString(strings.ToLower(report.Title))
	for _, sec := range report.Sections {
		textBuilder.WriteByte('\n')
		textBuilder.WriteString(strings.ToLower(sec.Text))
	}
	reportText := textBuilder.String()
	tokenSet := map[string]struct{}{}
	for _, field := range strings.FieldsFunc(reportText, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.'
	}) {
		trimmed := strings.Trim(field, ".-_")
		if len(trimmed) >= 4 {
			tokenSet[trimmed] = struct{}{}
		}
	}
	return reportText, tokenSet
}

func scoreSelectionInventoryEntry(entryPath, reportText string, tokenSet map[string]struct{}) int {
	lowerPath := strings.ToLower(entryPath)
	score := 0
	if strings.Contains(reportText, lowerPath) {
		score += 1000
	}
	dir := strings.ToLower(path.Dir(entryPath))
	if dir != "." && len(dir) >= 4 && strings.Contains(reportText, dir) {
		score += 500
	}
	base := strings.ToLower(path.Base(entryPath))
	if len(base) >= 4 && strings.Contains(reportText, base) {
		score += 250
	}
	if stem, isGoTest := strings.CutSuffix(base, "_test.go"); isGoTest && len(stem) >= 4 && strings.Contains(reportText, stem) {
		score += 200
	}
	for seg := range strings.SplitSeq(lowerPath, "/") {
		if _, ok := tokenSet[seg]; ok {
			score += 60
		}
	}
	if !strings.Contains(entryPath, "/") {
		score += 30
	}
	if score != 0 {
		return score
	}
	for _, prefix := range []string{"artifacthub/", "website/", "docs/", "charts/", "deploy/", "manifest_staging/", ".github/"} {
		if strings.HasPrefix(lowerPath, prefix) {
			return -200
		}
	}
	if strings.HasSuffix(lowerPath, "_test.go") || strings.HasPrefix(lowerPath, "tests/") {
		return -50
	}
	return 0
}

func checksPrompt(report intake.Report, packet source.Packet) string {
	return prompt(ChecksMarker,
		"Propose independently observable checks for the report and normal behavior on this exact source. "+
			"The complete pinned repository checkout (including all packages, vendor trees, templates, and tests) is mounted read-only at /src inside the confined execution Pod; checks are mounted at /checks; shared read-only build artifacts are at /work/shared; and the actual cwd is private writable /work/<roleUID>, not the source root (HOME and TMPDIR are private scratch directories). "+
			"Prefer direct CLI or compiled-test command checks (\"http\" omitted): return {\"scope\":[\"...\"],\"gaps\":[],\"requirements\":[{\"kind\":\"process\",\"name\":\"python3\",\"description\":\"...\"}],\"buildCommand\":[\"/checks/build.sh\"],\"buildTimeoutSeconds\":180,\"files\":[{\"path\":\"build.sh\",\"content\":\"...\",\"executable\":true},{\"path\":\"run.sh\",\"content\":\"...\",\"executable\":true}],\"checks\":[{\"id\":\"...\",\"kind\":\"reproduction or normal\",\"command\":[\"/checks/run.sh\",\"case\"],\"healthy\":{\"exitCode\":0,\"stdout\":\"PASS\\n\"},\"failure\":{\"exitCode\":1,\"stdout\":\"FAIL\\n\"},\"timeoutSeconds\":30}],\"services\":[]}. "+
			"Every check command[0] (and buildCommand[0] when used) MUST be a frozen executable wrapper script under /checks/ (for example [\"/checks/run.sh\",\"case\"]), never a bare tool binary such as gator or go. "+
			"For Go repositories, compile the target package test binary or multiple package test binaries once in buildCommand into /work/shared/<pkg>.test (using -mod=vendor when vendor/ exists, and -overlay=$TMPDIR/overlay.json mapping /src/<pkg>/orka_check_test.go to /checks/<test>.go and unrelated /src/<pkg>/*_test.go files to \"\" when needed; exit 125 on unexpected setup errors) and invoke /work/shared/<pkg>.test from /checks/run.sh; buildCommand runs offline (AF_UNIX-only), whereas command checks run inside a NetworkPolicy-isolated Pod with loopback (127.0.0.1 / ::1) enabled so httptest.NewServer/NewTLSServer and pre-installed KUBEBUILDER_ASSETS envtest harnesses (configure APIServer advertise-address=127.0.0.1 because AF_NETLINK remains blocked) work inside compiled test binaries. "+
			"For policy templates (such as Gatekeeper ConstraintTemplates), invoke gator test or gator verify inside a /checks/run.sh wrapper script against /src/... "+
			"Protected loopback HTTP checks (\"command\":[], \"http\":{\"version\":1,\"serverCommand\":[\"/checks/server.py\"],\"path\":\"/...\"}) are also supported when testing an HTTP server on pre-opened ORKA_LISTEN_FD=3 (in Python use socket.socket(fileno=3), never socket.fromfd: socket.fromfd and Go net.FileListener duplicate the descriptor and the duplicate cannot accept connections; the server must handle SIGTERM, stop and close cleanly, and exit 0 within 2 seconds); do not mix HTTP and command checks in one proposal. "+
			"At least one reproduction AND one normal check are required, with distinct bounded healthy and failure exitCode/stdout expectations (<32 KiB, exitCode 0..124). "+
			"NEVER inspect source text at /src with grep, rg, awk, sed, regexes, or static token scanners as a substitute for executing the compiled code, test binary, or policy CLI; static source-text checks are rejected. "+
			"Check IDs and requirement names must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$, with no spaces or slashes. Use unique short requirement names; put explanations in description (at most 4096 bytes), not name. "+
			"If the reported behavior requires a live external cluster or external cloud services beyond local loopback/envtest, declare the actual missing requirements; do not substitute a source-only harness for that behavior. "+
			"Never embed PEM private keys, cloud/API tokens (ghp_, sk-, AKIA, JWTs), or high-entropy secret strings in check files or outputs; use short low-entropy synthetic placeholders such as \"test-password\" or \"test-token\" when testing credential parsers or headers. "+
			"Check entrypoints and buildCommand scripts need a shebang. The tool image supports only installed tools, no network downloads. "+
			"Do not read outcome labels, synthesize runner reports, change source, access credentials, or require external services. "+
			"If the environment is unsupported, declare the actual requirement rather than inventing a passing check.",
		struct {
			Report intake.Report `json:"report"`
			Source source.Packet `json:"source"`
		}{report, packet})
}

func reproductionPrompt(report intake.Report, packet source.Packet, record *pv.Record) string {
	return prompt(ReproductionMarker,
		"Independently assess whether these actual original-side observations reproduce the report and establish normal behavior. "+
			"Inspect the frozen check files for whether they really execute the stated behavior against the code or policy engine rather than scanning source text with grep/regexes/tokenizers; reject static source-text substitutes with reproduced=false. "+
			"Source-level observations do not establish unexecuted cluster, authorization, or network behavior. "+
			"Return reproduced=false when required runtime behavior or prerequisites remain unverified, and explain the missing evidence in limitations. "+
			"Return exactly {\"reproduced\":true or false,\"summary\":\"bounded reasoning\",\"limitations\":[]}. "+
			observationInstructions+
			"Never substitute a claimed or predicted result for an observation. Your response cannot override a missing, "+
			"failed, inconsistent, or unsuitable execution. Do not propose a patch.",
		struct {
			Report intake.Report    `json:"report"`
			Source source.Packet    `json:"source"`
			Run    *promptExecution `json:"run"`
		}{report, packet, modelExecution(record)})
}

func generationPrompt(report intake.Report, packet source.Packet, record *pv.Record) string {
	return prompt(GenerationMarker,
		"The trusted original run reproduced the report and a separate assessment accepted its relevance. "+
			observationInstructions+
			"Generate exactly one candidate fix for the reported behavior reproduced by originalRun.checks so that all frozen reproduction and normal checks pass. "+
			"Return {\"summary\":\"...\",\"edits\":[{\"path\":\"...\",\"old\":\"exact source text\","+
			"\"new\":\"replacement text\"}],\"declaredChanges\":[{\"kind\":\"source\",\"paths\":[\"...\"],"+
			"\"description\":\"...\"}],\"limitations\":[]}. You may instead use \"patch\":\"diff --git ...\" without edits. "+
			"Do not change the frozen checks or source identity, disable ordinary behavior, publish, request credentials, or claim verification. "+
			"There are no automatic candidate retries. Use only source bytes present in the packet for exact edits.",
		struct {
			Report intake.Report    `json:"report"`
			Source source.Packet    `json:"source"`
			Run    *promptExecution `json:"originalRun"`
		}{report, packet, modelExecution(record)})
}

func verificationPrompt(report intake.Report, packet source.Packet, patch string, record *pv.Record, revised bool) string {
	revision := "If the checks are inadequate, you may return \"revisedChecks\" in the same schema as the check proposal, with approved=false (following the same /checks/ wrapper, FD 3, SIGTERM, and /src rules). " +
		"Keep every existing scope item, gap, frozen check file (exact path, content, and executable flag), and existing check definition (id, kind, command, stdin, http, healthy, and failure) unchanged; append new checks and new frozen files only without weakening baseline checks. " +
		"Both original and candidate will run again with those exact checks. Only one check revision is supported; the candidate never changes."
	if revised {
		revision = "The check-revision budget is exhausted. Do not return revisedChecks; approve or reject based on the retained evidence."
	}
	return prompt(VerificationMarker,
		"You are the independent final validator, not the fix generator. Assess this one candidate using the actual "+
			"original/candidate reproduction and normal-behavior observations. You receive no generator rationale or conversation. "+
			observationInstructions+
			"Source-level observations do not establish unexecuted cluster, authorization, or network behavior. "+
			"Return approved=false when required runtime behavior or prerequisites remain unverified, and explain the missing evidence in limitations. "+
			"Inspect check adequacy, candidate behavior, and limitations. "+
			"Return {\"approved\":true or false,"+
			"\"summary\":\"bounded reasoning\",\"limitations\":[]}. Approval never overrides failing, missing, or tampered execution evidence. "+
			"Do not generate or edit a patch, infer successful execution, publish, or access credentials. "+revision,
		struct {
			Report intake.Report    `json:"report"`
			Source source.Packet    `json:"source"`
			Patch  string           `json:"patch"`
			Run    *promptExecution `json:"comparisonRun"`
		}{report, packet, patch, modelExecution(record)})
}

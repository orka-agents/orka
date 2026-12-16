package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorEditTargetLimit     = 20
	repositoryMonitorEditTargetScanLimit = 64 * 1024
	repositoryMonitorEditTargetMaxLength = 256
)

type repositoryMonitorEditPolicy struct {
	AllowedPaths                 []string `json:"allowedPaths,omitempty"`
	DeniesRepositoryControlPaths bool     `json:"deniesRepositoryControlPaths"`
	EditableFiles                []string `json:"editableFiles,omitempty"`
	ReadOnlyFiles                []string `json:"readOnlyFiles,omitempty"`
	unlocatedTargets             bool
}

func (p repositoryMonitorEditPolicy) restricted() bool {
	return len(p.AllowedPaths) > 0
}

func (p repositoryMonitorEditPolicy) noEditableTarget() bool {
	return p.restricted() && !p.unlocatedTargets && len(p.EditableFiles) == 0 && len(p.ReadOnlyFiles) > 0
}

func repositoryMonitorPathEditable(monitor *corev1alpha1.RepositoryMonitor, target string) bool {
	if harnessv2.WorkspaceDeltaRepositoryControlPath(target) {
		return false
	}
	if directory, ok := strings.CutSuffix(target, "/"); ok {
		return repositoryMonitorDirectoryMayHoldEditableFiles(monitor, directory)
	}
	return repositoryMonitorImplementationPathAllowed(monitor, target)
}

func repositoryMonitorDirectoryMayHoldEditableFiles(monitor *corev1alpha1.RepositoryMonitor, directory string) bool {
	if monitor == nil || len(monitor.Spec.IssueWorkflow.Implementation.AllowedPaths) == 0 {
		return true
	}
	directorySegments := strings.Split(directory, "/")
	for _, pattern := range monitor.Spec.IssueWorkflow.Implementation.AllowedPaths {
		pattern = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(pattern), "./"), "/")
		if pattern != "" && repositoryMonitorPatternReachesBelow(strings.Split(pattern, "/"), directorySegments) {
			return true
		}
	}
	return false
}

func repositoryMonitorPatternReachesBelow(patternSegments, directorySegments []string) bool {
	for i, segment := range directorySegments {
		if i >= len(patternSegments) {
			return false
		}
		if patternSegments[i] == "**" {
			return true
		}
		if matched, err := path.Match(patternSegments[i], segment); err != nil || !matched {
			return false
		}
	}
	return len(patternSegments) > len(directorySegments)
}

func newRepositoryMonitorEditPolicy(monitor *corev1alpha1.RepositoryMonitor, targets []string) repositoryMonitorEditPolicy {
	policy := repositoryMonitorEditPolicy{DeniesRepositoryControlPaths: true}
	if monitor != nil {
		for _, pattern := range monitor.Spec.IssueWorkflow.Implementation.AllowedPaths {
			if pattern = strings.TrimSpace(pattern); pattern != "" {
				policy.AllowedPaths = append(policy.AllowedPaths, pattern)
			}
		}
	}
	for _, target := range repositoryMonitorEditTargets(targets) {
		switch {
		case repositoryMonitorPathEditable(monitor, target):
			if len(policy.EditableFiles) < repositoryMonitorEditTargetLimit {
				policy.EditableFiles = append(policy.EditableFiles, target)
			}
		case len(policy.ReadOnlyFiles) < repositoryMonitorEditTargetLimit:
			policy.ReadOnlyFiles = append(policy.ReadOnlyFiles, target)
		}
	}
	return policy
}

func repositoryMonitorEditTargets(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := map[string]struct{}{}
	for _, raw := range paths {
		target, ok := repositoryMonitorNormalizeEditTarget(raw)
		if !ok {
			continue
		}
		if strings.HasSuffix(strings.TrimSpace(raw), "/") {
			target += "/"
		}
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		out = append(out, target)
	}
	return out
}

var (
	repositoryMonitorEditTargetPattern   = regexp.MustCompile(`^[A-Za-z0-9._+@-]+(/[A-Za-z0-9._+@-]+)*$`)
	repositoryMonitorEditTargetLocSuffix = regexp.MustCompile(`(:\d+(-\d+)?(:\d+)?|#L\d+(-L?\d+)?)$`)
	repositoryMonitorInlineCodePattern   = regexp.MustCompile("`([^`\n]{1,256})`")
	repositoryMonitorMarkdownLinkPattern = regexp.MustCompile(`\[([^\]\n]{1,256})\]\(([^)\s]{0,1000})(?:\s+"[^"\n]*")?\)`)
)

func repositoryMonitorNormalizeEditTarget(raw string) (string, bool) {
	target := strings.TrimSpace(raw)
	if target == "" || len(target) > repositoryMonitorEditTargetMaxLength || strings.Contains(target, "://") {
		return "", false
	}
	target = repositoryMonitorEditTargetLocSuffix.ReplaceAllString(target, "")
	target = strings.TrimSuffix(strings.TrimPrefix(target, "./"), "/")
	if !repositoryMonitorEditTargetPattern.MatchString(target) || !strings.ContainsAny(target, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		return "", false
	}
	for segment := range strings.SplitSeq(target, "/") {
		if segment == "." || segment == ".." || strings.HasPrefix(segment, "-") {
			return "", false
		}
	}
	return target, true
}

var repositoryMonitorRootFileNames = map[string]struct{}{
	"readme": {}, "changelog": {}, "contributing": {}, "license": {}, "security": {}, "code_of_conduct": {},
	"codeowners": {}, "maintainers": {}, "governance": {}, "authors": {}, "notice": {}, "support": {},
	"makefile": {}, "dockerfile": {}, "go.mod": {}, "go.sum": {}, "package.json": {}, "pyproject.toml": {},
	"cargo.toml": {}, "requirements.txt": {},
}

func repositoryMonitorIssueNamedPaths(title, body string) []string {
	text := title + "\n" + body
	if len(text) > repositoryMonitorEditTargetScanLimit {
		text = text[:repositoryMonitorEditTargetScanLimit]
	}
	text = repositoryMonitorMarkdownLinkPattern.ReplaceAllString(text, " $1 $2 ")
	var candidates []string
	for _, match := range repositoryMonitorInlineCodePattern.FindAllStringSubmatch(text, -1) {
		raw := strings.TrimSpace(match[1])
		target, ok := repositoryMonitorNormalizeEditTarget(raw)
		if !ok {
			continue
		}
		explicitDirectory := strings.HasSuffix(raw, "/") && !strings.Contains(raw, "://")
		switch {
		case explicitDirectory:
			candidates = append(candidates, target+"/")
		case repositoryMonitorDirectoryQualifiedFile(target) || repositoryMonitorRootFileName(target, false):
			candidates = append(candidates, target)
		}
	}
	for word := range strings.FieldsSeq(repositoryMonitorInlineCodePattern.ReplaceAllString(text, " ")) {
		word = strings.Trim(word, "()[]{}<>\"'`,;:!?*")
		word = strings.TrimSuffix(word, ".")
		target, ok := repositoryMonitorNormalizeEditTarget(word)
		if !ok {
			continue
		}
		if repositoryMonitorRootFileName(target, true) || repositoryMonitorDirectoryQualifiedFile(target) {
			candidates = append(candidates, target)
		}
	}
	return repositoryMonitorEditTargets(candidates)
}

func repositoryMonitorDirectoryQualifiedFile(target string) bool {
	slash := strings.LastIndex(target, "/")
	if slash < 0 {
		return false
	}
	name := target[slash+1:]
	dot := strings.LastIndex(name, ".")
	if dot < 0 {
		return false
	}
	extension := name[dot+1:]
	if !strings.ContainsFunc(extension, unicode.IsLetter) || strings.IndexFunc(extension, unicode.IsUpper) == 0 {
		return false
	}
	first, _, _ := strings.Cut(target, "/")
	return strings.HasPrefix(first, ".") || !strings.Contains(first, ".")
}

func repositoryMonitorRootFileName(target string, plainWord bool) bool {
	if strings.Contains(target, "/") {
		return false
	}
	name := strings.ToLower(target)
	if _, ok := repositoryMonitorRootFileNames[name]; ok {
		_, distinctive := repositoryMonitorDistinctiveRootFileNames[name]
		return !plainWord || strings.Contains(name, ".") || distinctive
	}
	stem, _, _ := strings.Cut(name, ".")
	_, ok := repositoryMonitorRootFileNames[stem]
	return ok && stem != name
}

var repositoryMonitorDistinctiveRootFileNames = map[string]struct{}{"makefile": {}, "dockerfile": {}, "codeowners": {}}

func repositoryMonitorIssuePlannedPaths(records []store.ActionRecord) []string {
	var planFiles, researchFiles []string
	planSeen, researchSeen := false, false
	for _, record := range records {
		switch record.ActionKind {
		case repositoryMonitorIssueActionPlan:
			if planSeen {
				continue
			}
			planSeen = true
			planFiles = repositoryMonitorPayloadStrings(record.PayloadJSON, "allowedFiles")
		case repositoryMonitorIssueActionResearch:
			if researchSeen {
				continue
			}
			researchSeen = true
			researchFiles = repositoryMonitorPayloadStrings(record.PayloadJSON, "affectedFiles")
		}
	}
	return append(planFiles, researchFiles...)
}

func repositoryMonitorPayloadStrings(payloadJSON, field string) []string {
	var payload map[string]json.RawMessage
	if json.Unmarshal([]byte(payloadJSON), &payload) != nil {
		return nil
	}
	var values []string
	if json.Unmarshal(payload[field], &values) != nil {
		return nil
	}
	return values
}

const (
	repositoryMonitorNoEditableTargetReason = "no_editable_target"
	repositoryMonitorIssueActionRefused     = "issue_action_refused"
	repositoryMonitorEditPolicyField        = "editPolicy"
	repositoryMonitorReadOnlyFilesField     = "readOnlyFiles"

	repositoryMonitorEditPolicyInstruction     = " Change only files the input's editPolicy allows: editableFiles are named files you may change, and readOnlyFiles are context to read but not change. When editPolicy.allowedPaths is set, every file you change must match it, and repository-control paths (.github/workflows/, config/rbac/, and chart files about secrets) are never changeable; a change outside the policy is rejected after the run."
	repositoryMonitorPlanEditPolicyInstruction = " Keep allowedFiles inside the input's editPolicy: when editPolicy.allowedPaths is set, list only files that match it, and never list repository-control paths (.github/workflows/, config/rbac/, or chart files about secrets). Mention other relevant files in steps as read-only context."
)

func repositoryMonitorIssueImplementationEditPolicy(monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, planned []store.ActionRecord) repositoryMonitorEditPolicy {
	var targets []string
	if item != nil {
		targets = repositoryMonitorIssueNamedPaths(item.Title, item.Body)
	}
	return newRepositoryMonitorEditPolicy(monitor, append(targets, repositoryMonitorIssuePlannedPaths(planned)...))
}

func (r *RepositoryMonitorReconciler) repositoryMonitorIssueEditPolicyRecords(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) ([]store.ActionRecord, error) {
	var records []store.ActionRecord
	plan, err := r.latestCurrentIssuePlan(ctx, monitor, item)
	if err != nil {
		return nil, err
	}
	if plan != nil {
		records = append(records, *plan)
	}
	filter := store.ActionRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: item.Number, ActionKind: repositoryMonitorIssueActionResearch, Limit: 25}
	for {
		research, next, err := r.Store.ListActionRecords(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, record := range research {
			if record.SnapshotDigest == item.SnapshotDigest {
				return append(records, record), nil
			}
		}
		if next == "" {
			return records, nil
		}
		filter.Cursor = next
	}
}

func repositoryMonitorRepairEditTargets(findings []repositoryMonitorReviewFinding, threads []repositoryMonitorExternalReviewThread, ciInput *repositoryMonitorRepairCIInput) []string {
	var targets []string
	for _, finding := range findings {
		targets = append(targets, finding.File)
	}
	for _, thread := range threads {
		targets = append(targets, thread.Path)
	}
	if ciInput != nil {
		for _, check := range ciInput.Evidence.Checks {
			for _, annotation := range check.Annotations {
				targets = append(targets, annotation.Path)
			}
		}
	}
	return targets
}

func repositoryMonitorRepairHasUnlocatedTarget(findings []repositoryMonitorReviewFinding, threads []repositoryMonitorExternalReviewThread) bool {
	for _, finding := range findings {
		if _, ok := repositoryMonitorNormalizeEditTarget(finding.File); !ok {
			return true
		}
	}
	for _, thread := range threads {
		if _, ok := repositoryMonitorNormalizeEditTarget(thread.Path); !ok {
			return true
		}
	}
	return false
}

type repositoryMonitorNoEditableTargetError struct {
	policy repositoryMonitorEditPolicy
}

func repositoryMonitorRepairRefusesNoEditableTarget(intent string, policy repositoryMonitorEditPolicy) bool {
	return intent == repositoryMonitorCommandIntentFix && policy.noEditableTarget()
}

func (e *repositoryMonitorNoEditableTargetError) Error() string {
	return "repair input names no file the monitor's allowed paths let it change"
}

func repositoryMonitorNoEditableTargetSummary(subject string, policy repositoryMonitorEditPolicy) string {
	files := make([]string, 0, len(policy.ReadOnlyFiles))
	for _, file := range policy.ReadOnlyFiles {
		files = append(files, "`"+file+"`")
	}
	return subject + " was not started: none of the files it names can be changed under this monitor's allowed paths. Read-only: " + strings.Join(files, ", ") + "."
}

func (r *RepositoryMonitorReconciler) refuseRepositoryMonitorIssueImplementation(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, policy repositoryMonitorEditPolicy) error {
	metadata := map[string]any{
		repositoryMonitorEventActionKindKey: repositoryMonitorIssueActionImplementation,
		eventReasonField:                    repositoryMonitorNoEditableTargetReason,
		repositoryMonitorReadOnlyFilesField: policy.ReadOnlyFiles,
	}
	commandID := ""
	if command != nil {
		commandID = command.ID
		metadata[commandEventIDField] = command.ID
	}
	runID := ""
	if run != nil {
		runID = run.ID
	}
	if err := r.createMonitorEvent(ctx, monitor, runID, repositoryMonitorIssueKind, item.Number, item.SnapshotDigest, repositoryMonitorIssueActionRefused, fmt.Sprintf("Issue #%d implementation refused: %s", item.Number, repositoryMonitorNoEditableTargetReason), metadata); err != nil {
		return err
	}
	record := &store.ActionRecord{
		ID:             "refusal-" + repositoryMonitorShortHash(strings.Join([]string{monitor.Namespace, monitor.Name, strconv.FormatInt(item.Number, 10), item.SnapshotDigest, commandID, repositoryMonitorNoEditableTargetReason}, "|")),
		CommandEventID: commandID,
		ActionKind:     repositoryMonitorIssueActionImplementation,
		Summary:        repositoryMonitorNoEditableTargetSummary("Implementation", policy),
	}
	blocked := *item
	blocked.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
	blocked.SkipReason = repositoryMonitorNoEditableTargetReason
	if err := r.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, &blocked, record); err != nil {
		return err
	}
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, repositoryMonitorIssueActionImplementation, repositoryMonitorWorkActionStatusBlocked, blocked.WorkflowPhase, "", blocked.SkipReason); err != nil {
		return err
	}
	*item = blocked
	return r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) refuseRepositoryMonitorRepairNoEditableTarget(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, pr repositoryMonitorPullRequest, item *store.MonitorItem, policy repositoryMonitorEditPolicy) error {
	item.RepairState = repositoryMonitorRepairPhaseFailed
	item.SkipReason = repositoryMonitorNoEditableTargetReason
	metadata := map[string]any{
		intentField:                         command.Intent,
		eventReasonField:                    repositoryMonitorNoEditableTargetReason,
		commandEventIDField:                 command.ID,
		repositoryMonitorReadOnlyFilesField: policy.ReadOnlyFiles,
	}
	if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorEventRepairRefused, fmt.Sprintf("Pull request #%d repair refused: %s", pr.Number, repositoryMonitorNoEditableTargetReason), metadata); err != nil {
		return err
	}
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, "", repositoryMonitorRepairWorkflowActionKind(command.Intent), repositoryMonitorWorkActionStatusBlocked, "repair_refused", "", repositoryMonitorNoEditableTargetReason); err != nil {
		return err
	}
	return r.Store.UpsertMonitorItem(ctx, item)
}

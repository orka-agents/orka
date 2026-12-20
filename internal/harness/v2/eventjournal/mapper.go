package eventjournal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	executionevents "github.com/orka-agents/orka/internal/events"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

const (
	sensitiveTokenWord    = "token"
	sensitivePasswordWord = "pwd"
)

const (
	mappedUpdateIdentityKeySeparator  = "\x00"
	mappedToolCallIDPrefix            = "event-tool-call-v1-sha256-"
	mappedToolCallIDDomain            = "orka.harness.v2.execution-event.tool-call-id.v1\x00"
	mappedJournalDedupeKeyPrefix      = "harness-v2-event-v1-sha256-"
	mappedJournalDedupeKeyDomain      = "orka.harness.v2.execution-event.dedupe-key.v1\x00"
	mappedAssistantTranscriptKind     = "assistant_transcript"
	mappedToolStreamClosureKind       = "tool_stream_closure"
	mappedToolTerminalKind            = "tool_terminal"
	mappedTerminalUsageKind           = "terminal_usage"
	mappedPromptAcceptedKind          = "prompt_accepted"
	mappedPromptTerminalKind          = "prompt_terminal"
	mappedPromptStreamFailureCode     = "prompt_stream_error"
	mappedPromptSettlementFailureCode = "prompt_cancellation_failed"
	mappedPromptSettlementUnknownCode = "prompt_settlement_outcome_unknown"
	mappedHarnessV2ContentKey         = "harnessV2"
	mappedControllerSynthesizedKey    = "controllerSynthesized"
	mappedUpdateKindContentKey        = "updateKind"
	mappedJournalKindContentKey       = "journalKind"
	mappedModelRequestIDContentKey    = "modelRequestID"
)

type mappedJournalRecordKind uint8

const (
	mappedJournalRecordUpdate mappedJournalRecordKind = iota
	mappedJournalRecordAssistantTranscript
	mappedJournalRecordToolStreamClosure
	mappedJournalRecordTerminalUsage
	mappedJournalRecordPromptAccepted
	mappedJournalRecordPromptTerminal
)

type MapContext struct {
	Namespace   string
	TaskName    string
	SessionName string
	AgentName   string
	StreamID    string
	Provider    string
	Model       string
}

func (c MapContext) normalized() MapContext {
	c.Namespace = strings.TrimSpace(c.Namespace)
	c.TaskName = strings.TrimSpace(c.TaskName)
	c.SessionName = strings.TrimSpace(c.SessionName)
	c.AgentName = strings.TrimSpace(c.AgentName)
	c.StreamID = strings.TrimSpace(c.StreamID)
	c.Provider = strings.TrimSpace(c.Provider)
	c.Model = strings.TrimSpace(c.Model)
	if c.StreamID == "" {
		c.StreamID = c.TaskName
	}
	return c
}

func (c MapContext) validate() error {
	c = c.normalized()
	if c.Namespace == "" {
		return fmt.Errorf("namespace is required")
	}
	if c.TaskName == "" {
		return fmt.Errorf("task name is required")
	}
	if c.StreamID == "" {
		return fmt.Errorf("stream id is required")
	}
	return nil
}

type MappedUpdateIdentity struct {
	Protocol                 string                      `json:"protocol"`
	RuntimeInstanceID        harnessv2.RuntimeInstanceID `json:"runtimeInstanceID"`
	SupervisorBootID         harnessv2.SupervisorBootID  `json:"supervisorBootID"`
	RuntimeSessionUID        harnessv2.RuntimeSessionUID `json:"runtimeSessionUID"`
	RuntimeSessionGeneration uint64                      `json:"runtimeSessionGeneration"`
	TaskUID                  harnessv2.TaskUID           `json:"taskUID"`
	TaskAttempt              uint32                      `json:"taskAttempt"`
	PromptID                 harnessv2.PromptID          `json:"promptID"`
	Sequence                 uint64                      `json:"sequence"`
}

func mappedUpdateIdentity(event harnessv2.Event) MappedUpdateIdentity {
	return MappedUpdateIdentity{
		Protocol:                 event.Protocol,
		RuntimeInstanceID:        event.Identity.RuntimeInstanceID,
		SupervisorBootID:         event.Identity.SupervisorBootID,
		RuntimeSessionUID:        event.Identity.RuntimeSessionUID,
		RuntimeSessionGeneration: event.Identity.RuntimeSessionGeneration,
		TaskUID:                  event.Identity.TaskUID,
		TaskAttempt:              event.Identity.TaskAttempt,
		PromptID:                 event.Identity.PromptID,
		Sequence:                 event.Identity.Sequence,
	}
}

func (i MappedUpdateIdentity) valid() bool {
	return i.promptValid() && i.Sequence > 0
}

func (i MappedUpdateIdentity) promptValid() bool {
	return i.Protocol == harnessv2.ProtocolVersion &&
		strings.TrimSpace(string(i.RuntimeInstanceID)) != "" &&
		strings.TrimSpace(string(i.SupervisorBootID)) != "" &&
		strings.TrimSpace(string(i.RuntimeSessionUID)) != "" &&
		i.RuntimeSessionGeneration > 0 &&
		strings.TrimSpace(string(i.TaskUID)) != "" &&
		i.TaskAttempt > 0 &&
		strings.TrimSpace(string(i.PromptID)) != ""
}

func (i MappedUpdateIdentity) samePrompt(other MappedUpdateIdentity) bool {
	return i.Protocol == other.Protocol &&
		i.RuntimeInstanceID == other.RuntimeInstanceID &&
		i.SupervisorBootID == other.SupervisorBootID &&
		i.RuntimeSessionUID == other.RuntimeSessionUID &&
		i.RuntimeSessionGeneration == other.RuntimeSessionGeneration &&
		i.TaskUID == other.TaskUID &&
		i.TaskAttempt == other.TaskAttempt &&
		i.PromptID == other.PromptID
}

func (i MappedUpdateIdentity) Key() string {
	return mappedPromptIdentityKey(i) + mappedUpdateIdentityKeySeparator + strconv.FormatUint(i.Sequence, 10)
}

func mappedPromptIdentityKey(identity MappedUpdateIdentity) string {
	return strings.Join([]string{
		identity.Protocol,
		string(identity.RuntimeInstanceID),
		string(identity.SupervisorBootID),
		string(identity.RuntimeSessionUID),
		strconv.FormatUint(identity.RuntimeSessionGeneration, 10),
		string(identity.TaskUID),
		strconv.FormatUint(uint64(identity.TaskAttempt), 10),
		string(identity.PromptID),
	}, mappedUpdateIdentityKeySeparator)
}

func MappedUpdateIdentityFromEvent(event store.ExecutionEvent) (MappedUpdateIdentity, bool) {
	if len(event.Content) == 0 {
		return MappedUpdateIdentity{}, false
	}
	var content struct {
		HarnessV2 MappedUpdateIdentity `json:"harnessV2"`
	}
	if err := json.Unmarshal(event.Content, &content); err != nil || !content.HarnessV2.valid() {
		return MappedUpdateIdentity{}, false
	}
	return content.HarnessV2, true
}

func mappedExecutionEventKey(event store.ExecutionEvent) (MappedUpdateIdentity, string, bool) {
	identity, key, _, ok := mappedExecutionEventRecord(event)
	return identity, key, ok
}

func mappedExecutionEventRecord(
	event store.ExecutionEvent,
) (MappedUpdateIdentity, string, mappedJournalRecordKind, bool) {
	identity, ok := MappedUpdateIdentityFromEvent(event)
	if !ok {
		return MappedUpdateIdentity{}, "", mappedJournalRecordUpdate, false
	}
	var content struct {
		JournalKind string `json:"journalKind"`
		UpdateKind  string `json:"updateKind"`
	}
	if err := json.Unmarshal(event.Content, &content); err != nil {
		return MappedUpdateIdentity{}, "", mappedJournalRecordUpdate, false
	}
	if isMappedToolTerminalEvent(event) {
		kind := mappedJournalRecordUpdate
		if content.JournalKind == mappedToolStreamClosureKind {
			kind = mappedJournalRecordToolStreamClosure
		}
		return identity, mappedToolTerminalKey(identity, event.ToolCallID), kind, true
	}
	if content.JournalKind == mappedToolStreamClosureKind {
		return identity, mappedToolStreamClosureKey(identity), mappedJournalRecordToolStreamClosure, true
	}
	if content.JournalKind == mappedTerminalUsageKind {
		return identity, mappedTerminalUsageKey(identity), mappedJournalRecordTerminalUsage, true
	}
	if content.JournalKind == mappedPromptAcceptedKind {
		return identity, mappedPromptLifecycleKey(identity, mappedPromptAcceptedKind), mappedJournalRecordPromptAccepted, true
	}
	if content.JournalKind == mappedPromptTerminalKind {
		return identity, mappedPromptLifecycleKey(identity, mappedPromptTerminalKind), mappedJournalRecordPromptTerminal, true
	}
	if content.UpdateKind == mappedAssistantTranscriptKind {
		return identity, identity.Key(), mappedJournalRecordAssistantTranscript, true
	}
	return identity, identity.Key(), mappedJournalRecordUpdate, true
}

func mappedToolStreamClosureKey(identity MappedUpdateIdentity) string {
	return identity.Key() + mappedUpdateIdentityKeySeparator + mappedToolStreamClosureKind
}

func mappedToolTerminalKey(identity MappedUpdateIdentity, toolCallID string) string {
	return strings.Join([]string{
		mappedPromptIdentityKey(identity),
		mappedToolTerminalKind,
		strings.TrimSpace(toolCallID),
	}, mappedUpdateIdentityKeySeparator)
}

func isMappedToolTerminalEvent(event store.ExecutionEvent) bool {
	if strings.TrimSpace(event.ToolCallID) == "" {
		return false
	}
	return event.Type == executionevents.ExecutionEventTypeToolCallCompleted ||
		event.Type == executionevents.ExecutionEventTypeToolCallFailed
}

func mappedTerminalUsageKey(identity MappedUpdateIdentity) string {
	return identity.Key() + mappedUpdateIdentityKeySeparator + mappedTerminalUsageKind
}

func mappedPromptLifecycleKey(identity MappedUpdateIdentity, kind string) string {
	return identity.Key() + mappedUpdateIdentityKeySeparator + kind
}

func mappedJournalDedupeKey(key string) string {
	digest := sha256.Sum256([]byte(mappedJournalDedupeKeyDomain + key))
	return mappedJournalDedupeKeyPrefix + hex.EncodeToString(digest[:])
}

type PlanProjection struct {
	Summary                    string
	ProgressPct                int
	GoalComplete               bool
	Document                   string
	EventDocument              string
	EventDocumentTruncated     bool
	EventDocumentOriginalChars int
	Total                      int
	Pending                    int
	InProgress                 int
	Completed                  int
}

func ProjectPlanUpdate(update harnessv2.PlanUpdate) PlanProjection {
	projection, _ := projectPlanUpdate(update, nil, false)
	return projection
}

func projectPlanUpdate(
	update harnessv2.PlanUpdate,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (PlanProjection, []logicalFieldBoundaries) {
	projection := PlanProjection{Total: len(update.Entries)}
	entries, publishedFields := redactPlanEntries(update.Entries, history, historySaturated)
	var inProgressSummary string
	var document strings.Builder
	document.WriteString("# Plan")
	for _, entry := range entries {
		switch entry.Status {
		case harnessv2.PlanEntryCompleted:
			projection.Completed++
		case harnessv2.PlanEntryInProgress:
			projection.InProgress++
			if inProgressSummary == "" {
				inProgressSummary = compactSummary(entry.Content)
			}
		case harnessv2.PlanEntryPending:
			fallthrough
		default:
			projection.Pending++
		}
		document.WriteString("\n- ")
		if entry.Status == harnessv2.PlanEntryCompleted {
			document.WriteString("[x] ")
		} else {
			document.WriteString("[ ] ")
		}
		document.WriteString(strings.TrimSpace(entry.Content))
		if entry.Status == harnessv2.PlanEntryInProgress {
			document.WriteString(" _(in progress)_")
		}
		if priority := strings.TrimSpace(entry.Priority); priority != "" {
			document.WriteString(" _(priority: ")
			document.WriteString(priority)
			document.WriteString(")_")
		}
	}
	if projection.Total > 0 {
		projection.ProgressPct = projection.Completed * 100 / projection.Total
		projection.GoalComplete = projection.Completed == projection.Total
	}
	switch {
	case projection.GoalComplete:
		projection.Summary = fmt.Sprintf("Plan complete (%d/%d steps)", projection.Completed, projection.Total)
	case inProgressSummary != "":
		projection.Summary = fmt.Sprintf("Plan in progress (%d/%d complete): %s", projection.Completed, projection.Total, inProgressSummary)
	default:
		projection.Summary = fmt.Sprintf("Plan updated (%d/%d steps complete)", projection.Completed, projection.Total)
	}
	projection.Summary, _, _ = executionevents.RedactAndTruncateExecutionEventText(
		projection.Summary, executionevents.MaxExecutionEventSummaryChars,
	)
	projection.Document = executionevents.RedactExecutionEventText(document.String())
	projection.EventDocument, projection.EventDocumentTruncated, projection.EventDocumentOriginalChars =
		executionevents.RedactAndTruncateExecutionEventText(projection.Document, executionevents.MaxExecutionEventContentTextChars)
	return projection, publishedFields
}

func redactPlanEntries(
	entries []harnessv2.PlanEntry,
	history []logicalFieldBoundaries,
	historySaturated bool,
) ([]harnessv2.PlanEntry, []logicalFieldBoundaries) {
	redacted := append([]harnessv2.PlanEntry(nil), entries...)
	values := make([]string, 0, len(entries)*2)
	copyKinds := make([]logicalFieldCopyKind, 0, len(entries)*2)
	summaryCopies := make([][]string, len(entries)*2)
	completed := 0
	for _, entry := range entries {
		if entry.Status == harnessv2.PlanEntryCompleted {
			completed++
		}
	}
	summaryPrefix := fmt.Sprintf("Plan in progress (%d/%d complete): ", completed, len(entries))
	summaryAssigned := false
	for _, entry := range entries {
		content := strings.TrimSpace(executionevents.RedactExecutionEventText(strings.TrimSpace(entry.Content)))
		if !summaryAssigned && entry.Status == harnessv2.PlanEntryInProgress && content != "" {
			summaryAssigned = true
			summary, _, _ := executionevents.RedactAndTruncateExecutionEventText(
				summaryPrefix+compactSummary(content), executionevents.MaxExecutionEventSummaryChars,
			)
			published := strings.TrimPrefix(summary, summaryPrefix)
			summaryCopies[len(values)] = []string{published, published}
		}
		values = append(values, content, strings.TrimSpace(entry.Priority))
		copyKinds = append(copyKinds, logicalFieldTrimmedCopies, logicalFieldTrimmedCopies)
	}
	values, publishedFields := redactLogicalFieldsWithSummaryCopies(history, historySaturated, copyKinds, summaryCopies, values...)
	for index := range redacted {
		redacted[index].Content = values[index*2]
		redacted[index].Priority = values[index*2+1]
	}
	return redacted, publishedFields
}

type diagnosticProjection struct {
	code    string
	message string
}

type toolProjection struct {
	title       string
	kind        string
	contentText string
}

func projectDiagnosticUpdate(
	update harnessv2.DiagnosticUpdate,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (diagnosticProjection, []logicalFieldBoundaries) {
	values, publishedFields := redactDiagnosticFields(update.Code, update.Message, logicalFieldContentTextCopy, history, historySaturated)
	return diagnosticProjection{code: values[0], message: values[1]}, publishedFields
}

func redactDiagnosticFields(
	code, message string,
	messageKind logicalFieldCopyKind,
	history []logicalFieldBoundaries,
	historySaturated bool,
) ([]string, []logicalFieldBoundaries) {
	code = executionevents.RedactExecutionEventText(code)
	message = executionevents.RedactExecutionEventText(message)
	summary := compactSummary(code + ": " + message)
	codeSummary := compactSummary(code + ": ")
	summaryCopies := [][]string{{summary}, nil}
	if after, ok := strings.CutPrefix(summary, codeSummary); ok {
		summaryCopies = [][]string{{codeSummary}, {strings.TrimSpace(after)}}
	}
	return redactLogicalFieldsWithSummaryCopies(
		history, historySaturated, []logicalFieldCopyKind{logicalFieldSingleCopy, messageKind}, summaryCopies, code, message,
	)
}

func projectToolUpdate(
	tool harnessv2.ToolCallUpdate,
	history []logicalFieldBoundaries,
	historySaturated bool,
	contentText *string,
	contentTruncated bool,
) (toolProjection, []logicalFieldBoundaries) {
	title := executionevents.RedactExecutionEventText(tool.Title)
	contentOmitted := contentTruncated || tool.ContentOmitted
	if contentOmitted && strings.TrimSpace(title) != "" {
		contentText = nil
	}
	values := []string{title, tool.Kind}
	copyKinds := []logicalFieldCopyKind{logicalFieldSummaryCopies, logicalFieldToolNameCopies}
	if contentText != nil {
		values = append(values, *contentText)
		kind := logicalFieldContentTextCopy
		if strings.TrimSpace(title) == "" {
			kind = logicalFieldContentSummaryCopies
			if contentOmitted {
				kind = logicalFieldCompactSummaryCopy
			}
		}
		copyKinds = append(copyKinds, kind)
	}
	values, publishedFields := redactLogicalFieldsWithPublicCopies(history, historySaturated, copyKinds, values...)
	projection := toolProjection{title: values[0], kind: values[1]}
	if contentText != nil {
		projection.contentText = values[2]
	}
	return projection, publishedFields
}

func redactLogicalFieldsWithHistory(
	history []logicalFieldBoundaries,
	historySaturated bool,
	values ...string,
) ([]string, []logicalFieldBoundaries) {
	return redactLogicalFieldsWithPublicCopies(history, historySaturated, nil, values...)
}

func redactModelWithHistory(
	provider, model string,
	history []logicalFieldBoundaries,
	historySaturated bool,
	published []logicalFieldBoundaries,
) (string, string, []logicalFieldBoundaries) {
	if provider == "" && model == "" {
		return provider, model, published
	}
	combined := make([]logicalFieldBoundaries, 0, len(history)+len(published))
	combined = append(combined, history...)
	combined = append(combined, published...)
	values, fields := redactLogicalFieldsWithPublicCopies(
		combined, historySaturated, []logicalFieldCopyKind{logicalFieldTrimmedCopies, logicalFieldTrimmedCopies}, provider, model,
	)
	return values[0], values[1], append(published, fields...)
}

type logicalFieldCopyKind uint8

const (
	logicalFieldSingleCopy logicalFieldCopyKind = iota
	logicalFieldTrimmedCopies
	logicalFieldSummaryCopies
	logicalFieldContentTextCopy
	logicalFieldContentSummaryCopies
	logicalFieldToolNameCopies
	logicalFieldCompactSummaryCopy
)

func logicalFieldPublicCopies(value string, kind logicalFieldCopyKind) []string {
	switch kind {
	case logicalFieldTrimmedCopies:
		return []string{value, value}
	case logicalFieldSummaryCopies:
		return []string{value, compactWhitespace(value)}
	case logicalFieldContentTextCopy, logicalFieldContentSummaryCopies:
		contentText, _, _ := executionevents.RedactAndTruncateExecutionEventText(value, executionevents.MaxExecutionEventContentTextChars)
		if kind == logicalFieldContentTextCopy {
			return []string{contentText}
		}
		return []string{contentText, compactSummary(value)}
	case logicalFieldCompactSummaryCopy:
		return []string{compactSummary(value)}
	case logicalFieldToolNameCopies:
		name, _, _ := executionevents.RedactAndTruncateExecutionEventText(strings.TrimSpace(value), 128)
		return []string{value, name}
	case logicalFieldSingleCopy:
	}
	return []string{value}
}

func redactLogicalFieldsWithPublicCopies(
	history []logicalFieldBoundaries,
	historySaturated bool,
	copyKinds []logicalFieldCopyKind,
	values ...string,
) ([]string, []logicalFieldBoundaries) {
	return redactLogicalFieldsWithSummaryCopies(history, historySaturated, copyKinds, nil, values...)
}

func redactLogicalFieldsWithSummaryCopies(
	history []logicalFieldBoundaries,
	historySaturated bool,
	copyKinds []logicalFieldCopyKind,
	summaryCopies [][]string,
	values ...string,
) ([]string, []logicalFieldBoundaries) {
	redacted := make([]string, len(values))
	publicText := make([]bool, len(values))
	current := make([]logicalFieldBoundaries, 0, len(values))
	for index, value := range values {
		kind := logicalFieldSingleCopy
		if index < len(copyKinds) {
			kind = copyKinds[index]
		}
		trimmed := kind == logicalFieldTrimmedCopies
		if trimmed {
			value = strings.TrimSpace(value)
		}
		redacted[index] = executionevents.RedactExecutionEventText(value)
		if trimmed {
			redacted[index] = strings.TrimSpace(redacted[index])
		}
		copies := logicalFieldPublicCopies(redacted[index], kind)
		if index < len(summaryCopies) {
			copies = append(copies, summaryCopies[index]...)
		}
		sensitiveCopy := false
		for _, copy := range copies {
			publicText[index] = publicText[index] || copy != ""
			if copy != redacted[index] && executionevents.RedactExecutionEventText(copy) != copy {
				sensitiveCopy = true
			}
		}
		if historySaturated || sensitiveCopy {
			if publicText[index] {
				redacted[index] = executionevents.ExecutionEventRedactedValue
			}
			continue
		}
		if redacted[index] != executionevents.ExecutionEventRedactedValue {
			current = appendLogicalFieldCopies(current, copies...)
		}
	}
	if historySaturated {
		return redacted, nil
	}
	fields := make([]logicalFieldBoundaries, 0, len(history)+len(current))
	fields = append(fields, history...)
	fields = append(fields, current...)
	if permutedLogicalFieldSubsetsSensitive(fields) {
		for index := range redacted {
			if publicText[index] {
				redacted[index] = executionevents.ExecutionEventRedactedValue
			}
		}
		return redacted, nil
	}
	return redacted, current
}

const (
	maxLogicalFieldBoundaryRunes       = 256
	maxLogicalFieldSubsetCandidates    = 4096
	maxLogicalFieldPermutationFields   = 256
	maxLogicalFieldPermutationBitWords = 4 * maxLogicalFieldPermutationFields / 64
)

type logicalFieldBoundaries []logicalFieldBoundary

type logicalFieldBoundary struct {
	prefix                 string
	suffix                 string
	whole                  bool
	assignmentTruncated    bool
	assignmentContinuation bool
	assignmentDelimiter    bool
}

type logicalFieldPermutationCandidate struct {
	suffix string
	used   [maxLogicalFieldPermutationBitWords]uint64
}

type logicalFieldSensitiveMarkerState struct {
	marker  int
	matched int
	used    [32]int
}

func (state logicalFieldSensitiveMarkerState) consume(index int) (logicalFieldSensitiveMarkerState, bool) {
	identity := index + 1
	for slot, used := range state.used {
		if used == identity {
			return state, false
		}
		if used == 0 || used > identity {
			copy(state.used[slot+1:], state.used[slot:len(state.used)-1])
			state.used[slot] = identity
			return state, true
		}
	}
	return state, false
}

var logicalFieldSensitiveMarkers = []string{
	"authorization",
	"txn-token",
	"transaction-token",
	"cookie",
	"set-cookie",
	"api-key",
	"api_key",
	"apikey",
	"api key",
	sensitiveTokenWord,
	"token is",
	"secret",
	"password",
	"passwd",
	sensitivePasswordWord,
	"credential",
	"private-key",
	"private_key",
	"privatekey",
	"private key",
	"sk-",
	"ghp_",
	"gho_",
	"ghu_",
	"ghs_",
	"ghr_",
	"github_pat_",
	"xoxb-",
	"xoxa-",
	"xoxp-",
	"xoxo-",
	"xoxr-",
	"xoxs-",
	"eyj",
	"://",
	"//",
	"?",
	"#",
	"&sig=",
	"&signature=",
	"&sas=",
	"&x-amz-signature=",
	"&x-goog-signature=",
}

var simplePathFieldRe = regexp.MustCompile(`^[a-zA-Z0-9_./ -]+$`)

var simplePathMarkers = slices.Concat(logicalFieldSensitiveMarkers, []string{
	"xapp-", "ya29.", "aiza", "sk_", "rk_", "glpat-", "glptt-", "gldt-", "glrt-",
	"npm_", "hvs.", "hvb.", "hvr.", "dckr_pat_",
	"/services/", "/workflows/", "/triggers/", "/api/webhooks/", "/webhookb2/",
})

var logicalFieldPWDAssignmentRe = regexp.MustCompile(`(?i)pwd[a-z0-9_.-]*["']?\s*(?:[:=]|\z)`)
var logicalFieldTokenAssignmentRe = regexp.MustCompile(`(?i)token[a-z0-9_.-]*["']?\s*(?:[:=]|\z)`)

var logicalFieldAssignmentDelimiterRe = regexp.MustCompile(`(?i)\A[a-z0-9_.-]*["']?\s*[:=]`)

var logicalFieldOpenAssignmentRe = regexp.MustCompile(`(?i)(?:api[-_]?key|token|secret|password|passwd|pwd|credential|private[-_]?key|client[-_]?secret|access[-_]?token|refresh[-_]?token)[a-z0-9_.-]*["']?\s*(?:\z|[:=]\s*("[^"\r\n]*|'[^'\r\n]*)?\z)`)

var logicalFieldAssignmentContinuationRe = regexp.MustCompile(`(?i)\A[a-z0-9_.-]*["']?\s*(?:[:=]|\z)`)

var logicalFieldWhitespaceRunRe = regexp.MustCompile(`[\t\n\f\r ]{2,}`)

func compactLogicalFieldWhitespace(value string) string {
	return logicalFieldWhitespaceRunRe.ReplaceAllStringFunc(value, func(run string) string {
		if !strings.ContainsAny(run, "\r\n") {
			return " "
		}
		var result strings.Builder
		if run[0] != '\r' && run[0] != '\n' {
			result.WriteByte(' ')
		}
		result.WriteByte('\n')
		if last := run[len(run)-1]; last != '\r' && last != '\n' {
			result.WriteByte(' ')
		}
		return result.String()
	})
}

func appendLogicalFieldBoundary(fields []logicalFieldBoundaries, value string) []logicalFieldBoundaries {
	return appendLogicalFieldCopies(fields, value, compactWhitespace(value))
}

func appendLogicalFieldCopies(fields []logicalFieldBoundaries, values ...string) []logicalFieldBoundaries {
	var boundaries logicalFieldBoundaries
	for _, value := range values {
		if value != "" && value != executionevents.ExecutionEventRedactedValue {
			boundaries = append(boundaries, boundLogicalFieldText(value))
		}
	}
	if len(boundaries) > 0 {
		fields = append(fields, boundaries)
	}
	return fields
}

func boundLogicalFieldText(value string) logicalFieldBoundary {
	value = compactLogicalFieldWhitespace(value)
	runes := []rune(value)
	if len(runes) <= maxLogicalFieldBoundaryRunes {
		return logicalFieldBoundary{prefix: value, suffix: value, whole: true}
	}
	suffix := string(runes[len(runes)-maxLogicalFieldBoundaryRunes:])
	return logicalFieldBoundary{
		prefix:                 string(runes[:maxLogicalFieldBoundaryRunes]),
		suffix:                 suffix,
		assignmentTruncated:    logicalFieldTruncatesAssignment(value, suffix),
		assignmentContinuation: logicalFieldAssignmentContinuationRe.MatchString(value),
		assignmentDelimiter:    logicalFieldAssignmentDelimiterRe.MatchString(value),
	}
}

func logicalFieldTruncatesAssignment(value, suffix string) bool {
	clippedBytes := len(value) - len(suffix)
	if clippedBytes <= 0 {
		return false
	}
	match := logicalFieldOpenAssignmentRe.FindStringIndex(value)
	return match != nil && match[0] < clippedBytes
}

func logicalFieldsMayReconstructSensitiveMarker(fields []logicalFieldBoundaries) bool {
	boundaries := slices.Concat(fields...)
	return logicalFieldsHaveSensitiveMarker(boundaries, markerReachability) && logicalFieldsHaveSensitiveMarker(boundaries, markerCopySearch)
}

type logicalFieldMarkerSearch uint8

const (
	markerReachability logicalFieldMarkerSearch = iota
	markerCopySearch
	markerSimplePaths
)

func (search logicalFieldMarkerSearch) markers() []string {
	if search == markerSimplePaths {
		return simplePathMarkers
	}
	return logicalFieldSensitiveMarkers
}

func logicalFieldsHaveSensitiveMarker(boundaries logicalFieldBoundaries, search logicalFieldMarkerSearch) bool {
	countCopies := search == markerCopySearch
	prefixes := make([]string, len(boundaries))
	suffixes := make([]string, len(boundaries))
	delimiters := make([]int, 0)
	for index, boundary := range boundaries {
		if boundary.assignmentTruncated {
			return true
		}
		prefixes[index] = foldLogicalFieldMarkerText(boundary.prefix)
		suffixes[index] = foldLogicalFieldMarkerText(boundary.suffix)
		if boundary.assignmentDelimiter || logicalFieldAssignmentDelimiterRe.MatchString(boundary.prefix) {
			delimiters = append(delimiters, index)
		}
	}
	seen := make(map[logicalFieldSensitiveMarkerState]struct{})
	states, sensitive := initialLogicalFieldMarkerStates(suffixes, delimiters, search, seen)
	if sensitive {
		return true
	}
	for cursor := 0; cursor < len(states); cursor++ {
		state := states[cursor]
		marker := search.markers()[state.marker]
		remaining := marker[state.matched:]
		for index, boundary := range boundaries {
			next := state
			if countCopies {
				var unused bool
				next, unused = state.consume(index)
				if !unused {
					continue
				}
			}
			text := prefixes[index]
			if marker[state.matched-1] == ' ' {
				text = strings.TrimLeft(text, " ")
			}
			if text == "" {
				continue
			}
			if strings.HasPrefix(text, remaining) {
				if !countCopies || (marker != sensitivePasswordWord && marker != sensitiveTokenWord) {
					return true
				}
				tail := text[len(remaining):]
				if logicalFieldAssignmentDelimiterRe.MatchString(tail) || boundary.assignmentDelimiter {
					return true
				}
				if logicalFieldAssignmentContinuationRe.MatchString(tail) &&
					(boundary.whole || boundary.assignmentContinuation) && logicalFieldAssignmentPossible(next, delimiters, countCopies) {
					return true
				}
				continue
			}
			if !boundary.whole || !strings.HasPrefix(remaining, text) {
				continue
			}
			next.matched += len(text)
			if _, exists := seen[next]; exists {
				continue
			}
			if len(seen) >= maxLogicalFieldSubsetCandidates {
				return true
			}
			seen[next] = struct{}{}
			states = append(states, next)
		}
	}
	return false
}

func logicalFieldAssignmentPossible(state logicalFieldSensitiveMarkerState, delimiters []int, countCopies bool) bool {
	for _, index := range delimiters {
		if !countCopies {
			return true
		}
		if _, unused := state.consume(index); unused {
			return true
		}
	}
	return false
}

func initialLogicalFieldMarkerStates(
	suffixes []string,
	delimiters []int,
	search logicalFieldMarkerSearch,
	seen map[logicalFieldSensitiveMarkerState]struct{},
) ([]logicalFieldSensitiveMarkerState, bool) {
	states := make([]logicalFieldSensitiveMarkerState, 0)
	countCopies := search == markerCopySearch
	for markerIndex, marker := range search.markers() {
		if len(marker) > len(logicalFieldSensitiveMarkerState{}.used) {
			return nil, true
		}
		var assignmentMarker *regexp.Regexp
		switch {
		case search != markerSimplePaths && marker == sensitivePasswordWord:
			assignmentMarker = logicalFieldPWDAssignmentRe
		case search != markerSimplePaths && marker == sensitiveTokenWord:
			assignmentMarker = logicalFieldTokenAssignmentRe
		}
		for index := range suffixes {
			initial := logicalFieldSensitiveMarkerState{marker: markerIndex}
			if countCopies {
				initial, _ = initial.consume(index)
			}
			text := suffixes[index]
			if strings.Contains(text, marker) {
				if assignmentMarker == nil {
					return nil, true
				}
				match := assignmentMarker.FindString(text)
				if match != "" && (strings.ContainsAny(match, ":=") || logicalFieldAssignmentPossible(initial, delimiters, countCopies)) {
					return nil, true
				}
			}
			if assignmentMarker != nil && len(delimiters) == 0 {
				continue
			}
			for matched := 1; matched < len(marker) && matched <= len(text); matched++ {
				if !strings.HasSuffix(text, marker[:matched]) {
					continue
				}
				state := initial
				state.matched = matched
				if _, exists := seen[state]; exists {
					continue
				}
				if len(seen) >= maxLogicalFieldSubsetCandidates {
					return nil, true
				}
				seen[state] = struct{}{}
				states = append(states, state)
			}
		}
	}
	return states, false
}

func foldLogicalFieldMarkerText(value string) string {
	value = strings.Map(func(r rune) rune {
		switch r {
		case '\t', '\n', '\f', '\r':
			return ' '
		}
		lowest := r
		for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
			if folded < lowest {
				lowest = folded
			}
		}
		return unicode.ToLower(lowest)
	}, value)
	return logicalFieldWhitespaceRunRe.ReplaceAllString(value, " ")
}

func logicalFieldsNeedExactSearch(boundaries logicalFieldBoundaries) bool {
	hasPath := false
	for _, boundary := range boundaries {
		if !boundary.whole {
			return true
		}
		hasPath = hasPath || strings.Contains(boundary.prefix, "/")
	}
	if !hasPath {
		return logicalFieldsHaveSensitiveMarker(boundaries, markerReachability)
	}
	for _, boundary := range boundaries {
		if !simplePathFieldRe.MatchString(boundary.prefix) {
			return true
		}
	}
	return logicalFieldsHaveSensitiveMarker(boundaries, markerSimplePaths)
}

func permutedLogicalFieldSubsetsSensitive(fields []logicalFieldBoundaries) bool {
	if len(fields) > maxLogicalFieldPermutationFields {
		return logicalFieldsMayReconstructSensitiveMarker(fields)
	}
	boundaries := slices.Concat(fields...)
	if len(boundaries) < 2 || !logicalFieldsNeedExactSearch(boundaries) {
		return false
	}
	previousEqualWhole := make([]int, len(boundaries))
	lastEqualWhole := make(map[logicalFieldBoundary]int, len(boundaries))
	for index, boundary := range boundaries {
		previousEqualWhole[index] = -1
		if !boundary.whole {
			continue
		}
		if previous, ok := lastEqualWhole[boundary]; ok {
			previousEqualWhole[index] = previous
		}
		lastEqualWhole[boundary] = index
	}
	candidates := make([]logicalFieldPermutationCandidate, 0, min(len(boundaries), maxLogicalFieldSubsetCandidates))
	seen := make(map[logicalFieldPermutationCandidate]struct{}, min(len(boundaries), maxLogicalFieldSubsetCandidates))
	for index, boundary := range boundaries {
		if previousEqualWhole[index] >= 0 {
			continue
		}
		if boundary.assignmentTruncated {
			return true
		}
		candidate := logicalFieldPermutationCandidate{suffix: boundary.suffix}
		candidate.used[index/64] = uint64(1) << uint(index%64)
		if _, exists := seen[candidate]; exists {
			continue
		}
		seen[candidate] = struct{}{}
		candidates = append(candidates, candidate)
	}
	for cursor := 0; cursor < len(candidates); cursor++ {
		candidate := candidates[cursor]
		for index, boundary := range boundaries {
			word := index / 64
			bit := uint64(1) << uint(index%64)
			if candidate.used[word]&bit != 0 {
				continue
			}
			if previous := previousEqualWhole[index]; previous >= 0 &&
				candidate.used[previous/64]&(uint64(1)<<uint(previous%64)) == 0 {
				continue
			}
			joined := candidate.suffix + boundary.prefix
			if executionevents.RedactExecutionEventText(joined) != joined {
				return true
			}
			next := candidate
			next.used[word] |= bit
			if boundary.whole {
				joined = compactLogicalFieldWhitespace(joined)
				next.suffix = logicalFieldSuffix(joined)
				if logicalFieldTruncatesAssignment(joined, next.suffix) {
					return true
				}
			} else {
				assignment := logicalFieldOpenAssignmentRe.FindStringSubmatchIndex(joined)
				if assignment != nil && (boundary.assignmentContinuation || assignment[2] >= 0) {
					return true
				}
				next.suffix = boundary.suffix
			}
			if _, exists := seen[next]; exists {
				continue
			}
			if len(seen) >= maxLogicalFieldSubsetCandidates {
				return logicalFieldsMayReconstructSensitiveMarker(fields)
			}
			seen[next] = struct{}{}
			candidates = append(candidates, next)
		}
	}
	return false
}

func logicalFieldSuffix(value string) string {
	runes := []rune(value)
	if len(runes) <= maxLogicalFieldBoundaryRunes {
		return value
	}
	return string(runes[len(runes)-maxLogicalFieldBoundaryRunes:])
}

func validateMappedUpdate(event harnessv2.Event, mapCtx MapContext) error {
	if err := mapCtx.validate(); err != nil {
		return err
	}
	if event.Protocol != harnessv2.ProtocolVersion {
		return fmt.Errorf("unsupported protocol %q", event.Protocol)
	}
	if event.Type != harnessv2.EventUpdate || event.Update == nil {
		return fmt.Errorf("harness v2 update event is required")
	}
	if err := event.Identity.Validate(); err != nil {
		return fmt.Errorf("invalid update identity: %w", err)
	}
	if err := event.Update.Validate(); err != nil {
		return fmt.Errorf("invalid update payload: %w", err)
	}
	return nil
}

type mapUpdateOptions struct {
	toolContentText                  *string
	toolContentTruncated             bool
	toolContentMultipleBlocksOmitted bool
	omitToolMetadata                 bool
	toolProjection                   *toolProjection
	planProjection                   *PlanProjection
	diagnosticProjection             *diagnosticProjection
	journalKind                      string
}

const (
	toolContentMultipleBlocksOmittedReason = "streamed_text_multiple_blocks_omitted"
	streamedTextTruncatedOrOmittedReason   = "streamed_text_truncated_or_omitted"
	assistantResponseOmittedSummary        = "Assistant response omitted"
	recoveredToolOutcomeUnknownSummary     = "Tool call outcome unknown"
)

//nolint:gocyclo // Each update kind maps in one explicit switch, easier to audit together.
func mapUpdate(event harnessv2.Event, mapCtx MapContext, options mapUpdateOptions) (*store.ExecutionEvent, error) {
	if err := validateMappedUpdate(event, mapCtx); err != nil {
		return nil, err
	}
	mapCtx = mapCtx.normalized()
	content := map[string]any{
		mappedHarnessV2ContentKey:  mappedUpdateIdentity(event),
		mappedUpdateKindContentKey: event.Update.Kind,
	}
	if options.journalKind != "" {
		content[mappedJournalKindContentKey] = options.journalKind
	}
	mapped := &store.ExecutionEvent{
		Namespace:   mapCtx.Namespace,
		StreamType:  store.ExecutionEventStreamTypeTask,
		StreamID:    mapCtx.StreamID,
		Severity:    executionevents.ExecutionEventSeverityInfo,
		TaskName:    mapCtx.TaskName,
		SessionName: mapCtx.SessionName,
		AgentName:   mapCtx.AgentName,
		CreatedAt:   event.Identity.Timestamp.UTC(),
	}

	switch event.Update.Kind {
	case harnessv2.UpdateAssistantMessageChunk:
		mapped.Type = executionevents.ExecutionEventTypeModelMessage
		mapped.Summary = "Assistant message streamed"
		content["contentOmitted"] = "streamed_text_pending_terminal_redaction"
	case harnessv2.UpdateAssistantThoughtChunk:
		mapped.Type = executionevents.ExecutionEventTypeModelMessage
		mapped.Summary = "Assistant reasoning streamed"
		content["contentOmitted"] = "reasoning_not_persisted"
	case harnessv2.UpdateToolCall, harnessv2.UpdateToolCallUpdate:
		tool := event.Update.ToolCall
		mapped.ToolCallID = safeMappedToolCallID(tool.ToolCallID)
		mapped.Type, mapped.Severity = toolCallEventType(tool.Status)
		if options.omitToolMetadata {
			metadataFree := *tool
			metadataFree.Title = ""
			metadataFree.Kind = ""
			mapped.Summary = toolCallSummary(metadataFree)
			content["metadataOmitted"] = "streamed_metadata_pending_completion_redaction"
		} else {
			var projection toolProjection
			if options.toolProjection != nil {
				projection = *options.toolProjection
			} else {
				projection, _ = projectToolUpdate(*tool, nil, false, options.toolContentText, options.toolContentTruncated)
			}
			redactedTool := *tool
			redactedTool.Title = projection.title
			redactedTool.Kind = projection.kind
			mapped.ToolName = strings.TrimSpace(projection.kind)
			mapped.ToolName, _, _ = executionevents.RedactAndTruncateExecutionEventText(mapped.ToolName, 128)
			mapped.Summary = toolCallSummary(redactedTool)
			if options.toolContentText != nil && strings.TrimSpace(projection.title) == "" {
				if summary := compactSummary(projection.contentText); summary != "" {
					mapped.Summary = summary
				}
			}
			content["title"] = projection.title
			content["toolKind"] = projection.kind
			if options.toolContentText != nil {
				mapped.ContentText = projection.contentText
			}
		}
		content["toolCallID"] = mapped.ToolCallID
		content["status"] = tool.Status
		content["contentBlockCount"] = len(tool.Content)
		if options.toolContentText == nil && len(tool.Content) > 0 {
			content["contentOmitted"] = "streamed_text_pending_completion_redaction"
		}
		if options.toolContentTruncated || tool.ContentOmitted {
			mapped.ContentText = ""
			mapped.Truncation = &executionevents.ExecutionEventTruncation{ContentTextTruncated: true}
			content["contentOmitted"] = streamedTextTruncatedOrOmittedReason
		} else if options.toolContentMultipleBlocksOmitted {
			content["contentOmitted"] = toolContentMultipleBlocksOmittedReason
		}
	case harnessv2.UpdatePlan:
		var projection PlanProjection
		if options.planProjection != nil {
			projection = *options.planProjection
		} else {
			projection = ProjectPlanUpdate(*event.Update.Plan)
		}
		mapped.Type = executionevents.ExecutionEventTypePlanUpdated
		mapped.Summary = projection.Summary
		mapped.ContentText = projection.EventDocument
		content["totalEntries"] = projection.Total
		content["pendingEntries"] = projection.Pending
		content["inProgressEntries"] = projection.InProgress
		content["completedEntries"] = projection.Completed
		content["progressPct"] = projection.ProgressPct
		content["goalComplete"] = projection.GoalComplete
		if projection.EventDocumentTruncated {
			mapped.Truncation = &executionevents.ExecutionEventTruncation{
				ContentTextTruncated:     true,
				ContentTextOriginalChars: projection.EventDocumentOriginalChars,
			}
		}
	case harnessv2.UpdateUsage:
		if event.Update.Usage.ProviderReported && options.journalKind != mappedTerminalUsageKind {
			return nil, fmt.Errorf("provider usage requires a terminal event")
		}
		mapUsageUpdate(event.Update.Usage, mapCtx, mapped, content)
	case harnessv2.UpdateDiagnostic:
		diagnostic := event.Update.Diagnostic
		var projection diagnosticProjection
		if options.diagnosticProjection != nil {
			projection = *options.diagnosticProjection
		} else {
			projection, _ = projectDiagnosticUpdate(*diagnostic, nil, false)
		}
		mapped.Type = executionevents.ExecutionEventTypeAgentRuntimeCommandStarted
		mapped.Severity = executionevents.ExecutionEventSeverityError
		if diagnostic.Retryable {
			mapped.Severity = executionevents.ExecutionEventSeverityWarning
		}
		mapped.Summary = compactSummary(projection.code + ": " + projection.message)
		mapped.ContentText = projection.message
		content["code"] = projection.code
		content["retryable"] = diagnostic.Retryable
	default:
		return nil, fmt.Errorf("unsupported harness v2 update kind %q", event.Update.Kind)
	}

	encoded, err := json.Marshal(content)
	if err != nil {
		return nil, fmt.Errorf("marshal mapped harness v2 update: %w", err)
	}
	mapped.Content = encoded
	if err := store.SanitizeExecutionEventPayloadFields(mapped); err != nil {
		return nil, fmt.Errorf("sanitize mapped harness v2 update: %w", err)
	}
	return mapped, nil
}

func mapUsageUpdate(
	usage *harnessv2.UsageUpdate,
	mapCtx MapContext,
	mapped *store.ExecutionEvent,
	content map[string]any,
) {
	mapped.Summary = usageSummary(usage)
	if hasTokenUsage(*usage) || usage.ContextWindowUsed == nil {
		mapped.Type = executionevents.ExecutionEventTypeModelUsageUpdated
		if !usage.MissingInputTokens {
			content["inputTokens"] = usage.InputTokens
		}
		if !usage.MissingOutputTokens {
			content["outputTokens"] = usage.OutputTokens
		}
		if usage.CachedInputTokens != nil {
			content["cachedInputTokens"] = *usage.CachedInputTokens
		}
		if usage.CacheWriteInputTokens != nil {
			content["cacheWriteInputTokens"] = *usage.CacheWriteInputTokens
		}
		content["usageScope"] = usage.Scope
		content["usageReported"] = usage.Reported
		content["usageComplete"] = usage.Complete
		if usage.ProviderReported {
			content["usageSource"] = store.UsageSourceProvider
		}
	} else {
		mapped.Type = executionevents.ExecutionEventTypeModelContextUpdated
	}
	if usage.ContextWindowUsed != nil {
		content["contextWindowUsed"] = *usage.ContextWindowUsed
		content["contextWindowSize"] = *usage.ContextWindowSize
	}
	if mapCtx.Provider != "" {
		content["provider"] = mapCtx.Provider
	}
	if mapCtx.Model != "" {
		content["model"] = mapCtx.Model
	}
}

func usageSummary(usage *harnessv2.UsageUpdate) string {
	if hasTokenUsage(*usage) || usage.ContextWindowUsed == nil {
		counts := make([]string, 0, 3)
		if !usage.MissingInputTokens {
			counts = append(counts, fmt.Sprintf("%d input", usage.InputTokens))
		}
		if !usage.MissingOutputTokens {
			counts = append(counts, fmt.Sprintf("%d output", usage.OutputTokens))
		}
		if usage.CachedInputTokens != nil {
			counts = append(counts, fmt.Sprintf("%d cached input", *usage.CachedInputTokens))
		}
		if len(counts) == 0 {
			return "Model usage updated"
		}
		return "Model usage updated: " + strings.Join(counts, ", ") + " tokens"
	}
	return fmt.Sprintf(
		"Model context updated: %d of %d tokens used",
		*usage.ContextWindowUsed, *usage.ContextWindowSize,
	)
}

func mapUsageUpdateWithHistory(
	event harnessv2.Event,
	mapCtx MapContext,
	journalKind string,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (*store.ExecutionEvent, []logicalFieldBoundaries, error) {
	if event.Update == nil || event.Update.Usage == nil {
		return nil, nil, fmt.Errorf("harness v2 usage update is required")
	}
	if err := event.Update.Usage.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid usage: %w", err)
	}
	mapCtx = mapCtx.normalized()
	provider, model, publishedFields := redactModelWithHistory(
		mapCtx.Provider, mapCtx.Model, history, historySaturated, nil,
	)
	mapCtx.Provider, mapCtx.Model = provider, model
	combined := make([]logicalFieldBoundaries, 0, len(history)+len(publishedFields))
	combined = append(combined, history...)
	combined = append(combined, publishedFields...)
	values, summaryFields := redactLogicalFieldsWithPublicCopies(
		combined, historySaturated, []logicalFieldCopyKind{logicalFieldSingleCopy}, usageSummary(event.Update.Usage),
	)
	publishedFields = append(publishedFields, summaryFields...)
	mapped, err := mapUpdate(event, mapCtx, mapUpdateOptions{journalKind: journalKind})
	if err != nil {
		return nil, nil, err
	}
	mapped.Summary = values[0]
	return mapped, publishedFields, nil
}

func hasTokenUsage(usage harnessv2.UsageUpdate) bool {
	return usage.Reported || usage.InputTokens > 0 || usage.OutputTokens > 0 ||
		(usage.CachedInputTokens != nil && *usage.CachedInputTokens > 0) ||
		(usage.CacheWriteInputTokens != nil && *usage.CacheWriteInputTokens > 0)
}

func hasUsageTelemetry(usage harnessv2.UsageUpdate) bool {
	return hasTokenUsage(usage) || usage.ContextWindowUsed != nil || usage.ContextWindowSize != nil
}

func mapToolUpdateWithHistory(
	event harnessv2.Event,
	mapCtx MapContext,
	contentText *string,
	contentTruncated bool,
	contentMultipleBlocksOmitted bool,
	journalKind string,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (*store.ExecutionEvent, []logicalFieldBoundaries, error) {
	if event.Update == nil || event.Update.ToolCall == nil {
		return nil, nil, fmt.Errorf("harness v2 tool update is required")
	}
	projection, publishedFields := projectToolUpdate(
		*event.Update.ToolCall, history, historySaturated, contentText, contentTruncated,
	)
	if historySaturated && isTerminalToolUpdate(event) && journalKind != mappedToolStreamClosureKind {
		for _, kind := range [...]string{"read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode", "other"} {
			if event.Update.ToolCall.Kind == kind {
				projection.kind = kind
				break
			}
		}
	}
	mapped, err := mapUpdate(event, mapCtx, mapUpdateOptions{
		toolContentText:                  contentText,
		toolContentTruncated:             contentTruncated,
		toolContentMultipleBlocksOmitted: contentMultipleBlocksOmitted,
		toolProjection:                   &projection,
		journalKind:                      journalKind,
	})
	return mapped, publishedFields, err
}

func mapRecoveredToolStreamClosure(
	identity MappedUpdateIdentity,
	started store.ExecutionEvent,
	at time.Time,
	mapCtx MapContext,
) (*store.ExecutionEvent, error) {
	if err := mapCtx.validate(); err != nil {
		return nil, err
	}
	mapCtx = mapCtx.normalized()
	if !identity.valid() {
		return nil, fmt.Errorf("valid harness v2 tool identity is required")
	}
	if started.Type != executionevents.ExecutionEventTypeToolCallStarted || strings.TrimSpace(started.ToolCallID) == "" {
		return nil, fmt.Errorf("persisted open tool lifecycle is required")
	}
	if at.IsZero() {
		return nil, fmt.Errorf("tool recovery timestamp is required")
	}
	content, err := json.Marshal(map[string]any{
		mappedHarnessV2ContentKey:      identity,
		mappedUpdateKindContentKey:     harnessv2.UpdateToolCallUpdate,
		mappedJournalKindContentKey:    mappedToolStreamClosureKind,
		"toolCallID":                   started.ToolCallID,
		"status":                       harnessv2.ToolCallStatusFailed,
		"outcome":                      harnessv2.EventOutcomeUnknown,
		mappedControllerSynthesizedKey: true,
		"contentOmitted":               streamedTextTruncatedOrOmittedReason,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal recovered harness v2 tool closure: %w", err)
	}
	mapped := &store.ExecutionEvent{
		Namespace:   mapCtx.Namespace,
		StreamType:  store.ExecutionEventStreamTypeTask,
		StreamID:    mapCtx.StreamID,
		Type:        executionevents.ExecutionEventTypeToolCallFailed,
		Severity:    executionevents.ExecutionEventSeverityError,
		TaskName:    mapCtx.TaskName,
		SessionName: started.SessionName,
		AgentName:   started.AgentName,
		ToolName:    started.ToolName,
		ToolCallID:  started.ToolCallID,
		Summary:     recoveredToolOutcomeUnknownSummary,
		Content:     content,
		Truncation:  &executionevents.ExecutionEventTruncation{ContentTextTruncated: true},
		CreatedAt:   at.UTC(),
	}
	if err := store.SanitizeExecutionEventPayloadFields(mapped); err != nil {
		return nil, fmt.Errorf("sanitize recovered harness v2 tool closure: %w", err)
	}
	return mapped, nil
}

func mapToolUpdateWithoutMetadata(event harnessv2.Event, mapCtx MapContext) (*store.ExecutionEvent, error) {
	return mapUpdate(event, mapCtx, mapUpdateOptions{omitToolMetadata: true})
}

func terminalUsage(event harnessv2.Event) (*harnessv2.UsageUpdate, error) {
	switch {
	case event.Type == harnessv2.EventCompleted && event.Completed != nil:
		return &event.Completed.Result.Usage, nil
	case event.Type == harnessv2.EventFailed && event.Failed != nil:
		return event.Failed.Usage, event.Failed.Validate()
	case event.Type == harnessv2.EventCancelled && event.Cancelled != nil:
		return event.Cancelled.Usage, event.Cancelled.Validate()
	case event.Type == harnessv2.EventOutcomeUnknown && event.OutcomeUnknown != nil:
		return nil, nil
	default:
		return nil, fmt.Errorf("terminal harness v2 event is required")
	}
}

func mapTerminalUsageWithHistory(
	event harnessv2.Event,
	mapCtx MapContext,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (*store.ExecutionEvent, []logicalFieldBoundaries, error) {
	usage, err := terminalUsage(event)
	if err != nil {
		return nil, nil, err
	}
	if usage == nil || !hasUsageTelemetry(*usage) {
		return nil, nil, fmt.Errorf("terminal harness v2 usage is required")
	}
	if err := usage.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid terminal usage: %w", err)
	}
	if event.Completed != nil && event.Completed.Result.Model != "" {
		mapCtx.Model = event.Completed.Result.Model
	}
	update := harnessv2.Event{
		Protocol: event.Protocol, Type: harnessv2.EventUpdate, Identity: event.Identity,
		Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateUsage, Usage: usage},
	}
	return mapUsageUpdateWithHistory(update, mapCtx, mappedTerminalUsageKind, history, historySaturated)
}

func MapPromptLifecycle(event harnessv2.Event, mapCtx MapContext) (*store.ExecutionEvent, error) {
	mapped, _, err := mapPromptLifecycleWithHistory(event, mapCtx, nil, false)
	return mapped, err
}

func mapPromptLifecycleWithHistory(
	event harnessv2.Event,
	mapCtx MapContext,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (*store.ExecutionEvent, []logicalFieldBoundaries, error) {
	if err := mapCtx.validate(); err != nil {
		return nil, nil, err
	}
	mapCtx = mapCtx.normalized()
	if event.Protocol != harnessv2.ProtocolVersion {
		return nil, nil, fmt.Errorf("unsupported protocol %q", event.Protocol)
	}
	if err := event.Identity.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid lifecycle identity: %w", err)
	}
	content := map[string]any{
		mappedHarnessV2ContentKey:      mappedUpdateIdentity(event),
		mappedModelRequestIDContentKey: string(event.Identity.PromptID),
	}
	mapped := &store.ExecutionEvent{
		Namespace:   mapCtx.Namespace,
		StreamType:  store.ExecutionEventStreamTypeTask,
		StreamID:    mapCtx.StreamID,
		Severity:    executionevents.ExecutionEventSeverityInfo,
		TaskName:    mapCtx.TaskName,
		SessionName: mapCtx.SessionName,
		AgentName:   mapCtx.AgentName,
		CreatedAt:   event.Identity.Timestamp.UTC(),
	}
	model := mapCtx.Model
	var publishedFields []logicalFieldBoundaries
	switch event.Type {
	case harnessv2.EventAccepted:
		if event.Accepted == nil {
			return nil, nil, fmt.Errorf("accepted harness v2 event is required")
		}
		if err := event.Accepted.Validate(); err != nil {
			return nil, nil, fmt.Errorf("invalid accepted payload: %w", err)
		}
		content[mappedJournalKindContentKey] = mappedPromptAcceptedKind
		content["acceptedAt"] = event.Accepted.AcceptedAt.UTC()
		content["acpVersion"] = event.Accepted.ACPVersion
		mapped.Type = executionevents.ExecutionEventTypeModelRequestStarted
		mapped.Summary = "Model request started"
	case harnessv2.EventCompleted:
		if event.Completed == nil {
			return nil, nil, fmt.Errorf("completed harness v2 event is required")
		}
		if err := event.Completed.Validate(); err != nil {
			return nil, nil, fmt.Errorf("invalid completed payload: %w", err)
		}
		if event.Completed.Result.Model != "" {
			model = event.Completed.Result.Model
		}
		content[mappedJournalKindContentKey] = mappedPromptTerminalKind
		content["terminalEvent"] = event.Type
		content["stopReason"] = event.Completed.StopReason
		mapped.Type = executionevents.ExecutionEventTypeModelRequestCompleted
		mapped.Summary = "Model request completed"
	case harnessv2.EventCancelled:
		if event.Cancelled == nil {
			return nil, nil, fmt.Errorf("cancelled harness v2 event is required")
		}
		if err := event.Cancelled.Validate(); err != nil {
			return nil, nil, fmt.Errorf("invalid cancelled payload: %w", err)
		}
		fields, published := redactLogicalFieldsWithHistory(
			history, historySaturated, event.Cancelled.Reason,
		)
		publishedFields = published
		content[mappedJournalKindContentKey] = mappedPromptTerminalKind
		content["terminalEvent"] = event.Type
		content["stopReason"] = event.Cancelled.StopReason
		content["reason"] = fields[0]
		mapped.Type = executionevents.ExecutionEventTypeModelRequestFailed
		mapped.Severity = executionevents.ExecutionEventSeverityWarning
		mapped.Summary = "Model request cancelled"
	case harnessv2.EventFailed:
		if event.Failed == nil {
			return nil, nil, fmt.Errorf("failed harness v2 event is required")
		}
		if err := event.Failed.Validate(); err != nil {
			return nil, nil, fmt.Errorf("invalid failed payload: %w", err)
		}
		fields, published := redactDiagnosticFields(
			event.Failed.Code, event.Failed.Message, logicalFieldSingleCopy, history, historySaturated,
		)
		publishedFields = published
		content[mappedJournalKindContentKey] = mappedPromptTerminalKind
		content["terminalEvent"] = event.Type
		content["stopReason"] = event.Failed.StopReason
		content["code"] = fields[0]
		content["message"] = fields[1]
		mapped.Type = executionevents.ExecutionEventTypeModelRequestFailed
		mapped.Severity = executionevents.ExecutionEventSeverityError
		mapped.Summary = compactSummary(fields[0] + ": " + fields[1])
	case harnessv2.EventOutcomeUnknown:
		if event.OutcomeUnknown == nil {
			return nil, nil, fmt.Errorf("outcome_unknown harness v2 event is required")
		}
		if err := event.OutcomeUnknown.Validate(); err != nil {
			return nil, nil, fmt.Errorf("invalid outcome_unknown payload: %w", err)
		}
		fields, published := redactDiagnosticFields(
			event.OutcomeUnknown.Code, event.OutcomeUnknown.Message, logicalFieldSingleCopy, history, historySaturated,
		)
		publishedFields = published
		content[mappedJournalKindContentKey] = mappedPromptTerminalKind
		content["terminalEvent"] = event.Type
		content["stopReason"] = event.Type
		content["code"] = fields[0]
		content["message"] = fields[1]
		content["forcedTermination"] = event.OutcomeUnknown.ForcedTermination
		mapped.Type = executionevents.ExecutionEventTypeModelRequestFailed
		mapped.Severity = executionevents.ExecutionEventSeverityError
		mapped.Summary = compactSummary(fields[0] + ": " + fields[1])
	case harnessv2.EventUpdate, harnessv2.EventPermissionRequested:
		fallthrough
	default:
		return nil, nil, fmt.Errorf("accepted or terminal harness v2 event is required")
	}
	mapCtx.Provider, model, publishedFields = redactModelWithHistory(mapCtx.Provider, model, history, historySaturated, publishedFields)
	if mapCtx.Provider != "" {
		content["provider"] = mapCtx.Provider
	}
	if model != "" {
		content["model"] = model
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal mapped harness v2 lifecycle: %w", err)
	}
	mapped.Content = encoded
	if err := store.SanitizeExecutionEventPayloadFields(mapped); err != nil {
		return nil, nil, fmt.Errorf("sanitize mapped harness v2 lifecycle: %w", err)
	}
	return mapped, publishedFields, nil
}

func mapPromptStreamFailure(
	identity MappedUpdateIdentity,
	at time.Time,
	mapCtx MapContext,
	diagnostic string,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (*store.ExecutionEvent, []logicalFieldBoundaries, error) {
	if err := mapCtx.validate(); err != nil {
		return nil, nil, err
	}
	mapCtx = mapCtx.normalized()
	if !identity.valid() {
		return nil, nil, fmt.Errorf("valid harness v2 prompt identity is required")
	}
	if at.IsZero() {
		return nil, nil, fmt.Errorf("prompt stream failure timestamp is required")
	}
	fields, publishedFields := redactDiagnosticFields(
		mappedPromptStreamFailureCode, diagnostic, logicalFieldSingleCopy, history, historySaturated,
	)
	content := map[string]any{
		mappedHarnessV2ContentKey:      identity,
		mappedModelRequestIDContentKey: string(identity.PromptID),
		mappedJournalKindContentKey:    mappedPromptTerminalKind,
		"terminalEvent":                harnessv2.EventOutcomeUnknown,
		mappedControllerSynthesizedKey: true,
		"code":                         fields[0],
		"message":                      fields[1],
	}
	provider, model, publishedFields := redactModelWithHistory(mapCtx.Provider, mapCtx.Model, history, historySaturated, publishedFields)
	if provider != "" {
		content["provider"] = provider
	}
	if model != "" {
		content["model"] = model
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal mapped harness v2 prompt stream failure: %w", err)
	}
	mapped := &store.ExecutionEvent{
		Namespace:   mapCtx.Namespace,
		StreamType:  store.ExecutionEventStreamTypeTask,
		StreamID:    mapCtx.StreamID,
		Type:        executionevents.ExecutionEventTypeModelRequestFailed,
		Severity:    executionevents.ExecutionEventSeverityError,
		TaskName:    mapCtx.TaskName,
		SessionName: mapCtx.SessionName,
		AgentName:   mapCtx.AgentName,
		Summary:     compactSummary(fields[0] + ": " + fields[1]),
		Content:     encoded,
		CreatedAt:   at.UTC(),
	}
	if err := store.SanitizeExecutionEventPayloadFields(mapped); err != nil {
		return nil, nil, fmt.Errorf("sanitize mapped harness v2 prompt stream failure: %w", err)
	}
	return mapped, publishedFields, nil
}

func mapPromptSettlement(
	identity MappedUpdateIdentity,
	settlement harnessv2.PromptSettlement,
	cancellationReason harnessv2.CancelReason,
	mapCtx MapContext,
	history []logicalFieldBoundaries,
	historySaturated bool,
) (*store.ExecutionEvent, []logicalFieldBoundaries, error) {
	if err := mapCtx.validate(); err != nil {
		return nil, nil, err
	}
	mapCtx = mapCtx.normalized()
	if !identity.valid() {
		return nil, nil, fmt.Errorf("valid harness v2 prompt identity is required")
	}
	if err := settlement.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid prompt settlement: %w", err)
	}
	if cancellationReason != "" && !validPromptCancellationReason(cancellationReason) {
		return nil, nil, fmt.Errorf("invalid prompt cancellation reason %q", cancellationReason)
	}
	content := map[string]any{
		mappedHarnessV2ContentKey:      identity,
		mappedModelRequestIDContentKey: string(identity.PromptID),
		mappedJournalKindContentKey:    mappedPromptTerminalKind,
		"terminalEvent":                settlement.TerminalEvent,
		"outcome":                      settlement.Outcome,
		"stopReason":                   settlement.StopReason,
		"settledAt":                    settlement.SettledAt.UTC(),
		mappedControllerSynthesizedKey: true,
		"settlementProven":             true,
	}
	if cancellationReason != "" {
		content["cancellationReason"] = cancellationReason
	}
	mapped := &store.ExecutionEvent{
		Namespace:   mapCtx.Namespace,
		StreamType:  store.ExecutionEventStreamTypeTask,
		StreamID:    mapCtx.StreamID,
		Severity:    executionevents.ExecutionEventSeverityInfo,
		TaskName:    mapCtx.TaskName,
		SessionName: mapCtx.SessionName,
		AgentName:   mapCtx.AgentName,
		CreatedAt:   settlement.SettledAt.UTC(),
	}
	switch settlement.TerminalEvent {
	case harnessv2.EventCompleted:
		mapped.Type = executionevents.ExecutionEventTypeModelRequestCompleted
		mapped.Summary = "Model request completed"
	case harnessv2.EventCancelled:
		content["reason"] = "prompt cancellation settled"
		mapped.Type = executionevents.ExecutionEventTypeModelRequestFailed
		mapped.Severity = executionevents.ExecutionEventSeverityWarning
		mapped.Summary = "Model request cancelled"
	case harnessv2.EventFailed:
		content["code"] = mappedPromptSettlementFailureCode
		content["message"] = "runtime reported prompt failure during cancellation"
		mapped.Type = executionevents.ExecutionEventTypeModelRequestFailed
		mapped.Severity = executionevents.ExecutionEventSeverityError
		mapped.Summary = "Model request failed during cancellation"
	case harnessv2.EventOutcomeUnknown:
		content["code"] = mappedPromptSettlementUnknownCode
		content["message"] = "runtime reported an unknown prompt outcome during cancellation"
		mapped.Type = executionevents.ExecutionEventTypeModelRequestFailed
		mapped.Severity = executionevents.ExecutionEventSeverityError
		mapped.Summary = "Model request outcome unknown"
	case harnessv2.EventAccepted, harnessv2.EventUpdate, harnessv2.EventPermissionRequested:
		fallthrough
	default:
		return nil, nil, fmt.Errorf("unsupported prompt settlement terminal event %q", settlement.TerminalEvent)
	}
	provider, model, publishedFields := redactModelWithHistory(mapCtx.Provider, mapCtx.Model, history, historySaturated, nil)
	if provider != "" {
		content["provider"] = provider
	}
	if model != "" {
		content["model"] = model
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal mapped harness v2 prompt settlement: %w", err)
	}
	mapped.Content = encoded
	if err := store.SanitizeExecutionEventPayloadFields(mapped); err != nil {
		return nil, nil, fmt.Errorf("sanitize mapped harness v2 prompt settlement: %w", err)
	}
	return mapped, publishedFields, nil
}

func validPromptCancellationReason(reason harnessv2.CancelReason) bool {
	switch reason {
	case harnessv2.CancelReasonUserRequested, harnessv2.CancelReasonTaskTimeout,
		harnessv2.CancelReasonLeaseExpired, harnessv2.CancelReasonStreamDisconnected,
		harnessv2.CancelReasonControllerShutdown:
		return true
	default:
		return false
	}
}

func MapAssistantTranscript(
	event harnessv2.Event,
	mapCtx MapContext,
	transcript string,
	contentOmitted bool,
) (*store.ExecutionEvent, error) {
	if err := mapCtx.validate(); err != nil {
		return nil, err
	}
	mapCtx = mapCtx.normalized()
	if event.Protocol != harnessv2.ProtocolVersion {
		return nil, fmt.Errorf("unsupported protocol %q", event.Protocol)
	}
	if !event.Type.IsTerminal() &&
		(event.Type != harnessv2.EventUpdate || event.Update == nil || event.Update.AssistantMessage == nil) {
		return nil, fmt.Errorf("terminal or assistant-update harness v2 event is required")
	}
	if err := event.Identity.Validate(); err != nil {
		return nil, fmt.Errorf("invalid terminal identity: %w", err)
	}
	if transcript == "" && !contentOmitted {
		return nil, fmt.Errorf("assistant transcript is required")
	}
	if contentOmitted {
		transcript = ""
	}

	contentBody := map[string]any{
		mappedHarnessV2ContentKey:  mappedUpdateIdentity(event),
		mappedUpdateKindContentKey: mappedAssistantTranscriptKind,
	}
	if contentOmitted {
		contentBody["contentOmitted"] = streamedTextTruncatedOrOmittedReason
	}
	content, err := json.Marshal(contentBody)
	if err != nil {
		return nil, fmt.Errorf("marshal mapped harness v2 assistant transcript: %w", err)
	}
	mapped := &store.ExecutionEvent{
		Namespace:   mapCtx.Namespace,
		StreamType:  store.ExecutionEventStreamTypeTask,
		StreamID:    mapCtx.StreamID,
		Type:        executionevents.ExecutionEventTypeModelMessage,
		Severity:    executionevents.ExecutionEventSeverityInfo,
		TaskName:    mapCtx.TaskName,
		SessionName: mapCtx.SessionName,
		AgentName:   mapCtx.AgentName,
		Summary:     compactSummary(transcript),
		Content:     content,
		ContentText: transcript,
		CreatedAt:   event.Identity.Timestamp.UTC(),
	}
	if contentOmitted {
		mapped.Summary = assistantResponseOmittedSummary
		mapped.Truncation = &executionevents.ExecutionEventTruncation{ContentTextTruncated: true}
	}
	if err := store.SanitizeExecutionEventPayloadFields(mapped); err != nil {
		return nil, fmt.Errorf("sanitize mapped harness v2 assistant transcript: %w", err)
	}
	return mapped, nil
}

func safeMappedToolCallID(value string) string {
	value = strings.TrimSpace(value)
	digest := sha256.Sum256([]byte(mappedToolCallIDDomain + value))
	return mappedToolCallIDPrefix + hex.EncodeToString(digest[:])
}

func toolCallEventType(status harnessv2.ToolCallStatus) (string, string) {
	switch status {
	case harnessv2.ToolCallStatusCompleted:
		return executionevents.ExecutionEventTypeToolCallCompleted, executionevents.ExecutionEventSeverityInfo
	case harnessv2.ToolCallStatusFailed:
		return executionevents.ExecutionEventTypeToolCallFailed, executionevents.ExecutionEventSeverityError
	case harnessv2.ToolCallStatusPending, harnessv2.ToolCallStatusInProgress:
	}
	return executionevents.ExecutionEventTypeToolCallStarted, executionevents.ExecutionEventSeverityInfo
}

func toolCallSummary(tool harnessv2.ToolCallUpdate) string {
	if title := compactSummary(tool.Title); title != "" {
		return title
	}
	return fmt.Sprintf("Tool call %s", strings.ReplaceAll(string(tool.Status), "_", " "))
}

func compactSummary(value string) string {
	value = compactWhitespace(value)
	value, _, _ = executionevents.RedactAndTruncateExecutionEventText(value, executionevents.MaxExecutionEventSummaryChars)
	return value
}

func compactWhitespace(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

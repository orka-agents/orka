package security

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/store"
)

const (
	threatModelOperationalNotesHeading = "## Operational notes"
	threatModelOperationalNotesMarker  = "<!-- orka:security-operational-notes -->"

	MaxThreatModelOperationalNotes = 16
	maxOperationalNoteTextBytes    = 320
	maxOperationalNotePathBytes    = 256
	maxOperationalNotesSectionSize = 32 << 10
)

type OperationalNote struct {
	Kind      string `json:"kind"`
	Category  string `json:"category,omitempty"`
	FilePath  string `json:"file_path,omitempty"`
	Summary   string `json:"summary"`
	FindingID string `json:"finding_id,omitempty"`
	TargetKey string `json:"target_key,omitempty"`
}

func CanonicalizeOperationalNotes(notes []OperationalNote) []OperationalNote {
	clean := SanitizeOperationalNotes(notes)
	slices.SortStableFunc(clean, func(a, b OperationalNote) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.FindingID, b.FindingID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.FilePath, b.FilePath); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Category, b.Category); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Summary, b.Summary); c != 0 {
			return c
		}
		return cmp.Compare(a.TargetKey, b.TargetKey)
	})
	return clean
}

func RenderThreatModelOperationalNotes(content string, notes []OperationalNote) string {
	content = stripThreatModelOperationalNotes(content)
	notes = CanonicalizeOperationalNotes(notes)
	if len(notes) == 0 {
		return content
	}
	var data []byte
	for len(notes) > 0 {
		encoded, err := json.MarshalIndent(notes, "", "  ")
		if err != nil {
			return content
		}
		if len(encoded) <= maxOperationalNotesSectionSize {
			data = encoded
			break
		}
		notes = notes[:len(notes)-1]
	}
	if len(data) == 0 {
		return content
	}
	var out strings.Builder
	out.WriteString(strings.TrimRight(content, "\n"))
	out.WriteString("\n\n")
	out.WriteString(threatModelOperationalNotesHeading)
	out.WriteString("\n\nBounded operational notes distilled from prior scan outcomes (dismissed patterns, confirmed controls, and accepted fixes).\n\n")
	out.WriteString(threatModelOperationalNotesMarker)
	out.WriteString("\n```json\n")
	out.Write(data)
	out.WriteString("\n```\n")
	return out.String()
}

func ThreatModelOperationalNotes(content string) []OperationalNote {
	block, _, _, ok := threatModelOperationalNotesBlock(content)
	if !ok {
		return nil
	}
	var notes []OperationalNote
	if err := json.Unmarshal([]byte(block), &notes); err != nil {
		return nil
	}
	return SanitizeOperationalNotes(notes)
}

func FilterOperationalNotesByTarget(notes []OperationalNote, targetKey string) []OperationalNote {
	targetKey = strings.TrimSpace(targetKey)
	if targetKey == "" {
		return SanitizeOperationalNotes(notes)
	}
	filtered := make([]OperationalNote, 0, len(notes))
	for _, note := range notes {
		if note.TargetKey != "" && note.TargetKey != targetKey {
			continue
		}
		filtered = append(filtered, note)
	}
	return SanitizeOperationalNotes(filtered)
}

func SanitizeOperationalNotes(notes []OperationalNote) []OperationalNote {
	out := make([]OperationalNote, 0, min(len(notes), MaxThreatModelOperationalNotes))
	seen := map[string]struct{}{}
	for _, note := range notes {
		kind := strings.ToLower(strings.TrimSpace(note.Kind))
		switch kind {
		case "dismissed_pattern", "validated_finding", "fixed_pattern", "invariant":
		default:
			continue
		}
		summary := truncateUTF8(singleLine(redact.SensitiveText(stripUnsafeTextRunes(note.Summary))), maxOperationalNoteTextBytes)
		if summary == "" || LooksLikeSecret(note.Summary) || LooksLikeSecret(summary) {
			continue
		}
		category := truncateUTF8(singleLine(redact.SensitiveText(stripUnsafeTextRunes(note.Category))), 80)
		if LooksLikeSecret(note.Category) || LooksLikeSecret(category) {
			continue
		}
		filePath := strings.TrimSuffix(strings.TrimSpace(stripUnsafeTextRunes(note.FilePath)), "/")
		if filePath != "" && (len(filePath) > maxOperationalNotePathBytes ||
			!SafeRepoPath(filePath) ||
			LooksLikeSecret(filePath) ||
			redact.SensitiveText(filePath) != filePath) {
			filePath = ""
		}
		findingID := truncateUTF8(singleLine(redact.SensitiveText(stripUnsafeTextRunes(note.FindingID))), 80)
		if LooksLikeSecret(note.FindingID) || LooksLikeSecret(findingID) {
			findingID = ""
		}
		targetKey := truncateUTF8(singleLine(redact.SensitiveText(stripUnsafeTextRunes(note.TargetKey))), 256)
		if LooksLikeSecret(note.TargetKey) || LooksLikeSecret(targetKey) {
			targetKey = ""
		}
		key := kind + "|" + strings.ToLower(filePath) + "|" + strings.ToLower(summary)
		if findingID != "" {
			key = "finding:" + strings.ToLower(findingID)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, OperationalNote{
			Kind:      kind,
			Category:  category,
			FilePath:  filePath,
			Summary:   summary,
			FindingID: findingID,
			TargetKey: targetKey,
		})
		if len(out) == MaxThreatModelOperationalNotes {
			break
		}
	}
	return out
}

func MergeOperationalNotes(existing, added []OperationalNote) []OperationalNote {
	combined := make([]OperationalNote, 0, len(added)+len(existing))
	combined = append(combined, added...)
	combined = append(combined, existing...)
	return SanitizeOperationalNotes(combined)
}

func BuildOperationalNotesFromFindings(findings []store.Finding, targetKey ...string) []OperationalNote {
	key := ""
	if len(targetKey) > 0 {
		key = strings.TrimSpace(targetKey[0])
	}
	notes := make([]OperationalNote, 0, min(len(findings), MaxThreatModelOperationalNotes))
	for i := range findings {
		f := &findings[i]
		kind := operationalNoteKindForFinding(f)
		if kind == "" {
			continue
		}
		if LooksLikeSecret(f.Title) || LooksLikeSecret(f.Category) || LooksLikeSecret(f.FilePath) ||
			LooksLikeSecret(f.RootCause) || LooksLikeSecret(f.Remediation) || LooksLikeSecret(f.ID) {
			continue
		}
		cleanTitle := redact.SensitiveText(stripUnsafeTextRunes(f.Title))
		cleanRoot := redact.SensitiveText(stripUnsafeTextRunes(f.RootCause))
		cleanRem := redact.SensitiveText(stripUnsafeTextRunes(f.Remediation))
		title := truncateUTF8(singleLine(cleanTitle), 140)
		if title == "" {
			continue
		}
		summary := title
		if root := truncateUTF8(singleLine(cleanRoot), 140); root != "" {
			summary = fmt.Sprintf("%s: %s", title, root)
		} else if rem := truncateUTF8(singleLine(cleanRem), 140); rem != "" {
			summary = fmt.Sprintf("%s (%s)", title, rem)
		}
		notes = append(notes, OperationalNote{
			Kind:      kind,
			Category:  f.Category,
			FilePath:  f.FilePath,
			Summary:   summary,
			FindingID: f.ID,
			TargetKey: key,
		})
	}
	return SanitizeOperationalNotes(notes)
}

func operationalNoteKindForFinding(f *store.Finding) string {
	state := strings.ToLower(strings.TrimSpace(f.State))
	if isSuppressedFindingState(state) {
		return "dismissed_pattern"
	}
	switch state {
	case "fixed", "resolved":
		return "fixed_pattern"
	default:
		if strings.EqualFold(strings.TrimSpace(f.ValidationStatus), validationStatusValidated) {
			return "validated_finding"
		}
		return ""
	}
}

func FormatOperationalNotesForPrompt(notes []OperationalNote) string {
	clean := SanitizeOperationalNotes(notes)
	if len(clean) == 0 {
		return ""
	}
	var out strings.Builder
	for _, note := range clean {
		out.WriteString("- [")
		out.WriteString(note.Kind)
		if note.Category != "" {
			out.WriteString(" / ")
			out.WriteString(note.Category)
		}
		out.WriteString("]")
		if note.FilePath != "" {
			out.WriteString(" ")
			out.WriteString(note.FilePath)
			out.WriteString(":")
		}
		out.WriteString(" ")
		out.WriteString(note.Summary)
		out.WriteString("\n")
	}
	return strings.TrimSpace(out.String())
}

func stripThreatModelOperationalNotes(content string) string {
	for {
		_, start, end, ok := threatModelOperationalNotesBlock(content)
		if !ok {
			return content
		}
		content = strings.TrimRight(content[:start], "\n") + "\n" + strings.TrimLeft(content[end:], "\n")
	}
}

func threatModelOperationalNotesBlock(content string) (block string, start, end int, ok bool) {
	searchEnd := len(content)
	for searchEnd > 0 {
		marker := strings.LastIndex(content[:searchEnd], threatModelOperationalNotesMarker)
		if marker < 0 {
			return "", 0, 0, false
		}
		start = marker
		if heading := strings.LastIndex(content[:marker], threatModelOperationalNotesHeading); heading >= 0 &&
			(heading == 0 || content[heading-1] == '\n') &&
			!strings.Contains(content[heading+len(threatModelOperationalNotesHeading):marker], "\n#") {
			start = heading
		}
		rest := content[marker+len(threatModelOperationalNotesMarker):]
		open := strings.Index(rest, "```json")
		if open >= 0 && strings.TrimSpace(rest[:open]) == "" {
			body := rest[open+len("```json"):]
			if closeIndex := strings.Index(body, "\n```"); closeIndex >= 0 {
				block = body[:closeIndex]
				end = marker + len(threatModelOperationalNotesMarker) + open + len("```json") + closeIndex + len("\n```")
				return block, start, end, true
			}
		}
		searchEnd = marker
	}
	return "", 0, 0, false
}

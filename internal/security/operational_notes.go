package security

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/orka-agents/orka/internal/store"
)

const (
	threatModelOperationalNotesHeading = "## Operational notes"
	threatModelOperationalNotesMarker  = "<!-- orka:security-operational-notes -->"

	MaxThreatModelOperationalNotes = 16
	maxOperationalNoteTextBytes    = 320
	maxOperationalNotesSectionSize = 32 << 10
)

type OperationalNote struct {
	Kind      string `json:"kind"`
	Category  string `json:"category,omitempty"`
	FilePath  string `json:"file_path,omitempty"`
	Summary   string `json:"summary"`
	FindingID string `json:"finding_id,omitempty"`
}

func RenderThreatModelOperationalNotes(content string, notes []OperationalNote) string {
	content = stripThreatModelOperationalNotes(content)
	notes = SanitizeOperationalNotes(notes)
	if len(notes) == 0 {
		return content
	}
	data, err := json.MarshalIndent(notes, "", "  ")
	if err != nil || len(data) > maxOperationalNotesSectionSize {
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
		summary := truncateUTF8(singleLine(note.Summary), maxOperationalNoteTextBytes)
		if summary == "" || LooksLikeSecret(note.Summary) || LooksLikeSecret(summary) {
			continue
		}
		category := truncateUTF8(singleLine(note.Category), 80)
		if LooksLikeSecret(note.Category) || LooksLikeSecret(category) {
			continue
		}
		filePath := strings.TrimSuffix(strings.TrimSpace(note.FilePath), "/")
		if filePath != "" && (!SafeRepoPath(filePath) || LooksLikeSecret(filePath)) {
			filePath = ""
		}
		findingID := truncateUTF8(singleLine(note.FindingID), 80)
		key := kind + "|" + strings.ToLower(filePath) + "|" + strings.ToLower(summary)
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

func BuildOperationalNotesFromFindings(findings []store.Finding) []OperationalNote {
	notes := make([]OperationalNote, 0, min(len(findings), MaxThreatModelOperationalNotes))
	for i := range findings {
		f := &findings[i]
		kind := ""
		switch strings.ToLower(strings.TrimSpace(f.State)) {
		case "false_positive", "dismissed", "wont_fix", "suppressed":
			kind = "dismissed_pattern"
		case "fixed":
			kind = "fixed_pattern"
		default:
			if strings.EqualFold(strings.TrimSpace(f.ValidationStatus), validationStatusValidated) {
				kind = "validated_finding"
			}
		}
		if kind == "" {
			continue
		}
		title := truncateUTF8(singleLine(f.Title), 140)
		if title == "" {
			continue
		}
		summary := title
		if root := truncateUTF8(singleLine(f.RootCause), 140); root != "" {
			summary = fmt.Sprintf("%s: %s", title, root)
		} else if rem := truncateUTF8(singleLine(f.Remediation), 140); rem != "" {
			summary = fmt.Sprintf("%s (%s)", title, rem)
		}
		notes = append(notes, OperationalNote{
			Kind:      kind,
			Category:  f.Category,
			FilePath:  f.FilePath,
			Summary:   summary,
			FindingID: f.ID,
		})
	}
	return SanitizeOperationalNotes(notes)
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
	_, start, end, ok := threatModelOperationalNotesBlock(content)
	if !ok {
		return content
	}
	return strings.TrimRight(content[:start], "\n") + "\n" + strings.TrimLeft(content[end:], "\n")
}

func threatModelOperationalNotesBlock(content string) (block string, start, end int, ok bool) {
	marker := strings.LastIndex(content, threatModelOperationalNotesMarker)
	if marker < 0 {
		return "", 0, 0, false
	}
	start = marker
	if heading := strings.LastIndex(content[:marker], threatModelOperationalNotesHeading); heading >= 0 &&
		!strings.Contains(content[heading+len(threatModelOperationalNotesHeading):marker], "\n#") {
		start = heading
	}
	rest := content[marker+len(threatModelOperationalNotesMarker):]
	open := strings.Index(rest, "```json")
	if open < 0 || strings.TrimSpace(rest[:open]) != "" {
		return "", 0, 0, false
	}
	body := rest[open+len("```json"):]
	closeIndex := strings.Index(body, "\n```")
	if closeIndex < 0 {
		return "", 0, 0, false
	}
	block = body[:closeIndex]
	end = marker + len(threatModelOperationalNotesMarker) + open + len("```json") + closeIndex + len("\n```")
	return block, start, end, true
}

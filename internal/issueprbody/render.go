package issueprbody

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/orka-agents/orka/internal/security"
)

type Description struct {
	Summary    string
	Details    Details
	Validation []Validation
}

type Details struct {
	Changes         string `json:"changes,omitempty"`
	Why             string `json:"why,omitempty"`
	Impact          string `json:"impact,omitempty"`
	Rollback        string `json:"rollback,omitempty"`
	BreakingChanges string `json:"breakingChanges,omitempty"`
	Migration       string `json:"migration,omitempty"`
}

type Validation struct {
	Command string `json:"command"`
	Result  string `json:"result"`
}

func ParseDescription(payload string) Description {
	var fields struct {
		Summary    string            `json:"summary"`
		Details    json.RawMessage   `json:"prDetails"`
		Validation []json.RawMessage `json:"validation"`
	}
	_ = json.Unmarshal([]byte(payload), &fields)
	description := Description{Summary: fields.Summary}
	_ = json.Unmarshal(fields.Details, &description.Details)
	for _, raw := range fields.Validation {
		var check Validation
		if json.Unmarshal(raw, &check) == nil && strings.TrimSpace(check.Command) != "" && strings.TrimSpace(check.Result) != "" {
			description.Validation = append(description.Validation, check)
		}
		if len(description.Validation) == maxChecks {
			break
		}
	}
	return description
}

const (
	summary        = "Summary"
	why            = "Why"
	impact         = "Impact"
	tests          = "Tests"
	rollback       = "Rollback"
	breaking       = "Breaking changes"
	migration      = "Migration"
	maxChecks      = 6
	maxDetailRunes = 600
)

var sectionAliases = map[string]string{
	"summary": summary, "description": summary, "overview": summary, "changes": summary, "what changed": summary,
	"why": why, "motivation": why, "context": why, "rationale": why, "why is this needed": why,
	"impact": impact, "risk": impact, "risks": impact, "impact and rollback": impact, "impact rollback": impact,
	"tests": tests, "test plan": tests, "testing": tests, "validation": tests, "verification": tests,
	"how was this tested": tests, "how has this been tested": tests, "testing and validation": tests, "testing validation": tests,
	"rollback": rollback, "rollback plan": rollback,
	"breaking changes": breaking, "breaking changes and migration": breaking, "breaking changes migration": breaking,
	"migration": migration, "migration steps": migration, "migration plan": migration,
}

func Render(issueNumber int64, description Description, headings []Heading) string {
	if len(headings) == 0 {
		headings = []Heading{{2, summary}, {2, why}, {2, impact}, {2, tests}}
	}
	sections := descriptionSections(description)
	present := make(map[string]bool)
	for _, heading := range headings {
		present[sectionFor(heading.Title)] = true
	}
	for _, section := range []string{rollback, breaking, migration} {
		if !present[section] {
			moveSection(sections, section, fallbackSection(section, present))
		}
	}
	var body strings.Builder
	for _, heading := range headings {
		section := sectionFor(heading.Title)
		writeSection(&body, min(6, max(1, heading.Level)), displayText(heading.Title, 96), sections[section])
		delete(sections, section)
	}
	for _, section := range []string{summary, why, impact, tests, rollback, breaking, migration} {
		if sections[section] != "" {
			writeSection(&body, 2, section, sections[section])
		}
	}
	fmt.Fprintf(&body, "Closes #%d\n", issueNumber)
	return body.String()
}

func descriptionSections(description Description) map[string]string {
	details := description.Details
	changes := displayText(details.Changes, maxDetailRunes)
	if changes == "" {
		changes = displayText(description.Summary, maxDetailRunes)
	}
	return map[string]string{
		summary:   changes,
		why:       displayText(details.Why, maxDetailRunes),
		impact:    displayText(details.Impact, maxDetailRunes),
		tests:     renderValidation(description.Validation),
		rollback:  displayText(details.Rollback, maxDetailRunes),
		breaking:  displayText(details.BreakingChanges, maxDetailRunes),
		migration: displayText(details.Migration, maxDetailRunes),
	}
}

func fallbackSection(section string, present map[string]bool) string {
	if section == migration && present[breaking] {
		return breaking
	}
	if section == breaking && present[migration] {
		return migration
	}
	if present[impact] {
		return impact
	}
	return section
}

func moveSection(sections map[string]string, source, target string) {
	if source == target || sections[source] == "" {
		return
	}
	if sections[target] != "" {
		sections[target] += "\n\n"
	}
	sections[target] += source + ": " + sections[source]
	delete(sections, source)
}

func renderValidation(checks []Validation) string {
	items := make([]string, 0, min(maxChecks, len(checks)))
	for _, check := range checks[:min(maxChecks, len(checks))] {
		command, result := displayText(check.Command, 240), displayText(check.Result, 320)
		if command != "" && result != "" {
			items = append(items, "- "+command+" — "+result)
		}
	}
	if len(items) == 0 {
		return "No validation was reported."
	}
	return strings.Join(items, "\n")
}

func sectionFor(title string) string {
	normalized := strings.FieldsFunc(strings.ToLower(title), func(char rune) bool {
		return !unicode.IsLetter(char) && !unicode.IsNumber(char)
	})
	return sectionAliases[strings.Join(normalized, " ")]
}

func writeSection(body *strings.Builder, level int, heading, content string) {
	if content == "" {
		content = "Not applicable."
	}
	fmt.Fprintf(body, "%s %s\n\n%s\n\n", strings.Repeat("#", level), heading, content)
}

var displayEscapes = strings.NewReplacer(
	"@", "＠", "#", "＃", "&", "&amp;", "<", "&lt;", ">", "&gt;", ":", "&#58;", ".", "&#46;",
	"\\", "&#92;", "`", "&#96;", "*", "&#42;", "_", "&#95;", "[", "&#91;", "]", "&#93;",
	"~", "&#126;", "|", "&#124;", "-", "&#45;", "+", "&#43;", "=", "&#61;", "$", "&#36;", ")", "&#41;",
)

func displayText(value string, limit int) string {
	if security.LooksLikeSecret(value) {
		return "[REDACTED]"
	}
	value = strings.Map(func(char rune) rune {
		if !unicode.IsSpace(char) && (unicode.IsControl(char) || unicode.Is(unicode.Cf, char)) {
			return -1
		}
		return char
	}, value)
	if security.LooksLikeSecret(strings.NewReplacer("\r", "", "\n", "").Replace(value)) {
		return "[REDACTED]"
	}
	value = strings.Join(strings.Fields(value), " ")
	if strings.HasPrefix(value, "/") {
		value = "\u200b" + value
	}
	runes := []rune(value)
	return displayEscapes.Replace(strings.TrimSpace(string(runes[:min(len(runes), limit)])))
}

package replypolicy

import (
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/security"
)

type Rule string

const (
	Version = "orka.replyPolicy.v1"

	RuleGateError          Rule = "gate_error"
	RuleScope              Rule = "scope"
	RuleLabel              Rule = "label"
	RuleAgentConfiguration Rule = "agent_configuration"
	RuleCredential         Rule = "credential"
	RulePersonalIdentifier Rule = "personal_identifier"
	RuleDeniedTerm         Rule = "denied_term"

	DeniedTermsKey         = "denied-terms"
	IdentifierPatternsKey  = "identifier-patterns"
	AgentConfigurationKey  = "agent-configuration"
	ConfigurationPublic    = "public"
	ConfigurationInternal  = "internal"
	VisibilityPublic       = "public"
	VisibilityInternal     = "internal"
	VisibilityPrivate      = "private"
	redactionMarker        = "[REDACTED]"
	maxDeniedTerms         = 1024
	maxIdentifierPatterns  = 64
	maxEntryBytes          = 512
	minDeniedTermRunes     = 2
	fullwidthFirst         = '！'
	fullwidthLast          = '～'
	fullwidthToASCIIOffset = fullwidthFirst - '!'
)

var (
	ErrInvalid = errors.New("reply policy is invalid")

	knownAuthorAssociations = []string{
		"COLLABORATOR", "CONTRIBUTOR", "FIRST_TIMER", "FIRST_TIME_CONTRIBUTOR", "MEMBER", "NONE", "OWNER",
	}
)

type Policy struct {
	deniedTerms        []string
	identifierPatterns []*regexp.Regexp
	agentConfiguration string
}

type Input struct {
	Raw                  string
	Posted               string
	InScope              bool
	RepositoryVisibility string
	AuthorAssociation    string
	AgentConfigured      bool
}

type Decision struct {
	Version string
	Allowed bool
	Rules   []Rule
}

func Parse(data map[string][]byte) (*Policy, error) {
	policy := &Policy{}
	for key, value := range data {
		switch key {
		case DeniedTermsKey:
			terms, err := parseDeniedTerms(value)
			if err != nil {
				return nil, err
			}
			policy.deniedTerms = terms
		case IdentifierPatternsKey:
			patterns, err := parseIdentifierPatterns(value)
			if err != nil {
				return nil, err
			}
			policy.identifierPatterns = patterns
		case AgentConfigurationKey:
			policy.agentConfiguration = strings.TrimSpace(string(value))
			if policy.agentConfiguration != ConfigurationPublic && policy.agentConfiguration != ConfigurationInternal {
				return nil, fmt.Errorf("%w: %s must be %s or %s", ErrInvalid, AgentConfigurationKey, ConfigurationPublic, ConfigurationInternal)
			}
		default:
			return nil, fmt.Errorf("%w: only the %s, %s and %s keys are supported", ErrInvalid, DeniedTermsKey, IdentifierPatternsKey, AgentConfigurationKey)
		}
	}
	if !policy.hasContentRules() {
		return nil, fmt.Errorf("%w: %s or %s is required", ErrInvalid, DeniedTermsKey, IdentifierPatternsKey)
	}
	return policy, nil
}

func (Policy) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "reply policy")
}

func (p *Policy) LabelsAgentConfiguration() bool {
	return p != nil && p.agentConfiguration != ""
}

func (p *Policy) hasContentRules() bool {
	return p != nil && len(p.deniedTerms)+len(p.identifierPatterns) > 0
}

func Evaluate(policy *Policy, input Input) (decision Decision) {
	defer func() {
		if recover() != nil {
			decision = deny(RuleGateError)
		}
	}()
	if !policy.hasContentRules() || strings.TrimSpace(input.Raw) == "" || strings.TrimSpace(input.Posted) == "" {
		return deny(RuleGateError)
	}
	var rules []Rule
	if !input.InScope {
		rules = append(rules, RuleScope)
	}
	if !labelsKnown(input) {
		rules = append(rules, RuleLabel)
	}
	if !policy.admitsAgentConfiguration(input) {
		rules = append(rules, RuleAgentConfiguration)
	}
	rules = append(rules, contentRules(policy, input)...)
	if len(rules) > 0 {
		return deny(rules...)
	}
	return Decision{Version: Version, Allowed: true}
}

func deny(rules ...Rule) Decision {
	return Decision{Version: Version, Rules: rules}
}

func labelsKnown(input Input) bool {
	switch input.RepositoryVisibility {
	case VisibilityPublic, VisibilityInternal, VisibilityPrivate:
		return slices.Contains(knownAuthorAssociations, input.AuthorAssociation)
	default:
		return false
	}
}

func (p *Policy) admitsAgentConfiguration(input Input) bool {
	if !input.AgentConfigured {
		return true
	}
	switch p.agentConfiguration {
	case ConfigurationPublic:
		return true
	case ConfigurationInternal:
		return input.RepositoryVisibility == VisibilityInternal || input.RepositoryVisibility == VisibilityPrivate
	default:
		return false
	}
}

func hasCredential(input Input) bool {
	sensitive := func(text string) bool { return redact.SensitiveText(text) != text || security.LooksLikeSecret(text) }
	for _, text := range []string{input.Raw, input.Posted} {
		if sensitive(text) {
			return true
		}
		if normalized := foldLines(text); normalized != text && sensitive(normalized) {
			return true
		}
	}
	return strings.Count(input.Posted, redactionMarker) > strings.Count(input.Raw, redactionMarker)
}

func (p *Policy) matchesIdentifier(views []string) bool {
	return slices.ContainsFunc(p.identifierPatterns, func(pattern *regexp.Regexp) bool {
		return slices.ContainsFunc(views, pattern.MatchString)
	})
}

func (p *Policy) matchesDeniedTerm(views []string) bool {
	return slices.ContainsFunc(views, func(view string) bool {
		folded := foldTerm(view)
		return slices.ContainsFunc(p.deniedTerms, func(term string) bool {
			return strings.Contains(folded, term)
		})
	})
}

func parseDeniedTerms(value []byte) ([]string, error) {
	entries, err := parseEntries(DeniedTermsKey, value, maxDeniedTerms)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		entries[i] = foldTerm(entry)
		if utf8.RuneCountInString(entries[i]) < minDeniedTermRunes {
			return nil, invalidEntry(DeniedTermsKey, i)
		}
	}
	return entries, nil
}

func parseIdentifierPatterns(value []byte) ([]*regexp.Regexp, error) {
	entries, err := parseEntries(IdentifierPatternsKey, value, maxIdentifierPatterns)
	if err != nil {
		return nil, err
	}
	patterns := make([]*regexp.Regexp, 0, len(entries))
	for i, entry := range entries {
		pattern, compileErr := regexp.Compile(entry)
		if compileErr != nil || pattern.MatchString("") {
			return nil, invalidEntry(IdentifierPatternsKey, i)
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

func parseEntries(key string, value []byte, limit int) ([]string, error) {
	if !utf8.Valid(value) {
		return nil, fmt.Errorf("%w: %s is not UTF-8 text", ErrInvalid, key)
	}
	var entries []string
	for line := range strings.SplitSeq(strings.TrimPrefix(string(value), "\ufeff"), "\n") {
		entry := strings.TrimSpace(line)
		if entry == "" {
			continue
		}
		if len(entry) > maxEntryBytes {
			return nil, invalidEntry(key, len(entries))
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 || len(entries) > limit {
		return nil, fmt.Errorf("%w: %s must hold between 1 and %d entries", ErrInvalid, key, limit)
	}
	return entries, nil
}

func invalidEntry(key string, index int) error {
	return fmt.Errorf("%w: %s entry %d is not usable", ErrInvalid, key, index+1)
}

func foldTerm(text string) string {
	return strings.ToLower(fold(text))
}

func foldLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = fold(line)
	}
	return strings.Join(lines, "\n")
}

func fold(text string) string {
	mapped := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			return -1
		case r >= fullwidthFirst && r <= fullwidthLast:
			return r - fullwidthToASCIIOffset
		default:
			return r
		}
	}, html.UnescapeString(strings.ToValidUTF8(text, "")))
	return strings.Join(strings.Fields(mapped), " ")
}

func contentRules(policy *Policy, input Input) []Rule {
	var rules []Rule
	if hasCredential(input) {
		rules = append(rules, RuleCredential)
	}
	views := []string{input.Raw, input.Posted, fold(input.Raw), fold(input.Posted)}
	if policy.matchesIdentifier(views) {
		rules = append(rules, RulePersonalIdentifier)
	}
	if policy.matchesDeniedTerm(views) {
		rules = append(rules, RuleDeniedTerm)
	}
	return rules
}

func (p *Policy) AllowsRoomReply(raw, posted string) (allowed bool) {
	defer func() {
		if recover() != nil {
			allowed = false
		}
	}()
	return p.hasContentRules() && p.agentConfiguration == ConfigurationPublic && strings.TrimSpace(raw) != "" && strings.TrimSpace(posted) != "" && len(contentRules(p, Input{Raw: raw, Posted: posted})) == 0
}

package replypolicy

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func testPolicy(t *testing.T, configuration string) *Policy {
	t.Helper()
	data := map[string][]byte{
		DeniedTermsKey:        []byte("Project Nightfall\r\n\nacme-internal\n"),
		IdentifierPatternsKey: []byte("EMP-[0-9]{6}\n"),
	}
	if configuration != "" {
		data[AgentConfigurationKey] = []byte(configuration + "\n")
	}
	policy, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return policy
}

func testInput(answer string) Input {
	return Input{Raw: answer, Posted: answer, InScope: true, RepositoryVisibility: VisibilityPublic, AuthorAssociation: "MEMBER"}
}

func TestEvaluateContentRules(t *testing.T) {
	credential := "api_key=" + strings.Repeat("a1B2", 8)
	for name, tc := range map[string]struct {
		raw    string
		posted string
		want   []Rule
	}{
		"plain answer":                   {raw: "The parser keeps the last field."},
		"only links stripped":            {raw: "See https://example.com/a", posted: "See [link removed]"},
		"model wrote the marker":         {raw: "Logs show [REDACTED] here.", posted: "Logs show [REDACTED] here."},
		"credential":                     {raw: "Use " + credential, want: []Rule{RuleCredential}},
		"credential stripped from post":  {raw: "Fixed.<!-- " + credential + " -->", posted: "Fixed.", want: []Rule{RuleCredential}},
		"entity encoded credential":      {raw: "Use api&#95;key&#61;" + strings.Repeat("a&#49;B2", 8), want: []Rule{RuleCredential}},
		"fullwidth credential":           {raw: "Use ａｐｉ＿ｋｅｙ＝" + strings.Repeat("a1B2", 8), want: []Rule{RuleCredential}},
		"sanitizer withheld a line":      {raw: "first part", posted: "[REDACTED]", want: []Rule{RuleCredential}},
		"identifier":                     {raw: "Owned by EMP-123456.", want: []Rule{RulePersonalIdentifier}},
		"identifier split by zero width": {raw: "Owned by EMP-\u200b123456.", want: []Rule{RulePersonalIdentifier}},
		"term ignores case and spacing":  {raw: "It is project\n  NIGHTFALL.", want: []Rule{RuleDeniedTerm}},
		"fullwidth term":                 {raw: "It is ａｃｍｅ-internal.", want: []Rule{RuleDeniedTerm}},
		"entity encoded term":            {raw: "It is acme&#45;internal.", want: []Rule{RuleDeniedTerm}},
		"term joined by the sanitizer":   {raw: "acme-<!-- x -->internal", posted: "acme-internal", want: []Rule{RuleDeniedTerm}},
		"several rules":                  {raw: "acme-internal EMP-123456 " + credential, want: []Rule{RuleCredential, RulePersonalIdentifier, RuleDeniedTerm}},
		"empty answer":                   {raw: " ", want: []Rule{RuleGateError}},
	} {
		t.Run(name, func(t *testing.T) {
			input := testInput(tc.raw)
			if tc.posted != "" {
				input.Posted = tc.posted
			}
			decision := Evaluate(testPolicy(t, ""), input)
			if decision.Allowed != (len(tc.want) == 0) || !slices.Equal(decision.Rules, tc.want) || decision.Version != Version {
				t.Fatalf("decision = %#v, want rules %v", decision, tc.want)
			}
		})
	}
}

func TestEvaluateScopeAndLabels(t *testing.T) {
	for name, tc := range map[string]struct {
		configuration string
		change        func(*Input)
		want          []Rule
	}{
		"known labels":        {change: func(*Input) {}},
		"out of scope":        {change: func(i *Input) { i.InScope = false }, want: []Rule{RuleScope}},
		"unknown visibility":  {change: func(i *Input) { i.RepositoryVisibility = "" }, want: []Rule{RuleLabel}},
		"unknown association": {change: func(i *Input) { i.AuthorAssociation = "" }, want: []Rule{RuleLabel}},
		"unlabelled configuration": {
			change: func(i *Input) { i.AgentConfigured = true }, want: []Rule{RuleAgentConfiguration},
		},
		"public configuration": {configuration: ConfigurationPublic, change: func(i *Input) { i.AgentConfigured = true }},
		"internal configuration in a public repository": {
			configuration: ConfigurationInternal, change: func(i *Input) { i.AgentConfigured = true }, want: []Rule{RuleAgentConfiguration},
		},
		"internal configuration in a private repository": {
			configuration: ConfigurationInternal,
			change:        func(i *Input) { i.AgentConfigured, i.RepositoryVisibility = true, VisibilityPrivate },
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := testInput("An answer.")
			tc.change(&input)
			decision := Evaluate(testPolicy(t, tc.configuration), input)
			if decision.Allowed != (len(tc.want) == 0) || !slices.Equal(decision.Rules, tc.want) {
				t.Fatalf("decision = %#v, want rules %v", decision, tc.want)
			}
		})
	}
}

func TestEvaluateDeniesWithoutAUsablePolicy(t *testing.T) {
	for name, policy := range map[string]*Policy{"nil": nil, "zero value": {}} {
		if decision := Evaluate(policy, testInput("An answer.")); decision.Allowed || !slices.Equal(decision.Rules, []Rule{RuleGateError}) {
			t.Fatalf("%s policy: decision = %#v, want a gate error", name, decision)
		}
	}
}

func TestParseRejectsUnusablePoliciesWithoutEchoingThem(t *testing.T) {
	const private = "nightfall"
	for name, data := range map[string]map[string][]byte{
		"no data":                   nil,
		"configuration label only":  {AgentConfigurationKey: []byte(ConfigurationPublic)},
		"unknown key":               {DeniedTermsKey: []byte(private), "denied-" + private: []byte(private)},
		"blank terms":               {DeniedTermsKey: []byte(" \n\n")},
		"one letter term":           {DeniedTermsKey: []byte(private + "\nx")},
		"invisible term":            {DeniedTermsKey: []byte("\u200b\u200b\u200b")},
		"oversized term":            {DeniedTermsKey: []byte(strings.Repeat(private, maxEntryBytes))},
		"too many terms":            {DeniedTermsKey: []byte(strings.Repeat(private+"\n", maxDeniedTerms+1))},
		"not UTF-8":                 {DeniedTermsKey: []byte(private + "\xff")},
		"pattern does not compile":  {IdentifierPatternsKey: []byte("(" + private)},
		"pattern matches no text":   {IdentifierPatternsKey: []byte("(" + private + ")?")},
		"unknown configuration use": {DeniedTermsKey: []byte(private), AgentConfigurationKey: []byte(private)},
	} {
		t.Run(name, func(t *testing.T) {
			policy, err := Parse(data)
			if policy != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("Parse() = %v, %v, want ErrInvalid", policy, err)
			}
			if strings.Contains(err.Error(), private) {
				t.Fatalf("Parse() error repeats policy content: %v", err)
			}
		})
	}
}

func TestPolicyNeverFormatsItsContent(t *testing.T) {
	policy := testPolicy(t, "")
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, value := range []any{policy, *policy} {
			if got := fmt.Sprintf(format, value); got != "reply policy" {
				t.Fatalf("Sprintf(%q) = %q, want no policy content", format, got)
			}
		}
	}
}

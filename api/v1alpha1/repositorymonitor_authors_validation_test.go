package v1alpha1

import (
	"fmt"
	"testing"
)

func TestRepositoryMonitorPullRequestAuthorsAdmission(t *testing.T) {
	admit := admitSpec(t, "../../config/crd/bases/core.orka.ai_repositorymonitors.yaml", "spec")
	spec := func(authors []any) map[string]any {
		return map[string]any{
			"repoURL": "https://github.com/o/r",
			"targets": map[string]any{"pullRequests": map[string]any{"authors": authors}},
		}
	}
	sixteen := make([]any, 0, 16)
	seventeen := make([]any, 0, 17)
	for i := range 17 {
		login := fmt.Sprintf("user-%d", i)
		if i < 16 {
			sixteen = append(sixteen, login)
		}
		seventeen = append(seventeen, login)
	}
	for _, tc := range []struct {
		name    string
		authors []any
		reject  bool
	}{
		{name: "login", authors: []any{"octocat"}},
		{name: "mixed case", authors: []any{"OctoCat"}},
		{name: "single character", authors: []any{"a"}},
		{name: "hyphenated", authors: []any{"octo-cat"}},
		{name: "enterprise managed user", authors: []any{"octo_acme"}},
		{name: "app account", authors: []any{"dependabot[bot]"}},
		{name: "sixteen logins", authors: sixteen},
		{name: "seventeen logins", authors: seventeen, reject: true},
		{name: "empty login", authors: []any{""}, reject: true},
		{name: "leading hyphen", authors: []any{"-octocat"}, reject: true},
		{name: "trailing underscore", authors: []any{"octocat_"}, reject: true},
		{name: "trailing hyphen", authors: []any{"octocat-"}, reject: true},
		{name: "space", authors: []any{"octo cat"}, reject: true},
		{name: "at sign", authors: []any{"@octocat"}, reject: true},
		{name: "suffix other than bot", authors: []any{"octocat[app]"}, reject: true},
		{name: "login too long", authors: []any{"a123456789012345678901234567890123456789"}, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if admitted := admit(spec(tc.authors)); admitted == tc.reject {
				t.Fatalf("admitted = %t, want %t", admitted, !tc.reject)
			}
		})
	}
}

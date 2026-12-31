package v1alpha1

import "testing"

func TestRepositoryMonitorReviewRequestersAdmission(t *testing.T) {
	admit := admitSpec(t, "../../config/crd/bases/core.orka.ai_repositorymonitors.yaml", "spec")
	requesters := map[string]any{"codeOwners": "Repository"}
	for _, tc := range []struct {
		name   string
		spec   map[string]any
		reject bool
	}{
		{name: "no requesters", spec: map[string]any{"repoURL": "https://github.com/o/r"}},
		{name: "requesters with review labels", spec: map[string]any{
			"repoURL": "https://github.com/o/r",
			"targets": map[string]any{"pullRequests": map[string]any{"includeLabels": []any{"orka:review"}}},
			"review":  map[string]any{"requesters": requesters},
		}},
		{name: "requesters without targets", reject: true, spec: map[string]any{
			"repoURL": "https://github.com/o/r",
			"review":  map[string]any{"requesters": requesters},
		}},
		{name: "requesters with empty review labels", reject: true, spec: map[string]any{
			"repoURL": "https://github.com/o/r",
			"targets": map[string]any{"pullRequests": map[string]any{"includeLabels": []any{}}},
			"review":  map[string]any{"requesters": requesters},
		}},
		{name: "requesters with only repair labels", reject: true, spec: map[string]any{
			"repoURL": "https://github.com/o/r",
			"repair":  map[string]any{"includeLabels": []any{"orka:fix"}},
			"review":  map[string]any{"requesters": requesters},
		}},
		{name: "empty requesters", reject: true, spec: map[string]any{
			"repoURL": "https://github.com/o/r",
			"targets": map[string]any{"pullRequests": map[string]any{"includeLabels": []any{"orka:review"}}},
			"review":  map[string]any{"requesters": map[string]any{}},
		}},
		{name: "malformed team", reject: true, spec: map[string]any{
			"repoURL": "https://github.com/o/r",
			"targets": map[string]any{"pullRequests": map[string]any{"includeLabels": []any{"orka:review"}}},
			"review":  map[string]any{"requesters": map[string]any{"teams": []any{"no-slash"}}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if admitted := admit(tc.spec); admitted == tc.reject {
				t.Fatalf("admitted = %t, want %t", admitted, !tc.reject)
			}
		})
	}
}

func TestRepositoryMonitorCommentRequestersAdmission(t *testing.T) {
	admit := admitSpec(t, "../../config/crd/bases/core.orka.ai_repositorymonitors.yaml", "spec")
	for name, tc := range map[string]struct {
		requesters map[string]any
		want       bool
	}{
		"team without review labels":        {map[string]any{"teams": []any{"org/maintainers"}}, true},
		"code owners without review labels": {map[string]any{"codeOwners": "Repository"}, true},
		"empty":                             {map[string]any{}, false},
		"invalid team":                      {map[string]any{"teams": []any{"no-slash"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			spec := map[string]any{"repoURL": "https://github.com/o/r", "triggers": map[string]any{"github": map[string]any{"comments": map[string]any{"requesters": tc.requesters}}}}
			if got := admit(spec); got != tc.want {
				t.Fatalf("admitted = %t, want %t", got, tc.want)
			}
		})
	}
}

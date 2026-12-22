/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	schemavalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

const (
	publicationTestHeadSHA = "1111111111111111111111111111111111111111"
	publicationTestBaseSHA = "2222222222222222222222222222222222222222"
)

type taskSchemaValidator struct {
	schema     *apiextensions.JSONSchemaProps
	structural *structuralschema.Structural
	cel        *cel.Validator
}

func newTaskSchemaValidator(t *testing.T, path ...string) taskSchemaValidator {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "core.orka.ai_tasks.yaml"))
	require.NoError(t, err)
	var definition apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &definition))
	props := *definition.Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, name := range path {
		next, ok := props.Properties[name]
		require.True(t, ok, "schema is missing %s", name)
		props = next
	}
	var schema apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(&props, &schema, nil))
	structural, err := structuralschema.NewStructural(&schema)
	require.NoError(t, err)
	validator := cel.NewValidator(structural, false, celconfig.PerCallLimit)
	require.NotNil(t, validator)
	return taskSchemaValidator{schema: &schema, structural: structural, cel: validator}
}

func (v taskSchemaValidator) errors(t *testing.T, object map[string]any) string {
	t.Helper()
	schemaValidator, _, err := schemavalidation.NewSchemaValidator(v.schema)
	require.NoError(t, err)
	schemaErrs := schemavalidation.ValidateCustomResource(nil, object, schemaValidator)
	celErrs, _ := v.cel.Validate(t.Context(), nil, v.structural, object, nil, celconfig.RuntimeCELCostBudget)
	messages := make([]string, 0, len(schemaErrs)+len(celErrs))
	for _, schemaErr := range schemaErrs {
		messages = append(messages, schemaErr.Error())
	}
	for _, celErr := range celErrs {
		messages = append(messages, celErr.Error())
	}
	return strings.Join(messages, "\n")
}

func publicationTestWorkspace(overrides map[string]any) map[string]any {
	workspace := map[string]any{
		"intent":                   "write",
		"gitRepo":                  "https://github.com/example/repo.git",
		"publicationCredentialRef": map[string]any{"name": "write"},
		"forgeCredentialRef":       map[string]any{"name": "forge"},
		"pushBranch":               "feature",
		"expectedRemoteSHA":        publicationTestHeadSHA,
		"prBaseBranch":             "main",
		"createPR":                 false,
	}
	for key, value := range overrides {
		if value == nil {
			delete(workspace, key)
			continue
		}
		workspace[key] = value
	}
	return workspace
}

func publicationTestComment(fields map[string]any) map[string]any {
	return map[string]any{"comment": fields}
}

func TestTaskWorkspaceMergeSHAValidation(t *testing.T) {
	validator := newTaskSchemaValidator(t, "spec", "workspace")
	for _, tc := range []struct {
		name      string
		overrides map[string]any
		wantErr   string
	}{
		{name: "omitted", overrides: map[string]any{}},
		{name: "base merge", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA}},
		{name: "sha256 base merge", overrides: map[string]any{"mergeSHA": strings.Repeat("a", 64), "expectedRemoteSHA": strings.Repeat("b", 64)}},
		{name: "not a commit", overrides: map[string]any{"mergeSHA": "main"}, wantErr: "mergeSHA"},
		{name: "uppercase", overrides: map[string]any{"mergeSHA": strings.Repeat("AB", 20)}, wantErr: "mergeSHA"},
		{name: "read intent", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA, "intent": "read"}, wantErr: "mergeSHA requires write workspace intent"},
		{name: "omitted intent", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA, "intent": nil}, wantErr: "mergeSHA requires write workspace intent"},
		{name: "no head lease", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA, "expectedRemoteSHA": nil}, wantErr: "mergeSHA requires expectedRemoteSHA and must differ from it"},
		{name: "merge of the head", overrides: map[string]any{"mergeSHA": publicationTestHeadSHA}, wantErr: "mergeSHA requires expectedRemoteSHA and must differ from it"},
		{name: "sha1 merge on sha256 head", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA, "expectedRemoteSHA": strings.Repeat("b", 64)}, wantErr: "mergeSHA and expectedRemoteSHA must use the same object format"},
		{name: "sha256 merge on sha1 head", overrides: map[string]any{"mergeSHA": strings.Repeat("a", 64)}, wantErr: "mergeSHA and expectedRemoteSHA must use the same object format"},
		{name: "no base branch", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA, "prBaseBranch": nil}, wantErr: "mergeSHA requires prBaseBranch"},
		{name: "empty base branch", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA, "prBaseBranch": ""}, wantErr: "mergeSHA requires prBaseBranch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := validator.errors(t, publicationTestWorkspace(tc.overrides))
			if tc.wantErr == "" {
				require.Empty(t, errs)
				return
			}
			require.Contains(t, errs, tc.wantErr)
		})
	}
}

func TestTaskWorkspacePublicationCommentValidation(t *testing.T) {
	validator := newTaskSchemaValidator(t, "spec", "workspace")
	for _, tc := range []struct {
		name      string
		overrides map[string]any
		wantErr   string
	}{
		{name: "omitted", overrides: map[string]any{}},
		{name: "empty publication", overrides: map[string]any{"publication": map[string]any{}}},
		{name: "existing pull request", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42), "maxBytes": int64(4096)})}},
		{name: "created pull request", overrides: map[string]any{"createPR": true, "publication": publicationTestComment(map[string]any{"source": "TaskResult"})}},
		{name: "forge size limit", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(1), "maxBytes": int64(65536)})}},
		{name: "no source", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"pullRequestNumber": int64(42)})}, wantErr: "source: Required value"},
		{name: "free text source", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"source": "Hello from the agent", "pullRequestNumber": int64(42)})}, wantErr: "source: Unsupported value"},
		{name: "zero pull request", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(0)})}, wantErr: "pullRequestNumber"},
		{name: "zero cap", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42), "maxBytes": int64(0)})}, wantErr: "maxBytes"},
		{name: "over forge limit", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42), "maxBytes": int64(65537)})}, wantErr: "maxBytes"},
		{name: "no target", overrides: map[string]any{"publication": publicationTestComment(map[string]any{"source": "TaskResult"})}, wantErr: "publication.comment requires exactly one pull request target: createPR or pullRequestNumber"},
		{name: "two targets", overrides: map[string]any{"createPR": true, "publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42)})}, wantErr: "publication.comment requires exactly one pull request target: createPR or pullRequestNumber"},
		{name: "read intent", overrides: map[string]any{"intent": "read", "publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42)})}, wantErr: "publication.comment requires write workspace intent"},
		{name: "omitted intent", overrides: map[string]any{"intent": nil, "publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42)})}, wantErr: "publication.comment requires write workspace intent"},
		{name: "no forge credential", overrides: map[string]any{"forgeCredentialRef": nil, "publication": publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42)})}, wantErr: "publication.comment requires forgeCredentialRef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := validator.errors(t, publicationTestWorkspace(tc.overrides))
			if tc.wantErr == "" {
				require.Empty(t, errs)
				return
			}
			require.Contains(t, errs, tc.wantErr)
		})
	}
}

func TestTaskWorkspacePublicationFieldsRequireAgentTasks(t *testing.T) {
	validator := newTaskSchemaValidator(t, "spec")
	const message = "workspace.mergeSHA and workspace.publication are only supported for agent Tasks"
	comment := publicationTestComment(map[string]any{"source": "TaskResult", "pullRequestNumber": int64(42)})
	for _, tc := range []struct {
		name      string
		taskType  string
		overrides map[string]any
		wantErr   bool
	}{
		{name: "agent base merge", taskType: "agent", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA}},
		{name: "agent comment", taskType: "agent", overrides: map[string]any{"publication": comment}},
		{name: "container without new fields", taskType: "container", overrides: map[string]any{"expectedRemoteSHA": nil}},
		{name: "container base merge", taskType: "container", overrides: map[string]any{"mergeSHA": publicationTestBaseSHA}, wantErr: true},
		{name: "container comment", taskType: "container", overrides: map[string]any{"publication": comment}, wantErr: true},
		{name: "ai comment", taskType: "ai", overrides: map[string]any{"publication": comment}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := map[string]any{"type": tc.taskType, "workspace": publicationTestWorkspace(tc.overrides)}
			if tc.taskType == "agent" {
				spec["agentRef"] = map[string]any{"name": "agent"}
				spec["prompt"] = "work"
			}
			errs := validator.errors(t, spec)
			if tc.wantErr {
				require.Contains(t, errs, message)
				return
			}
			require.NotContains(t, errs, message)
		})
	}
}

func TestTaskPublicationCommentStatusValidation(t *testing.T) {
	validator := newTaskSchemaValidator(t, "status", "delivery", "comment")
	identity := "sha256:" + strings.Repeat("c", 64)
	for _, tc := range []struct {
		name    string
		status  map[string]any
		wantErr string
	}{
		{name: "posted", status: map[string]any{"state": "Posted", "commentID": "IC_1", "identity": identity, "pullRequestNumber": int64(42), "url": "https://github.com/example/repo/pull/42#issuecomment-1", "bodyDigest": identity}},
		{name: "updated", status: map[string]any{"state": "Updated", "commentID": "IC_1", "identity": identity, "pullRequestNumber": int64(42), "truncated": true}},
		{name: "unchanged", status: map[string]any{"state": "Unchanged", "commentID": "IC_1", "identity": identity, "pullRequestNumber": int64(42)}},
		{name: "refused", status: map[string]any{"state": "Refused", "reason": "ForgeCredentialMissing", "identity": identity}},
		{name: "skipped", status: map[string]any{"state": "Skipped", "reason": string(TaskDeliveryReasonCommentSourceUnavailable)}},
		{name: "no state", status: map[string]any{}, wantErr: "state: Required value"},
		{name: "unknown state", status: map[string]any{"state": "Sent"}, wantErr: "state: Unsupported value"},
		{name: "free text reason", status: map[string]any{"state": "Refused", "reason": "token ghp_123 was rejected"}, wantErr: "reason"},
		{name: "bad identity", status: map[string]any{"state": "Skipped", "reason": string(TaskDeliveryReasonCommentTargetMismatch), "identity": "task-uid"}, wantErr: "identity"},
		{name: "posted without comment", status: map[string]any{"state": "Posted", "identity": identity, "pullRequestNumber": int64(42)}, wantErr: "a delivered comment records its commentID, identity and pullRequestNumber"},
		{name: "updated without identity", status: map[string]any{"state": "Updated", "commentID": "IC_1", "pullRequestNumber": int64(42)}, wantErr: "a delivered comment records its commentID, identity and pullRequestNumber"},
		{name: "unchanged without pull request", status: map[string]any{"state": "Unchanged", "commentID": "IC_1", "identity": identity}, wantErr: "a delivered comment records its commentID, identity and pullRequestNumber"},
		{name: "refused without reason", status: map[string]any{"state": "Refused"}, wantErr: "an undelivered comment records a reason"},
		{name: "outcome unknown without reason", status: map[string]any{"state": "OutcomeUnknown"}, wantErr: "an undelivered comment records a reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := validator.errors(t, tc.status)
			if tc.wantErr == "" {
				require.Empty(t, errs)
				return
			}
			require.Contains(t, errs, tc.wantErr)
		})
	}
}

func TestTaskDeliveryStatusWithPublicationComment(t *testing.T) {
	validator := newTaskSchemaValidator(t, "status", "delivery")
	identity := "sha256:" + strings.Repeat("c", 64)
	delivered := map[string]any{"state": "VerifiedExact", "outcome": "VerifiedExact", "branch": "feature"}
	require.Empty(t, validator.errors(t, delivered))

	refused := runtime.DeepCopyJSON(delivered)
	refused["comment"] = map[string]any{"state": "Refused", "reason": "ForgeCredentialMissing", "identity": identity, "pullRequestNumber": int64(42)}
	require.Empty(t, validator.errors(t, refused), "a refused comment must not change a verified delivery")

	posted := runtime.DeepCopyJSON(delivered)
	posted["comment"] = map[string]any{"state": "Posted", "commentID": "IC_1", "identity": identity, "pullRequestNumber": int64(42)}
	require.Empty(t, validator.errors(t, posted))

	invalid := runtime.DeepCopyJSON(delivered)
	invalid["comment"] = map[string]any{"state": "Posted"}
	require.Contains(t, validator.errors(t, invalid), "a delivered comment records its commentID, identity and pullRequestNumber")
}

func TestTaskWorkspaceWithoutPublicationFieldsIsUnchanged(t *testing.T) {
	validator := newTaskSchemaValidator(t, "spec", "workspace")
	legacy := publicationTestWorkspace(map[string]any{"createPR": nil})
	require.Empty(t, validator.errors(t, legacy))
	defaulted := runtime.DeepCopyJSON(legacy)
	defaulting.Default(defaulted, validator.structural)
	require.Equal(t, false, defaulted["createPR"])
	require.NotContains(t, defaulted, "mergeSHA")
	require.NotContains(t, defaulted, "publication")
	for key, value := range legacy {
		if ref, ok := value.(map[string]any); ok {
			require.Equal(t, ref["name"], defaulted[key].(map[string]any)["name"])
			continue
		}
		require.Equal(t, value, defaulted[key])
	}
	require.Len(t, defaulted, len(legacy)+1)

	encoded, err := json.Marshal(WorkspaceConfig{GitRepo: "https://github.com/example/repo.git", ExpectedRemoteSHA: publicationTestHeadSHA})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "mergeSHA")
	require.NotContains(t, string(encoded), "publication\"")
	var decoded WorkspaceConfig
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Empty(t, decoded.MergeSHA)
	require.Nil(t, decoded.Publication)

	encoded, err = json.Marshal(TaskDeliveryStatus{State: TaskDeliveryStateVerifiedExact, Outcome: TaskDeliveryOutcomeVerifiedExact})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "comment")
}

func TestTaskWorkspacePublicationFieldsRoundTrip(t *testing.T) {
	maxBytes := int32(4096)
	original := WorkspaceConfig{
		MergeSHA: publicationTestBaseSHA,
		Publication: &TaskPublicationSpec{Comment: &TaskPublicationCommentSpec{
			Source:            TaskPublicationCommentSourceTaskResult,
			PullRequestNumber: 42,
			MaxBytes:          &maxBytes,
		}},
	}
	encoded, err := json.Marshal(original)
	require.NoError(t, err)
	var decoded WorkspaceConfig
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, original, decoded)
	copied := original.DeepCopy()
	*copied.Publication.Comment.MaxBytes = 1
	require.Equal(t, int32(4096), *original.Publication.Comment.MaxBytes)
}

func TestTaskPublicationValidationGate(t *testing.T) {
	validator := newTaskSchemaValidator(t, "spec", "workspace")
	for _, tc := range []string{"valid", "old ref", "branch", "tag", "no push credential", "other head", "read", "comment", "subpath"} {
		t.Run(tc, func(t *testing.T) {
			gate := map[string]any{"image": "registry.example/repo@sha256:" + strings.Repeat("a", 64), "publicationCredentialRef": map[string]any{"name": "push"}}
			publication := map[string]any{"validation": gate}
			w := publicationTestWorkspace(map[string]any{"ref": publicationTestHeadSHA, "publicationCredentialRef": nil, "publication": publication})
			switch tc {
			case "old ref":
				w["publicationCredentialRef"] = map[string]any{"name": "push"}
			case "branch":
				w["branch"] = "main"
			case "tag":
				gate["image"] = "registry.example/repo:latest"
			case "no push credential":
				delete(gate, "publicationCredentialRef")
			case "other head":
				w["ref"] = publicationTestBaseSHA
			case "read":
				w["intent"] = "read"
			case "comment":
				publication["comment"] = map[string]any{"source": "TaskResult", "pullRequestNumber": int64(7)}
			case "subpath":
				w["subPath"] = "pkg"
			}
			errs := validator.errors(t, w)
			if tc == "valid" {
				require.Empty(t, errs)
			} else {
				require.NotEmpty(t, errs)
			}
		})
	}
}

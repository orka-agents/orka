package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	schemavalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

const teammateCRDFile = "core.orka.ai_teammates.yaml"

func teammateObject() map[string]any {
	return map[string]any{
		"apiVersion": "core.orka.ai/v1alpha1",
		"kind":       "Teammate",
		"metadata":   map[string]any{"name": "installation", "namespace": "team-a"},
		"spec": map[string]any{
			"displayName":        "Installation teammate",
			"owner":              map[string]any{"issuer": "https://login.example.org", "subject": "4127", "username": "alex"},
			"agentRef":           map[string]any{"name": "installation-reader"},
			"serviceAccountName": "installation-reader",
			"charter": map[string]any{
				"configMapRef": map[string]any{"name": "installation-charter", "key": "charter.md"},
				"digest":       "sha256:" + strings.Repeat("a", 64),
			},
			"purview": map[string]any{
				"monitors":      []any{"project", "platform"},
				"tools":         []any{"cluster-status"},
				"turnWorkspace": map[string]any{"monitor": "project"},
			},
			"channels": map[string]any{"maxMessagesPerSenderPerHour": int64(30)},
			"wake": map[string]any{
				"schedule": "0 * * * *", "timeZone": "UTC", "maxTurnsPerHour": int64(6),
				"maxTurnsPerDay": int64(48), "turnTimeout": "15m",
			},
			"continuity": map[string]any{"rotateAtMessages": int64(40), "maxAge": "168h", "retainEpochs": int64(4)},
			"suspend":    false,
		},
	}
}

func setTeammateField(object map[string]any, path string, value any) {
	keys := strings.Split(path, ".")
	parent := object
	for _, key := range keys[:len(keys)-1] {
		next, ok := parent[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			parent[key] = next
		}
		parent = next
	}
	parent[keys[len(keys)-1]] = value
}

func removeTeammateField(object map[string]any, path string) {
	keys := strings.Split(path, ".")
	parent := object
	for _, key := range keys[:len(keys)-1] {
		parent = parent[key].(map[string]any)
	}
	delete(parent, keys[len(keys)-1])
}

func decodeTeammate(t *testing.T, object map[string]any) (*Teammate, error) {
	t.Helper()
	raw, err := json.Marshal(object)
	require.NoError(t, err)
	var teammate Teammate
	return &teammate, json.Unmarshal(raw, &teammate)
}

type teammateSchema struct {
	structural *structuralschema.Structural
	openAPI    schemavalidation.SchemaValidator
	rules      *cel.Validator
}

func loadTeammateSchema(t *testing.T) teammateSchema {
	t.Helper()
	definition := loadCRD(t, teammateCRDFile)
	var schema apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		definition.Spec.Versions[0].Schema.OpenAPIV3Schema, &schema, nil))
	structural, err := structuralschema.NewStructural(&schema)
	require.NoError(t, err)
	openAPI, _, err := schemavalidation.NewSchemaValidator(&schema)
	require.NoError(t, err)
	rules := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	require.NotNil(t, rules)
	return teammateSchema{structural: structural, openAPI: openAPI, rules: rules}
}

func (s teammateSchema) errors(t *testing.T, object, previous map[string]any) string {
	t.Helper()
	pruned := runtime.DeepCopyJSON(object)
	pruning.Prune(pruned, s.structural, true)
	defaulting.Default(pruned, s.structural)
	errs := schemavalidation.ValidateCustomResource(nil, pruned, s.openAPI)
	var old any
	if previous != nil {
		old = previous
	}
	ruleErrs, _ := s.rules.Validate(t.Context(), nil, s.structural, pruned, old, celconfig.RuntimeCELCostBudget)
	errs = append(errs, ruleErrs...)
	if len(errs) == 0 {
		return ""
	}
	return errs.ToAggregate().Error()
}

func TestTeammateCRDIsAdmissible(t *testing.T) {
	external := loadCRD(t, teammateCRDFile)
	apiextensionsv1.SetDefaults_CustomResourceDefinition(&external)
	external.Status.StoredVersions = []string{external.Spec.Versions[0].Name}
	var definition apiextensions.CustomResourceDefinition
	require.NoError(t, apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&external, &definition, nil))
	require.Empty(t, apiextensionsvalidation.ValidateCustomResourceDefinition(t.Context(), &definition))
	require.Equal(t, apiextensionsv1.NamespaceScoped, external.Spec.Scope)
	require.NotNil(t, external.Spec.Versions[0].Subresources)
	require.NotNil(t, external.Spec.Versions[0].Subresources.Status)
}

func TestTeammateAdmission(t *testing.T) {
	schema := loadTeammateSchema(t)
	set := func(path string, value any) func(map[string]any) {
		return func(object map[string]any) { setTeammateField(object, path, value) }
	}
	remove := func(path string) func(map[string]any) {
		return func(object map[string]any) { removeTeammateField(object, path) }
	}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		reject bool
	}{
		{name: "example"},
		{name: "messages only", mutate: remove("spec.wake.schedule")},
		{name: "no purview", mutate: remove("spec.purview")},
		{name: "no username", mutate: remove("spec.owner.username")},
		{name: "no retained epochs", mutate: set("spec.continuity.retainEpochs", int64(0))},
		{name: "one hour turns", mutate: set("spec.wake.turnTimeout", "1h0m0s")},
		{name: "regional time zone", mutate: set("spec.wake.timeZone", "America/New_York")},
		{name: "weekday schedule", mutate: set("spec.wake.schedule", "*/15 9-17 * * MON-FRI")},
		{name: "longest name", mutate: set("metadata.name", strings.Repeat("a", 63))},
		{name: "name too long for a label", mutate: set("metadata.name", strings.Repeat("a", 64)), reject: true},
		{name: "long display name", mutate: set("spec.displayName", strings.Repeat("a", 129)), reject: true},
		{name: "missing owner", mutate: remove("spec.owner"), reject: true},
		{name: "missing issuer", mutate: remove("spec.owner.issuer"), reject: true},
		{name: "missing subject", mutate: remove("spec.owner.subject"), reject: true},
		{name: "empty subject", mutate: set("spec.owner.subject", ""), reject: true},
		{name: "issuer with whitespace", mutate: set("spec.owner.issuer", "https://login.example.org "), reject: true},
		{name: "missing agent", mutate: remove("spec.agentRef"), reject: true},
		{name: "invalid agent", mutate: set("spec.agentRef.name", "Installation_Reader"), reject: true},
		{name: "missing service account", mutate: remove("spec.serviceAccountName"), reject: true},
		{name: "invalid service account", mutate: set("spec.serviceAccountName", "team-a/reader"), reject: true},
		{name: "missing charter", mutate: remove("spec.charter"), reject: true},
		{name: "missing charter key", mutate: remove("spec.charter.configMapRef.key"), reject: true},
		{name: "parent charter key", mutate: set("spec.charter.configMapRef.key", ".."), reject: true},
		{name: "missing digest", mutate: remove("spec.charter.digest"), reject: true},
		{name: "uppercase digest", mutate: set("spec.charter.digest", "sha256:"+strings.Repeat("A", 64)), reject: true},
		{name: "short digest", mutate: set("spec.charter.digest", "sha256:"+strings.Repeat("a", 63)), reject: true},
		{name: "invalid monitor", mutate: set("spec.purview.monitors", []any{"project", "*"}), reject: true},
		{name: "invalid tool", mutate: set("spec.purview.tools", []any{"Cluster Status"}), reject: true},
		{name: "unlisted workspace monitor", mutate: set("spec.purview.turnWorkspace.monitor", "other"), reject: true},
		{name: "workspace without monitors", mutate: remove("spec.purview.monitors"), reject: true},
		{name: "no messages allowed", mutate: set("spec.channels.maxMessagesPerSenderPerHour", int64(0)), reject: true},
		{name: "schedule with four fields", mutate: set("spec.wake.schedule", "0 * * *"), reject: true},
		{name: "schedule with a time zone", mutate: set("spec.wake.schedule", "TZ=UTC 0 * * * *"), reject: true},
		{name: "interval schedule", mutate: set("spec.wake.schedule", "@every 1h"), reject: true},
		{name: "controller time zone", mutate: set("spec.wake.timeZone", "Local"), reject: true},
		{name: "path as time zone", mutate: set("spec.wake.timeZone", "../UTC"), reject: true},
		{name: "too many hourly turns", mutate: set("spec.wake.maxTurnsPerHour", int64(7)), reject: true},
		{name: "too many daily turns", mutate: set("spec.wake.maxTurnsPerDay", int64(49)), reject: true},
		{name: "zero turn timeout", mutate: set("spec.wake.turnTimeout", "0s"), reject: true},
		{name: "long turn timeout", mutate: set("spec.wake.turnTimeout", "61m"), reject: true},
		{name: "malformed turn timeout", mutate: set("spec.wake.turnTimeout", "soon"), reject: true},
		{name: "rotation without room for a reply", mutate: set("spec.continuity.rotateAtMessages", int64(1)), reject: true},
		{name: "short epoch age", mutate: set("spec.continuity.maxAge", "59m"), reject: true},
		{name: "negative retention", mutate: set("spec.continuity.retainEpochs", int64(-1)), reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object := teammateObject()
			if tc.mutate != nil {
				tc.mutate(object)
			}
			schemaErrs := schema.errors(t, object, nil)
			teammate, decodeErr := decodeTeammate(t, object)
			if tc.reject {
				require.NotEmpty(t, schemaErrs)
				if decodeErr == nil {
					require.NotEmpty(t, ValidateTeammate(teammate))
				}
				return
			}
			require.Empty(t, schemaErrs)
			require.NoError(t, decodeErr)
			require.Empty(t, ValidateTeammate(teammate))
		})
	}
}

func TestTeammateReservedFieldsAreRejectedWithoutStrictValidation(t *testing.T) {
	schema := loadTeammateSchema(t)
	for _, path := range []string{
		"spec.autonomy",
		"spec.accountableFor",
		"spec.identity",
		"spec.notify",
		"spec.digest",
		"spec.channels.home",
		"spec.channels.delegates",
		"spec.purview.taskTemplates",
		"spec.purview.maxActiveTasks",
		"spec.purview.commitAuthor",
	} {
		t.Run(path, func(t *testing.T) {
			leaf := path[strings.LastIndex(path, ".")+1:]
			for _, value := range []any{
				map[string]any{}, map[string]any{"name": "value"}, "value", "", int64(0), int64(1), false, true,
				[]any{}, []any{"value"},
			} {
				object := teammateObject()
				setTeammateField(object, path, value)
				require.Contains(t, schema.errors(t, object, nil), leaf, "value %#v", value)
				require.Contains(t, schema.errors(t, object, teammateObject()), leaf, "updated value %#v", value)

				teammate, err := decodeTeammate(t, object)
				if _, isObject := value.(map[string]any); !isObject {
					require.Error(t, err, "value %#v", value)
					continue
				}
				require.NoError(t, err)
				errs := ValidateTeammate(teammate)
				require.Len(t, errs, 1)
				require.Equal(t, path, errs[0].Field)
			}
		})
	}
}

func TestTeammateIdentityIsImmutable(t *testing.T) {
	schema := loadTeammateSchema(t)
	for _, tc := range []struct {
		path   string
		value  any
		reject bool
	}{
		{path: "spec.owner.issuer", value: "https://other.example.org", reject: true},
		{path: "spec.owner.subject", value: "4128", reject: true},
		{path: "spec.owner.username", value: "sam", reject: true},
		{path: "spec.agentRef.name", value: "other-reader", reject: true},
		{path: "spec.serviceAccountName", value: "other-reader", reject: true},
		{path: "spec.suspend", value: true},
		{path: "spec.displayName", value: "Renamed teammate"},
		{path: "spec.charter.digest", value: "sha256:" + strings.Repeat("b", 64)},
		{path: "spec.purview.tools", value: []any{}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			object := teammateObject()
			setTeammateField(object, tc.path, tc.value)
			updated, err := decodeTeammate(t, object)
			require.NoError(t, err)
			previous, err := decodeTeammate(t, teammateObject())
			require.NoError(t, err)
			schemaErrs := schema.errors(t, object, teammateObject())
			errs := ValidateTeammateUpdate(updated, previous)
			if tc.reject {
				require.Contains(t, schemaErrs, "is immutable")
				require.NotEmpty(t, errs)
				return
			}
			require.Empty(t, schemaErrs)
			require.Empty(t, errs)
		})
	}
}

func TestTeammateUpdateAllowsStoppingAnInvalidObject(t *testing.T) {
	previous, err := decodeTeammate(t, teammateObject())
	require.NoError(t, err)
	previous.Spec.Wake.TimeZone = "Unknown/Zone"
	require.NotEmpty(t, ValidateTeammate(previous))

	finalizing := *previous
	finalizing.Finalizers = nil
	require.Empty(t, ValidateTeammateUpdate(&finalizing, previous))

	suspended := *previous
	suspended.Spec.Suspend = true
	require.Empty(t, ValidateTeammateUpdate(&suspended, previous))

	renamed := suspended
	renamed.Spec.DisplayName = "Renamed teammate"
	require.NotEmpty(t, ValidateTeammateUpdate(&renamed, previous))
}

func TestTeammateValidationChecksWhatTheSchemaCannot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*TeammateSpec)
		field  string
	}{
		{name: "minute out of range", mutate: func(s *TeammateSpec) { s.Wake.Schedule = "99 * * * *" }, field: "spec.wake.schedule"},
		{name: "date that never occurs", mutate: func(s *TeammateSpec) { s.Wake.Schedule = "0 0 31 2 *" }, field: "spec.wake.schedule"},
		{name: "unknown time zone", mutate: func(s *TeammateSpec) { s.Wake.TimeZone = "Unknown/Zone" }, field: "spec.wake.timeZone"},
		{name: "duplicate monitor", mutate: func(s *TeammateSpec) { s.Purview.Monitors = []string{"project", "project"} }, field: "spec.purview.monitors[1]"},
		{name: "duplicate tool", mutate: func(s *TeammateSpec) { s.Purview.Tools = []string{"status", "status"} }, field: "spec.purview.tools[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			teammate, err := decodeTeammate(t, teammateObject())
			require.NoError(t, err)
			tc.mutate(&teammate.Spec)
			errs := ValidateTeammate(teammate)
			require.Len(t, errs, 1)
			require.Equal(t, tc.field, errs[0].Field)
		})
	}
}

func TestTeammateDefaultsMatchTheSchema(t *testing.T) {
	schema := loadTeammateSchema(t)
	minimal := teammateObject()
	for _, path := range []string{"spec.purview", "spec.channels", "spec.wake", "spec.continuity", "spec.suspend"} {
		removeTeammateField(minimal, path)
	}
	fromCode, err := decodeTeammate(t, minimal)
	require.NoError(t, err)
	DefaultTeammateSpec(&fromCode.Spec)

	defaulted := runtime.DeepCopyJSON(minimal)
	defaulting.Default(defaulted, schema.structural)
	fromSchema, err := decodeTeammate(t, defaulted)
	require.NoError(t, err)

	require.Equal(t, fromSchema.Spec, fromCode.Spec)
	require.Empty(t, schema.errors(t, minimal, nil))
	require.Empty(t, ValidateTeammate(fromCode))
	require.Equal(t, int32(30), *fromCode.Spec.Channels.MaxMessagesPerSenderPerHour)
	require.Equal(t, "UTC", fromCode.Spec.Wake.TimeZone)
	require.Empty(t, fromCode.Spec.Wake.Schedule)
	require.Equal(t, int32(6), *fromCode.Spec.Wake.MaxTurnsPerHour)
	require.Equal(t, int32(48), *fromCode.Spec.Wake.MaxTurnsPerDay)
	require.Equal(t, 15*time.Minute, fromCode.Spec.Wake.TurnTimeout.Duration)
	require.Equal(t, int32(40), *fromCode.Spec.Continuity.RotateAtMessages)
	require.Equal(t, 168*time.Hour, fromCode.Spec.Continuity.MaxAge.Duration)
	require.Equal(t, int32(4), *fromCode.Spec.Continuity.RetainEpochs)
	require.False(t, fromCode.Spec.Suspend)
}

func TestTeammateDefaultsKeepExplicitValues(t *testing.T) {
	zero, hour := int32(0), metav1.Duration{Duration: time.Hour}
	spec := TeammateSpec{
		Wake:       TeammateWake{TimeZone: "Europe/Paris", TurnTimeout: &hour},
		Continuity: TeammateContinuity{RetainEpochs: &zero},
	}
	DefaultTeammateSpec(&spec)
	require.Equal(t, "Europe/Paris", spec.Wake.TimeZone)
	require.Equal(t, time.Hour, spec.Wake.TurnTimeout.Duration)
	require.Equal(t, int32(0), *spec.Continuity.RetainEpochs)
}

func TestTeammateStatusSchema(t *testing.T) {
	schema := loadTeammateSchema(t)
	object := teammateObject()
	object["status"] = map[string]any{
		"observedGeneration": int64(3), "teammateUID": "teammate-uid", "agentUID": "agent-uid",
		"serviceAccountUID": "account-uid", "claimGeneration": int64(2), "stopGeneration": int64(1),
		"epoch": int64(4), "lastWakeTime": "2026-12-13T09:00:00Z", "queued": int64(2), "activeEntryID": "entry-1",
		"conditions": []any{map[string]any{
			"type": TeammateConditionReady, "status": "False", "reason": TeammateReasonInUse,
			"message": "The Agent is in use.", "lastTransitionTime": "2026-12-13T09:00:00Z",
		}},
	}
	require.Empty(t, schema.errors(t, object, nil))
	teammate, err := decodeTeammate(t, object)
	require.NoError(t, err)
	require.Equal(t, int64(3), teammate.Status.ObservedGeneration)
	require.Equal(t, "teammate-uid", teammate.Status.TeammateUID)
	require.Equal(t, "agent-uid", teammate.Status.AgentUID)
	require.Equal(t, "account-uid", teammate.Status.ServiceAccountUID)
	require.Equal(t, int64(2), teammate.Status.ClaimGeneration)
	require.Equal(t, int64(1), teammate.Status.StopGeneration)
	require.Equal(t, int64(4), teammate.Status.Epoch)
	require.Equal(t, int64(2), teammate.Status.Queued)
	require.Equal(t, "entry-1", teammate.Status.ActiveEntryID)
	require.NotNil(t, teammate.Status.LastWakeTime)
	require.Len(t, teammate.Status.Conditions, 1)

	setTeammateField(object, "status.queued", int64(-1))
	require.Contains(t, schema.errors(t, object, nil), "queued")
}

func TestTeammateIsRegistered(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, AddToScheme(scheme))
	require.True(t, scheme.Recognizes(GroupVersion.WithKind("Teammate")))
	require.True(t, scheme.Recognizes(GroupVersion.WithKind("TeammateList")))
}

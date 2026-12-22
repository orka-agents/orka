package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"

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

var delegatingTaskTypes = []TaskType{TaskTypeAgent}

type delegationSchema struct {
	structural *structuralschema.Structural
	openAPI    schemavalidation.SchemaValidator
	rules      *cel.Validator
}

func loadDelegationSchema(t *testing.T) delegationSchema {
	t.Helper()
	task := newTaskSchemaValidator(t)
	openAPI, _, err := schemavalidation.NewSchemaValidator(task.schema)
	require.NoError(t, err)
	rules := cel.NewValidator(task.structural, true, celconfig.PerCallLimit)
	require.NotNil(t, rules)
	return delegationSchema{structural: task.structural, openAPI: openAPI, rules: rules}
}

func (s delegationSchema) stored(object map[string]any) map[string]any {
	stored := runtime.DeepCopyJSON(object)
	pruning.Prune(stored, s.structural, true)
	defaulting.Default(stored, s.structural)
	return stored
}

func (s delegationSchema) errors(t *testing.T, object, previous map[string]any) string {
	t.Helper()
	stored := s.stored(object)
	errs := schemavalidation.ValidateCustomResource(nil, stored, s.openAPI)
	if len(errs) == 0 {
		var old any
		if previous != nil {
			old = s.stored(previous)
		}
		errs, _ = s.rules.Validate(t.Context(), nil, s.structural, stored, old, celconfig.RuntimeCELCostBudget)
	}
	if len(errs) == 0 {
		return ""
	}
	return errs.ToAggregate().Error()
}

func delegationTask(taskType TaskType, budget, usage map[string]any) map[string]any {
	spec := map[string]any{"type": string(taskType)}
	switch taskType {
	case TaskTypeAgent:
		spec["agentRef"] = map[string]any{"name": "coordinator"}
		spec["prompt"] = "Delegate the work"
	case TaskTypeAI:
		spec["ai"] = map[string]any{"prompt": "Delegate the work"}
	case TaskTypeContainer:
		spec["image"] = "registry.example/worker:v1"
	}
	if budget != nil {
		spec["delegationBudget"] = budget
	}
	task := map[string]any{
		"apiVersion": "core.orka.ai/v1alpha1",
		"kind":       "Task",
		"metadata":   map[string]any{"name": "parent", "namespace": "team-a"},
		"spec":       spec,
	}
	if usage != nil {
		task["status"] = map[string]any{"phase": string(TaskPhaseRunning), "delegationUsage": usage}
	}
	return task
}

func delegationLimits(tasks, turns int64) map[string]any {
	return map[string]any{"maxChildTasks": tasks, "maxChildTurns": turns}
}

func delegationCharges(tasks, turns int64) map[string]any {
	return map[string]any{"childTasks": tasks, "childTurns": turns}
}

func requireDelegationVerdict(t *testing.T, errs string, rejected bool) {
	t.Helper()
	if !rejected {
		require.Empty(t, errs)
		return
	}
	require.Contains(t, strings.ToLower(errs), "delegation")
}

func TestTaskDelegationCRDIsAdmissible(t *testing.T) {
	external := loadCRD(t, "core.orka.ai_tasks.yaml")
	apiextensionsv1.SetDefaults_CustomResourceDefinition(&external)
	external.Status.StoredVersions = []string{external.Spec.Versions[0].Name}
	var definition apiextensions.CustomResourceDefinition
	require.NoError(t, apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&external, &definition, nil))
	require.Empty(t, apiextensionsvalidation.ValidateCustomResourceDefinition(t.Context(), &definition))
}

func TestTaskDelegationSchemaShape(t *testing.T) {
	root := loadCRD(t, "core.orka.ai_tasks.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, tc := range []struct {
		parent, field string
		counters      []string
	}{
		{parent: "spec", field: "delegationBudget", counters: []string{"maxChildTasks", "maxChildTurns"}},
		{parent: "status", field: "delegationUsage", counters: []string{"childTasks", "childTurns"}},
	} {
		t.Run(tc.parent+"."+tc.field, func(t *testing.T) {
			parent := root.Properties[tc.parent]
			require.Contains(t, parent.Properties, tc.field)
			require.NotContains(t, parent.Required, tc.field)
			schema := parent.Properties[tc.field]
			require.Equal(t, "object", schema.Type)
			require.Nil(t, schema.Default)
			require.ElementsMatch(t, tc.counters, schema.Required)
			require.Len(t, schema.Properties, len(tc.counters))
			for _, counter := range tc.counters {
				property := schema.Properties[counter]
				require.Equal(t, "integer", property.Type, counter)
				require.Equal(t, "int32", property.Format, counter)
				require.Nil(t, property.Default, counter)
			}
		})
	}
}

func TestTaskDelegationBudgetAdmission(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, tc := range []struct {
		name     string
		budget   map[string]any
		rejected bool
	}{
		{name: "absent"},
		{name: "no delegation", budget: delegationLimits(0, 0)},
		{name: "one turn", budget: delegationLimits(1, 1)},
		{name: "ordinary", budget: delegationLimits(4, 40)},
		{name: "one turn per task", budget: delegationLimits(128, 128)},
		{name: "both maximums", budget: delegationLimits(128, 128000)},
		{name: "too many tasks", budget: delegationLimits(129, 128000), rejected: true},
		{name: "too many turns", budget: delegationLimits(128, 128001), rejected: true},
		{name: "fewer turns than tasks", budget: delegationLimits(4, 3), rejected: true},
		{name: "tasks without turns", budget: delegationLimits(1, 0), rejected: true},
		{name: "turns without tasks", budget: delegationLimits(0, 1), rejected: true},
		{name: "negative tasks", budget: delegationLimits(-1, 1), rejected: true},
		{name: "negative turns", budget: delegationLimits(1, -1), rejected: true},
		{name: "negative pair", budget: delegationLimits(-1, -1), rejected: true},
		{name: "empty", budget: map[string]any{}, rejected: true},
		{name: "missing turns", budget: map[string]any{"maxChildTasks": int64(1)}, rejected: true},
		{name: "missing tasks", budget: map[string]any{"maxChildTurns": int64(1)}, rejected: true},
		{name: "missing turns on a zero limit", budget: map[string]any{"maxChildTasks": int64(0)}, rejected: true},
		{name: "text limit", budget: map[string]any{"maxChildTasks": "4", "maxChildTurns": int64(40)}, rejected: true},
	} {
		for _, taskType := range delegatingTaskTypes {
			t.Run(string(taskType)+"/"+tc.name, func(t *testing.T) {
				requireDelegationVerdict(t, schema.errors(t, delegationTask(taskType, tc.budget, nil), nil), tc.rejected)
			})
		}
	}
}

func TestTaskDelegationBudgetRefusesContainerTasks(t *testing.T) {
	schema := loadDelegationSchema(t)
	require.Empty(t, schema.errors(t, delegationTask(TaskTypeContainer, nil, nil), nil))
	require.NotEmpty(t, schema.errors(t, delegationTask(TaskTypeAI, delegationLimits(1, 1), nil), nil))
	scheduled := delegationTask(TaskTypeAgent, delegationLimits(1, 1), nil)
	scheduled["spec"].(map[string]any)["schedule"] = "0 * * * *"
	require.NotEmpty(t, schema.errors(t, scheduled, nil))
	for name, budget := range map[string]map[string]any{
		"no delegation": delegationLimits(0, 0),
		"ordinary":      delegationLimits(4, 40),
	} {
		t.Run(name, func(t *testing.T) {
			requireDelegationVerdict(t, schema.errors(t, delegationTask(TaskTypeContainer, budget, nil), nil), true)
		})
	}
}

func TestTaskDelegationFieldsStayAbsentByDefault(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, taskType := range []TaskType{TaskTypeAI, TaskTypeAgent, TaskTypeContainer} {
		t.Run(string(taskType), func(t *testing.T) {
			task := delegationTask(taskType, nil, nil)
			task["status"] = map[string]any{"phase": string(TaskPhaseRunning)}
			stored := schema.stored(task)
			require.NotContains(t, stored["spec"], "delegationBudget")
			require.NotContains(t, stored["status"], "delegationUsage")

			finished := runtime.DeepCopyJSON(task)
			finished["status"] = map[string]any{"phase": string(TaskPhaseSucceeded)}
			require.Empty(t, schema.errors(t, finished, task))
		})
	}
}

func TestTaskDelegationBudgetIsImmutable(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, tc := range []struct {
		name     string
		from, to map[string]any
		rejected bool
	}{
		{name: "stays absent"},
		{name: "stays zero", from: delegationLimits(0, 0), to: delegationLimits(0, 0)},
		{name: "stays positive", from: delegationLimits(4, 40), to: delegationLimits(4, 40)},
		{name: "added", to: delegationLimits(4, 40), rejected: true},
		{name: "zero added", to: delegationLimits(0, 0), rejected: true},
		{name: "removed", from: delegationLimits(4, 40), rejected: true},
		{name: "zero removed", from: delegationLimits(0, 0), rejected: true},
		{name: "tasks raised", from: delegationLimits(4, 40), to: delegationLimits(5, 40), rejected: true},
		{name: "tasks lowered", from: delegationLimits(4, 40), to: delegationLimits(3, 40), rejected: true},
		{name: "turns raised", from: delegationLimits(4, 40), to: delegationLimits(4, 41), rejected: true},
		{name: "turns lowered", from: delegationLimits(4, 40), to: delegationLimits(4, 39), rejected: true},
		{name: "zero opened", from: delegationLimits(0, 0), to: delegationLimits(4, 40), rejected: true},
		{name: "positive closed", from: delegationLimits(4, 40), to: delegationLimits(0, 0), rejected: true},
	} {
		for _, taskType := range delegatingTaskTypes {
			t.Run(string(taskType)+"/"+tc.name, func(t *testing.T) {
				previous := delegationTask(taskType, tc.from, nil)
				require.Empty(t, schema.errors(t, previous, nil))
				updated := delegationTask(taskType, tc.to, nil)
				updated["spec"].(map[string]any)["priority"] = int64(700)
				requireDelegationVerdict(t, schema.errors(t, updated, previous), tc.rejected)
			})
		}
	}
}

func TestTaskDelegationBudgetSurvivesSpecRemoval(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, taskType := range delegatingTaskTypes {
		for name, usage := range map[string]map[string]any{
			"unused":  nil,
			"charged": delegationCharges(1, 10),
		} {
			t.Run(string(taskType)+"/"+name, func(t *testing.T) {
				previous := delegationTask(taskType, delegationLimits(4, 40), usage)
				require.Empty(t, schema.errors(t, previous, nil))
				updated := runtime.DeepCopyJSON(previous)
				delete(updated, "spec")
				require.NotEmpty(t, schema.errors(t, updated, previous))
			})
		}
	}
}

func TestTaskDelegationUsageTransitions(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, tc := range []struct {
		name     string
		from, to map[string]any
		rejected bool
	}{
		{name: "nothing charged"},
		{name: "first charge", to: delegationCharges(1, 10)},
		{name: "first charge takes everything", to: delegationCharges(4, 40)},
		{name: "unchanged", from: delegationCharges(1, 10), to: delegationCharges(1, 10)},
		{name: "next charge", from: delegationCharges(1, 10), to: delegationCharges(2, 11)},
		{name: "last charge", from: delegationCharges(3, 30), to: delegationCharges(4, 40)},
		{name: "unchanged at the limit", from: delegationCharges(4, 40), to: delegationCharges(4, 40)},
		{name: "starts at zero", to: delegationCharges(0, 0), rejected: true},
		{name: "zero tasks", to: delegationCharges(0, 1), rejected: true},
		{name: "zero turns", to: delegationCharges(1, 0), rejected: true},
		{name: "negative tasks", to: delegationCharges(-1, 10), rejected: true},
		{name: "negative turns", to: delegationCharges(1, -10), rejected: true},
		{name: "empty", to: map[string]any{}, rejected: true},
		{name: "missing turns", to: map[string]any{"childTasks": int64(1)}, rejected: true},
		{name: "missing tasks", to: map[string]any{"childTurns": int64(10)}, rejected: true},
		{name: "too many tasks", from: delegationCharges(4, 30), to: delegationCharges(5, 40), rejected: true},
		{name: "too many turns", from: delegationCharges(3, 40), to: delegationCharges(4, 41), rejected: true},
		{name: "first charge over the limit", to: delegationCharges(1, 41), rejected: true},
		{name: "reset", from: delegationCharges(2, 20), to: delegationCharges(0, 0), rejected: true},
		{name: "refund", from: delegationCharges(2, 20), to: delegationCharges(1, 10), rejected: true},
		{name: "tasks refunded", from: delegationCharges(2, 20), to: delegationCharges(1, 20), rejected: true},
		{name: "turns refunded", from: delegationCharges(2, 20), to: delegationCharges(2, 19), rejected: true},
		{name: "turns refunded by a new charge", from: delegationCharges(2, 20), to: delegationCharges(3, 19), rejected: true},
		{name: "tasks refunded by a new charge", from: delegationCharges(2, 20), to: delegationCharges(1, 30), rejected: true},
		{name: "counter removed", from: delegationCharges(2, 20), to: map[string]any{"childTasks": int64(2)}, rejected: true},
		{name: "usage removed", from: delegationCharges(2, 20), rejected: true},
	} {
		for _, taskType := range delegatingTaskTypes {
			t.Run(string(taskType)+"/"+tc.name, func(t *testing.T) {
				previous := delegationTask(taskType, delegationLimits(4, 40), tc.from)
				require.Empty(t, schema.errors(t, previous, nil))
				updated := delegationTask(taskType, delegationLimits(4, 40), tc.to)
				status, ok := updated["status"].(map[string]any)
				if !ok {
					status = map[string]any{}
					updated["status"] = status
				}
				status["phase"] = string(TaskPhaseSucceeded)
				requireDelegationVerdict(t, schema.errors(t, updated, previous), tc.rejected)
			})
		}
	}
}

func TestTaskDelegationUsageSurvivesStatusRemoval(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, taskType := range delegatingTaskTypes {
		t.Run(string(taskType), func(t *testing.T) {
			previous := delegationTask(taskType, delegationLimits(4, 40), delegationCharges(1, 10))
			require.Empty(t, schema.errors(t, previous, nil))
			requireDelegationVerdict(t, schema.errors(t, delegationTask(taskType, delegationLimits(4, 40), nil), previous), true)
		})
	}
}

func TestTaskDelegationUsageRequiresAPositiveBudget(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, taskType := range delegatingTaskTypes {
		for name, budget := range map[string]map[string]any{
			"absent":        nil,
			"no delegation": delegationLimits(0, 0),
		} {
			t.Run(string(taskType)+"/"+name, func(t *testing.T) {
				previous := delegationTask(taskType, budget, nil)
				require.Empty(t, schema.errors(t, previous, nil))
				charged := delegationTask(taskType, budget, delegationCharges(1, 1))
				requireDelegationVerdict(t, schema.errors(t, charged, previous), true)
			})
		}
	}
}

func TestTaskDelegationJSON(t *testing.T) {
	encoded, err := json.Marshal(Task{Spec: TaskSpec{Type: TaskTypeAI}})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "delegation")
	var absent Task
	require.NoError(t, json.Unmarshal(encoded, &absent))
	require.Nil(t, absent.Spec.DelegationBudget)
	require.Nil(t, absent.Status.DelegationUsage)

	encoded, err = json.Marshal(DelegationBudget{})
	require.NoError(t, err)
	require.JSONEq(t, `{"maxChildTasks":0,"maxChildTurns":0}`, string(encoded))
	encoded, err = json.Marshal(DelegationUsage{})
	require.NoError(t, err)
	require.JSONEq(t, `{"childTasks":0,"childTurns":0}`, string(encoded))

	encoded, err = json.Marshal(TaskSpec{Type: TaskTypeAgent, DelegationBudget: &DelegationBudget{}})
	require.NoError(t, err)
	var prohibited TaskSpec
	require.NoError(t, json.Unmarshal(encoded, &prohibited))
	require.Equal(t, &DelegationBudget{}, prohibited.DelegationBudget)

	var decoded Task
	require.NoError(t, json.Unmarshal([]byte(`{
		"spec": {"type": "agent", "delegationBudget": {"maxChildTasks": 4, "maxChildTurns": 40}},
		"status": {"delegationUsage": {"childTasks": 1, "childTurns": 10}}
	}`), &decoded))
	require.NotNil(t, decoded.Spec.DelegationBudget)
	require.Equal(t, int32(4), decoded.Spec.DelegationBudget.MaxChildTasks)
	require.Equal(t, int32(40), decoded.Spec.DelegationBudget.MaxChildTurns)
	require.NotNil(t, decoded.Status.DelegationUsage)
	require.Equal(t, int32(1), decoded.Status.DelegationUsage.ChildTasks)
	require.Equal(t, int32(10), decoded.Status.DelegationUsage.ChildTurns)
}

func TestTaskDelegationDeepCopy(t *testing.T) {
	original := &Task{
		Spec:   TaskSpec{DelegationBudget: &DelegationBudget{MaxChildTasks: 4, MaxChildTurns: 40}},
		Status: TaskStatus{DelegationUsage: &DelegationUsage{ChildTasks: 1, ChildTurns: 10}},
	}
	copied := original.DeepCopy()
	require.Equal(t, original, copied)
	copied.Spec.DelegationBudget.MaxChildTasks = 5
	copied.Status.DelegationUsage.ChildTasks = 2
	require.Equal(t, int32(4), original.Spec.DelegationBudget.MaxChildTasks)
	require.Equal(t, int32(1), original.Status.DelegationUsage.ChildTasks)
}

func TestTypedTaskDelegationFitsTheSchema(t *testing.T) {
	schema := loadDelegationSchema(t)
	for _, tc := range []struct {
		name     string
		budget   *DelegationBudget
		usage    *DelegationUsage
		rejected bool
	}{
		{name: "absent"},
		{name: "no delegation", budget: &DelegationBudget{}},
		{name: "unused", budget: &DelegationBudget{MaxChildTasks: 4, MaxChildTurns: 40}},
		{name: "charged", budget: &DelegationBudget{MaxChildTasks: 4, MaxChildTurns: 40}, usage: &DelegationUsage{ChildTasks: 1, ChildTurns: 10}},
		{name: "empty usage", budget: &DelegationBudget{MaxChildTasks: 4, MaxChildTurns: 40}, usage: &DelegationUsage{}, rejected: true},
	} {
		for _, taskType := range delegatingTaskTypes {
			t.Run(string(taskType)+"/"+tc.name, func(t *testing.T) {
				object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&Task{
					TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "Task"},
					ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "team-a"},
					Spec:       TaskSpec{Type: taskType, DelegationBudget: tc.budget},
					Status:     TaskStatus{Phase: TaskPhaseRunning, DelegationUsage: tc.usage},
				})
				require.NoError(t, err)
				requireDelegationVerdict(t, schema.errors(t, object, nil), tc.rejected)
			})
		}
	}
}

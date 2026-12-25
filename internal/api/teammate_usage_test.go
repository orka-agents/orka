package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/usage"
)

const teammateUsageTurn = teammateTurnNamePrefix + "0123456789abcdef0123456789abcdef"

type teammateUsageFixture struct {
	h        *Handlers
	verifier *fakeTeammateTurnVerifier
	gets     int
	lists    int
	fail     error
}

func newTeammateUsageFixture(tasks ...client.Object) *teammateUsageFixture {
	f := &teammateUsageFixture{verifier: &fakeTeammateTurnVerifier{}}
	kube := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(tasks...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			f.gets++
			if f.fail != nil {
				return f.fail
			}
			return c.Get(ctx, key, object, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			f.lists++
			if f.fail != nil {
				return f.fail
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	f.h = &Handlers{client: kube, teammateTurns: f.verifier}
	return f
}

func (f *teammateUsageFixture) hide(t *testing.T, caller *UserInfo, data *store.UsageData, teams ...string) error {
	t.Helper()
	f.gets, f.lists = 0, 0
	var hideErr error
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, caller)
		hideErr = f.h.hideTeammateUsage(c, teams, data)
		return c.SendStatus(fiber.StatusNoContent)
	})
	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil), testRequestConfig)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusNoContent, response.StatusCode)
	return hideErr
}

func teammateUsageRow(name, uid string) store.UsageTask {
	return store.UsageTask{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: uid, TaskName: name}
}

func teammateUsageRows(count int) []store.UsageTask {
	rows := make([]store.UsageTask, count)
	for i := range rows {
		name := fmt.Sprintf("ordinary-%03d", i)
		rows[i] = teammateUsageRow(name, name+"-uid")
	}
	return rows
}

func TestTeammateUsageStaysPrivateAfterTheTurnTaskIsDeleted(t *testing.T) {
	t.Parallel()
	data := usageLoadData(1)
	at := data.Works[0].StartedAt
	row := teammateUsageRow(teammateUsageTurn, teammateTestUID)
	row.TeammateTurn = true
	row.Phase, row.StartedAt = "Succeeded", at
	data.Tasks = append(data.Tasks, row)
	data.Observations = append(data.Observations, store.UsageObservation{
		Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: teammateTestUID, ID: "turn-call", CounterID: "turn-call",
		Scope: store.UsageScopeCall, Source: store.UsageSourceProvider, Model: "model", InputTokens: new(int64(7654)), OutputTokens: new(int64(0)),
		Complete: true, Status: store.UsageStatusCompleted, ObservedAt: at,
	})
	h := newUsageLoadHarness(&usageCountingStore{data: data})
	h.handlers.teammateTurns = &fakeTeammateTurnVerifier{}
	check := func(state string, visible map[string]bool) {
		t.Helper()
		for _, caller := range []string{"person:alice", "person:bob", usageHarnessOperator} {
			body := h.get(t, caller, "/usage?from=2000-01-01")
			detail := h.get(t, caller, "/usage/other/unassociated?from=2000-01-01")
			require.Equal(t, visible[caller], usageReportHasNumber(t, body, 7674), "%s %s", state, caller)
			require.NotContains(t, detail, `"teammateTurn"`)
			require.Equal(t, visible[caller], usageReportHasNumber(t, detail, 7654), "%s %s", state, caller)
			for _, private := range []string{teammateTestUID, teammateUsageTurn} {
				require.Equal(t, visible[caller], strings.Contains(detail, private), "%s %s", state, caller)
			}
			var report usage.Report
			require.NoError(t, json.Unmarshal([]byte(body), &report))
			require.Len(t, report.Works, 1, "ordinary work stays visible")
		}
	}
	turn := markTeammateTurn(teammateTestTask(teammateUsageTurn, teammateTestUID))
	require.NoError(t, h.handlers.client.Create(t.Context(), turn))
	check("live", map[string]bool{"person:alice": true})

	require.NoError(t, h.handlers.client.Delete(t.Context(), turn))
	check("deleted", nil)

	replacement := markTeammateTurn(teammateTestTask(teammateUsageTurn, "replacement-uid"))
	require.NoError(t, h.handlers.client.Create(t.Context(), replacement))
	check("replaced", nil)
}

func TestTeammateUsageFailsClosedOnUnprovenTurns(t *testing.T) {
	t.Parallel()
	const uid = "reported-uid"
	mutated := func(mutate func(*corev1alpha1.Task)) *corev1alpha1.Task {
		task := teammateTestTask("ordinary", uid)
		mutate(task)
		return task
	}
	for _, test := range []struct {
		name   string
		row    string
		task   *corev1alpha1.Task
		denied bool
		hidden bool
	}{
		{name: "ordinary Task", row: "ordinary", task: teammateTestTask("ordinary", uid)},
		{name: "deleted ordinary Task", row: "ordinary"},
		{name: "replaced ordinary Task", row: "ordinary", task: markTeammateTurn(teammateTestTask("ordinary", "other-uid"))},
		{name: "owned turn", row: teammateUsageTurn, task: markTeammateTurn(teammateTestTask(teammateUsageTurn, uid))},
		{name: "owned turn with another name", row: "ordinary", task: markTeammateTurn(teammateTestTask("ordinary", uid))},
		{name: "deleted turn", row: teammateUsageTurn, hidden: true},
		{name: "refused turn", row: teammateUsageTurn, task: markTeammateTurn(teammateTestTask(teammateUsageTurn, uid)), denied: true, hidden: true},
		{name: "turn name without provenance", row: teammateUsageTurn, task: teammateTestTask(teammateUsageTurn, uid), hidden: true},
		{name: "forged label", row: "ordinary", hidden: true, task: mutated(func(task *corev1alpha1.Task) {
			task.Labels = map[string]string{teammateTaskLabel: "helper"}
		})},
		{name: "forged entry", row: "ordinary", hidden: true, task: mutated(func(task *corev1alpha1.Task) {
			task.Annotations = map[string]string{teammateEntryAnnotation: "entry-1"}
		})},
		{name: "forged owner", row: "ordinary", hidden: true, task: mutated(func(task *corev1alpha1.Task) {
			markTeammateTurn(task)
			task.Labels, task.Annotations = nil, nil
		})},
	} {
		for _, large := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/large=%t", test.name, large), func(t *testing.T) {
				var objects []client.Object
				if test.task != nil {
					objects = append(objects, test.task.DeepCopy())
				}
				f := newTeammateUsageFixture(objects...)
				if test.denied {
					f.verifier.allow = func(int) (bool, error) { return true, errors.New("store unavailable") }
				}
				data := store.UsageData{Tasks: []store.UsageTask{teammateUsageRow(test.row, uid)}}
				if large {
					data.Tasks = append(data.Tasks, teammateUsageRows(teammateUsageMaxGets)...)
				}
				require.NoError(t, f.hide(t, oidcUser("alice"), &data, "default"))
				require.Equal(t, test.hidden, data.HiddenTasks["default/"+uid])
				if !test.hidden {
					require.Empty(t, data.HiddenTasks)
				} else {
					require.Len(t, data.HiddenTasks, 1)
				}
				require.Equal(t, large, f.lists == 1)
				require.Equal(t, !large, f.gets == 1)
			})
		}
	}
}

func TestTeammateUsageReadsOnlyTasksThatNeedADecision(t *testing.T) {
	t.Parallel()
	objects := make([]client.Object, 0, 2*teammateUsageMaxGets)
	for i := range 2 * teammateUsageMaxGets {
		task := teammateTestTask(fmt.Sprintf("unreported-%03d", i), "")
		task.UID = types.UID(task.Name)
		objects = append(objects, task)
	}
	f := newTeammateUsageFixture(objects...)
	unnamed := teammateUsageRows(1)
	unnamed[0].TaskName = ""
	hidden := map[string]bool{}
	for _, row := range teammateUsageRows(teammateUsageMaxGets) {
		hidden["default/"+row.TaskUID] = true
	}
	for _, test := range []struct {
		name        string
		caller      *UserInfo
		tasks       []store.UsageTask
		hidden      map[string]bool
		gets, lists int
	}{
		{name: "empty report", caller: oidcUser("alice")},
		{name: "small report", caller: oidcUser("alice"), tasks: teammateUsageRows(3), gets: 3},
		{name: "largest report read by name", caller: teammateTestServiceAccount(), tasks: teammateUsageRows(teammateUsageMaxGets), gets: teammateUsageMaxGets},
		{name: "large report", caller: oidcUser("alice"), tasks: teammateUsageRows(teammateUsageMaxGets + 1), lists: 1},
		{name: "row without a name", caller: oidcUser("alice"), tasks: unnamed, lists: 1},
		{name: "rows already hidden", caller: oidcUser("alice"), tasks: teammateUsageRows(teammateUsageMaxGets + 1), hidden: hidden, gets: 1},
		{name: "turn that a service account cannot own", caller: teammateTestServiceAccount(), tasks: []store.UsageTask{teammateUsageRow(teammateUsageTurn, "turn")}},
		{name: "turn that a context token cannot own", caller: teammateTestContextToken(), tasks: []store.UsageTask{teammateUsageRow(teammateUsageTurn, "turn")}},
		{name: "turn that a person may own", caller: oidcUser("alice"), tasks: []store.UsageTask{teammateUsageRow(teammateUsageTurn, "turn")}, gets: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := store.UsageData{Tasks: test.tasks, HiddenTasks: test.hidden}
			require.NoError(t, f.hide(t, test.caller, &data, "default", "idle"))
			require.Equal(t, test.gets, f.gets)
			require.Equal(t, test.lists, f.lists)
			for _, row := range test.tasks {
				key := row.Namespace + "/" + row.TaskUID
				require.Equal(t, test.hidden[key] || row.TaskName == teammateUsageTurn, data.HiddenTasks[key], key)
			}
		})
	}
	require.Empty(t, f.verifier.turns)
}

func TestTeammateUsageStaysHiddenWhileTeammatesAreDisabled(t *testing.T) {
	t.Parallel()
	f := newTeammateUsageFixture(
		markTeammateTurn(teammateTestTask(teammateUsageTurn, teammateTestUID)), markTeammateTurn(teammateTestTask("marked", "marked-uid")),
	)
	f.h.teammateTurns = nil
	data := store.UsageData{Tasks: []store.UsageTask{teammateUsageRow(teammateUsageTurn, teammateTestUID), teammateUsageRow("marked", "marked-uid")}}
	require.NoError(t, f.hide(t, oidcUser("alice"), &data, "default"))
	require.Equal(t, map[string]bool{"default/" + teammateTestUID: true, "default/marked-uid": true}, data.HiddenTasks)
}

func TestTeammateUsageDecidesEachNamespaceSeparately(t *testing.T) {
	t.Parallel()
	turn := markTeammateTurn(teammateTestTask(teammateUsageTurn, "shared-uid"))
	f := newTeammateUsageFixture(turn)
	other := teammateUsageRow(teammateUsageTurn, "shared-uid")
	other.Namespace = "other"
	unlisted := teammateUsageRow(teammateUsageTurn, "shared-uid")
	unlisted.Namespace = "unlisted"
	data := store.UsageData{Tasks: []store.UsageTask{teammateUsageRow(teammateUsageTurn, "shared-uid"), other, unlisted}}
	require.NoError(t, f.hide(t, oidcUser("alice"), &data, "default", "other"))
	require.Equal(t, map[string]bool{"other/shared-uid": true, "unlisted/shared-uid": true}, data.HiddenTasks)
}

func TestTeammateUsageRefusesTheReportWhenTasksCannotBeRead(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, teammateUsageMaxGets + 1} {
		f := newTeammateUsageFixture()
		f.fail = errors.New("cache unavailable")
		data := store.UsageData{Tasks: teammateUsageRows(count)}
		requireFiberStatus(t, f.hide(t, oidcUser("alice"), &data, "default"), fiber.StatusInternalServerError)
	}
}

func TestTeammateUsagePrivateAcrossProviderNamingSchemes(t *testing.T) {
	t.Parallel()
	f := newTeammateUsageFixture()
	row := teammateUsageRow("provider-specific-name", "deleted")
	row.TeammateTurn = true
	data := store.UsageData{Tasks: []store.UsageTask{row}}
	require.NoError(t, f.hide(t, oidcUser("alice"), &data, "default"))
	require.True(t, data.HiddenTasks["default/deleted"])
}

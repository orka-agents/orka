package api

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	cliclient "github.com/orka-agents/orka/internal/cli/client"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type teammateEventLiveFixture struct {
	*teammateLiveFixture

	mu      sync.Mutex
	callers map[string]authenticationv1.UserInfo
	granted map[string]bool
	reviews []authorizationv1.SubjectAccessReviewSpec
}

func teammateEventGrant() authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{
		Namespace: "default", Verb: "create", Group: corev1alpha1.GroupVersion.Group,
		Resource: "teammates", Subresource: "events", Name: testTeammateName,
	}
}

func newTeammateEventLiveFixture(t *testing.T, limits storagev1.TeammateClaimRequest) *teammateEventLiveFixture {
	t.Helper()
	f := &teammateEventLiveFixture{
		teammateLiveFixture: newTeammateLiveFixture(t, limits),
		callers:             map[string]authenticationv1.UserInfo{},
		granted:             map[string]bool{},
	}
	cluster, ok := f.kube.(client.WithWatch)
	require.True(t, ok)
	f.kube = interceptor.NewClient(cluster, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, ok := obj.(*authenticationv1.TokenReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			caller, known := f.callers[review.Spec.Token]
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: known, User: caller}
			return nil
		},
	})
	f.clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reviews = append(f.reviews, *review.Spec.DeepCopy())
		review.Status.Allowed = f.granted[review.Spec.User] && *review.Spec.ResourceAttributes == teammateEventGrant()
		return true, review, nil
	})
	f.restart(t)
	return f
}

func (f *teammateEventLiveFixture) account(t *testing.T, namespace, name string, granted bool, annotations map[string]string) string {
	t.Helper()
	uid := namespace + "-" + name + "-uid"
	require.NoError(t, f.kube.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace, Name: name, UID: types.UID(uid), Annotations: annotations,
	}}))
	token := "kubernetes-fixture-" + t.Name() + "-" + namespace + "-" + name
	username := serviceAccountUsernamePrefix + namespace + ":" + name
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callers[token] = authenticationv1.UserInfo{Username: username, UID: uid}
	f.granted[username] = granted
	return token
}

func (f *teammateEventLiveFixture) configure(t *testing.T, change func(*corev1alpha1.TeammateSpec)) {
	t.Helper()
	teammate := &corev1alpha1.Teammate{}
	require.NoError(t, f.kube.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: testTeammateName}, teammate))
	change(&teammate.Spec)
	require.NoError(t, f.kube.Update(t.Context(), teammate))
}

func (f *teammateEventLiveFixture) subscribe(t *testing.T, rules ...corev1alpha1.TeammateEventSubscription) {
	t.Helper()
	f.configure(t, func(spec *corev1alpha1.TeammateSpec) { spec.Wake.Events = rules })
}

func (f *teammateEventLiveFixture) post(t *testing.T, token string, changes map[string]any) (int, string) {
	t.Helper()
	return f.request(t, http.MethodPost, testTeammateEventPath, token, teammateEventBody(t, changes), nil)
}

func (f *teammateEventLiveFixture) tryPost(ctx context.Context, token, body string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url+testTeammateEventPath, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(AuthHeader, BearerPrefix+token)
	response, err := f.http.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(response.Body)
	return fmt.Sprintf("%d %s", response.StatusCode, data), err
}

func (f *teammateEventLiveFixture) requireAccepted(t *testing.T, token, id string) {
	t.Helper()
	status, body := f.post(t, token, map[string]any{"id": id})
	require.Equal(t, http.StatusAccepted, status, body)
	require.Empty(t, body)
}

func (f *teammateEventLiveFixture) requireRefused(t *testing.T, token string, changes map[string]any, want int) {
	t.Helper()
	before := f.records(t)
	event := map[string]any{"id": testTeammateEventMarker}
	maps.Copy(event, changes)
	status, body := f.post(t, token, event)
	require.Equal(t, want, status, body)
	requireTeammateEventResponsePrivate(t, body)
	require.Equal(t, before, f.records(t))
	f.requireNoTasks(t)
}

func (f *teammateEventLiveFixture) requireNoTasks(t *testing.T) {
	t.Helper()
	tasks := &corev1alpha1.TaskList{}
	require.NoError(t, f.kube.List(t.Context(), tasks))
	require.Empty(t, tasks.Items)
}

func (f *teammateEventLiveFixture) requireNothingQueued(t *testing.T) {
	t.Helper()
	request := storagev1.TeammateTurnRequest{TeammateScope: f.scope, Action: "claim"}
	claimTeammateLiveTurn(&request)
	_, err := f.inbox.AdvanceTeammateTurn(t.Context(), request)
	require.ErrorIs(t, err, storagev1.ErrNotFound)
}

func (f *teammateEventLiveFixture) records(t *testing.T) map[string][][]string {
	t.Helper()
	records := map[string][][]string{}
	for _, table := range f.rows(t, `SELECT name FROM sqlite_master WHERE type = 'table'`) {
		records[table[0]] = f.rows(t, `SELECT * FROM "`+table[0]+`"`)
	}
	return records
}

func (f *teammateEventLiveFixture) ordinaryRecords(t *testing.T) map[string][][]string {
	t.Helper()
	records := f.records(t)
	maps.DeleteFunc(records, func(table string, _ [][]string) bool { return strings.HasPrefix(table, "teammate_") })
	require.NotEmpty(t, records)
	return records
}

func (f *teammateEventLiveFixture) accessReviews() []authorizationv1.SubjectAccessReviewSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reviews)
}

func (f *teammateEventLiveFixture) wake(t *testing.T, nominal time.Time) storagev1.TeammateReceipt {
	t.Helper()
	receipt, err := f.inbox.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{
		TeammateScope: f.scope, Kind: "wake", ScheduledAt: nominal,
	})
	require.NoError(t, err)
	return receipt
}

func (f *teammateEventLiveFixture) requireWatermark(t *testing.T, nominal int64) {
	t.Helper()
	require.Equal(t, [][]string{{fmt.Sprint(nominal)}}, f.rows(t, `SELECT last_wake_at_ns FROM teammate_claims`))
}

func (f *teammateEventLiveFixture) answer(t *testing.T, reply string) []storagev1.TeammateMessage {
	t.Helper()
	running, replay := f.begin(t)
	f.finish(t, f.stage(t, running, reply))
	return replay
}

func TestTeammateEventIntegrationRetriesConsumeOneEntry(t *testing.T) {
	t.Parallel()
	const reply = "the canary build failed"
	f := newTeammateEventLiveFixture(t, storagev1.TeammateClaimRequest{})
	notifier := f.account(t, "default", testTeammateEventAccount, true, nil)
	f.subscribe(t, newTestTeammateEventRule(nil))
	ordinary := f.ordinaryRecords(t)

	bodies, responses, errs := make([]string, 8), make([]string, 8), make([]error, 8)
	for i := range bodies {
		bodies[i] = teammateEventBody(t, map[string]any{
			"id": testTeammateEventMarker, "time": teammateEventTime(-time.Duration(i) * time.Second),
		})
	}
	var group sync.WaitGroup
	for i := range bodies {
		group.Go(func() { responses[i], errs[i] = f.tryPost(t.Context(), notifier, bodies[i]) })
	}
	group.Wait()
	for i := range bodies {
		require.NoError(t, errs[i])
		require.Equal(t, "202 ", responses[i])
	}
	admitted := f.rows(t, `SELECT r.kind, r.accepted, e.kind, e.state, m.kind, m.role, m.channel, m.sender_method,
			m.sender_issuer, m.sender_subject, m.body
		FROM teammate_receipts r LEFT JOIN teammate_entries e ON e.entry_id = r.entry_id
			LEFT JOIN teammate_messages m ON m.message_id = e.input_id`)
	require.Equal(t, [][]string{{
		"wake", "1", "wake", "Queued", "event", "user", "event", "controller", "", "", testTeammateEventText,
	}}, admitted)
	require.Equal(t, ordinary, f.ordinaryRecords(t))

	f.restart(t)
	ordinary = f.ordinaryRecords(t)
	queued := f.records(t)
	f.requireAccepted(t, notifier, testTeammateEventMarker)
	require.Equal(t, queued, f.records(t))

	replay := f.answer(t, reply)
	require.Equal(t, []string{testTeammateEventText}, teammateReplayTexts(replay))
	require.Equal(t, "event", replay[0].Kind)
	completed := f.records(t)
	f.requireAccepted(t, notifier, testTeammateEventMarker)
	require.Equal(t, completed, f.records(t))
	require.Len(t, completed["teammate_entries"], 1)
	require.Len(t, completed["teammate_receipts"], 1)
	require.Len(t, completed[teammateLiveMessagesTable], 2)
	f.requireNothingQueued(t)

	for _, outside := range []string{
		testTeammateEventMarker, testTeammateEventSource, testTeammateEventType, testTeammateEventAccount,
		teammateEventKey(testTeammateEventSource, testTeammateEventType, testTeammateEventMarker),
	} {
		require.Empty(t, f.tablesContaining(t, outside), outside)
	}
	for _, private := range []string{testTeammateEventText, reply} {
		require.Equal(t, []string{teammateLiveMessagesTable}, f.tablesContaining(t, private))
	}
	require.Equal(t, ordinary, f.ordinaryRecords(t))
	f.requireNoTasks(t)

	reviews := f.accessReviews()
	require.Len(t, reviews, len(bodies)+2)
	for _, review := range reviews {
		require.Equal(t, serviceAccountUsernamePrefix+"default:"+testTeammateEventAccount, review.User)
		require.Equal(t, "default-"+testTeammateEventAccount+"-uid", review.UID)
		require.Equal(t, teammateEventGrant(), *review.ResourceAttributes)
	}
}

func TestTeammateEventIntegrationUnapprovedSignalsLeaveNothingBehind(t *testing.T) {
	t.Parallel()
	f := newTeammateEventLiveFixture(t, storagev1.TeammateClaimRequest{})
	notifier := f.account(t, "default", testTeammateEventAccount, true, nil)
	ungranted := f.account(t, "default", "ungranted", false, nil)
	unlisted := f.account(t, "default", "unlisted", true, nil)
	foreign := f.account(t, "other", testTeammateEventAccount, true, nil)
	dedicated := f.account(t, "default", "dedicated", true, map[string]string{
		corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue,
	})
	f.requireRefused(t, notifier, nil, http.StatusForbidden)
	f.subscribe(t,
		newTestTeammateEventRule(nil),
		newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) {
			r.Name, r.Type, r.ActiveUntil = "expired-builds", "build.expired", metav1.NewTime(time.Now().Add(-time.Minute))
		}),
		newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) {
			r.Name, r.ServiceAccountName = "ungranted-builds", "ungranted"
		}),
		newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) {
			r.Name, r.ServiceAccountName = "dedicated-builds", "dedicated"
		}),
	)

	for name, tc := range map[string]struct {
		token   string
		changes map[string]any
		status  int
	}{
		"no token":                     {status: http.StatusUnauthorized},
		"unknown token":                {token: "kubernetes-fixture-" + t.Name() + "-unknown", status: http.StatusUnauthorized},
		"rule without a grant":         {token: ungranted, status: http.StatusForbidden},
		"grant without a rule":         {token: unlisted, status: http.StatusForbidden},
		"account in another namespace": {token: foreign, status: http.StatusForbidden},
		"dedicated account":            {token: dedicated, status: http.StatusForbidden},
		"signed-in owner":              {token: f.owner(t), status: http.StatusForbidden},
		"another source":               {notifier, map[string]any{"source": "other.example.org"}, http.StatusForbidden},
		"another type":                 {notifier, map[string]any{"type": "build.passed"}, http.StatusForbidden},
		"expired rule":                 {notifier, map[string]any{"type": "build.expired"}, http.StatusForbidden},
		"another uid":                  {notifier, map[string]any{"uid": "replacement-uid"}, http.StatusConflict},
		"stale event":                  {notifier, map[string]any{"time": teammateEventTime(-6 * time.Minute)}, http.StatusBadRequest},
		"message text":                 {notifier, map[string]any{"message": testTeammateEventMarker}, http.StatusBadRequest},
		"event data": {
			notifier, map[string]any{"data": map[string]any{"body": testTeammateEventMarker}}, http.StatusBadRequest,
		},
	} {
		t.Run(name, func(t *testing.T) { f.requireRefused(t, tc.token, tc.changes, tc.status) })
	}

	f.configure(t, func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = true })
	f.requireRefused(t, notifier, nil, http.StatusConflict)
	f.configure(t, func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = false })
	f.requireNothingQueued(t)
	require.Empty(t, f.list(t, f.owner(t)))

	f.requireAccepted(t, notifier, testTeammateEventMarker)
	require.Equal(t, []string{testTeammateEventText}, teammateLiveTexts(f.list(t, f.owner(t))))
	require.Empty(t, f.tablesContaining(t, testTeammateEventMarker))
	f.requireNoTasks(t)
	reviews := f.accessReviews()
	require.NotEmpty(t, reviews)
	for _, review := range reviews {
		require.Equal(t, teammateEventGrant(), *review.ResourceAttributes)
	}
}

func TestTeammateEventIntegrationSharesLimitsAndHistoryWithTheSchedule(t *testing.T) {
	t.Parallel()
	const question = "which report should I read first"
	f := newTeammateEventLiveFixture(t, storagev1.TeammateClaimRequest{WakeHourlyLimit: 3})
	notifier := f.account(t, "default", testTeammateEventAccount, true, nil)
	f.subscribe(t, newTestTeammateEventRule(nil))
	latest := time.Now().UTC().Truncate(time.Second)
	first, second := latest.Add(-2*time.Minute), latest.Add(-time.Minute)

	f.requireAccepted(t, notifier, "event-one")
	f.requireWatermark(t, 0)
	skipped := storagev1.TeammateReceipt{State: "SkippedWaiting"}
	require.Equal(t, skipped, f.wake(t, first))
	f.requireWatermark(t, first.UnixNano())
	f.answer(t, "first event report")
	f.requireAccepted(t, notifier, "event-one")
	require.Equal(t, skipped, f.wake(t, first))
	f.requireNothingQueued(t)

	scheduled := f.wake(t, second)
	require.Equal(t, "Queued", scheduled.State)
	f.requireWatermark(t, second.UnixNano())
	f.requireRefused(t, notifier, map[string]any{"id": "event-two"}, http.StatusTooManyRequests)
	require.Equal(t, []string{testTeammateEventText, "first event report", "Scheduled wake."},
		teammateReplayTexts(f.answer(t, "schedule report")))
	f.requireAccepted(t, notifier, "event-two")
	f.requireWatermark(t, second.UnixNano())
	f.answer(t, "second event report")

	f.requireRefused(t, notifier, map[string]any{"id": "event-three"}, http.StatusTooManyRequests)
	require.Equal(t, storagev1.TeammateReceipt{State: "SkippedHourlyLimit"}, f.wake(t, latest))
	f.requireWatermark(t, latest.UnixNano())
	f.requireNothingQueued(t)
	owner := f.owner(t)
	require.Equal(t, "Queued", f.send(t, owner, "key-1", question).State)

	var history []cliclient.TeammateMessage
	for after := ""; ; {
		page, err := f.tryList(t, owner, after, 2)
		require.NoError(t, err)
		require.NotEmpty(t, page.Messages)
		require.LessOrEqual(t, len(page.Messages), 2)
		history = append(history, page.Messages...)
		if after = page.Next; after == "" {
			break
		}
	}
	read := make([][3]string, 0, len(history))
	for _, message := range history {
		read = append(read, [3]string{message.Kind, message.Role, message.Text})
	}
	require.Equal(t, [][3]string{
		{"event", "user", testTeammateEventText},
		{"reply", "assistant", "first event report"},
		{"wake", "user", "Scheduled wake."},
		{"reply", "assistant", "schedule report"},
		{"event", "user", testTeammateEventText},
		{"reply", "assistant", "second event report"},
		{"message", "user", question},
	}, read)
	require.Equal(t, scheduled.EntryID, history[2].EntryID)
	for i := 0; i < len(history)-1; i += 2 {
		require.Equal(t, history[i].EntryID, history[i+1].EntryID)
		require.Less(t, history[i].Order, history[i+1].Order)
	}
	require.NotEqual(t, history[0].EntryID, history[4].EntryID)

	status, body := f.request(t, http.MethodGet, testTeammateList, owner, "", nil)
	require.Equal(t, http.StatusOK, status, body)
	for _, outside := range []string{
		testTeammateEventSource, testTeammateEventType, testTeammateEventAccount, "event-one", "event-two", "event-three",
	} {
		require.NotContains(t, body, outside)
		require.Empty(t, f.tablesContaining(t, outside), outside)
	}
	for name, token := range map[string]string{
		"event sender":   notifier,
		"another person": f.token(t, teammateLiveOtherSubject, teammateLiveSignInValue),
	} {
		for _, path := range []string{testTeammateList, testTeammateList + "&after=" + history[0].ID, testTeammatePath} {
			status, body := f.request(t, http.MethodGet, path, token, "", nil)
			require.Equal(t, http.StatusForbidden, status, "%s %s: %s", name, path, body)
			for _, message := range history {
				require.NotContains(t, body, message.Text)
			}
		}
	}
	f.requireNoTasks(t)
}

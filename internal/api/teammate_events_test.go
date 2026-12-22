package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	testTeammateEventPath    = testTeammatePath + "/events"
	testTeammateEventName    = "failed-builds"
	testTeammateEventSource  = "builds.example.org"
	testTeammateEventType    = "build.failed"
	testTeammateEventID      = "event-1"
	testTeammateEventAccount = "notifier"
	testTeammateEventMarker  = "private-event-marker"
	testTeammateEventText    = `Event subscription "failed-builds" fired. Follow your charter.`
)

func newTestTeammateEventRule(change func(*corev1alpha1.TeammateEventSubscription)) corev1alpha1.TeammateEventSubscription {
	rule := corev1alpha1.TeammateEventSubscription{
		Name: testTeammateEventName, Source: testTeammateEventSource, Type: testTeammateEventType,
		ServiceAccountName: testTeammateEventAccount, ActiveUntil: metav1.NewTime(time.Now().Add(time.Hour)),
	}
	if change != nil {
		change(&rule)
	}
	return rule
}

func newTestTeammateEventCaller(change func(*UserInfo)) *UserInfo {
	caller := &UserInfo{
		AuthType: AuthTypeTokenReview, Namespace: "default", UID: testTeammateEventAccount + "-uid",
		Username: serviceAccountUsernamePrefix + "default:" + testTeammateEventAccount,
	}
	if change != nil {
		change(caller)
	}
	return caller
}

func newTeammateEventFixture(t *testing.T, rules ...corev1alpha1.TeammateEventSubscription) *teammateAPIFixture {
	t.Helper()
	f := newTeammateAPIFixture(t)
	f.app.Post("/api/v1/teammates/:name/events", f.api.ReceiveEvent)
	f.user, f.personal = newTestTeammateEventCaller(nil), false
	require.NoError(t, corev1.AddToScheme(f.live.Scheme()))
	require.NoError(t, f.live.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: testTeammateEventAccount, UID: types.UID(f.user.UID),
	}}))
	current := f.current(t)
	current.Spec.Wake.Events = rules
	require.NoError(t, f.live.Update(t.Context(), current))
	return f
}

func teammateEventTime(offset time.Duration) string {
	return time.Now().UTC().Add(offset).Format(time.RFC3339)
}

func teammateEventBody(t *testing.T, changes map[string]any) string {
	t.Helper()
	event := map[string]any{
		"uid": testTeammateUID, "source": testTeammateEventSource, "type": testTeammateEventType,
		"id": testTeammateEventID, "time": teammateEventTime(0),
	}
	for name, value := range changes {
		if value == nil {
			delete(event, name)
			continue
		}
		event[name] = value
	}
	data, err := json.Marshal(event)
	require.NoError(t, err)
	return string(data)
}

func teammateEventKey(source, eventType, id string) string {
	return storagev1.CanonicalControlID("teammate-event", source, eventType, id)
}

func requireTeammateEventResponsePrivate(t *testing.T, body string) {
	t.Helper()
	for _, private := range []string{
		testTeammateEventMarker, testTeammateEventName, testTeammateIssuer, testTeammateSubject, "entry-1", "entry-9",
	} {
		require.NotContains(t, body, private)
	}
}

func TestTeammateEventAdmitsOnlyTheApprovedSignal(t *testing.T) {
	t.Parallel()
	f := newTeammateEventFixture(t,
		newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) {
			r.Name, r.Type = "passed-builds", "build.passed"
		}),
		newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) {
			r.Name, r.ServiceAccountName = "other-account", "other"
		}),
		newTestTeammateEventRule(nil),
	)
	before := f.current(t)
	id := testTeammateEventMarker + "-1"
	status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath+"?namespace=default", teammateEventBody(t, map[string]any{"id": id}))
	require.Equal(t, http.StatusAccepted, status, body)
	require.Empty(t, body)

	fence, err := publisherEpochSourceForTest().CurrentFence(t.Context())
	require.NoError(t, err)
	require.Equal(t, []storagev1.TeammateInput{{
		TeammateScope: storagev1.TeammateScope{
			Namespace: "default", UID: testTeammateUID, Issuer: testTeammateIssuer, Subject: testTeammateSubject,
			Generation: 7, Fence: fence,
		},
		EventActiveUntil: before.Spec.Wake.Events[2].ActiveUntil.UTC(),
		Kind:             "event",
		Key:              teammateEventKey(testTeammateEventSource, testTeammateEventType, id),
		Text:             testTeammateEventText,
	}}, f.inbox.inputs)
	require.NotContains(t, fmt.Sprintf("%+v", f.inbox.inputs), testTeammateEventMarker)
	require.NotEmpty(t, f.inbox.claims)
	for _, claim := range f.inbox.claims {
		require.Equal(t, storagev1.TeammateClaimRequest{
			TeammateScope: storagev1.TeammateScope{Namespace: "default", UID: testTeammateUID}, Action: teammateClaimInspect,
		}, claim)
	}
	for _, deadline := range f.inbox.deadlines {
		require.False(t, deadline.IsZero())
	}
	require.Empty(t, f.inbox.pages)
	require.Empty(t, f.patches)
	require.Equal(t, before, f.current(t))

	for _, request := range [][3]string{
		{http.MethodPost, testTeammatePath + "/messages", teammateMessageBody(t, testTeammateUID, testTeammateText, "key-1")},
		{http.MethodGet, testTeammateList, ""},
	} {
		status, body, _ = f.request(t, request[0], request[1], request[2])
		require.Equal(t, http.StatusForbidden, status, body)
	}
	require.Len(t, f.inbox.inputs, 1)
	require.Empty(t, f.inbox.pages)
}

func TestTeammateEventRetriesKeepOneKey(t *testing.T) {
	t.Parallel()
	f := newTeammateEventFixture(t, newTestTeammateEventRule(nil),
		newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) {
			r.Name, r.Type = "passed-builds", "build.passed"
		}),
		newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) {
			r.Name, r.Source = "other-builds", "other.example.org"
		}),
	)
	first := teammateEventKey(testTeammateEventSource, testTeammateEventType, testTeammateEventID)
	want := make([]string, 0, 7)
	for _, request := range []struct {
		state   string
		changes map[string]any
		key     string
	}{
		{state: "Queued", key: first},
		{state: "Queued", key: first},
		{state: "Queued", changes: map[string]any{"time": teammateEventTime(-time.Minute)}, key: first},
		{state: "Succeeded", key: first},
		{state: "Queued", changes: map[string]any{"id": "event-2"},
			key: teammateEventKey(testTeammateEventSource, testTeammateEventType, "event-2")},
		{state: "Queued", changes: map[string]any{"type": "build.passed"},
			key: teammateEventKey(testTeammateEventSource, "build.passed", testTeammateEventID)},
		{state: "Queued", changes: map[string]any{"source": "other.example.org"},
			key: teammateEventKey("other.example.org", testTeammateEventType, testTeammateEventID)},
	} {
		f.inbox.receipt.State = request.state
		status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath, teammateEventBody(t, request.changes))
		require.Equal(t, http.StatusAccepted, status, body)
		require.Empty(t, body)
		want = append(want, request.key)
	}
	keys := make([]string, 0, len(f.inbox.inputs))
	for _, input := range f.inbox.inputs {
		keys = append(keys, input.Key)
	}
	require.Equal(t, want, keys)
}

func TestTeammateEventRequiresAKubernetesServiceAccount(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		user     *UserInfo
		personal bool
	}{
		"no identity": {},
		"enrolled owner": {personal: true, user: &UserInfo{
			AuthType: AuthTypeOIDC, Issuer: testTeammateIssuer, Subject: testTeammateSubject, Namespace: "default",
		}},
		"OIDC naming the account": {user: newTestTeammateEventCaller(func(ui *UserInfo) {
			ui.AuthType, ui.Issuer, ui.Subject = AuthTypeOIDC, testTeammateIssuer, ui.Username
		})},
		"GitHub session": {user: newTestTeammateEventCaller(func(ui *UserInfo) { ui.AuthType = AuthTypeGitHubSession })},
		"context token": {user: newTestTeammateEventCaller(func(ui *UserInfo) {
			ui.AuthType, ui.ContextToken = AuthTypeContextToken, &ContextToken{}
		})},
		"carried token":          {user: newTestTeammateEventCaller(func(ui *UserInfo) { ui.ContextToken = &ContextToken{} })},
		"unknown authentication": {user: newTestTeammateEventCaller(func(ui *UserInfo) { ui.AuthType = "" })},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
			f.user, f.personal = tc.user, tc.personal
			for _, request := range []string{
				teammateEventBody(t, map[string]any{"id": testTeammateEventMarker}),
				`{"not":"parsed ` + testTeammateEventMarker,
			} {
				status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath, request)
				require.Equal(t, http.StatusForbidden, status, body)
				requireTeammateEventResponsePrivate(t, body)
			}
			f.requireInboxUntouched(t)
			require.Empty(t, f.patches)
		})
	}
}

func TestTeammateEventRequiresOneExactRule(t *testing.T) {
	t.Parallel()
	as := func(username, namespace string) *UserInfo {
		return newTestTeammateEventCaller(func(ui *UserInfo) { ui.Username, ui.Namespace = username, namespace })
	}
	rules := func(changes ...func(*corev1alpha1.TeammateEventSubscription)) []corev1alpha1.TeammateEventSubscription {
		changed := make([]corev1alpha1.TeammateEventSubscription, 0, len(changes))
		for _, change := range changes {
			changed = append(changed, newTestTeammateEventRule(change))
		}
		return changed
	}
	exact := rules(nil)
	for name, tc := range map[string]struct {
		user  *UserInfo
		rules []corev1alpha1.TeammateEventSubscription
		query string
	}{
		"another account":                 {user: as("system:serviceaccount:default:other", "default"), rules: exact},
		"account name prefix":             {user: as("system:serviceaccount:default:notif", "default"), rules: exact},
		"account name with a suffix":      {user: as("system:serviceaccount:default:notifier:extra", "default"), rules: exact},
		"person named after the account":  {user: as(testTeammateEventAccount, "default"), rules: exact},
		"same name in another namespace":  {user: as("system:serviceaccount:other:notifier", "other"), rules: exact},
		"another namespace in the name":   {user: as("system:serviceaccount:other:notifier", "default"), rules: exact},
		"identity without a namespace":    {user: as("system:serviceaccount:default:notifier", ""), rules: exact},
		"request for another namespace":   {query: "?namespace=other", rules: exact},
		"no rules":                        {},
		"rule for another source":         {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.Source = "other.example.org" })},
		"rule for a parent source":        {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.Source = "example.org" })},
		"rule for another type":           {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.Type = "build.passed" })},
		"rule for a shorter type":         {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.Type = "build" })},
		"rule for another account":        {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.ServiceAccountName = "other" })},
		"wildcard source is not a grant":  {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.Source = "*" })},
		"wildcard type is not a grant":    {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.Type = "*" })},
		"wildcard account is not a grant": {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.ServiceAccountName = "*" })},
		"expired rule": {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) {
			r.ActiveUntil = metav1.NewTime(time.Now().Add(-time.Second))
		})},
		"rule without an expiry": {rules: rules(func(r *corev1alpha1.TeammateEventSubscription) { r.ActiveUntil = metav1.Time{} })},
		"rules that match only when combined": {rules: rules(
			func(r *corev1alpha1.TeammateEventSubscription) { r.Name, r.ServiceAccountName = "first", "other" },
			func(r *corev1alpha1.TeammateEventSubscription) { r.Name, r.Type = "second", "build.passed" },
			func(r *corev1alpha1.TeammateEventSubscription) { r.Name, r.Source = "third", "other.example.org" },
		)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateEventFixture(t, tc.rules...)
			if tc.user != nil {
				f.user = tc.user
			}
			status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath+tc.query,
				teammateEventBody(t, map[string]any{"id": testTeammateEventMarker}))
			require.Equal(t, http.StatusForbidden, status, body)
			requireTeammateEventResponsePrivate(t, body)
			f.requireInboxUntouched(t)
			require.Empty(t, f.patches)
		})
	}
}

func TestTeammateEventAcceptsOnlyTheDocumentedShape(t *testing.T) {
	t.Parallel()
	changed := func(name string, value any) string { return teammateEventBody(t, map[string]any{name: value}) }
	for name, body := range map[string]string{
		"empty body":              "",
		"malformed":               `{"uid":"` + testTeammateEventMarker,
		"null":                    `null`,
		"array":                   `[` + teammateEventBody(t, nil) + `]`,
		"trailing object":         teammateEventBody(t, nil) + `{}`,
		"invalid UTF-8":           strings.Replace(teammateEventBody(t, nil), testTeammateEventID, "\xff", 1),
		"message field":           changed("message", testTeammateEventMarker),
		"data field":              changed("data", map[string]any{"body": testTeammateEventMarker}),
		"text field":              changed("text", testTeammateEventMarker),
		"actor field":             changed("actor", testTeammateEventMarker),
		"rule name field":         changed("name", testTeammateEventMarker),
		"account field":           changed("serviceAccountName", testTeammateEventAccount),
		"no uid":                  changed("uid", nil),
		"no source":               changed("source", nil),
		"no type":                 changed("type", nil),
		"no id":                   changed("id", nil),
		"no time":                 changed("time", nil),
		"empty uid":               changed("uid", ""),
		"empty source":            changed("source", ""),
		"empty type":              changed("type", ""),
		"empty id":                changed("id", ""),
		"empty time":              changed("time", ""),
		"wildcard source":         changed("source", "*"),
		"uppercase source":        changed("source", "Builds.example.org"),
		"long source":             changed("source", strings.Repeat("a.", 127)+"a"),
		"source with a path":      changed("source", "builds.example.org/"+testTeammateEventMarker),
		"wildcard type":           changed("type", "*"),
		"uppercase type":          changed("type", "Build.Failed"),
		"type with text":          changed("type", "build failed "+testTeammateEventMarker),
		"long id":                 changed("id", strings.Repeat("a", 129)),
		"id with a space":         changed("id", testTeammateEventMarker+" text"),
		"id with a newline":       changed("id", testTeammateEventMarker+"\ntext"),
		"id with a delete byte":   changed("id", testTeammateEventMarker+"\x7f"),
		"id outside ASCII":        changed("id", testTeammateEventMarker+"é"),
		"numeric id":              changed("id", 1),
		"time without a zone":     changed("time", time.Now().UTC().Format("2006-01-02T15:04:05")),
		"time in another zone":    changed("time", time.Now().In(time.FixedZone("", 2*60*60)).Format(time.RFC3339)),
		"time that is not a time": changed("time", testTeammateEventMarker),
		"numeric time":            changed("time", time.Now().Unix()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
			status, response, _ := f.request(t, http.MethodPost, testTeammateEventPath, body)
			require.Equal(t, http.StatusBadRequest, status, response)
			requireTeammateEventResponsePrivate(t, response)
			f.requireInboxUntouched(t)
			require.Empty(t, f.patches)
		})
	}
}

func TestTeammateEventRejectsTimesOutsideTheWindow(t *testing.T) {
	t.Parallel()
	for name, offset := range map[string]time.Duration{
		"just stale":  -5*time.Minute - 2*time.Second,
		"long stale":  -24 * time.Hour,
		"just future": time.Minute,
		"far future":  24 * time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
			status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath,
				teammateEventBody(t, map[string]any{"id": testTeammateEventMarker, "time": teammateEventTime(offset)}))
			require.Equal(t, http.StatusBadRequest, status, body)
			requireTeammateEventResponsePrivate(t, body)
			f.requireInboxUntouched(t)
			require.Empty(t, f.patches)
		})
	}
}

func TestTeammateEventAcceptsValuesInsideTheLimits(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func() map[string]any{
		"longest visible id": func() map[string]any { return map[string]any{"id": "!" + strings.Repeat("~", 127)} },
		"delayed event": func() map[string]any {
			return map[string]any{"time": teammateEventTime(-4*time.Minute - 30*time.Second)}
		},
		"small clock skew": func() map[string]any { return map[string]any{"time": teammateEventTime(20 * time.Second)} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
			changes := change()
			status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath, teammateEventBody(t, changes))
			require.Equal(t, http.StatusAccepted, status, body)
			require.Empty(t, body)
			id := testTeammateEventID
			if changed, ok := changes["id"].(string); ok {
				id = changed
			}
			require.Len(t, f.inbox.inputs, 1)
			require.Equal(t, teammateEventKey(testTeammateEventSource, testTeammateEventType, id), f.inbox.inputs[0].Key)
			require.Equal(t, testTeammateEventText, f.inbox.inputs[0].Text)
			require.True(t, f.inbox.inputs[0].ScheduledAt.IsZero())
		})
	}
}

func TestTeammateEventRequiresTheLiveActiveTeammate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status  int
		prepare func(*testing.T, *teammateAPIFixture)
	}{
		"replaced": {http.StatusConflict, func(t *testing.T, f *teammateAPIFixture) {
			f.replace(t, "replacement-uid")
			current := f.current(t)
			current.Spec.Wake.Events = []corev1alpha1.TeammateEventSubscription{newTestTeammateEventRule(nil)}
			require.NoError(t, f.live.Update(t.Context(), current))
		}},
		"deleting": {http.StatusConflict, func(t *testing.T, f *teammateAPIFixture) {
			require.NoError(t, f.live.Delete(t.Context(), f.current(t)))
		}},
		"suspended": {http.StatusConflict, func(t *testing.T, f *teammateAPIFixture) {
			current := f.current(t)
			current.Spec.Suspend = true
			require.NoError(t, f.live.Update(t.Context(), current))
			f.inbox.claim.State, f.inbox.admitErr = teammateClaimSuspended, storagev1.ErrConflict
		}},
		"pending claim": {http.StatusConflict, func(_ *testing.T, f *teammateAPIFixture) { f.inbox.claim.State = "Pending" }},
		"no claim":      {http.StatusConflict, func(_ *testing.T, f *teammateAPIFixture) { f.inbox.claimErr = storagev1.ErrNotFound }},
		"replacement claim": {http.StatusConflict, func(_ *testing.T, f *teammateAPIFixture) {
			f.inbox.claim.Generation++
		}},
		"inbox unavailable": {http.StatusServiceUnavailable, func(_ *testing.T, f *teammateAPIFixture) {
			f.inbox.claimErr = storagev1.ErrUnavailable
		}},
		"no live reader":  {http.StatusServiceUnavailable, func(_ *testing.T, f *teammateAPIFixture) { f.api.reader = nil }},
		"no epoch source": {http.StatusServiceUnavailable, func(_ *testing.T, f *teammateAPIFixture) { f.api.epochs = nil }},
		"epoch unreadable": {http.StatusServiceUnavailable, func(_ *testing.T, f *teammateAPIFixture) {
			f.api.epochs = fixedControllerEpochFenceSource{err: errors.New(testTeammateEventMarker)}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
			tc.prepare(t, f)
			status, body, header := f.request(t, http.MethodPost, testTeammateEventPath,
				teammateEventBody(t, map[string]any{"id": testTeammateEventMarker}))
			require.Equal(t, tc.status, status, body)
			requireTeammateEventResponsePrivate(t, body)
			if status == http.StatusServiceUnavailable {
				require.NotEmpty(t, header.Get("Retry-After"))
			}
			if f.inbox.admitErr == nil {
				require.Empty(t, f.inbox.inputs)
			}
			require.Empty(t, f.patches)
		})
	}
}

func TestTeammateEventKeepsPrivateInputOutOfResponsesAndLogs(t *testing.T) {
	previousLog := log
	var logs bytes.Buffer
	log = zap.New(zap.WriteTo(&logs))
	t.Cleanup(func() { log = previousLog })
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"queued":          {nil, http.StatusAccepted},
		"capacity":        {storagev1.ErrCapacity, http.StatusTooManyRequests},
		"stopped":         {storagev1.ErrConflict, http.StatusConflict},
		"unavailable":     {storagev1.ErrUnavailable, http.StatusServiceUnavailable},
		"not ready":       {storagev1.ErrNotReady, http.StatusServiceUnavailable},
		"fenced":          {storagev1.ErrFenced, http.StatusServiceUnavailable},
		"outcome unknown": {storagev1.ErrOutcomeUnknown, http.StatusServiceUnavailable},
		"deadline":        {context.DeadlineExceeded, http.StatusServiceUnavailable},
		"unclassified":    {errors.New("backend failure"), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
			if tc.err != nil {
				f.inbox.admitErr = fmt.Errorf("%w: %s", tc.err, testTeammateEventMarker)
			}
			status, body, header := f.request(t, http.MethodPost, testTeammateEventPath,
				teammateEventBody(t, map[string]any{"id": testTeammateEventMarker}))
			require.Equal(t, tc.status, status, body)
			requireTeammateEventResponsePrivate(t, body)
			if status == http.StatusServiceUnavailable {
				require.NotEmpty(t, header.Get("Retry-After"))
			}
			require.Len(t, f.inbox.inputs, 1)
			require.NotContains(t, fmt.Sprintf("%+v", f.inbox.inputs), testTeammateEventMarker)
		})
	}
	for name, tc := range map[string]struct {
		changes map[string]any
		status  int
	}{
		"unknown field":    {map[string]any{"message": testTeammateEventMarker}, http.StatusBadRequest},
		"unmatched source": {map[string]any{"source": testTeammateEventMarker + ".example.org"}, http.StatusForbidden},
		"unmatched type":   {map[string]any{"type": testTeammateEventMarker}, http.StatusForbidden},
		"another uid":      {map[string]any{"uid": testTeammateEventMarker}, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
			status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath, teammateEventBody(t, tc.changes))
			require.Equal(t, tc.status, status, body)
			requireTeammateEventResponsePrivate(t, body)
			f.requireInboxUntouched(t)
		})
	}
	require.NotContains(t, logs.String(), testTeammateEventMarker)
}

func TestTeammateEventRouteRequiresTheExactSubresourceGrant(t *testing.T) {
	t.Parallel()
	grant := authorizationv1.ResourceAttributes{
		Namespace: "default", Verb: "create", Group: corev1alpha1.GroupVersion.Group,
		Resource: "teammates", Subresource: "events", Name: testTeammateName,
	}
	for name, tc := range map[string]struct {
		change func(*authorizationv1.ResourceAttributes)
		status int
	}{
		"exact grant":         {func(*authorizationv1.ResourceAttributes) {}, http.StatusAccepted},
		"Teammate creation":   {func(a *authorizationv1.ResourceAttributes) { a.Subresource, a.Name = "", "" }, http.StatusForbidden},
		"Teammate update":     {func(a *authorizationv1.ResourceAttributes) { a.Subresource, a.Verb = "", "update" }, http.StatusForbidden},
		"another verb":        {func(a *authorizationv1.ResourceAttributes) { a.Verb = "get" }, http.StatusForbidden},
		"another Teammate":    {func(a *authorizationv1.ResourceAttributes) { a.Name = "other" }, http.StatusForbidden},
		"another namespace":   {func(a *authorizationv1.ResourceAttributes) { a.Namespace = "other" }, http.StatusForbidden},
		"another API group":   {func(a *authorizationv1.ResourceAttributes) { a.Group = "" }, http.StatusForbidden},
		"another subresource": {func(a *authorizationv1.ResourceAttributes) { a.Subresource = "status" }, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMCPTeammateFixture(t)
			require.NoError(t, f.kube.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "viewer", UID: "viewer-uid"}}))
			current := &corev1alpha1.Teammate{}
			require.NoError(t, f.kube.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: testTeammateName}, current))
			current.Spec.Wake.Events = []corev1alpha1.TeammateEventSubscription{
				newTestTeammateEventRule(func(r *corev1alpha1.TeammateEventSubscription) { r.ServiceAccountName = "viewer" }),
			}
			require.NoError(t, f.kube.Update(t.Context(), current))
			allowed := grant
			tc.change(&allowed)
			f.allowOnly(t, allowed)

			status, body := f.request(t, http.MethodPost, testTeammateEventPath,
				teammateEventBody(t, map[string]any{"id": testTeammateEventMarker}))
			require.Equal(t, tc.status, status, body)
			require.NotEmpty(t, f.reviews)
			for _, review := range f.reviews {
				require.Equal(t, grant, *review.ResourceAttributes)
			}
			if tc.status == http.StatusAccepted {
				require.Empty(t, body)
				require.Len(t, f.inbox.inputs, 1)
				require.Equal(t, testTeammateEventText, f.inbox.inputs[0].Text)
				return
			}
			requireTeammateEventResponsePrivate(t, body)
			require.Empty(t, f.inbox.claims)
			require.Empty(t, f.inbox.inputs)
		})
	}
}

func TestTeammateEventRouteClosesWhenDisabled(t *testing.T) {
	t.Parallel()
	f := newTeammateEventFixture(t, newTestTeammateEventRule(nil))
	f.api.config.Enabled = false
	status, body, _ := f.request(t, http.MethodPost, testTeammateEventPath,
		teammateEventBody(t, map[string]any{"id": testTeammateEventMarker}))
	require.Equal(t, http.StatusNotImplemented, status, body)
	requireTeammateEventResponsePrivate(t, body)
	require.Zero(t, f.reads)
	f.requireInboxUntouched(t)
}

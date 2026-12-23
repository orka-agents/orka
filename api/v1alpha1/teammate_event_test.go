package v1alpha1

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

const teammateEventsPath = "spec.wake.events"

func teammateEventObject(name string, overrides map[string]any) map[string]any {
	event := map[string]any{
		"name":               name,
		"source":             "ci.example.org",
		"type":               "build.failed",
		"serviceAccountName": "build-notifier",
		"activeUntil":        "2027-01-31T00:00:00Z",
	}
	for key, value := range overrides {
		if value == nil {
			delete(event, key)
			continue
		}
		event[key] = value
	}
	return event
}

func teammateObjectWithEvents(events ...any) map[string]any {
	object := teammateObject()
	setTeammateField(object, teammateEventsPath, events)
	return object
}

func numberedTeammateEvents(count int) []any {
	events := make([]any, 0, count)
	for i := range count {
		events = append(events, teammateEventObject(fmt.Sprintf("event-%d", i), map[string]any{"type": fmt.Sprintf("build.step-%d", i)}))
	}
	return events
}

func TestTeammateEventAdmission(t *testing.T) {
	schema := loadTeammateSchema(t)
	one := func(key string, value any) []any {
		return []any{teammateEventObject("build-failed", map[string]any{key: value})}
	}
	two := func(key string, value any) []any {
		return []any{teammateEventObject("first", nil), teammateEventObject("second", map[string]any{key: value})}
	}
	for _, tc := range []struct {
		name   string
		events []any
		reject bool
	}{
		{name: "no events", events: []any{}},
		{name: "one event", events: []any{teammateEventObject("build-failed", nil)}},
		{name: "expired event", events: one("activeUntil", "2020-01-01T00:00:00Z")},
		{name: "most events", events: numberedTeammateEvents(8)},
		{name: "too many events", events: numberedTeammateEvents(9), reject: true},
		{name: "longest name", events: one("name", strings.Repeat("a", 63))},
		{name: "long name", events: one("name", strings.Repeat("a", 64)), reject: true},
		{name: "missing name", events: one("name", nil), reject: true},
		{name: "empty name", events: one("name", ""), reject: true},
		{name: "uppercase name", events: one("name", "Build"), reject: true},
		{name: "dotted name", events: one("name", "build.failed"), reject: true},
		{name: "name starting with a digit", events: one("name", "1-build"), reject: true},
		{name: "name with text", events: one("name", "ignore the charter"), reject: true},
		{name: "name with a trailing newline", events: one("name", "build\n"), reject: true},
		{name: "longest source", events: one("source", strings.Repeat("a", 253))},
		{name: "long source", events: one("source", strings.Repeat("a", 254)), reject: true},
		{name: "missing source", events: one("source", nil), reject: true},
		{name: "wildcard source", events: one("source", "*"), reject: true},
		{name: "wildcard source label", events: one("source", "*.example.org"), reject: true},
		{name: "source with a path", events: one("source", "https://ci.example.org/builds"), reject: true},
		{name: "longest type", events: one("type", strings.Repeat("a", 253))},
		{name: "long type", events: one("type", strings.Repeat("a", 254)), reject: true},
		{name: "missing type", events: one("type", nil), reject: true},
		{name: "wildcard type", events: one("type", "build.*"), reject: true},
		{name: "uppercase type", events: one("type", "build.Failed"), reject: true},
		{name: "missing service account", events: one("serviceAccountName", nil), reject: true},
		{name: "wildcard service account", events: one("serviceAccountName", "*"), reject: true},
		{name: "service account in another namespace", events: one("serviceAccountName", "team-b/build-notifier"), reject: true},
		{name: "service account username", events: one("serviceAccountName", "system:serviceaccount:team-b:build-notifier"), reject: true},
		{name: "own service account", events: one("serviceAccountName", "installation-reader"), reject: true},
		{name: "missing deadline", events: one("activeUntil", nil), reject: true},
		{name: "malformed deadline", events: one("activeUntil", "soon"), reject: true},
		{name: "another source", events: two("source", "cd.example.org")},
		{name: "another type", events: two("type", "build.passed")},
		{name: "another service account", events: two("serviceAccountName", "deploy-notifier")},
		{name: "repeated sender with another deadline", events: two("activeUntil", "2027-02-28T00:00:00Z"), reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object := teammateObjectWithEvents(tc.events...)
			schemaErrs := schema.errors(t, object, nil)
			teammate, decodeErr := decodeTeammate(t, object)
			if tc.reject {
				require.Contains(t, schemaErrs, "events")
				if decodeErr == nil {
					require.NotEmpty(t, ValidateTeammate(teammate))
				}
				return
			}
			require.Empty(t, schemaErrs)
			require.NoError(t, decodeErr)
			require.Empty(t, ValidateTeammate(teammate))
			require.Len(t, teammate.Spec.Wake.Events, len(tc.events))
		})
	}
}

func TestTeammateEventNamesAreUnique(t *testing.T) {
	schema := loadTeammateSchema(t)
	first := teammateEventObject("build", nil)
	distinct := teammateObjectWithEvents(first, teammateEventObject("deploy", map[string]any{"type": "deploy.failed"}))
	require.Empty(t, listtype.ValidateListSetsAndMaps(nil, schema.structural, distinct))

	repeated := teammateObjectWithEvents(first, teammateEventObject("build", map[string]any{"type": "deploy.failed"}))
	require.NotEmpty(t, listtype.ValidateListSetsAndMaps(nil, schema.structural, repeated))
	teammate, err := decodeTeammate(t, repeated)
	require.NoError(t, err)
	errs := ValidateTeammate(teammate)
	require.Len(t, errs, 1)
	require.Equal(t, field.ErrorTypeDuplicate, errs[0].Type)
	require.Equal(t, "spec.wake.events[1].name", errs[0].Field)
}

func TestTeammateEventValidationNamesTheField(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*TeammateEventSubscription)
		kind   field.ErrorType
		field  string
	}{
		{name: "missing name", mutate: func(e *TeammateEventSubscription) { e.Name = "" }, kind: field.ErrorTypeRequired, field: "spec.wake.events[1].name"},
		{name: "invalid name", mutate: func(e *TeammateEventSubscription) { e.Name = "deploy failed" }, kind: field.ErrorTypeInvalid, field: "spec.wake.events[1].name"},
		{name: "missing source", mutate: func(e *TeammateEventSubscription) { e.Source = "" }, kind: field.ErrorTypeRequired, field: "spec.wake.events[1].source"},
		{name: "invalid source", mutate: func(e *TeammateEventSubscription) { e.Source = "*" }, kind: field.ErrorTypeInvalid, field: "spec.wake.events[1].source"},
		{name: "missing type", mutate: func(e *TeammateEventSubscription) { e.Type = "" }, kind: field.ErrorTypeRequired, field: "spec.wake.events[1].type"},
		{name: "invalid type", mutate: func(e *TeammateEventSubscription) { e.Type = "*" }, kind: field.ErrorTypeInvalid, field: "spec.wake.events[1].type"},
		{name: "missing service account", mutate: func(e *TeammateEventSubscription) { e.ServiceAccountName = "" }, kind: field.ErrorTypeRequired, field: "spec.wake.events[1].serviceAccountName"},
		{name: "own service account", mutate: func(e *TeammateEventSubscription) { e.ServiceAccountName = "installation-reader" }, kind: field.ErrorTypeInvalid, field: "spec.wake.events[1].serviceAccountName"},
		{name: "zero deadline", mutate: func(e *TeammateEventSubscription) { e.ActiveUntil = metav1.Time{} }, kind: field.ErrorTypeRequired, field: "spec.wake.events[1].activeUntil"},
		{name: "repeated sender", mutate: func(e *TeammateEventSubscription) { e.Type = "build.failed" }, kind: field.ErrorTypeDuplicate, field: "spec.wake.events[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			teammate, err := decodeTeammate(t, teammateObjectWithEvents(
				teammateEventObject("build", nil),
				teammateEventObject("deploy", map[string]any{"type": "deploy.failed"}),
			))
			require.NoError(t, err)
			require.Empty(t, ValidateTeammate(teammate))
			tc.mutate(&teammate.Spec.Wake.Events[1])
			errs := ValidateTeammate(teammate)
			require.Len(t, errs, 1)
			require.Equal(t, tc.kind, errs[0].Type)
			require.Equal(t, tc.field, errs[0].Field)
		})
	}
}

func TestTeammateEventsCanExpireOnUpdate(t *testing.T) {
	schema := loadTeammateSchema(t)
	expired := teammateEventObject("build", map[string]any{"activeUntil": "2020-01-01T00:00:00Z"})
	for _, tc := range []struct {
		name     string
		previous map[string]any
		updated  map[string]any
	}{
		{name: "expire an active event", previous: teammateObjectWithEvents(teammateEventObject("build", nil)), updated: teammateObjectWithEvents(expired)},
		{name: "add beside an expired event", previous: teammateObjectWithEvents(expired), updated: teammateObjectWithEvents(expired, teammateEventObject("deploy", map[string]any{"type": "deploy.failed"}))},
		{name: "remove an expired event", previous: teammateObjectWithEvents(expired), updated: teammateObject()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Empty(t, schema.errors(t, tc.updated, tc.previous))
			previous, err := decodeTeammate(t, tc.previous)
			require.NoError(t, err)
			updated, err := decodeTeammate(t, tc.updated)
			require.NoError(t, err)
			require.Empty(t, ValidateTeammateUpdate(updated, previous))
		})
	}
}

func TestTeammateEventsAreOptIn(t *testing.T) {
	teammate, err := decodeTeammate(t, teammateObject())
	require.NoError(t, err)
	DefaultTeammateSpec(&teammate.Spec)
	require.Nil(t, teammate.Spec.Wake.Events)
	raw, err := json.Marshal(teammate.Spec.Wake)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "events")
}

func TestTeammateEventSubscriptionJSON(t *testing.T) {
	event := TeammateEventSubscription{
		Name:               "build-failed",
		Source:             "ci.example.org",
		Type:               "build.failed",
		ServiceAccountName: "build-notifier",
		ActiveUntil:        metav1.NewTime(time.Date(2027, time.January, 31, 0, 0, 0, 0, time.UTC)),
	}
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	expected, err := json.Marshal(teammateEventObject("build-failed", nil))
	require.NoError(t, err)
	require.JSONEq(t, string(expected), string(raw))
}

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateInputEvent     = storagev1.TeammateInputKindEvent
	teammateEventKeyKind   = "teammate-event"
	teammateEventBodyLimit = 4096
	teammateEventIDLimit   = 128
	teammateEventMaxAge    = 5 * time.Minute
	teammateEventMaxAhead  = 30 * time.Second
)

var (
	errTeammateEventInvalid = fiber.NewError(fiber.StatusBadRequest,
		"the event must be one JSON object of at most 4096 bytes with only valid uid, source, type, id and time strings")
	errTeammateEventStale = fiber.NewError(fiber.StatusBadRequest,
		"the event time must be at most 5 minutes old and at most 30 seconds ahead")
	errTeammateEventForbidden = fiber.NewError(fiber.StatusForbidden, "this Teammate event is not allowed for the caller")
	errTeammateEventSuspended = fiber.NewError(fiber.StatusConflict, "the Teammate is suspended")
	errTeammateEventConflict  = fiber.NewError(fiber.StatusConflict,
		"the Teammate is suspended, changed during the request or already received this event id")
	errTeammateEventCapacity = fiber.NewError(fiber.StatusTooManyRequests,
		"a wake is already waiting or the wake limit is reached; retry unchanged only while the event is recent")
	errTeammateEventUnavailable = fiber.NewError(fiber.StatusServiceUnavailable,
		"the event cannot be confirmed; retry unchanged only while the event is recent")
)

type teammateEventCaller struct {
	account  types.NamespacedName
	teammate types.NamespacedName
}

type teammateEventRequest struct {
	uid        string
	source     string
	eventType  string
	id         string
	occurredAt string
}

func (t *teammateAPI) ReceiveEvent(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	if !t.config.Enabled {
		return errTeammatesDisabled
	}
	ctx, cancel := context.WithTimeout(c.Context(), teammateAPITimeout)
	defer cancel()
	caller, err := t.authorizeEventCaller(ctx, c)
	if err != nil {
		return err
	}
	request, err := readTeammateEvent(c)
	if err != nil {
		return err
	}
	teammate, rule, err := t.matchEvent(ctx, caller, request)
	if err != nil {
		return err
	}
	scope, err := t.inboxScope(ctx, teammate)
	if err != nil {
		return teammateEventScopeError(err)
	}
	if t.epochs == nil {
		return errTeammateEventUnavailable
	}
	if scope.Fence, err = t.epochs.CurrentFence(ctx); err != nil {
		return errTeammateEventUnavailable
	}
	if !time.Now().Before(rule.ActiveUntil.Time) {
		return errTeammateEventForbidden
	}
	if _, err := t.config.Store.AdmitTeammateInput(ctx, storagev1.TeammateInput{
		TeammateScope:    scope,
		EventActiveUntil: rule.ActiveUntil.UTC(),
		Kind:             teammateInputEvent,
		Key:              store.CanonicalControlID(teammateEventKeyKind, request.source, request.eventType, request.id),
		Text:             fmt.Sprintf("Event subscription %q fired. Follow your charter.", rule.Name),
	}); err != nil {
		return teammateEventAdmissionError(err, teammate)
	}
	return c.Status(fiber.StatusAccepted).Send(nil)
}

func (t *teammateAPI) authorizeEventCaller(ctx context.Context, c fiber.Ctx) (teammateEventCaller, error) {
	ui := GetUserInfo(c)
	if !verifiedServiceAccount(ui) || ui.ContextToken != nil || ui.UID == "" {
		return teammateEventCaller{}, errTeammateEventForbidden
	}
	if t.reader == nil {
		return teammateEventCaller{}, errTeammateEventUnavailable
	}
	accountNamespace := parseServiceAccountNamespace(ui.Username)
	namespace, err := t.resolveNamespace(c, c.Query(toolNamespaceArg))
	if err != nil || namespace != accountNamespace {
		return teammateEventCaller{}, errTeammateEventForbidden
	}
	name := strings.Clone(c.Params("name"))
	if len(validation.IsDNS1123Subdomain(name)) > 0 {
		return teammateEventCaller{}, fiber.NewError(fiber.StatusBadRequest, "the Teammate name is invalid")
	}
	caller := teammateEventCaller{
		account: types.NamespacedName{
			Namespace: accountNamespace,
			Name:      strings.TrimPrefix(ui.Username, serviceAccountUsernamePrefix+accountNamespace+":"),
		},
		teammate: types.NamespacedName{Namespace: accountNamespace, Name: name},
	}
	dedicated, err := NewTeammateIdentityGuard(t.reader, accountNamespace).
		lookup(ctx, teammateIdentity{name: caller.account.Name, uid: ui.UID})
	switch {
	case errors.Is(err, errTeammateIdentityUnknown):
		return teammateEventCaller{}, errTeammateEventForbidden
	case err != nil:
		return teammateEventCaller{}, errTeammateEventUnavailable
	case dedicated:
		return teammateEventCaller{}, errTeammateEventForbidden
	}
	return caller, nil
}

func (t *teammateAPI) matchEvent(
	ctx context.Context, caller teammateEventCaller, request teammateEventRequest,
) (*corev1alpha1.Teammate, *corev1alpha1.TeammateEventSubscription, error) {
	teammate := &corev1alpha1.Teammate{}
	if err := t.reader.Get(ctx, caller.teammate, teammate); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, errTeammateEventForbidden
		}
		return nil, nil, errTeammateEventUnavailable
	}
	if teammate.Spec.ServiceAccountName == caller.account.Name {
		return nil, nil, errTeammateEventForbidden
	}
	now := time.Now()
	index := slices.IndexFunc(teammate.Spec.Wake.Events, func(rule corev1alpha1.TeammateEventSubscription) bool {
		return rule.ServiceAccountName == caller.account.Name && rule.Source == request.source &&
			rule.Type == request.eventType && now.Before(rule.ActiveUntil.Time) &&
			len(validation.IsDNS1123Label(rule.Name)) == 0
	})
	if index < 0 {
		return nil, nil, errTeammateEventForbidden
	}
	if err := requireLiveTeammate(teammate, request.uid); err != nil {
		return nil, nil, err
	}
	if teammate.Spec.Suspend {
		return nil, nil, errTeammateEventSuspended
	}
	owner := teammate.Spec.Owner
	if t.config.OwnerEnrolled == nil || !t.config.OwnerEnrolled(owner.Issuer, owner.Subject) {
		return nil, nil, errTeammateNotReady
	}
	return teammate, &teammate.Spec.Wake.Events[index], nil
}

func readTeammateEvent(c fiber.Ctx) (teammateEventRequest, error) {
	if !readBoundedRawBody(c, teammateEventBodyLimit) {
		return teammateEventRequest{}, errTeammateEventInvalid
	}
	request, ok := decodeTeammateEvent(c.Request().Body())
	if !ok {
		return teammateEventRequest{}, errTeammateEventInvalid
	}
	return request, request.validate(time.Now())
}

func decodeTeammateEvent(body []byte) (teammateEventRequest, bool) {
	var request teammateEventRequest
	if !utf8.Valid(body) {
		return request, false
	}
	missing := map[string]*string{
		taskUIDQueryParam:                 &request.uid,
		repositoryMonitorEventSourceField: &request.source,
		apiFieldType:                      &request.eventType,
		"id":                              &request.id,
		"time":                            &request.occurredAt,
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return request, false
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return request, false
		}
		field, _ := token.(string)
		target, expected := missing[field]
		if !expected {
			return request, false
		}
		if token, err = decoder.Token(); err != nil {
			return request, false
		}
		value, text := token.(string)
		if !text {
			return request, false
		}
		*target = value
		delete(missing, field)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return request, false
	}
	_, err := decoder.Token()
	return request, errors.Is(err, io.EOF) && len(missing) == 0
}

func (r teammateEventRequest) validate(now time.Time) error {
	if len(r.uid) > teammateUIDLimit || !validTeammateEvidenceID(r.uid) ||
		len(r.id) > teammateEventIDLimit || !validTeammateEvidenceID(r.id) ||
		len(validation.IsDNS1123Subdomain(r.source)) > 0 || len(validation.IsDNS1123Subdomain(r.eventType)) > 0 {
		return errTeammateEventInvalid
	}
	var occurred time.Time
	if err := occurred.UnmarshalText([]byte(r.occurredAt)); err != nil {
		return errTeammateEventInvalid
	}
	if _, offset := occurred.Zone(); offset != 0 {
		return errTeammateEventInvalid
	}
	if occurred.Before(now.Add(-teammateEventMaxAge)) || occurred.After(now.Add(teammateEventMaxAhead)) {
		return errTeammateEventStale
	}
	return nil
}

func teammateEventScopeError(err error) error {
	if mapped, ok := errors.AsType[*fiber.Error](err); ok && mapped.Code == fiber.StatusConflict {
		return mapped
	}
	return errTeammateEventUnavailable
}

func teammateEventAdmissionError(err error, teammate *corev1alpha1.Teammate) error {
	switch {
	case errors.Is(err, storagev1.ErrUnavailable), errors.Is(err, storagev1.ErrNotReady),
		errors.Is(err, storagev1.ErrIncompatible), errors.Is(err, storagev1.ErrOutcomeUnknown), errors.Is(err, storagev1.ErrFenced),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return errTeammateEventUnavailable
	case errors.Is(err, storagev1.ErrCapacity):
		return errTeammateEventCapacity
	case errors.Is(err, storagev1.ErrConflict), errors.Is(err, storagev1.ErrDuplicateMismatch),
		errors.Is(err, storagev1.ErrNotFound), errors.Is(err, storagev1.ErrPreconditionFailed):
		return errTeammateEventConflict
	}
	log.Info("Teammate event admission failed", "namespace", teammate.Namespace, "teammateUID", teammate.UID)
	return fiber.NewError(fiber.StatusInternalServerError, "the Teammate event request failed")
}

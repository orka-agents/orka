/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateAPITimeout          = 15 * time.Second
	teammateControlBodyLimit    = 4 << 10
	teammateMessageBodyLimit    = mcpMaxRequestBytes
	teammateMessageTextLimit    = 128 << 10
	teammateIdempotencyKeyLimit = 256
	teammateCursorLimit         = 256
	teammateUIDLimit            = 128
	teammateDefaultPageSize     = 50
	teammateMaxPageSize         = 100

	teammateClaimInspect   = "inspect"
	teammateClaimHeld      = "Held"
	teammateClaimSuspended = "Suspended"
	teammateInputMessage   = "message"
)

var (
	errTeammatesDisabled = fiber.NewError(fiber.StatusNotImplemented, "Teammates are not enabled on this controller")
	errTeammateForbidden = fiber.NewError(fiber.StatusForbidden, "this Teammate operation is not allowed for the caller")
	errTeammateNotFound  = fiber.NewError(fiber.StatusNotFound, "Teammate not found")
	errTeammateReplaced  = fiber.NewError(fiber.StatusConflict, "the Teammate no longer has this uid; read its status again")
	errTeammateDeleting  = fiber.NewError(fiber.StatusConflict, "the Teammate is being deleted")
	errTeammateNotReady  = fiber.NewError(fiber.StatusConflict, "the Teammate inbox is not active; check the Teammate conditions")
	errTeammateNoInbox   = fiber.NewError(fiber.StatusNotImplemented, "the configured storage does not provide the Teammate inbox")
	errTeammateNoFence   = fiber.NewError(fiber.StatusServiceUnavailable, "the current controller cannot be confirmed; retry the request unchanged")
	errTeammateNoReader  = fiber.NewError(fiber.StatusServiceUnavailable, "the Teammate cannot be read from the cluster; retry")
)

type TeammateAPIConfig struct {
	Enabled       bool
	Store         storagev1.TeammateInboxStore
	OwnerEnrolled func(issuer, subject string) bool
}

type teammateAPI struct {
	config           TeammateAPIConfig
	client           client.Client
	reader           client.Reader
	epochs           ControllerEpochFenceSource
	resolveNamespace func(fiber.Ctx, string) (string, error)
	verifyOwner      func(fiber.Ctx) (issuer, subject string, ok bool)
}

func newTeammateAPI(handlers *Handlers, c client.Client, config ServerConfig) *teammateAPI {
	return &teammateAPI{
		config:           config.Teammates,
		client:           c,
		reader:           config.APIReader,
		epochs:           config.ControllerEpochs,
		resolveNamespace: handlers.resolveNamespace,
		verifyOwner:      verifiedPersonalOwner,
	}
}

type teammateStatusResponse struct {
	Name      string             `json:"name"`
	Namespace string             `json:"namespace"`
	UID       string             `json:"uid"`
	Status    teammateStatusView `json:"status"`
}

type teammateStatusView struct {
	ClaimGeneration    int64              `json:"claimGeneration"`
	StopGeneration     int64              `json:"stopGeneration"`
	Epoch              int64              `json:"epoch"`
	ObservedGeneration int64              `json:"observedGeneration"`
	Queued             int64              `json:"queued"`
	ActiveEntryID      string             `json:"activeEntryID,omitempty"`
	AgentUID           string             `json:"agentUID,omitempty"`
	ServiceAccountUID  string             `json:"serviceAccountUID,omitempty"`
	LastWakeTime       *metav1.Time       `json:"lastWakeTime,omitempty"`
	Conditions         []metav1.Condition `json:"conditions"`
}

type teammateMessagesResponse struct {
	Messages []storagev1.TeammateMessage `json:"messages"`
	Next     string                      `json:"next"`
}

type teammateControlRequest struct {
	UID string `json:"uid"`
}

type teammateMessageRequest struct {
	UID            string `json:"uid"`
	Text           string `json:"text"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type teammateCaller struct {
	owner           bool
	issuer, subject string
}

func (c teammateCaller) allows(teammate *corev1alpha1.Teammate) bool {
	return !c.owner || (teammate.Spec.Owner.Issuer == c.issuer && teammate.Spec.Owner.Subject == c.subject)
}

func (t *teammateAPI) Get(c fiber.Ctx) error {
	_, teammate, err := t.open(c, false)
	if err != nil {
		return err
	}
	return c.JSON(teammateStatus(teammate))
}

func (t *teammateAPI) Suspend(c fiber.Ctx) error { return t.setSuspend(c, true) }

func (t *teammateAPI) Resume(c fiber.Ctx) error { return t.setSuspend(c, false) }

func (t *teammateAPI) setSuspend(c fiber.Ctx, suspend bool) error {
	caller, teammate, err := t.open(c, false)
	if err != nil {
		return err
	}
	var request teammateControlRequest
	if err := decodeTeammateBody(c, teammateControlBodyLimit, &request); err != nil {
		return err
	}
	if err := requireLiveTeammate(teammate, request.UID); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Context(), teammateAPITimeout)
	defer cancel()
	key := client.ObjectKeyFromObject(teammate)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &corev1alpha1.Teammate{}
		if err := t.reader.Get(ctx, key, current); err != nil {
			return err
		}
		if err := requireLiveTeammate(current, request.UID); err != nil {
			return err
		}
		if !caller.allows(current) {
			return errTeammateForbidden
		}
		teammate = current
		if current.Spec.Suspend == suspend {
			return nil
		}
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]any{taskUIDQueryParam: current.UID, "resourceVersion": current.ResourceVersion},
			"spec":     map[string]any{"suspend": suspend},
		})
		if err != nil {
			return err
		}
		return t.client.Patch(ctx, current, client.RawPatch(types.MergePatchType, patch))
	})
	if err != nil {
		return teammateClusterError(err)
	}
	return c.JSON(teammateStatus(teammate))
}

func (t *teammateAPI) ListMessages(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	_, teammate, err := t.open(c, true)
	if err != nil {
		return err
	}
	if err := requireLiveTeammate(teammate, c.Query(taskUIDQueryParam)); err != nil {
		return err
	}
	limit, err := teammatePageSize(c.Query(mcpFieldLimit))
	if err != nil {
		return err
	}
	after := strings.Clone(c.Query("after"))
	if !validTeammateToken(after, teammateCursorLimit) {
		return fiber.NewError(fiber.StatusBadRequest, "after must be a message id from this conversation")
	}
	ctx, cancel := context.WithTimeout(c.Context(), teammateAPITimeout)
	defer cancel()
	scope, err := t.inboxScope(ctx, teammate)
	if err != nil {
		return err
	}
	page, err := t.config.Store.ListTeammateMessages(ctx, storagev1.TeammatePageRequest{TeammateScope: scope, After: after, Limit: limit})
	if err != nil {
		return teammateInboxError(err, "list", teammate)
	}
	response := teammateMessagesResponse{Messages: page.Messages, Next: page.Next}
	if response.Messages == nil {
		response.Messages = []storagev1.TeammateMessage{}
	}
	return c.JSON(response)
}

func (t *teammateAPI) SendMessage(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	_, teammate, err := t.open(c, true)
	if err != nil {
		return err
	}
	var request teammateMessageRequest
	if err := decodeTeammateBody(c, teammateMessageBodyLimit, &request); err != nil {
		return err
	}
	if err := requireLiveTeammate(teammate, request.UID); err != nil {
		return err
	}
	if err := request.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Context(), teammateAPITimeout)
	defer cancel()
	scope, err := t.inboxScope(ctx, teammate)
	if err != nil {
		return err
	}
	if t.epochs == nil {
		return errTeammateNoFence
	}
	if scope.Fence, err = t.epochs.CurrentFence(ctx); err != nil {
		return errTeammateNoFence
	}
	receipt, err := t.config.Store.AdmitTeammateInput(ctx, storagev1.TeammateInput{
		TeammateScope: scope, Kind: teammateInputMessage, Key: request.IdempotencyKey, Text: request.Text,
	})
	if err != nil {
		return teammateInboxError(err, "send", teammate)
	}
	return c.JSON(receipt)
}

func (t *teammateAPI) open(c fiber.Ctx, ownerOnly bool) (teammateCaller, *corev1alpha1.Teammate, error) {
	if !t.config.Enabled {
		return teammateCaller{}, nil, errTeammatesDisabled
	}
	caller, err := t.authorize(c, ownerOnly)
	if err != nil {
		return teammateCaller{}, nil, err
	}
	namespace, err := t.resolveNamespace(c, c.Query(toolNamespaceArg))
	if err != nil {
		return teammateCaller{}, nil, err
	}
	name := c.Params("name")
	if len(validation.IsDNS1123Subdomain(name)) > 0 {
		return teammateCaller{}, nil, fiber.NewError(fiber.StatusBadRequest, "the Teammate name is invalid")
	}
	if t.reader == nil {
		return teammateCaller{}, nil, errTeammateNoReader
	}
	ctx, cancel := context.WithTimeout(c.Context(), teammateAPITimeout)
	defer cancel()
	teammate := &corev1alpha1.Teammate{}
	if err := t.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, teammate); err != nil {
		return teammateCaller{}, nil, teammateClusterError(err)
	}
	if !caller.allows(teammate) {
		return teammateCaller{}, nil, errTeammateForbidden
	}
	return caller, teammate, nil
}

func (t *teammateAPI) authorize(c fiber.Ctx, ownerOnly bool) (teammateCaller, error) {
	ui := GetUserInfo(c)
	if ui == nil || ui.ContextToken != nil || ui.AuthType == AuthTypeContextToken {
		return teammateCaller{}, errTeammateForbidden
	}
	if ui.AuthType == AuthTypeTokenReview {
		if ownerOnly {
			return teammateCaller{}, errTeammateForbidden
		}
		return teammateCaller{}, nil
	}
	issuer, subject, ok := t.verifyOwner(c)
	if !ok || issuer == "" || subject == "" || t.config.OwnerEnrolled == nil || !t.config.OwnerEnrolled(issuer, subject) {
		return teammateCaller{}, errTeammateForbidden
	}
	return teammateCaller{owner: true, issuer: issuer, subject: subject}, nil
}

func (t *teammateAPI) inboxScope(ctx context.Context, teammate *corev1alpha1.Teammate) (storagev1.TeammateScope, error) {
	if t.config.Store == nil {
		return storagev1.TeammateScope{}, errTeammateNoInbox
	}
	scope := storagev1.TeammateScope{Namespace: teammate.Namespace, UID: string(teammate.UID)}
	claim, err := t.config.Store.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{TeammateScope: scope, Action: teammateClaimInspect})
	if errors.Is(err, storagev1.ErrNotFound) {
		return storagev1.TeammateScope{}, errTeammateNotReady
	}
	if err != nil {
		return storagev1.TeammateScope{}, teammateInboxError(err, teammateClaimInspect, teammate)
	}
	if !teammatepolicy.ClaimMatchesStatus(&teammate.Status, claim) || claim.UID != scope.UID || claim.Generation <= 0 || (claim.State != teammateClaimHeld && claim.State != teammateClaimSuspended) {
		return storagev1.TeammateScope{}, errTeammateNotReady
	}
	scope.Issuer, scope.Subject = teammate.Spec.Owner.Issuer, teammate.Spec.Owner.Subject
	scope.Generation = claim.Generation
	return scope, nil
}

func (r teammateMessageRequest) validate() error {
	if r.IdempotencyKey == "" || !validTeammateToken(r.IdempotencyKey, teammateIdempotencyKeyLimit) {
		return fiber.NewError(fiber.StatusBadRequest,
			fmt.Sprintf("idempotencyKey is required and must be at most %d bytes without control characters", teammateIdempotencyKeyLimit))
	}
	if strings.TrimSpace(r.Text) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "text is required")
	}
	if len(r.Text) > teammateMessageTextLimit {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "the message exceeds the 128 KiB limit")
	}
	return nil
}

func teammateStatus(teammate *corev1alpha1.Teammate) teammateStatusResponse {
	conditions := teammate.Status.Conditions
	if conditions == nil {
		conditions = []metav1.Condition{}
	}
	return teammateStatusResponse{
		Name: teammate.Name, Namespace: teammate.Namespace, UID: string(teammate.UID),
		Status: teammateStatusView{
			ClaimGeneration:    teammate.Status.ClaimGeneration,
			StopGeneration:     teammate.Status.StopGeneration,
			Epoch:              teammate.Status.Epoch,
			ObservedGeneration: teammate.Status.ObservedGeneration,
			Queued:             teammate.Status.Queued,
			ActiveEntryID:      teammate.Status.ActiveEntryID,
			AgentUID:           teammate.Status.AgentUID,
			ServiceAccountUID:  teammate.Status.ServiceAccountUID,
			LastWakeTime:       teammate.Status.LastWakeTime,
			Conditions:         conditions,
		},
	}
}

func requireLiveTeammate(teammate *corev1alpha1.Teammate, uid string) error {
	if uid == "" {
		return fiber.NewError(fiber.StatusBadRequest, "uid is required; read it from the Teammate status")
	}
	if string(teammate.UID) != uid {
		return errTeammateReplaced
	}
	if !teammate.DeletionTimestamp.IsZero() {
		return errTeammateDeleting
	}
	return nil
}

func teammatePageSize(raw string) (int, error) {
	if raw == "" {
		return teammateDefaultPageSize, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > teammateMaxPageSize {
		return 0, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", teammateMaxPageSize))
	}
	return limit, nil
}

func validTeammateToken(value string, limit int) bool {
	return len(value) <= limit && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl)
}

func decodeTeammateBody(c fiber.Ctx, limit int, target any) error {
	tooLarge := fiber.NewError(fiber.StatusRequestEntityTooLarge, "request body is too large")
	if !readBoundedRawBody(c, limit) {
		return tooLarge
	}
	body, refused := decodeMCPBody(c)
	switch {
	case refused == fiber.StatusRequestEntityTooLarge || len(body) > limit:
		return tooLarge
	case refused == fiber.StatusUnsupportedMediaType:
		return fiber.NewError(refused, "unsupported Content-Encoding")
	case refused != 0 || !utf8.Valid(body):
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body: only documented fields are accepted")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body: only one JSON object is accepted")
	}
	return nil
}

func teammateClusterError(err error) error {
	if mapped, ok := errors.AsType[*fiber.Error](err); ok {
		return mapped
	}
	switch {
	case apierrors.IsNotFound(err):
		return errTeammateNotFound
	case apierrors.IsConflict(err):
		return fiber.NewError(fiber.StatusConflict, "the Teammate changed during the request; retry")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), apierrors.IsTimeout(err),
		apierrors.IsServerTimeout(err), apierrors.IsTooManyRequests(err), apierrors.IsServiceUnavailable(err):
		return errTeammateNoReader
	}
	log.Error(err, "Teammate cluster request failed")
	return fiber.NewError(fiber.StatusInternalServerError, "the Teammate request failed")
}

func teammateInboxError(err error, operation string, teammate *corev1alpha1.Teammate) error {
	switch {
	case errors.Is(err, storagev1.ErrOutcomeUnknown), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return fiber.NewError(fiber.StatusServiceUnavailable,
			"the outcome is not confirmed; retry the request unchanged, keeping any idempotencyKey")
	case errors.Is(err, storagev1.ErrTeammateInputTooLarge), errors.Is(err, storagev1.ErrTooLarge):
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "the message exceeds the 128 KiB limit")
	case errors.Is(err, storagev1.ErrTeammateCursorExpired):
		return fiber.NewError(fiber.StatusGone,
			"the cursor is outside retained history; omit after to restart at the oldest retained message")
	case errors.Is(err, storagev1.ErrDuplicateMismatch):
		return fiber.NewError(fiber.StatusConflict, "idempotencyKey was already used with different text")
	case errors.Is(err, storagev1.ErrCapacity):
		return fiber.NewError(fiber.StatusTooManyRequests, "the Teammate's hourly message limit is reached; retry later")
	case errors.Is(err, storagev1.ErrFenced):
		return errTeammateNoFence
	case errors.Is(err, storagev1.ErrValidation):
		return fiber.NewError(fiber.StatusBadRequest, "the Teammate inbox rejected the request as invalid")
	case errors.Is(err, storagev1.ErrNotFound), errors.Is(err, storagev1.ErrConflict), errors.Is(err, storagev1.ErrPreconditionFailed):
		return errTeammateNotReady
	}
	if mapped := storageHTTPError(err); mapped != nil {
		return mapped
	}
	log.Info("Teammate inbox request failed", "operation", operation, "namespace", teammate.Namespace, "teammateUID", teammate.UID)
	return fiber.NewError(fiber.StatusInternalServerError, "the Teammate inbox request failed")
}

func (cfg TeammateAPIConfig) TurnVerifier(reader client.Reader) TeammateTurnVerifier {
	return &teammateAPI{config: cfg, reader: reader}
}

func (t *teammateAPI) VerifyTeammateTurnOwner(ctx context.Context, caller *UserInfo, turn TeammateTurn) (bool, error) {
	if !t.config.Enabled || t.reader == nil || t.config.Store == nil || caller == nil ||
		caller.AuthType != AuthTypeOIDC || caller.ContextToken != nil || !caller.personalSignIn ||
		caller.Issuer == "" || caller.Subject == "" || t.config.OwnerEnrolled == nil ||
		!t.config.OwnerEnrolled(caller.Issuer, caller.Subject) || turn.Namespace == "" || turn.TeammateName == "" ||
		turn.EntryID == "" || turn.TaskUID == "" || turn.TaskName == "" {
		return false, nil
	}
	var tm corev1alpha1.Teammate
	if err := t.reader.Get(ctx, client.ObjectKey{Namespace: turn.Namespace, Name: turn.TeammateName}, &tm); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if requireLiveTeammate(&tm, turn.TeammateUID) != nil || caller.Issuer != tm.Spec.Owner.Issuer || caller.Subject != tm.Spec.Owner.Subject {
		return false, nil
	}
	scope, err := t.inboxScope(ctx, &tm)
	if err != nil {
		return false, err
	}
	linked, err := t.config.Store.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{TeammateScope: scope, Action: "inspect", EntryID: turn.EntryID})
	if errors.Is(err, storagev1.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return linked.EntryID == turn.EntryID && linked.TaskUID == turn.TaskUID && linked.TaskName == turn.TaskName && linked.ClaimGeneration > 0, nil
}

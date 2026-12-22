package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	TeammateEvidenceAudience  = "orka.ai/teammate-evidence"
	TeammateEvidenceClaimPath = "/api/v1/internal/teammates/claim"
	TeammateEvidenceTurnPath  = "/api/v1/internal/teammates/turn"

	teammateEvidenceResource      = "teammates/evidence"
	teammateEvidenceAction        = "inspect"
	teammateEvidenceMaxIDBytes    = 256
	teammateEvidenceFailedMessage = "failed to inspect teammate evidence"
)

type TeammateEvidenceStore interface {
	ReconcileTeammateClaim(context.Context, storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error)
	AdvanceTeammateTurn(context.Context, storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error)
}

type TeammateEvidenceConfig struct {
	TeammateIdentities *TeammateIdentityGuard
	Client             client.Client
	Clientset          kubernetes.Interface
	Store              TeammateEvidenceStore
	WatchNamespace     string
	CallerUsernames    []string
}

type TeammateEvidence struct {
	Namespace   string                 `json:"namespace"`
	TeammateUID string                 `json:"teammateUID"`
	Found       bool                   `json:"found"`
	Claim       *TeammateClaimEvidence `json:"claim,omitempty"`
	Turn        *TeammateTurnEvidence  `json:"turn,omitempty"`
}

type TeammateClaimEvidence struct {
	UID               string `json:"uid"`
	AgentUID          string `json:"agentUID"`
	ServiceAccountUID string `json:"serviceAccountUID"`
	State             string `json:"state"`
	ActiveEntryID     string `json:"activeEntryID"`
	Generation        int64  `json:"generation"`
	StopGeneration    int64  `json:"stopGeneration"`
	Epoch             int64  `json:"epoch"`
}

type TeammateTurnEvidence struct {
	EntryID         string    `json:"entryID"`
	TaskName        string    `json:"taskName"`
	TaskUID         string    `json:"taskUID"`
	State           string    `json:"state"`
	ClaimGeneration int64     `json:"claimGeneration"`
	StopGeneration  int64     `json:"stopGeneration"`
	Epoch           int64     `json:"epoch"`
	LeaseUntil      time.Time `json:"leaseUntil"`
}

type teammateEvidenceHandlers struct {
	config TeammateEvidenceConfig
}

func ParseTeammateEvidenceCallers(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var usernames []string
	for entry := range strings.SplitSeq(raw, ",") {
		username := strings.TrimSpace(entry)
		if parseServiceAccountNamespace(username) == "" {
			return nil, errors.New("teammate evidence callers must be exact system:serviceaccount:<namespace>:<name> usernames")
		}
		if !slices.Contains(usernames, username) {
			usernames = append(usernames, username)
		}
	}
	return usernames, nil
}

func RegisterTeammateEvidenceRoutes(router fiber.Router, config TeammateEvidenceConfig) {
	h := teammateEvidenceHandlers{config: config}
	authenticate := NewAuthMiddleware(config.Client, AuthConfig{
		TeammateIdentities:           config.TeammateIdentities,
		TokenReviewAudiences:         []string{TeammateEvidenceAudience},
		ReportTokenReviewUnavailable: true,
	})
	router.Get(TeammateEvidenceClaimPath, authenticate, h.authorizeCaller, h.getClaim)
	router.Get(TeammateEvidenceTurnPath, authenticate, h.authorizeCaller, h.getTurn)
}

func (h teammateEvidenceHandlers) authorizeCaller(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	ui := GetUserInfo(c)
	if !verifiedServiceAccount(ui) || ui.ContextToken != nil || !slices.Contains(h.config.CallerUsernames, ui.Username) {
		return fiber.NewError(fiber.StatusForbidden, "not authorized")
	}
	if firstUserExtra(ui, "authentication.kubernetes.io/pod-name") == "" ||
		firstUserExtra(ui, "authentication.kubernetes.io/pod-uid") == "" {
		return fiber.NewError(fiber.StatusForbidden, "caller pod identity required")
	}
	return c.Next()
}

func (h teammateEvidenceHandlers) getClaim(c fiber.Ctx) error {
	scope, err := h.authorizeScope(c)
	if err != nil {
		return err
	}
	evidence := TeammateEvidence{Namespace: scope.Namespace, TeammateUID: scope.UID}
	claim, err := h.config.Store.ReconcileTeammateClaim(c.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: scope, Action: teammateEvidenceAction,
	})
	if errors.Is(err, storagev1.ErrNotFound) {
		return c.JSON(evidence)
	}
	if err != nil {
		return storageFailure(err, teammateEvidenceFailedMessage)
	}
	if claim.UID != scope.UID {
		return fiber.NewError(fiber.StatusInternalServerError, teammateEvidenceFailedMessage)
	}
	evidence.Found = true
	evidence.Claim = &TeammateClaimEvidence{
		UID: claim.UID, AgentUID: claim.AgentUID, ServiceAccountUID: claim.ServiceAccountUID,
		State: claim.State, ActiveEntryID: claim.ActiveEntryID,
		Generation: claim.Generation, StopGeneration: claim.StopGeneration, Epoch: claim.Epoch,
	}
	return c.JSON(evidence)
}

func (h teammateEvidenceHandlers) getTurn(c fiber.Ctx) error {
	entryID := strings.Clone(c.Query("entryID"))
	if entryID != "" && !validTeammateEvidenceID(entryID) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid entryID")
	}
	scope, err := h.authorizeScope(c)
	if err != nil {
		return err
	}
	evidence := TeammateEvidence{Namespace: scope.Namespace, TeammateUID: scope.UID}
	turn, err := h.config.Store.AdvanceTeammateTurn(c.Context(), storagev1.TeammateTurnRequest{
		TeammateScope: scope, Action: teammateEvidenceAction, EntryID: entryID,
	})
	if errors.Is(err, storagev1.ErrNotFound) {
		return c.JSON(evidence)
	}
	if err != nil {
		return storageFailure(err, teammateEvidenceFailedMessage)
	}
	if turn.EntryID == "" || (entryID != "" && turn.EntryID != entryID) {
		return fiber.NewError(fiber.StatusInternalServerError, teammateEvidenceFailedMessage)
	}
	evidence.Found = true
	evidence.Turn = &TeammateTurnEvidence{
		EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID, State: turn.State,
		ClaimGeneration: turn.ClaimGeneration, StopGeneration: turn.StopGeneration, Epoch: turn.Epoch,
		LeaseUntil: turn.LeaseUntil,
	}
	return c.JSON(evidence)
}

func (h teammateEvidenceHandlers) authorizeScope(c fiber.Ctx) (storagev1.TeammateScope, error) {
	scope := storagev1.TeammateScope{
		Namespace: strings.Clone(c.Query("namespace")),
		UID:       strings.Clone(c.Query("teammateUID")),
	}
	if len(utilvalidation.IsDNS1123Label(scope.Namespace)) != 0 {
		return storagev1.TeammateScope{}, fiber.NewError(fiber.StatusBadRequest, "invalid namespace")
	}
	if !validTeammateEvidenceID(scope.UID) {
		return storagev1.TeammateScope{}, fiber.NewError(fiber.StatusBadRequest, "invalid teammateUID")
	}
	if h.config.WatchNamespace != "" && scope.Namespace != h.config.WatchNamespace {
		return storagev1.TeammateScope{}, fiber.NewError(fiber.StatusForbidden, "namespace not allowed")
	}
	allowed, err := kubernetesResourceActionAllowed(c.Context(), h.config.Clientset, GetUserInfo(c),
		scope.Namespace, gatewayVerbGet, corev1alpha1.GroupVersion.Group, teammateEvidenceResource, "")
	if err != nil {
		return storagev1.TeammateScope{}, fiber.NewError(fiber.StatusServiceUnavailable, "authorization is temporarily unavailable")
	}
	if !allowed {
		return storagev1.TeammateScope{}, fiber.NewError(fiber.StatusForbidden,
			fmt.Sprintf("get %s is required in the requested namespace", teammateEvidenceResource))
	}
	if h.config.Store == nil {
		return storagev1.TeammateScope{}, fiber.NewError(fiber.StatusServiceUnavailable, "teammate evidence is unavailable")
	}
	return scope, nil
}

func validTeammateEvidenceID(value string) bool {
	return value != "" && len(value) <= teammateEvidenceMaxIDBytes &&
		!strings.ContainsFunc(value, func(r rune) bool { return r <= ' ' || r >= 0x7f })
}

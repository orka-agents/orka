package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	teammateIdentityRefusedMessage     = "a ServiceAccount dedicated to a Teammate cannot use the Orka API"
	teammateIdentityUnknownMessage     = "the calling ServiceAccount no longer exists"
	teammateIdentityUnavailableMessage = "ServiceAccount verification is temporarily unavailable; retry"
)

var errTeammateIdentityUnknown = errors.New("the authenticated ServiceAccount is not the live ServiceAccount")

type TeammateIdentityGuard struct {
	reader    client.Reader
	namespace string

	mu        sync.Mutex
	decisions map[teammateIdentity]teammateIdentityDecision
}

type teammateIdentity struct {
	name string
	uid  string
}

type teammateIdentityDecision struct {
	dedicated bool
	expiry    time.Time
}

func NewTeammateIdentityGuard(reader client.Reader, namespace string) *TeammateIdentityGuard {
	return &TeammateIdentityGuard{
		reader:    reader,
		namespace: namespace,
		decisions: make(map[teammateIdentity]teammateIdentityDecision),
	}
}

func (g *TeammateIdentityGuard) authorize(ctx context.Context, ui *UserInfo) error {
	if g == nil || ui == nil {
		return nil
	}
	principal := ui.Username
	switch ui.AuthType {
	case AuthTypeTokenReview:
	case AuthTypeOIDC:
		principal = ui.Subject
	default:
		return nil
	}
	name, protected := strings.CutPrefix(principal, serviceAccountUsernamePrefix+g.namespace+":")
	if !protected {
		return nil
	}
	var dedicated bool
	var err error
	if ui.AuthType == AuthTypeOIDC {
		dedicated, err = g.lookup(ctx, teammateIdentity{name: name})
	} else {
		dedicated, err = g.dedicated(ctx, teammateIdentity{name: name, uid: ui.UID})
	}
	if errors.Is(err, errTeammateIdentityUnknown) {
		log.Info("refused an unknown ServiceAccount", "username", ui.Username)
		return fiber.NewError(fiber.StatusUnauthorized, teammateIdentityUnknownMessage)
	}
	if err != nil {
		log.Error(err, "ServiceAccount verification failed", "username", ui.Username)
		return fiber.NewError(fiber.StatusServiceUnavailable, teammateIdentityUnavailableMessage)
	}
	if dedicated {
		log.Info("refused a ServiceAccount dedicated to a Teammate", "username", ui.Username)
		return fiber.NewError(fiber.StatusForbidden, teammateIdentityRefusedMessage)
	}
	return nil
}

func (g *TeammateIdentityGuard) dedicated(ctx context.Context, identity teammateIdentity) (bool, error) {
	if identity.name == "" || identity.uid == "" {
		return false, errTeammateIdentityUnknown
	}
	now := time.Now()
	if decision, ok := g.decision(identity); ok && now.Before(decision.expiry) {
		return decision.dedicated, nil
	}
	dedicated, err := g.lookup(ctx, identity)
	if err != nil {
		return false, err
	}
	g.remember(identity, teammateIdentityDecision{dedicated: dedicated, expiry: now.Add(cacheTTL)}, now)
	return dedicated, nil
}
func (g *TeammateIdentityGuard) lookup(ctx context.Context, identity teammateIdentity) (bool, error) {
	if g.reader == nil {
		return false, errors.New("live ServiceAccount reader is unavailable")
	}
	account := &corev1.ServiceAccount{}
	if err := g.reader.Get(ctx, client.ObjectKey{Namespace: g.namespace, Name: identity.name}, account); err != nil {
		if apierrors.IsNotFound(err) {
			return false, errTeammateIdentityUnknown
		}
		return false, fmt.Errorf("read the calling ServiceAccount: %w", err)
	}
	if identity.uid != "" && string(account.UID) != identity.uid {
		return false, errTeammateIdentityUnknown
	}
	return account.Annotations[corev1alpha1.TeammateOnlyAnnotation] == corev1alpha1.TeammateOnlyAnnotationValue, nil
}

func (g *TeammateIdentityGuard) decision(identity teammateIdentity) (teammateIdentityDecision, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	decision, ok := g.decisions[identity]
	return decision, ok
}

func (g *TeammateIdentityGuard) remember(identity teammateIdentity, decision teammateIdentityDecision, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	maps.DeleteFunc(g.decisions, func(_ teammateIdentity, known teammateIdentityDecision) bool {
		return !now.Before(known.expiry)
	})
	g.decisions[identity] = decision
}

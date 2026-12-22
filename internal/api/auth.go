/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/orka-agents/orka/internal/metrics"
)

const (
	AuthHeader = "Authorization"

	XAPIKeyHeader = "x-api-key"

	BearerPrefix = "Bearer "

	UserInfoContextKey = "userInfo"

	AuthTypeTokenReview = "tokenReview"

	AuthTypeOIDC = "oidc"
)

type tokenCacheEntry struct {
	userInfo *UserInfo
	expiry   time.Time
}

var (
	tokenCache     sync.Map
	tokenCacheSize atomic.Int64
	cacheTTL       = 60 * time.Second
)

const tokenCacheCleanupInterval = 1000

func cleanupTokenCache() {
	tokenCache.Range(func(key, value any) bool {
		if entry, ok := value.(*tokenCacheEntry); ok {
			if time.Now().After(entry.expiry) {
				tokenCache.Delete(key)
				tokenCacheSize.Add(-1)
			}
		}
		return true
	})
}

func getTokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

type UserInfo struct {
	Username  string
	UID       string
	Groups    []string
	Extra     map[string]authenticationv1.ExtraValue
	Namespace string

	AuthType     string
	Subject      string
	Email        string
	Issuer       string
	Roles        []string
	ContextToken *ContextToken

	namespaceIsolationObserver bool
	personalSignIn             bool
}

type OIDCConfig struct {
	Issuer          string
	Audience        string
	JWKSURL         string
	AllowedSubjects []string
	Namespace       string
	Scopes          []string

	PersonalSignInClaim string
	PersonalSignInValue string
}

func (c OIDCConfig) Enabled() bool {
	return c.Issuer != "" && c.Audience != ""
}

type AuthConfig struct {
	OIDC          OIDCConfig
	ContextTokens ContextTokenConfig

	TokenReviewAudiences []string

	Sessions func(ctx context.Context, token string) (*UserInfo, error)

	ReportTokenReviewUnavailable bool

	NamespaceIsolationObservers NamespaceIsolationObservers

	TeammateIdentities *TeammateIdentityGuard
}

func parseServiceAccountNamespace(username string) string {
	const prefix = "system:serviceaccount:"
	if !strings.HasPrefix(username, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(username, prefix)
	parts := strings.Split(rest, ":")
	if len(parts) != 2 || len(utilvalidation.IsDNS1123Label(parts[0])) != 0 || len(utilvalidation.IsDNS1123Subdomain(parts[1])) != 0 {
		return ""
	}
	return parts[0]
}

func verifiedServiceAccount(ui *UserInfo) bool {
	return ui != nil && ui.AuthType == AuthTypeTokenReview && parseServiceAccountNamespace(ui.Username) != ""
}

func NewAuthMiddleware(c client.Client, configs ...AuthConfig) fiber.Handler {
	var cfg AuthConfig
	if len(configs) > 0 {
		cfg = configs[0]
	}

	return func(ctx fiber.Ctx) error {
		contextToken, profile, ok, err := extractContextTokenCandidate(ctx, cfg.ContextTokens)
		if err != nil {
			log.Info("authentication failed: invalid context token header format", "ip", ctx.IP())
			return fiber.NewError(fiber.StatusUnauthorized, "invalid context token header format")
		}

		var userInfo *UserInfo
		if ok {
			userInfo, err = authenticateContextToken(ctx.Context(), contextToken, profile)
		} else {
			bearerContextToken, bearerErr := isUnconfiguredBearerContextToken(ctx, cfg.ContextTokens)
			if bearerErr != nil {
				log.Info("authentication failed: invalid authorization header format", "ip", ctx.IP())
				return fiber.NewError(fiber.StatusUnauthorized, "invalid authorization header format")
			}
			if bearerContextToken {
				log.Info("authentication failed: authorization bearer context token is not configured", "ip", ctx.IP())
				return fiber.NewError(fiber.StatusUnauthorized, "transaction tokens must be sent via the Txn-Token header unless Authorization: Bearer is explicitly enabled")
			}

			var token string
			token, err = extractAuthToken(ctx)
			if err != nil {
				if errors.Is(err, errInvalidAuthHeaderFormat) {
					log.Info("authentication failed: invalid authorization header format", "ip", ctx.IP())
					return fiber.NewError(fiber.StatusUnauthorized, "invalid authorization header format")
				}

				log.Info("authentication failed: missing authorization header", "ip", ctx.IP())
				return fiber.NewError(fiber.StatusUnauthorized, "missing authorization header")
			}

			userInfo, err = authenticateToken(ctx.Context(), c, token, cfg)
		}
		if err != nil {
			log.Error(err, "token validation failed")
			if cfg.ReportTokenReviewUnavailable && errors.Is(err, errTokenReviewUnavailable) {
				return fiber.NewError(fiber.StatusServiceUnavailable, "token authentication is temporarily unavailable")
			}
			if notAllowed, ok := errors.AsType[*oidcSubjectNotAllowedError](err); ok {
				return fiber.NewError(fiber.StatusForbidden, fmt.Sprintf(
					"your sign-in is valid, but its subject %q is not allowed to use this Orka installation; ask an administrator to add it to the allowed OIDC subjects",
					notAllowed.Subject))
			}
			if errors.Is(err, errSessionStoreUnavailable) {
				return fiber.NewError(fiber.StatusServiceUnavailable, "session authentication is temporarily unavailable; retry")
			}
			return fiber.NewError(fiber.StatusUnauthorized, "invalid token")
		}

		if err := cfg.TeammateIdentities.authorize(ctx.Context(), userInfo); err != nil {
			return err
		}

		ctx.Locals(UserInfoContextKey, cfg.NamespaceIsolationObservers.observerIdentity(userInfo))

		return ctx.Next()
	}
}

func authenticateToken(ctx context.Context, c client.Client, token string, cfg AuthConfig) (*UserInfo, error) {
	if strings.HasPrefix(token, sessionTokenPrefix) {
		if cfg.Sessions == nil {
			return nil, errors.New("sign-in sessions are not enabled")
		}
		return cfg.Sessions(ctx, token)
	}
	if !cfg.OIDC.Enabled() {
		return validateToken(ctx, c, token, cfg.TokenReviewAudiences...)
	}

	parsedOIDC, oidcErr := parseOIDCTokenCandidate(token, cfg.OIDC)
	if oidcErr == nil {
		userInfo, oidcErr := validateParsedOIDCToken(ctx, parsedOIDC, cfg.OIDC)
		if oidcErr == nil {
			return userInfo, nil
		}

		return nil, oidcErr
	}

	if c == nil {
		return nil, oidcErr
	}

	userInfo, tokenReviewErr := validateToken(ctx, c, token, cfg.TokenReviewAudiences...)
	if tokenReviewErr == nil {
		return userInfo, nil
	}

	return nil, fmt.Errorf("OIDC validation skipped: %w; TokenReview validation failed: %v", oidcErr, tokenReviewErr)
}

func authenticateContextToken(ctx context.Context, token string, profile ContextTokenProfileConfig) (*UserInfo, error) {
	contextToken, err := validateContextToken(ctx, token, profile)
	if err != nil {
		metrics.RecordContextTokenAuth(profile.Name, "failure")
		return nil, err
	}
	metrics.RecordContextTokenAuth(contextToken.Profile, "success")
	return contextTokenToUserInfo(contextToken), nil
}

var errTokenReviewUnavailable = errors.New("TokenReview backend unavailable")

var errSessionStoreUnavailable = errors.New("session store unavailable")

func validateToken(ctx context.Context, c client.Client, token string, audiences ...string) (*UserInfo, error) {
	audiences = normalizedTokenReviewAudiences(audiences)
	hash := tokenReviewCacheKey(token, audiences)

	if entry, ok := tokenCache.Load(hash); ok {
		if cached := entry.(*tokenCacheEntry); time.Now().Before(cached.expiry) {
			return cached.userInfo, nil
		}
		tokenCache.Delete(hash)
	}

	review := &authenticationv1.TokenReview{
		ObjectMeta: metav1.ObjectMeta{
			Name: "orka-token-review",
		},
		Spec: authenticationv1.TokenReviewSpec{
			Token:     token,
			Audiences: slices.Clone(audiences),
		},
	}

	if err := c.Create(ctx, review); err != nil {
		return nil, errTokenReviewUnavailable
	}

	if review.Status.Error != "" {
		return nil, errTokenReviewUnavailable
	}

	if !review.Status.Authenticated {
		tokenCache.Delete(hash)
		return nil, fiber.NewError(fiber.StatusUnauthorized, "token not authenticated")
	}
	for _, audience := range audiences {
		if !slices.Contains(review.Status.Audiences, audience) {
			tokenCache.Delete(hash)
			return nil, fiber.NewError(fiber.StatusUnauthorized, "token audience not authenticated")
		}
	}

	userInfo := &UserInfo{
		Username:  review.Status.User.Username,
		UID:       review.Status.User.UID,
		Groups:    review.Status.User.Groups,
		Extra:     review.Status.User.Extra,
		Namespace: parseServiceAccountNamespace(review.Status.User.Username),
		AuthType:  AuthTypeTokenReview,
	}

	tokenCache.Store(hash, &tokenCacheEntry{
		userInfo: userInfo,
		expiry:   time.Now().Add(cacheTTL),
	})
	if tokenCacheSize.Add(1)%tokenCacheCleanupInterval == 0 {
		cleanupTokenCache()
	}

	return userInfo, nil
}

func normalizedTokenReviewAudiences(audiences []string) []string {
	normalized := make([]string, 0, len(audiences))
	for _, audience := range audiences {
		if audience = strings.TrimSpace(audience); audience != "" && !slices.Contains(normalized, audience) {
			normalized = append(normalized, audience)
		}
	}
	slices.Sort(normalized)
	return normalized
}

func tokenReviewCacheKey(token string, audiences []string) string {
	if len(audiences) == 0 {
		return getTokenHash(token)
	}
	return getTokenHash(token + "\x00" + strings.Join(audiences, "\x00"))
}

func GetUserInfo(ctx fiber.Ctx) *UserInfo {
	userInfo, ok := ctx.Locals(UserInfoContextKey).(*UserInfo)
	if !ok {
		return nil
	}
	return userInfo
}

func verifiedPersonalOwner(c fiber.Ctx) (issuer, subject string, ok bool) {
	ui := GetUserInfo(c)
	if ui == nil || ui.AuthType != AuthTypeOIDC || ui.ContextToken != nil || !ui.personalSignIn ||
		ui.Issuer == "" || ui.Subject == "" {
		return "", "", false
	}
	return ui.Issuer, ui.Subject, true
}

func GetEffectiveNamespace(ctx fiber.Ctx, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if ui := GetUserInfo(ctx); ui != nil && ui.Namespace != "" {
		return ui.Namespace
	}
	return defaultNamespace
}

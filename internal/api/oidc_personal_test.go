/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/teammate"
)

const (
	testPersonalClaim   = "sign_in_kind"
	testPersonalValue   = "person"
	testPersonalSubject = "4127"
	testNotPersonal     = "personal sign-in required"
	testNotEnrolled     = "owner is not enrolled"
)

func (p *testOIDCProvider) personalConfig() OIDCConfig {
	cfg := p.config()
	cfg.PersonalSignInClaim = testPersonalClaim
	cfg.PersonalSignInValue = testPersonalValue
	return cfg
}

func (p *testOIDCProvider) personalToken(t *testing.T, subject string) string {
	t.Helper()
	return p.issueToken(t, testOIDCTokenOptions{Subject: subject, Claims: map[string]any{testPersonalClaim: testPersonalValue}})
}

func enrolledOwners(t *testing.T, issuer string, subjects ...string) *teammate.Registry {
	t.Helper()
	enrollments := make([]teammate.Enrollment, 0, len(subjects))
	for _, subject := range subjects {
		enrollments = append(enrollments, teammate.Enrollment{Issuer: issuer, Subject: subject})
	}
	registry, err := teammate.NewRegistry(enrollments...)
	require.NoError(t, err)
	return registry
}

func requestAsOwner(t *testing.T, authenticate fiber.Handler, registry *teammate.Registry, header, value string) (int, string) {
	t.Helper()
	app := fiber.New()
	app.Use(authenticate)
	app.Get("/owner", func(c fiber.Ctx) error {
		issuer, subject, ok := verifiedPersonalOwner(c)
		if !ok {
			if issuer != "" || subject != "" {
				return fiber.NewError(fiber.StatusInternalServerError, "a refused owner leaked an identity")
			}
			return fiber.NewError(fiber.StatusForbidden, testNotPersonal)
		}
		if !registry.IsEnrolled(issuer, subject) {
			return fiber.NewError(fiber.StatusForbidden, testNotEnrolled)
		}
		return c.SendString(issuer + "#" + subject)
	})
	req := httptest.NewRequest(http.MethodGet, "/owner", nil)
	if header != "" {
		req.Header.Set(header, value)
	}
	resp, err := app.Test(req, testRequestConfig)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func TestVerifiedPersonalOwnerAcceptsAnEnrolledPersonalSignIn(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	registry := enrolledOwners(t, provider.server.URL, testPersonalSubject)

	status, body := requestAsOwner(t, NewAuthMiddleware(nil, AuthConfig{OIDC: provider.personalConfig()}), registry,
		AuthHeader, BearerPrefix+provider.personalToken(t, testPersonalSubject))

	require.Equal(t, http.StatusOK, status)
	require.Equal(t, provider.server.URL+"#"+testPersonalSubject, body)
}

func TestVerifiedPersonalOwnerDeniesMissingOrMismatchedEvidence(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	registry := enrolledOwners(t, provider.server.URL, testPersonalSubject)
	authenticate := NewAuthMiddleware(nil, AuthConfig{OIDC: provider.personalConfig()})

	for name, opts := range map[string]testOIDCTokenOptions{
		"workload accepted by the wildcard filter": {Subject: "repo:example/project:ref:refs/heads/main"},
		"client credentials with a matching identity": {
			Subject: testPersonalSubject,
			Claims:  map[string]any{"gty": "client-credentials", "azp": testPersonalSubject},
		},
		"workload value": {Subject: testPersonalSubject, Claims: map[string]any{testPersonalClaim: "workload"}},
		"value case":     {Subject: testPersonalSubject, Claims: map[string]any{testPersonalClaim: "Person"}},
		"padded value":   {Subject: testPersonalSubject, Claims: map[string]any{testPersonalClaim: testPersonalValue + " "}},
		"empty value":    {Subject: testPersonalSubject, Claims: map[string]any{testPersonalClaim: ""}},
		"null value":     {Subject: testPersonalSubject, Claims: map[string]any{testPersonalClaim: nil}},
		"boolean value":  {Subject: testPersonalSubject, Claims: map[string]any{testPersonalClaim: true}},
		"several values": {Subject: testPersonalSubject, Claims: map[string]any{testPersonalClaim: []string{testPersonalValue, "workload"}}},
		"nested claim": {
			Subject: testPersonalSubject,
			Claims:  map[string]any{"ext": map[string]any{testPersonalClaim: testPersonalValue}},
		},
		"claim name case": {Subject: testPersonalSubject, Claims: map[string]any{"Sign_In_Kind": testPersonalValue}},
		"display fields only": {
			Subject: testPersonalSubject, Username: "alex", Email: "alex@example.org",
			Groups: []string{testPersonalValue}, Roles: []string{testPersonalValue},
		},
		"Kubernetes ServiceAccount subject": {
			Subject: "system:serviceaccount:default:reader",
			Claims:  map[string]any{testPersonalClaim: testPersonalValue},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			status, body := requestAsOwner(t, authenticate, registry, AuthHeader, BearerPrefix+provider.issueToken(t, opts))
			require.Equal(t, http.StatusForbidden, status)
			require.Equal(t, testNotPersonal, body)
		})
	}
}

func TestVerifiedPersonalOwnerDeniesWithoutUsableConfiguration(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	registry := enrolledOwners(t, provider.server.URL, testPersonalSubject)
	token := provider.personalToken(t, testPersonalSubject)

	for name, configure := range map[string]func(*OIDCConfig){
		"unset":       func(cfg *OIDCConfig) { cfg.PersonalSignInClaim, cfg.PersonalSignInValue = "", "" },
		"claim only":  func(cfg *OIDCConfig) { cfg.PersonalSignInValue = "" },
		"value only":  func(cfg *OIDCConfig) { cfg.PersonalSignInClaim = "" },
		"by subject":  func(cfg *OIDCConfig) { cfg.PersonalSignInClaim, cfg.PersonalSignInValue = "sub", testPersonalSubject },
		"by wildcard": func(cfg *OIDCConfig) { cfg.PersonalSignInValue = "*" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := provider.personalConfig()
			configure(&cfg)
			status, body := requestAsOwner(t, NewAuthMiddleware(nil, AuthConfig{OIDC: cfg}), registry, AuthHeader, BearerPrefix+token)
			require.Equal(t, http.StatusForbidden, status)
			require.Equal(t, testNotPersonal, body)
		})
	}
}

func TestVerifiedPersonalOwnerStillNeedsCurrentEnrollment(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	authenticate := NewAuthMiddleware(nil, AuthConfig{OIDC: provider.personalConfig()})
	bearer := BearerPrefix + provider.personalToken(t, testPersonalSubject)

	status, _ := requestAsOwner(t, authenticate, enrolledOwners(t, provider.server.URL, testPersonalSubject, "9000"), AuthHeader, bearer)
	require.Equal(t, http.StatusOK, status)

	for name, registry := range map[string]*teammate.Registry{
		"revoked":        enrolledOwners(t, provider.server.URL, "9000"),
		"another issuer": enrolledOwners(t, "https://login.example.org", testPersonalSubject),
		"no registry":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			status, body := requestAsOwner(t, authenticate, registry, AuthHeader, bearer)
			require.Equal(t, http.StatusForbidden, status)
			require.Equal(t, testNotEnrolled, body)
		})
	}
}

func TestVerifiedPersonalOwnerDeniesContextTokensWithAMatchingIdentity(t *testing.T) {
	t.Parallel()
	provider := newTestOIDCProvider(t)
	registry := enrolledOwners(t, provider.server.URL, testPersonalSubject)
	token := issueTestContextToken(t, provider, nil, map[string]any{"sub": testPersonalSubject, testPersonalClaim: testPersonalValue})

	for name, tc := range map[string]struct {
		contextTokens ContextTokenConfig
		header, value string
	}{
		"transaction header":                     {testContextTokenConfig(t, provider, ""), TransactionTokenHeaderName, token},
		"configured bearer":                      {testContextTokenConfig(t, provider, "Authorization:Bearer"), AuthHeader, BearerPrefix + token},
		"bearer without a context token profile": {ContextTokenConfig{}, AuthHeader, BearerPrefix + token},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			authenticate := NewAuthMiddleware(nil, AuthConfig{OIDC: provider.personalConfig(), ContextTokens: tc.contextTokens})
			status, body := requestAsOwner(t, authenticate, registry, tc.header, tc.value)
			require.Equal(t, http.StatusForbidden, status)
			require.Equal(t, testNotPersonal, body)
		})
	}
}

func TestVerifiedPersonalOwnerDependsOnTheAuthenticationMethod(t *testing.T) {
	t.Parallel()
	const issuer = "https://login.example.org"
	registry := enrolledOwners(t, issuer, testPersonalSubject)

	for name, ui := range map[string]*UserInfo{
		"no identity":        nil,
		"Kubernetes token":   {AuthType: AuthTypeTokenReview, Issuer: issuer, Subject: testPersonalSubject, personalSignIn: true},
		"GitHub session":     {AuthType: AuthTypeGitHubSession, Issuer: issuer, Subject: testPersonalSubject, personalSignIn: true},
		"context token":      {AuthType: AuthTypeContextToken, Issuer: issuer, Subject: testPersonalSubject, personalSignIn: true},
		"attached context":   {AuthType: AuthTypeOIDC, Issuer: issuer, Subject: testPersonalSubject, ContextToken: &ContextToken{}, personalSignIn: true},
		"identity only":      {AuthType: AuthTypeOIDC, Issuer: issuer, Subject: testPersonalSubject},
		"identity no issuer": {AuthType: AuthTypeOIDC, Subject: testPersonalSubject, personalSignIn: true},
		"no subject":         {AuthType: AuthTypeOIDC, Issuer: issuer, personalSignIn: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			status, body := requestAsOwner(t, func(c fiber.Ctx) error {
				c.Locals(UserInfoContextKey, ui)
				return c.Next()
			}, registry, "", "")
			require.Equal(t, http.StatusForbidden, status)
			require.Equal(t, testNotPersonal, body)
		})
	}
}

func TestPersonalSignInEvidenceMustBeUnambiguous(t *testing.T) {
	t.Parallel()
	cfg := OIDCConfig{
		Issuer: "https://login.example.org", Audience: "orka-api",
		PersonalSignInClaim: testPersonalClaim, PersonalSignInValue: testPersonalValue,
	}
	const valid = `{"iss":"https://login.example.org","sub":"4127","sign_in_kind":"person"}`

	for name, tc := range map[string]struct {
		tokenType, claims string
		want              bool
	}{
		"typed JWT":             {"JWT", valid, true},
		"untyped":               {"", valid, true},
		"access token":          {"application/at+jwt", valid, true},
		"transaction token":     {TransactionTokenJWTType, valid, false},
		"other typed token":     {"logout+jwt", valid, false},
		"repeated claim":        {"JWT", `{"iss":"https://login.example.org","sub":"4127","sign_in_kind":"workload","sign_in_kind":"person"}`, false},
		"repeated in two cases": {"JWT", `{"iss":"https://login.example.org","sub":"4127","Sign_In_Kind":"workload","sign_in_kind":"person"}`, false},
		"repeated subject":      {"JWT", `{"iss":"https://login.example.org","sub":"9000","sub":"4127","sign_in_kind":"person"}`, false},
		"subject in two cases":  {"JWT", `{"iss":"https://login.example.org","sub":"9000","SUB":"4127","sign_in_kind":"person"}`, false},
		"another issuer":        {"JWT", `{"iss":"https://other.example.org","sub":"4127","sign_in_kind":"person"}`, false},
		"missing subject":       {"JWT", `{"iss":"https://login.example.org","sign_in_kind":"person"}`, false},
		"not an object":         {"JWT", `["sign_in_kind","person"]`, false},
		"truncated":             {"JWT", `{"iss":"https://login.example.org","sub":"4127","sign_in_kind"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, cfg.provesPersonalSignIn(&verifiedJWT{
				Header: jwtHeader{Type: tc.tokenType}, RawClaims: json.RawMessage(tc.claims),
			}))
		})
	}
}

func TestValidatePersonalSignIn(t *testing.T) {
	t.Parallel()
	enabled := OIDCConfig{Issuer: "https://login.example.org", Audience: "orka-api"}
	for name, tc := range map[string]struct {
		base         OIDCConfig
		claim, value string
		wantErr      string
	}{
		"unset":                 {OIDCConfig{}, "", "", ""},
		"unset with OIDC":       {enabled, "", "", ""},
		"exact":                 {enabled, testPersonalClaim, testPersonalValue, ""},
		"namespaced claim":      {enabled, "https://login.example.org/sign_in_kind", testPersonalValue, ""},
		"claim without value":   {enabled, testPersonalClaim, "", "both"},
		"value without claim":   {enabled, "", testPersonalValue, "both"},
		"OIDC off":              {OIDCConfig{}, testPersonalClaim, testPersonalValue, "issuer and audience"},
		"padded claim":          {enabled, " " + testPersonalClaim, testPersonalValue, "whitespace"},
		"padded value":          {enabled, testPersonalClaim, testPersonalValue + " ", "whitespace"},
		"wildcard value":        {enabled, testPersonalClaim, "per*", "wildcards"},
		"subject":               {enabled, "sub", testPersonalSubject, "cannot prove"},
		"email in another case": {enabled, "Email", "alex@example.org", "cannot prove"},
		"groups":                {enabled, "groups", "people", "cannot prove"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := tc.base
			cfg.PersonalSignInClaim, cfg.PersonalSignInValue = tc.claim, tc.value
			err := cfg.ValidatePersonalSignIn()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

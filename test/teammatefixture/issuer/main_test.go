/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/api"
	"github.com/orka-agents/orka/internal/teammate"
)

const testHost = "127.0.0.1:18091"

func newTestHandler(t *testing.T) http.Handler {
	t.Helper()
	fixture, err := newIssuer(testHost)
	require.NoError(t, err)
	return fixture.handler()
}

func postForm(t *testing.T, handler http.Handler, path string,
	form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://"+testHost+path, strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func startForm() url.Values {
	return url.Values{"client_id": {fixtureAudience}, "scope": {"openid profile email offline_access"}}
}

func startSignIn(t *testing.T, handler http.Handler) deviceResponse {
	t.Helper()
	recorder := postForm(t, handler, deviceStartPath, startForm(), nil)
	require.Equal(t, http.StatusOK, recorder.Code)
	var started deviceResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &started))
	require.NotEmpty(t, started.DeviceCode)
	require.Len(t, started.UserCode, userCodeLength+1)
	return started
}

func submitDecision(t *testing.T, handler http.Handler, userCode, decision string) int {
	t.Helper()
	return postForm(t, handler, consentPath, url.Values{"user_code": {userCode}, "decision": {decision}}, nil).Code
}

func tokenForm(deviceCode string) url.Values {
	return url.Values{"client_id": {fixtureAudience}, "grant_type": {deviceGrantType}, "device_code": {deviceCode}}
}

func requireOAuthError(t *testing.T, recorder *httptest.ResponseRecorder, want string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.Equal(t, want, body["error"])
	require.NotContains(t, body, "access_token")
	require.NotContains(t, body, "id_token")
}

func requirePollError(t *testing.T, handler http.Handler, deviceCode, want string) {
	t.Helper()
	requireOAuthError(t, postForm(t, handler, tokenPath, tokenForm(deviceCode), nil), want)
}

func liveJSON(t *testing.T, client *http.Client, address string, form url.Values, into any) int {
	t.Helper()
	var response *http.Response
	var err error
	if form == nil {
		response, err = client.Get(address)
	} else {
		response, err = client.PostForm(address, form)
	}
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.NoError(t, json.NewDecoder(response.Body).Decode(into))
	return response.StatusCode
}

func authenticateWithOrka(t *testing.T, cfg api.OIDCConfig, token string) (int, api.UserInfo) {
	t.Helper()
	var authenticated api.UserInfo
	app := fiber.New()
	app.Use(api.NewAuthMiddleware(nil, api.AuthConfig{OIDC: cfg}))
	app.Get("/owner", func(c fiber.Ctx) error {
		if info := api.GetUserInfo(c); info != nil {
			authenticated = *info
		}
		return c.SendStatus(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodGet, "/owner", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := app.Test(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	return response.StatusCode, authenticated
}

func TestApprovedSignInAuthenticatesTheSyntheticOwnerOnce(t *testing.T) {
	t.Parallel()
	server := httptest.NewUnstartedServer(nil)
	fixture, err := newIssuer(server.Listener.Addr().String())
	require.NoError(t, err)
	server.Config.Handler = fixture.handler()
	server.Start()
	t.Cleanup(server.Close)
	client := server.Client()

	var discovery struct {
		Issuer string `json:"issuer"`
		Device string `json:"device_authorization_endpoint"`
		Token  string `json:"token_endpoint"`
	}
	require.Equal(t, http.StatusOK, liveJSON(t, client, server.URL+discoveryPath, nil, &discovery))
	require.Equal(t, server.URL, discovery.Issuer)

	var started deviceResponse
	require.Equal(t, http.StatusOK, liveJSON(t, client, discovery.Device, startForm(), &started))
	require.Equal(t, server.URL+consentPath, started.VerificationURI)

	var pending oauthError
	require.Equal(t, http.StatusBadRequest, liveJSON(t, client, discovery.Token, tokenForm(started.DeviceCode), &pending))
	require.Equal(t, "authorization_pending", pending.Code)

	approval, err := client.PostForm(started.VerificationURI, url.Values{
		"user_code": {strings.ToLower(started.UserCode)}, "decision": {decisionApprove},
	})
	require.NoError(t, err)
	require.NoError(t, approval.Body.Close())
	require.Equal(t, http.StatusOK, approval.StatusCode)

	var tokens tokenResponse
	require.Equal(t, http.StatusOK, liveJSON(t, client, discovery.Token, tokenForm(started.DeviceCode), &tokens))
	require.Equal(t, "Bearer", tokens.TokenType)

	parts := strings.Split(tokens.AccessToken, ".")
	require.Len(t, parts, 3)
	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(rawClaims, &claims))
	require.Equal(t, server.URL, claims["iss"])
	require.Equal(t, fixtureAudience, claims["aud"])
	require.Equal(t, fixtureSubject, claims["sub"])
	require.Equal(t, personalValue, claims[personalClaim])

	cfg := api.OIDCConfig{
		Issuer: server.URL, Audience: fixtureAudience, AllowedSubjects: []string{fixtureSubject},
		PersonalSignInClaim: personalClaim, PersonalSignInValue: personalValue,
	}
	require.NoError(t, cfg.ValidatePersonalSignIn())
	status, owner := authenticateWithOrka(t, cfg, tokens.AccessToken)
	require.Equal(t, http.StatusNoContent, status)
	require.Equal(t, api.AuthTypeOIDC, owner.AuthType)
	registry, err := teammate.ParseRegistry(server.URL + "#" + fixtureSubject)
	require.NoError(t, err)
	require.True(t, registry.IsEnrolled(owner.Issuer, owner.Subject))

	cfg.Audience = "another-audience"
	status, _ = authenticateWithOrka(t, cfg, tokens.AccessToken)
	require.Equal(t, http.StatusUnauthorized, status)

	var replayed, restarted oauthError
	require.Equal(t, http.StatusBadRequest, liveJSON(t, client, discovery.Token, tokenForm(started.DeviceCode), &replayed))
	require.Equal(t, "invalid_grant", replayed.Code)
	require.Equal(t, http.StatusBadRequest, liveJSON(t, client, discovery.Device, startForm(), &restarted))
	require.Equal(t, "access_denied", restarted.Code)
}

func TestDeniedSignInMintsNothingAndAllowsAnotherAttempt(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t)
	started := startSignIn(t, handler)

	require.Equal(t, http.StatusOK, submitDecision(t, handler, started.UserCode, decisionDeny))
	requirePollError(t, handler, started.DeviceCode, "access_denied")
	require.Equal(t, http.StatusBadRequest, submitDecision(t, handler, started.UserCode, decisionApprove))
	requirePollError(t, handler, started.DeviceCode, "access_denied")

	next := startSignIn(t, handler)
	requirePollError(t, handler, started.DeviceCode, "invalid_grant")
	requirePollError(t, handler, next.DeviceCode, "authorization_pending")
}

func TestConsentNeedsTheCodeAndAnExplicitDecision(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t)
	started := startSignIn(t, handler)

	for name, form := range map[string]url.Values{
		"no decision":       {"user_code": {started.UserCode}},
		"unknown decision":  {"user_code": {started.UserCode}, "decision": {"yes"}},
		"repeated decision": {"user_code": {started.UserCode}, "decision": {decisionApprove, decisionDeny}},
		"no code":           {"decision": {decisionApprove}},
	} {
		require.Equal(t, http.StatusBadRequest, postForm(t, handler, consentPath, form, nil).Code, name)
	}
	inQuery := postForm(t, handler, consentPath+"?user_code="+started.UserCode+"&decision="+decisionApprove, nil, nil)
	require.Equal(t, http.StatusBadRequest, inQuery.Code)

	page := httptest.NewRecorder()
	handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "http://"+testHost+consentPath, nil))
	require.Equal(t, http.StatusOK, page.Code)
	require.Contains(t, page.Body.String(), fixtureSubject)
	require.NotContains(t, page.Body.String(), started.UserCode)
	requirePollError(t, handler, started.DeviceCode, "authorization_pending")
}

func TestRepeatedWrongCodesCloseTheSignIn(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t)
	started := startSignIn(t, handler)

	for range maxCodeAttempts {
		require.Equal(t, http.StatusBadRequest, submitDecision(t, handler, "AAAA-AAAA", decisionApprove))
	}
	require.Equal(t, http.StatusBadRequest, submitDecision(t, handler, started.UserCode, decisionApprove))
	requirePollError(t, handler, started.DeviceCode, "access_denied")
}

func TestOnlyTheApprovedDeviceGrantIsServed(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t)
	started := startSignIn(t, handler)
	require.Equal(t, http.StatusOK, submitDecision(t, handler, started.UserCode, decisionApprove))

	for _, grant := range []string{"client_credentials", "password", "refresh_token", "authorization_code", ""} {
		form := tokenForm(started.DeviceCode)
		form.Set("grant_type", grant)
		requireOAuthError(t, postForm(t, handler, tokenPath, form, nil), "unsupported_grant_type")
	}
	otherClient := tokenForm(started.DeviceCode)
	otherClient.Set("client_id", "another-client")
	requireOAuthError(t, postForm(t, handler, tokenPath, otherClient, nil), "invalid_client")
	requirePollError(t, handler, "another-device-code", "invalid_grant")
	requireOAuthError(t, postForm(t, handler, deviceStartPath, startForm(), nil), "access_denied")

	require.Equal(t, http.StatusOK, postForm(t, handler, tokenPath, tokenForm(started.DeviceCode), nil).Code)
}

func TestDeviceStartNeedsTheExactClientAndOpenIDScope(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t)
	requireOAuthError(t, postForm(t, handler, deviceStartPath,
		url.Values{"client_id": {fixtureAudience + "-other"}, "scope": {openIDScope}}, nil), "invalid_client")
	requireOAuthError(t, postForm(t, handler, deviceStartPath,
		url.Values{"client_id": {fixtureAudience}, "scope": {"profile"}}, nil), "invalid_scope")
	startSignIn(t, handler)
}

func TestSignInExpires(t *testing.T) {
	t.Parallel()
	for name, approveFirst := range map[string]bool{"unanswered": false, "approved but never collected": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				handler := newTestHandler(t)
				started := startSignIn(t, handler)
				if approveFirst {
					require.Equal(t, http.StatusOK, submitDecision(t, handler, started.UserCode, decisionApprove))
				}
				time.Sleep(deviceLifetime)
				require.Equal(t, http.StatusBadRequest, submitDecision(t, handler, started.UserCode, decisionApprove))
				requirePollError(t, handler, started.DeviceCode, "expired_token")
				startSignIn(t, handler)
			})
		})
	}
}

func TestForeignPagesAndHostsAreRefused(t *testing.T) {
	t.Parallel()
	handler := newTestHandler(t)
	started := startSignIn(t, handler)
	approval := url.Values{"user_code": {started.UserCode}, "decision": {decisionApprove}}

	for name, headers := range map[string]map[string]string{
		"cross-site fetch": {"Sec-Fetch-Site": "cross-site"},
		"foreign origin":   {"Origin": "https://pages.example.org"},
	} {
		require.Equal(t, http.StatusForbidden, postForm(t, handler, consentPath, approval, headers).Code, name)
	}

	rebound := httptest.NewRequest(http.MethodGet, "http://pages.example.org:18091"+discoveryPath, nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, rebound)
	require.Equal(t, http.StatusMisdirectedRequest, recorder.Code)

	requirePollError(t, handler, started.DeviceCode, "authorization_pending")
	sameOrigin := map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://" + testHost}
	require.Equal(t, http.StatusOK, postForm(t, handler, consentPath, approval, sameOrigin).Code)
}

func TestEachIssuerHasItsOwnKey(t *testing.T) {
	t.Parallel()
	first, err := newIssuer(testHost)
	require.NoError(t, err)
	second, err := newIssuer(testHost)
	require.NoError(t, err)
	require.NotEqual(t, first.keyID, second.keyID)
	require.False(t, first.key.Equal(second.key))
}

func TestLoopbackAddress(t *testing.T) {
	t.Parallel()
	address, err := loopbackAddress(defaultPort)
	require.NoError(t, err)
	require.Equal(t, testHost, address)
	for _, port := range []uint{0, minPort - 1, maxPort + 1} {
		_, err := loopbackAddress(port)
		require.Error(t, err)
	}
}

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
	"net/http"
	"regexp"
	"slices"
	"strings"
)

type stringList []string

func (s *stringList) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*s = nil
		return nil
	}

	var many []string
	if err := json.Unmarshal(data, &many); err == nil {
		*s = many
		return nil
	}

	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*s = []string{single}
		return nil
	}

	return fmt.Errorf("expected string or string array")
}

type oidcClaims struct {
	Issuer      string          `json:"iss"`
	Subject     string          `json:"sub"`
	Email       string          `json:"email,omitempty"`
	Username    string          `json:"preferred_username,omitempty"`
	Name        string          `json:"name,omitempty"`
	Namespace   string          `json:"namespace,omitempty"`
	Groups      stringList      `json:"groups,omitempty"`
	Roles       stringList      `json:"roles,omitempty"`
	RealmAccess oidcRealmAccess `json:"realm_access,omitempty"`
}

type oidcRealmAccess struct {
	Roles stringList `json:"roles,omitempty"`
}

type oidcDiscoveryDocument struct {
	JWKSURI string `json:"jwks_uri"`
}

const oidcEmailClaim = "email"

var errOIDCAuthorization = errors.New("OIDC authorization failed")

type oidcSubjectNotAllowedError struct {
	Subject string
}

func (e *oidcSubjectNotAllowedError) Error() string {
	return fmt.Sprintf("%v: subject %q is not authorized", errOIDCAuthorization, e.Subject)
}

func (e *oidcSubjectNotAllowedError) Unwrap() error { return errOIDCAuthorization }

func validateParsedOIDCToken(ctx context.Context, parsed *parsedJWT, cfg OIDCConfig) (*UserInfo, error) {
	jwksURL := cfg.JWKSURL
	if jwksURL == "" {
		discovered, err := discoverOIDCJWKSURL(ctx, cfg.Issuer)
		if err != nil {
			return nil, err
		}
		jwksURL = discovered
	}

	verified, err := verifyParsedJWT(ctx, parsed, jwtVerificationConfig{
		Issuer:   cfg.Issuer,
		Audience: cfg.Audience,
		JWKSURL:  jwksURL,
	})
	if err != nil {
		return nil, err
	}

	var claims oidcClaims
	if err := json.Unmarshal(verified.RawClaims, &claims); err != nil {
		return nil, fmt.Errorf("parse JWT claims: %w", err)
	}
	if err := authorizeOIDCClaims(claims, cfg); err != nil {
		return nil, err
	}

	userInfo := userInfoFromOIDCClaims(claims, cfg)
	userInfo.personalSignIn = cfg.provesPersonalSignIn(verified)
	return userInfo, nil
}

var claimsUnfitForPersonalSignIn = []string{
	"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "nonce", "azp", "client_id", "scope", "scp",
	oidcEmailClaim, "email_verified", apiFieldName, "preferred_username", "username",
	toolNamespaceArg, "groups", "roles", "realm_access",
}

func (c OIDCConfig) ValidatePersonalSignIn() error {
	claim, value := c.PersonalSignInClaim, c.PersonalSignInValue
	switch {
	case claim == "" && value == "":
		return nil
	case claim == "" || value == "":
		return errors.New("personal sign-in evidence needs both a claim name and its exact value")
	case !c.Enabled():
		return errors.New("personal sign-in evidence needs an OIDC issuer and audience")
	case strings.TrimSpace(claim) != claim || strings.TrimSpace(value) != value:
		return errors.New("the personal sign-in claim name and value must not have surrounding whitespace")
	case strings.ContainsAny(claim, "*?") || strings.ContainsAny(value, "*?"):
		return errors.New("the personal sign-in claim name and value are matched exactly; wildcards are not allowed")
	case slices.Contains(claimsUnfitForPersonalSignIn, strings.ToLower(claim)):
		return fmt.Errorf("claim %q cannot prove a personal sign-in; name a claim the issuer signs only for personal sign-ins", claim)
	}
	return nil
}

func (c OIDCConfig) provesPersonalSignIn(verified *verifiedJWT) bool {
	if c.PersonalSignInClaim == "" || c.ValidatePersonalSignIn() != nil || !personalSignInTokenType(verified.Header.Type) {
		return false
	}
	claims, ok := unambiguousStringClaims(verified.RawClaims, "iss", "sub", c.PersonalSignInClaim)
	return ok && claims["iss"] == c.Issuer &&
		!strings.HasPrefix(claims["sub"], serviceAccountUsernamePrefix) &&
		claims[c.PersonalSignInClaim] == c.PersonalSignInValue
}

func personalSignInTokenType(tokenType string) bool {
	switch strings.TrimPrefix(strings.ToLower(tokenType), "application/") {
	case "", "jwt", "at+jwt":
		return true
	default:
		return false
	}
}

func unambiguousStringClaims(raw json.RawMessage, names ...string) (map[string]string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return nil, false
	}
	claims := make(map[string]string, len(names))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		name, ok := token.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		if !slices.ContainsFunc(names, func(wanted string) bool { return strings.EqualFold(wanted, name) }) {
			continue
		}
		if _, repeated := claims[name]; repeated || !slices.Contains(names, name) {
			return nil, false
		}
		var text *string
		if err := json.Unmarshal(value, &text); err != nil || text == nil {
			return nil, false
		}
		claims[name] = *text
	}
	return claims, len(claims) == len(names)
}

func parseOIDCTokenCandidate(token string, cfg OIDCConfig) (*parsedJWT, error) {
	parsed, err := parseCompactJWT(token)
	if err != nil {
		return nil, err
	}

	var claims struct {
		Issuer string `json:"iss"`
	}
	if err := json.Unmarshal(parsed.RawClaims, &claims); err != nil {
		return nil, fmt.Errorf("parse JWT claims: %w", err)
	}
	if claims.Issuer == "" {
		return nil, errors.New("missing issuer")
	}
	if claims.Issuer != cfg.Issuer {
		return nil, fmt.Errorf("invalid issuer: got %q, want %q", claims.Issuer, cfg.Issuer)
	}

	return parsed, nil
}

func authorizeOIDCClaims(claims oidcClaims, cfg OIDCConfig) error {
	for _, allowed := range cfg.AllowedSubjects {
		allowed = strings.TrimSpace(allowed)
		if allowed == "" {
			continue
		}
		matched, err := wildcardMatch(allowed, claims.Subject)
		if err != nil {
			return fmt.Errorf("%w: invalid allowed subject pattern %q: %v", errOIDCAuthorization, allowed, err)
		}
		if matched {
			return nil
		}
	}

	return &oidcSubjectNotAllowedError{Subject: claims.Subject}
}

func wildcardMatch(pattern, value string) (bool, error) {
	quoted := regexp.QuoteMeta(pattern)
	quoted = strings.ReplaceAll(quoted, `\*`, ".*")
	quoted = strings.ReplaceAll(quoted, `\?`, ".")
	return regexp.MatchString("^"+quoted+"$", value)
}

func userInfoFromOIDCClaims(claims oidcClaims, cfg OIDCConfig) *UserInfo {
	username := claims.Username
	if username == "" {
		username = claims.Email
	}
	if username == "" {
		username = claims.Name
	}
	if username == "" {
		username = claims.Subject
	}

	roles := append([]string{}, claims.Roles...)
	roles = append(roles, claims.RealmAccess.Roles...)

	namespace := cfg.Namespace
	if namespace == "" {
		namespace = defaultNamespace
	}

	return &UserInfo{
		Username:  username,
		Groups:    append([]string{}, claims.Groups...),
		Namespace: namespace,
		AuthType:  AuthTypeOIDC,
		Subject:   claims.Subject,
		Email:     claims.Email,
		Issuer:    claims.Issuer,
		Roles:     roles,
	}
}

func discoverOIDCJWKSURL(ctx context.Context, issuer string) (string, error) {
	discoveryURL := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"

	var discovery oidcDiscoveryDocument
	if err := getJSON(ctx, discoveryURL, &discovery); err != nil {
		return "", fmt.Errorf("fetch OIDC discovery document: %w", err)
	}
	if discovery.JWKSURI == "" {
		return "", errors.New("OIDC discovery document missing jwks_uri")
	}
	return discovery.JWKSURI, nil
}

func getJSON(ctx context.Context, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, authHTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

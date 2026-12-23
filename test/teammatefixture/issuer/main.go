/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	accessDenied = "access_denied"
	defaultPort  = 18091
	minPort      = 1024
	maxPort      = 65535

	fixtureAudience = "orka-teammate-fixture"
	fixtureSubject  = "synthetic-owner"
	personalClaim   = "sign_in_kind"
	personalValue   = "person"

	openIDScope     = "openid"
	deviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"
	signingMethod   = "RS256"

	discoveryPath   = "/.well-known/openid-configuration"
	jwksPath        = "/jwks"
	deviceStartPath = "/device_authorization"
	tokenPath       = "/token"
	consentPath     = "/device"

	decisionApprove = "approve"
	decisionDeny    = "deny"

	deviceLifetime  = 5 * time.Minute
	pollInterval    = 2 * time.Second
	tokenLifetime   = time.Hour
	maxCodeAttempts = 5
	maxFormBytes    = 4096

	userCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
	userCodeLength   = 8
)

var errMalformedForm = errors.New("malformed form")

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Orka test sign-in</title></head>
<body>
<h1>Orka test sign-in</h1>
{{with .Message}}<p role="status">{{.}}</p>{{end}}
{{if not .Done}}
<p>A command-line client is asking for a token that signs in to <strong>{{.Audience}}</strong> as the
synthetic owner <strong>{{.Subject}}</strong>.</p>
<p>Approve only if you started this sign-in and the code comes from your own terminal.</p>
<form method="post" action="/device">
<p><label>Code from your terminal <input name="user_code" required
autocomplete="off" autocapitalize="characters" spellcheck="false"></label></p>
<p><label><input type="radio" name="decision" value="approve" required> Approve this sign-in</label></p>
<p><label><input type="radio" name="decision" value="deny" required> Deny this sign-in</label></p>
<p><button type="submit">Submit</button></p>
</form>
{{end}}
</body>
</html>
`))

type consentView struct {
	Audience string
	Subject  string
	Message  string
	Done     bool
}

type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

type deviceResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	IDToken     string `json:"id_token"`
	TokenType   string `json:"token_type"`
	Scope       string `json:"scope"`
	ExpiresIn   int    `json:"expires_in"`
}

type signInState int

const (
	signInPending signInState = iota
	signInApproved
	signInDenied
)

type signIn struct {
	deviceCode    string
	userCode      string
	expiresAt     time.Time
	state         signInState
	wrongAttempts int
}

func (s *signIn) expired() bool {
	return !time.Now().Before(s.expiresAt)
}

type issuer struct {
	host  string
	url   string
	key   *rsa.PrivateKey
	keyID string

	mu       sync.Mutex
	current  *signIn
	finished bool
}

func newIssuer(host string) (*issuer, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate signing key: %w", err)
	}
	return &issuer{host: host, url: "http://" + host, key: key, keyID: rand.Text()}, nil
}

func (i *issuer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+discoveryPath, i.serveDiscovery)
	mux.HandleFunc("GET "+jwksPath, i.serveJWKS)
	mux.HandleFunc("POST "+deviceStartPath, i.serveDeviceStart)
	mux.HandleFunc("POST "+tokenPath, i.serveToken)
	mux.HandleFunc("GET "+consentPath, func(w http.ResponseWriter, _ *http.Request) {
		renderConsent(w, http.StatusOK, "", false)
	})
	mux.HandleFunc("POST "+consentPath, i.serveDecision)

	sameOrigin := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != i.host {
			http.Error(w, "unexpected host", http.StatusMisdirectedRequest)
			return
		}
		sameOrigin.ServeHTTP(w, r)
	})
}

func (i *issuer) serveDiscovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                i.url,
		"jwks_uri":                              i.url + jwksPath,
		"device_authorization_endpoint":         i.url + deviceStartPath,
		"token_endpoint":                        i.url + tokenPath,
		"grant_types_supported":                 []string{deviceGrantType},
		"response_types_supported":              []string{},
		"scopes_supported":                      []string{openIDScope},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{signingMethod},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

func (i *issuer) serveJWKS(w http.ResponseWriter, _ *http.Request) {
	public := i.key.PublicKey
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
		"kty": "RSA",
		"use": "sig",
		"alg": signingMethod,
		"kid": i.keyID,
		"n":   base64.RawURLEncoding.EncodeToString(public.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes()),
	}}})
}

func (i *issuer) serveDeviceStart(w http.ResponseWriter, r *http.Request) {
	form, failure := readClientForm(w, r)
	if failure != nil {
		writeJSON(w, http.StatusBadRequest, failure)
		return
	}
	if !slices.Contains(strings.Fields(onlyValue(form, "scope")), openIDScope) {
		writeJSON(w, http.StatusBadRequest, oauthError{Code: "invalid_scope", Description: "the openid scope is required"})
		return
	}
	started, failure, err := i.start()
	switch {
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, oauthError{Code: "server_error"})
	case failure != nil:
		writeJSON(w, http.StatusBadRequest, failure)
	default:
		writeJSON(w, http.StatusOK, started)
	}
}

func (i *issuer) start() (*deviceResponse, *oauthError, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.finished {
		return nil, &oauthError{Code: accessDenied, Description: "this issuer already completed its one sign-in"}, nil
	}
	if i.current != nil && i.current.state != signInDenied && !i.current.expired() {
		return nil, &oauthError{Code: accessDenied, Description: "another sign-in is still open"}, nil
	}
	userCode, err := newUserCode()
	if err != nil {
		return nil, nil, err
	}
	i.current = &signIn{deviceCode: rand.Text(), userCode: userCode, expiresAt: time.Now().Add(deviceLifetime)}
	return &deviceResponse{
		DeviceCode:      i.current.deviceCode,
		UserCode:        userCode[:userCodeLength/2] + "-" + userCode[userCodeLength/2:],
		VerificationURI: i.url + consentPath,
		ExpiresIn:       int(deviceLifetime.Seconds()),
		Interval:        int(pollInterval.Seconds()),
	}, nil, nil
}

func (i *issuer) serveDecision(w http.ResponseWriter, r *http.Request) {
	form, err := readForm(w, r)
	decision := onlyValue(form, "decision")
	if err != nil || (decision != decisionApprove && decision != decisionDeny) {
		renderConsent(w, http.StatusBadRequest, "Enter the code and choose whether to approve or deny.", false)
		return
	}
	approve := decision == decisionApprove
	if !i.decide(onlyValue(form, "user_code"), approve) {
		renderConsent(w, http.StatusBadRequest, "That code does not match an open sign-in.", false)
		return
	}
	message := "Sign-in denied. You can close this page."
	if approve {
		message = "Sign-in approved. Return to your terminal."
	}
	renderConsent(w, http.StatusOK, message, true)
}

func (i *issuer) decide(typedCode string, approve bool) bool {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.current == nil || i.current.state != signInPending || i.current.expired() {
		return false
	}
	normalized := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(typedCode))
	if !sameSecret(normalized, i.current.userCode) {
		i.current.wrongAttempts++
		if i.current.wrongAttempts >= maxCodeAttempts {
			i.current.state = signInDenied
		}
		return false
	}
	i.current.state = signInDenied
	if approve {
		i.current.state = signInApproved
	}
	return true
}

func (i *issuer) serveToken(w http.ResponseWriter, r *http.Request) {
	form, failure := readClientForm(w, r)
	if failure != nil {
		writeJSON(w, http.StatusBadRequest, failure)
		return
	}
	if onlyValue(form, "grant_type") != deviceGrantType {
		writeJSON(w, http.StatusBadRequest, oauthError{Code: "unsupported_grant_type"})
		return
	}
	tokens, failure, err := i.redeem(onlyValue(form, "device_code"))
	switch {
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, oauthError{Code: "server_error"})
	case failure != nil:
		writeJSON(w, http.StatusBadRequest, failure)
	default:
		writeJSON(w, http.StatusOK, tokens)
	}
}

func (i *issuer) redeem(deviceCode string) (*tokenResponse, *oauthError, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	switch {
	case i.current == nil || !sameSecret(deviceCode, i.current.deviceCode):
		return nil, &oauthError{Code: "invalid_grant"}, nil
	case i.current.state == signInDenied:
		return nil, &oauthError{Code: accessDenied}, nil
	case i.current.expired():
		return nil, &oauthError{Code: "expired_token"}, nil
	case i.current.state != signInApproved:
		return nil, &oauthError{Code: "authorization_pending"}, nil
	}
	token, err := i.signToken()
	if err != nil {
		return nil, nil, err
	}
	i.current = nil
	i.finished = true
	return &tokenResponse{
		AccessToken: token,
		IDToken:     token,
		TokenType:   "Bearer",
		Scope:       openIDScope,
		ExpiresIn:   int(tokenLifetime.Seconds()),
	}, nil, nil
}

func (i *issuer) signToken() (string, error) {
	now := time.Now()
	header, err := encodeSegment(map[string]any{"alg": signingMethod, "typ": "JWT", "kid": i.keyID})
	if err != nil {
		return "", err
	}
	claims, err := encodeSegment(map[string]any{
		"iss":         i.url,
		"sub":         fixtureSubject,
		"aud":         fixtureAudience,
		"iat":         now.Unix(),
		"exp":         now.Add(tokenLifetime).Unix(),
		"jti":         rand.Text(),
		personalClaim: personalValue,
	})
	if err != nil {
		return "", err
	}
	signed := header + "." + claims
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign token: %w", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func encodeSegment(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode token segment: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func newUserCode() (string, error) {
	code := make([]byte, userCodeLength)
	for position := range code {
		index, err := rand.Int(rand.Reader, big.NewInt(int64(len(userCodeAlphabet))))
		if err != nil {
			return "", fmt.Errorf("generate user code: %w", err)
		}
		code[position] = userCodeAlphabet[index.Int64()]
	}
	return string(code), nil
}

func sameSecret(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func readClientForm(w http.ResponseWriter, r *http.Request) (url.Values, *oauthError) {
	form, err := readForm(w, r)
	if err != nil {
		return nil, &oauthError{Code: "invalid_request"}
	}
	if onlyValue(form, "client_id") != fixtureAudience {
		return nil, &oauthError{Code: "invalid_client"}
	}
	return form, nil
}

func readForm(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if r.URL.RawQuery != "" || r.ParseForm() != nil {
		return nil, errMalformedForm
	}
	return r.PostForm, nil
}

func onlyValue(form url.Values, name string) string {
	if values := form[name]; len(values) == 1 {
		return values[0]
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func renderConsent(w http.ResponseWriter, status int, message string, done bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = consentPage.Execute(w, consentView{
		Audience: fixtureAudience, Subject: fixtureSubject, Message: message, Done: done,
	})
}

func loopbackAddress(port uint) (string, error) {
	if port < minPort || port > maxPort {
		return "", fmt.Errorf("port must be between %d and %d", minPort, maxPort)
	}
	return net.JoinHostPort("127.0.0.1", strconv.FormatUint(uint64(port), 10)), nil
}

func serve(ctx context.Context, port uint, out io.Writer) error {
	address, err := loopbackAddress(port)
	if err != nil {
		return err
	}
	fixture, err := newIssuer(address)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", address)
	if err != nil {
		return fmt.Errorf("listen on loopback: %w", err)
	}
	server := &http.Server{
		Handler:           fixture.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()

	_, _ = fmt.Fprintf(out, "Test issuer for one synthetic owner; never use it outside a disposable cluster.\n"+
		"issuer=%s\naudience=%s\nsubject=%s\npersonal sign-in claim=%s value=%s\n",
		fixture.url, fixtureAudience, fixtureSubject, personalClaim, personalValue)
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func run() error {
	port := flag.Uint("port", defaultPort, "Loopback port, which is also part of the issuer URL.")
	flag.Parse()
	if flag.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, *port, os.Stdout)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/orka-agents/orka/internal/entraclient"
	"github.com/orka-agents/orka/internal/provideridentity"
)

var errUpstreamToken = errors.New("provider upstream token is unavailable")

var errUpstreamOrigin = errors.New("refusing to send the upstream token outside the upstream origin")

var errUpstreamVersionedBasePath = errors.New("upstream Entra authentication needs the resource's /openai base URL, not one ending in /v1: " +
	"runtimes append their /v1 paths, so a /openai/v1 base would send /v1/responses to /openai/v1/v1/responses")

type upstreamEntraConfig struct {
	Identities string
	Identity   string
	TokenFile  string
}

func (c upstreamEntraConfig) enabled() bool {
	return strings.TrimSpace(c.Identities) != "" || strings.TrimSpace(c.Identity) != ""
}

type upstreamEntra struct {
	source   *provideridentity.Source
	identity string
	baseURL  string
	basePath string
	origin   string
}

func newUpstreamEntra(cfg upstreamEntraConfig, upstream *url.URL) (*upstreamEntra, error) {
	identity := strings.TrimSpace(cfg.Identity)
	tokenFile := strings.TrimSpace(cfg.TokenFile)
	if strings.TrimSpace(cfg.Identities) == "" || identity == "" || tokenFile == "" {
		return nil, errors.New("upstream Entra authentication needs the identities, the identity name and the token file")
	}
	config, err := provideridentity.Parse(cfg.Identities)
	if err != nil {
		return nil, err
	}
	source, err := provideridentity.NewSource(config, entraclient.FileCredential(tokenFile))
	if err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("upstream Entra authentication needs at least one identity")
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimRight(upstream.Path, "/")), "/v1") {
		return nil, errUpstreamVersionedBasePath
	}
	baseURL := upstream.String()
	if err := source.Check(identity, baseURL); err != nil {
		return nil, fmt.Errorf("upstream Entra identity %q cannot be used for the upstream: %w", identity, err)
	}
	origin, err := provideridentity.Origin(baseURL)
	if err != nil {
		return nil, err
	}
	return &upstreamEntra{source: source, identity: identity, baseURL: baseURL, basePath: upstream.Path, origin: origin}, nil
}

func (u *upstreamEntra) authenticate(ctx context.Context, request *http.Request) error {
	origin, err := provideridentity.Origin(request.URL.String())
	if err != nil || origin != u.origin {
		return errUpstreamOrigin
	}
	if !u.permitsUpstream(request.Method, request.URL) {
		return errUpstreamOperation
	}
	token, err := u.source.Token(ctx, u.identity, u.baseURL)
	if err != nil || token == "" {
		return errUpstreamToken
	}
	request.Header.Set(authorizationHeader, "Bearer "+token)
	return nil
}

var errUpstreamOperation = errors.New("refusing to send the upstream token for an operation outside the model API")

var entraUpstreamOperations = map[string]string{
	"/v1/responses":         http.MethodPost,
	"/v1/responses/compact": http.MethodPost,
	"/v1/chat/completions":  http.MethodPost,
	"/v1/models":            http.MethodGet,
}

func entraPermitsOperation(method, requestPath string) bool {
	allowed, ok := entraUpstreamOperations[requestPath]
	return ok && method == allowed
}

func (u *upstreamEntra) permitsUpstream(method string, target *url.URL) bool {
	if target == nil || target.RawPath != "" {
		return false
	}
	base := strings.TrimSuffix(u.basePath, "/")
	requestPath, ok := strings.CutPrefix(target.Path, base)
	return ok && entraPermitsOperation(method, requestPath)
}

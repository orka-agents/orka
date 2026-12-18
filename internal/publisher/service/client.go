package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/publisher"
)

type ClientConfig struct {
	BaseURL          string
	HTTPClient       *http.Client
	BearerToken      []byte
	CapabilitySecret []byte
	CapabilityTTL    time.Duration
	MaxResponseBytes int64
	Now              func() time.Time
}

type Client struct {
	baseURL          *url.URL
	httpClient       *http.Client
	bearerToken      []byte
	capabilitySecret []byte
	capabilityTTL    time.Duration
	maxResponseBytes int64
	now              func() time.Time
}

type ClientError struct {
	RetryAfter time.Duration
	StatusCode int
	Response   ErrorResponse
}

func (e *ClientError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("workspace publisher request failed with status %d and code %q", e.StatusCode, e.Response.Code)
}

type transportError struct {
	cause error
}

func (e *transportError) Error() string {
	return "workspace publisher transport failed"
}

func TransportCause(err error) error {
	if transport, ok := errors.AsType[*transportError](err); ok {
		return transport.cause
	}
	return nil
}

func NewClient(config ClientConfig) (*Client, error) {
	parsed, err := url.Parse(config.BaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return nil, fmt.Errorf("publisher base URL must be an absolute credential-free HTTP(S) URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Path != "" && parsed.Path != "/" {
		return nil, fmt.Errorf("publisher base URL must contain only scheme and authority")
	}
	parsed.Path = ""
	if len(config.BearerToken) < 16 || len(config.CapabilitySecret) < MinSecretBytes {
		return nil, fmt.Errorf("publisher client authentication is invalid")
	}
	if config.CapabilityTTL == 0 {
		config.CapabilityTTL = time.Minute
	}
	if config.CapabilityTTL <= 0 || config.CapabilityTTL > MaxCapabilityTTL {
		return nil, fmt.Errorf("publisher capability TTL is invalid")
	}
	if config.MaxResponseBytes == 0 {
		config.MaxResponseBytes = defaultMaxResponseBytes
	}
	if config.MaxResponseBytes < 1 {
		return nil, fmt.Errorf("publisher response limit is invalid")
	}
	if config.Now == nil {
		config.Now = func() time.Time { return time.Now().UTC() }
	}
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Transport: harnessv2.NewProxylessTransport()}
	} else {
		clone := *client
		client = &clone
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		baseURL: parsed, httpClient: client, bearerToken: append([]byte(nil), config.BearerToken...),
		capabilitySecret: append([]byte(nil), config.CapabilitySecret...), capabilityTTL: config.CapabilityTTL,
		maxResponseBytes: config.MaxResponseBytes, now: config.Now,
	}, nil
}

func (c *Client) Health(ctx context.Context) (HealthResponse, error) {
	var response HealthResponse
	err := c.get(ctx, HealthPath, &response)
	return response, err
}

func (c *Client) Capabilities(ctx context.Context) (CapabilitiesResponse, error) {
	var response CapabilitiesResponse
	err := c.get(ctx, CapabilitiesPath+"?features="+PullRequestPresentationFeature+"&features="+BaseMergeFeature, &response)
	return response, err
}

func (c *Client) SupportsBaseMerge(ctx context.Context) (bool, error) {
	merge, _, err := c.PublicationSupport(ctx)
	return merge, err
}

func (c *Client) PublicationSupport(ctx context.Context) (merge, comment bool, err error) {
	if c == nil {
		return false, false, nil
	}
	response, err := c.Capabilities(ctx)
	if err != nil {
		if refusal, ok := errors.AsType[*ClientError](err); ok && !refusal.Response.Retryable && refusal.StatusCode != http.StatusTooManyRequests && refusal.StatusCode < 500 {
			return false, false, nil
		}
		return false, false, err
	}
	if response.Protocol != ProtocolVersion {
		return false, false, nil
	}
	return response.BaseMerge, slices.Contains(response.Operations, OperationPullRequestComment), nil
}

func (c *Client) ResolveWorkspace(ctx context.Context, request WorkspaceResolveRequest) (WorkspaceResolveResponse, error) {
	var response WorkspaceResolveResponse
	err := c.post(ctx, OperationWorkspaceResolve, request.Metadata, request, &response)
	return response, err
}

func (c *Client) PrepareWorkspace(ctx context.Context, request WorkspacePrepareRequest) (WorkspacePrepareResponse, error) {
	var response WorkspacePrepareResponse
	err := c.post(ctx, OperationWorkspacePrepare, request.Metadata, request, &response)
	return response, err
}

func (c *Client) PreflightPublication(ctx context.Context, request PublicationPreflightRequest) (PublicationPreflightResponse, error) {
	var response PublicationPreflightResponse
	err := c.post(ctx, OperationPublicationPreflight, request.Metadata, request, &response)
	return response, err
}

func (c *Client) PreparePublication(ctx context.Context, request PublicationPrepareRequest) (PublicationPrepareResponse, error) {
	var response PublicationPrepareResponse
	err := c.post(ctx, OperationPublicationPrepare, request.Metadata, request, &response)
	return response, err
}

func (c *Client) Publish(ctx context.Context, request PublicationPublishRequest) (PublicationPublishResponse, error) {
	var response PublicationPublishResponse
	err := c.post(ctx, OperationPublicationPublish, request.Metadata, request, &response)
	return response, err
}

func (c *Client) Verify(ctx context.Context, request PublicationVerifyRequest) (PublicationVerifyResponse, error) {
	var response PublicationVerifyResponse
	err := c.post(ctx, OperationPublicationVerify, request.Metadata, request, &response)
	return response, err
}

func (c *Client) ReclaimPublication(ctx context.Context, request PublicationReclaimRequest) (PublicationReclaimResponse, error) {
	var response PublicationReclaimResponse
	err := c.post(ctx, OperationPublicationReclaim, request.Metadata, request, &response)
	return response, err
}

func (c *Client) RebaseBranch(ctx context.Context, request BranchRebaseRequest) (BranchRebaseResponse, error) {
	var response BranchRebaseResponse
	err := c.post(ctx, OperationBranchRebase, request.Metadata, request, &response)
	return response, err
}

func (c *Client) ReconcilePullRequest(ctx context.Context, request PullRequestReconcileRequest) (PullRequestReconcileResponse, error) {
	ctx, cancel := requestContext(ctx)
	defer cancel()
	retryDeadline := time.NewTimer(2 * time.Minute)
	defer retryDeadline.Stop()
	hasPresentation := request.Intent.Title != "" || request.Intent.Body != "" || request.Intent.TaskName != "" || request.Intent.TaskNamespace != ""
	for {
		var response PullRequestReconcileResponse
		err := c.post(ctx, OperationPullRequestReconcile, request.Metadata, request, &response)
		failure, rejected := errors.AsType[*ClientError](err)
		if !hasPresentation || !rejected || failure.StatusCode != http.StatusBadRequest ||
			failure.Response.Code != "invalid_request" || failure.Response.Message != "pull request reconcile JSON is invalid" {
			return response, err
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return response, ctx.Err()
		case <-retryDeadline.C:
			timer.Stop()
			return response, err
		case <-timer.C:
			c.httpClient.CloseIdleConnections()
		}
	}
}

const defaultRequestTimeout = 3 * time.Minute

func requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultRequestTimeout)
}

func (c *Client) get(ctx context.Context, path string, target any) error {
	ctx, cancel := requestContext(ctx)
	defer cancel()
	endpoint := *c.baseURL
	endpoint.Path, endpoint.RawQuery, _ = strings.Cut(path, "?")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("create workspace publisher request")
	}
	request.Header.Set("Accept", "application/json")
	return c.do(request, target)
}

func (c *Client) post(ctx context.Context, operation Operation, metadata OperationMetadata, value, target any) error {
	ctx, cancel := requestContext(ctx)
	defer cancel()
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode workspace publisher request")
	}
	body, err = canonicalRequestBody(body)
	if err != nil {
		return err
	}
	requestDigest, err := RequestDigest(http.MethodPost, operation.Path(), body)
	if err != nil {
		return err
	}
	claims := NewClaims(operation, metadata, requestDigest, c.now(), c.capabilityTTL)
	capability, err := SignCapability(c.capabilitySecret, claims)
	if err != nil {
		return fmt.Errorf("authorize workspace publisher request")
	}
	endpoint := *c.baseURL
	endpoint.Path = operation.Path()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create workspace publisher request")
	}
	request.Header.Set("Authorization", "Bearer "+string(c.bearerToken))
	request.Header.Set(OperationCapabilityHeader, capability)
	request.Header.Set(OperationRequestDigestHeader, requestDigest)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.ContentLength = int64(len(body))
	if err := c.do(request, target); err != nil {
		return err
	}
	if lookup, ok := value.(commentReceiptRequest); ok {
		requestDigest = lookup.RequestDigest
	}
	if comment, ok := target.(*PullRequestCommentResponse); ok && (comment.OperationID != metadata.OperationID || comment.RequestDigest != requestDigest) {
		return fmt.Errorf("publisher comment receipt is not bound to this operation")
	}
	return nil
}

func (c *Client) do(request *http.Request, target any) error {
	response, err := c.httpClient.Do(request)
	if err != nil {
		return &transportError{cause: err}
	}
	defer response.Body.Close() //nolint:errcheck
	if response.StatusCode >= 300 && response.StatusCode < 400 && strings.TrimSpace(response.Header.Get("Location")) != "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, c.maxResponseBytes))
		return fmt.Errorf("workspace publisher redirects are forbidden")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, c.maxResponseBytes+1))
	_, capabilities := target.(*CapabilitiesResponse)
	if err != nil && capabilities && request.Method == http.MethodGet &&
		(response.StatusCode >= 200 && response.StatusCode < 300 || response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500) {
		if request.Context().Err() != nil {
			return &transportError{cause: request.Context().Err()}
		}
		return &transportError{cause: err}
	}
	if err != nil || int64(len(data)) > c.maxResponseBytes {
		return fmt.Errorf("workspace publisher response is invalid")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var envelope ErrorResponse
		if decodeErr := decodeStrict(data, &envelope); decodeErr != nil || envelope.Code == "" || envelope.Message == "" {
			return &ClientError{StatusCode: response.StatusCode, Response: ErrorResponse{Code: "invalid_error_response", Message: "publisher returned an invalid error", Retryable: response.StatusCode >= 500}}
		}
		envelope.Stage = response.Header.Get(DeltaRejectionStageHeader)
		if _, known := publisher.ParseDeltaRejectionStage(envelope.Stage); !known || envelope.Code != "unsafe_delta" {
			envelope.Stage = ""
		}
		failure := &ClientError{StatusCode: response.StatusCode, Response: envelope}
		if response.StatusCode == http.StatusTooManyRequests {
			if delay, err := strconv.ParseInt(response.Header.Get("Retry-After"), 10, 32); err == nil && delay > 0 {
				failure.RetryAfter = time.Duration(delay) * time.Second
			}
		}
		return failure
	}
	if err := decodeStrict(data, target); err != nil {
		return fmt.Errorf("workspace publisher response is invalid")
	}
	return nil
}

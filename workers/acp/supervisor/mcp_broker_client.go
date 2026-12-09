package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/propagation"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

type MCPBroker interface {
	Call(context.Context, harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error)
}

type MCPBrokerFunc func(context.Context, harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error)

func (f MCPBrokerFunc) Call(ctx context.Context, request harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error) {
	return f(ctx, request)
}

const mcpBrokerErrorBodyLimit = 4 << 10

type controllerMCPBrokerClient struct {
	endpoint         *url.URL
	client           *http.Client
	namespace        string
	controllerBearer string
	capabilitySecret []byte
}

func NewControllerMCPBrokerClient(baseURL, namespace, bearer string, capabilitySecret []byte) (MCPBroker, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || (parsed.Scheme != providerProxyScheme && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("MCP broker URL is invalid")
	}
	parsed.Path = harnessv2.MCPBrokerCallPath
	namespace = strings.TrimSpace(namespace)
	if namespace == "" || len(strings.TrimSpace(bearer)) < 32 || len(capabilitySecret) < harnessv2.MinCapabilitySecretBytes {
		return nil, fmt.Errorf("MCP broker identity is invalid")
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           100,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
	return &controllerMCPBrokerClient{
		endpoint: parsed,
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		namespace: namespace, controllerBearer: bearer,
		capabilitySecret: append([]byte(nil), capabilitySecret...),
	}, nil
}

func (c *controllerMCPBrokerClient) Call(ctx context.Context, request harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error) {
	request.Namespace = c.namespace
	digest, err := harnessv2.CanonicalRequestDigest(request)
	if err != nil {
		return harnessv2.MCPBrokerCallResponse{}, err
	}
	if request.Metadata.RequestDigest != "" && request.Metadata.RequestDigest != digest {
		return harnessv2.MCPBrokerCallResponse{}, fmt.Errorf("MCP broker request digest is already sealed differently")
	}
	request.Metadata.RequestDigest = digest
	if _, err := request.ValidateAt(time.Now().UTC()); err != nil {
		return harnessv2.MCPBrokerCallResponse{}, err
	}
	capability, err := harnessv2.SignOperationCapability(c.capabilitySecret, harnessv2.ClaimsForMutation(request.Metadata))
	if err != nil {
		return harnessv2.MCPBrokerCallResponse{}, err
	}
	body, err := json.Marshal(request)
	if err != nil {
		return harnessv2.MCPBrokerCallResponse{}, err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return harnessv2.MCPBrokerCallResponse{}, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+c.controllerBearer)
	httpRequest.Header.Set(harnessv2.OperationCapabilityHeader, capability)
	httpRequest.Header.Set(harnessv2.MCPBrokerPoolNamespaceHeader, request.Namespace)
	httpRequest.Header.Set(harnessv2.MCPBrokerPoolUIDHeader, string(request.Metadata.Fence.RuntimePoolUID))
	propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(httpRequest.Header))
	response, err := c.client.Do(httpRequest)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return harnessv2.MCPBrokerCallResponse{}, context.Canceled
		}
		return harnessv2.MCPBrokerCallResponse{}, &harnessv2.MCPBrokerError{Code: harnessv2.MCPBrokerErrorUnreachable}
	}
	defer response.Body.Close() //nolint:errcheck
	if response.StatusCode != http.StatusOK {
		errorBody, _ := io.ReadAll(io.LimitReader(response.Body, mcpBrokerErrorBodyLimit))
		return harnessv2.MCPBrokerCallResponse{}, &harnessv2.MCPBrokerError{
			Status: response.StatusCode, Code: harnessv2.DecodeMCPBrokerErrorCode(errorBody),
		}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(harnessv2.MaxMCPResultBytes+(64<<10))))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return harnessv2.MCPBrokerCallResponse{}, context.Canceled
		}
		return harnessv2.MCPBrokerCallResponse{}, &harnessv2.MCPBrokerError{Status: response.StatusCode, Code: harnessv2.MCPBrokerErrorUnreachable}
	}
	var decoded harnessv2.MCPBrokerCallResponse
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil || decoded.CallID != request.Call.CallID {
		return harnessv2.MCPBrokerCallResponse{}, &harnessv2.MCPBrokerError{Status: response.StatusCode, Code: harnessv2.MCPBrokerErrorInvalidResponse}
	}
	if err := decoded.Validate(); err != nil {
		return harnessv2.MCPBrokerCallResponse{}, &harnessv2.MCPBrokerError{Status: response.StatusCode, Code: harnessv2.MCPBrokerErrorInvalidResponse}
	}
	return decoded, nil
}

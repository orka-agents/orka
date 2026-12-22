package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
)

const (
	teammateRecordMaxBytes   = 1 << 20
	teammateMessagesMaxBytes = 64 << 20
)

type TeammateDetail struct {
	Name      string         `json:"name"`
	Namespace string         `json:"namespace"`
	UID       string         `json:"uid"`
	Status    map[string]any `json:"status"`
}

type TeammateMessage struct {
	ID        string `json:"id"`
	EntryID   string `json:"entryID"`
	Order     int64  `json:"order"`
	Epoch     int64  `json:"epoch"`
	Kind      string `json:"kind"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	CreatedAt string `json:"createdAt"`
}

type TeammateMessagePage struct {
	Messages []TeammateMessage `json:"messages"`
	Next     string            `json:"next"`
}

type TeammateReceipt struct {
	EntryID string `json:"entryID"`
	State   string `json:"state"`
}

type ListTeammateMessagesOptions struct {
	UID   string
	After string
	Limit int
}

type SendTeammateMessageRequest struct {
	UID            string `json:"uid"`
	Text           string `json:"text"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type teammateOperation struct {
	method   string
	suffix   string
	denied   string
	conflict string
	maxBytes int64
}

const (
	teammateOwnerOnly = "access denied; only the Teammate's enrolled owner, signed in as a person and without a transaction token, can use its messages"
	teammateReplaced  = "the Teammate changed or was replaced; check 'orka teammate status'"
)

var (
	teammateGet = teammateOperation{
		method: http.MethodGet, maxBytes: teammateRecordMaxBytes, conflict: teammateReplaced,
		denied: "access denied; sign in as the Teammate's owner or use a Kubernetes identity allowed to get it",
	}
	teammateList = teammateOperation{
		method: http.MethodGet, suffix: "/messages", maxBytes: teammateMessagesMaxBytes,
		denied: teammateOwnerOnly, conflict: teammateReplaced,
	}
	teammateSend = teammateOperation{
		method: http.MethodPost, suffix: "/messages", maxBytes: teammateRecordMaxBytes, denied: teammateOwnerOnly,
		conflict: "the Teammate changed or was replaced, or the idempotency key was already used with different text",
	}
)

func (c *Client) GetTeammate(ctx context.Context, name string) (*TeammateDetail, error) {
	var detail TeammateDetail
	if err := c.teammateRequest(ctx, teammateGet, name, nil, nil, &detail); err != nil {
		return nil, err
	}
	if detail.Name != name || detail.UID == "" || (c.Namespace != "" && detail.Namespace != c.Namespace) {
		return nil, errors.New("the server's response does not describe the requested Teammate")
	}
	return &detail, nil
}

func (c *Client) ListTeammateMessages(ctx context.Context, name string, opts ListTeammateMessagesOptions) (*TeammateMessagePage, error) {
	query := map[string]string{"uid": opts.UID, "after": opts.After}
	if opts.Limit > 0 {
		query["limit"] = strconv.Itoa(opts.Limit)
	}
	var page TeammateMessagePage
	if err := c.teammateRequest(ctx, teammateList, name, query, nil, &page); err != nil {
		return nil, err
	}
	if page.Messages == nil {
		page.Messages = []TeammateMessage{}
	}
	return &page, nil
}

func (c *Client) SendTeammateMessage(ctx context.Context, name string, request SendTeammateMessageRequest) (*TeammateReceipt, error) {
	var receipt TeammateReceipt
	if err := c.teammateRequest(ctx, teammateSend, name, nil, request, &receipt); err != nil {
		return nil, err
	}
	if receipt.EntryID == "" {
		return nil, errors.New("the server's response is not a message receipt")
	}
	return &receipt, nil
}

func (c *Client) SuspendTeammate(ctx context.Context, name, uid string) error {
	return c.setTeammateSuspension(ctx, name, uid, "/suspend")
}

func (c *Client) ResumeTeammate(ctx context.Context, name, uid string) error {
	return c.setTeammateSuspension(ctx, name, uid, "/resume")
}

func (c *Client) setTeammateSuspension(ctx context.Context, name, uid, suffix string) error {
	operation := teammateOperation{
		method: http.MethodPost, suffix: suffix, conflict: teammateReplaced,
		denied: "access denied; sign in as the Teammate's owner or use a Kubernetes identity allowed to update it",
	}
	return c.teammateRequest(ctx, operation, name, nil, map[string]string{"uid": uid}, nil)
}

func (c *Client) teammateRequest(ctx context.Context, operation teammateOperation, name string, query map[string]string, payload, response any) error {
	endpoint, err := c.resourceURL("/api/v1/teammates/"+url.PathEscape(name)+operation.suffix, query)
	if err != nil {
		return errors.New("the server URL is invalid")
	}
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return errors.New("the request could not be encoded")
		}
		body = bytes.NewReader(encoded)
	}
	req, err := c.newRequest(ctx, operation.method, endpoint, body)
	if err != nil {
		return errors.New("the request could not be created")
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	httpClient := *c.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := httpClient.Do(req)
	if err != nil {
		return teammateTransportError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return &HTTPResponseError{StatusCode: resp.StatusCode, body: operation.explain(resp)}
	}
	if response == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, operation.maxBytes+1))
	if err != nil {
		return teammateTransportError(ctx, err)
	}
	if int64(len(data)) > operation.maxBytes {
		return fmt.Errorf("the server's response exceeds %d bytes", operation.maxBytes)
	}
	if err := json.Unmarshal(data, response); err != nil {
		return errors.New("the server's response is not a valid Teammate response")
	}
	return nil
}

func (operation teammateOperation) explain(resp *http.Response) string {
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "the server rejected the request as invalid"
	case http.StatusUnauthorized:
		return "authentication failed"
	case http.StatusForbidden:
		return operation.denied
	case http.StatusNotFound:
		return "Teammate not found, or Teammates are not enabled on this server"
	case http.StatusConflict, http.StatusPreconditionFailed:
		return operation.conflict
	case http.StatusGone:
		return "the cursor is outside the retained history; omit --after to restart at the oldest retained message"
	case http.StatusRequestEntityTooLarge:
		return "the message is too large; the limit is 128 KiB including the header the server adds"
	case http.StatusTooManyRequests:
		return "the Teammate's message limit was reached" + retryAfterHint(resp)
	case http.StatusServiceUnavailable:
		return "the Teammate is not available right now" + retryAfterHint(resp)
	}
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		return "the server answered with a redirect, which is not followed; use the final server URL"
	}
	if text := http.StatusText(resp.StatusCode); text != "" {
		return text
	}
	return "unexpected response"
}

func retryAfterHint(resp *http.Response) string {
	seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || seconds <= 0 {
		return ""
	}
	return fmt.Sprintf("; retry after %d seconds", seconds)
}

func teammateTransportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("request interrupted: %w", ctx.Err())
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		return fmt.Errorf("request failed: %w", opErr)
	}
	if certErr, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return fmt.Errorf("request failed: %w", certErr)
	}
	return errors.New("the request failed before a complete response arrived")
}

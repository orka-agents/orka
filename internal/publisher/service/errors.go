package service

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/publisher"
)

var (
	ErrUnauthorized      = errors.New("workspace publisher authorization failed")
	ErrInvalidRequest    = errors.New("invalid workspace publisher request")
	ErrOperationConflict = errors.New("workspace publisher operation conflicts with durable journal")
	ErrJournalFull       = errors.New("workspace publisher durable journal is full")
	ErrCredential        = errors.New("workspace publisher credential reference is invalid")
	ErrArtifactTransport = errors.New("workspace publisher artifact transport failed")
	ErrSCMTransport      = errors.New("workspace publisher SCM transport failed")
	ErrNotConfigured     = errors.New("workspace publisher feature is not configured")
	ErrBusy              = errors.New("workspace publisher is at its concurrency limit")
)

type operationError struct {
	kind       error
	code       string
	message    string
	status     int
	retryable  bool
	retryAfter time.Duration
	cause      error
	stage      publisher.DeltaRejectionStage
}

func (e *operationError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.message, e.cause)
	}
	return e.message
}

func (e *operationError) RetryAfter() time.Duration {
	if e == nil {
		return 0
	}
	return e.retryAfter
}

func (e *operationError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.kind == nil {
		return e.cause
	}
	if e.cause == nil {
		return e.kind
	}
	return errors.Join(e.kind, e.cause)
}

func apiError(kind error, code, message string, status int, retryable bool, cause error) error {
	return &operationError{kind: kind, code: code, message: message, status: status, retryable: retryable, cause: cause}
}

func apiErrorWithRetryAfter(kind error, code, message string, status int, retryable bool, retryAfter time.Duration, cause error) error {
	return &operationError{kind: kind, code: code, message: message, status: status, retryable: retryable, retryAfter: retryAfter, cause: cause}
}

func parseRetryAfter(header http.Header, now time.Time) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds > 0 {
		const maxSeconds = int64(math.MaxInt64) / int64(time.Second)
		if seconds > maxSeconds {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(raw)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

func setRetryAfterHeader(writer http.ResponseWriter, err error) {
	var retryError interface{ RetryAfter() time.Duration }
	if !errors.As(err, &retryError) || retryError.RetryAfter() <= 0 {
		return
	}
	const maxSeconds = int64(math.MaxInt64) / int64(time.Second)
	delay := retryError.RetryAfter()
	seconds := int64(delay / time.Second)
	if delay%time.Second != 0 && seconds < maxSeconds {
		seconds++
	}
	writer.Header().Set("Retry-After", strconv.FormatInt(min(max(seconds, int64(1)), maxSeconds), 10))
}

func invalidRequest(message string, cause error) error {
	return apiError(ErrInvalidRequest, "invalid_request", message, http.StatusBadRequest, false, cause)
}

func errorResponse(err error, metadata OperationMetadata, requestDigest string) (int, ErrorResponse, bool) {
	if typed, ok := errors.AsType[*operationError](err); ok {
		return typed.status, ErrorResponse{
			Code: typed.code, Message: typed.message, Retryable: typed.retryable, Stage: string(typed.stage),
			OperationID: metadata.OperationID, RequestDigest: requestDigest,
		}, !typed.retryable
	}
	return http.StatusBadGateway, ErrorResponse{
		Code: "upstream_failure", Message: "the clean-room operation did not complete", Retryable: true,
		OperationID: metadata.OperationID, RequestDigest: requestDigest,
	}, false
}

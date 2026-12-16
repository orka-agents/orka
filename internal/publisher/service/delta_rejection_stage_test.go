package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/publisher"
)

func TestUnsafeDeltaResponseCarriesOnlyTheRejectionStage(t *testing.T) {
	const leakedPath = "internal/secret-dir/private_token.go"
	const leakedDigest = "sha256:5f2b6e"
	for _, stage := range publisher.DeltaRejectionStages() {
		t.Run(string(stage), func(t *testing.T) {
			cause := &publisher.Error{
				Kind: publisher.ErrUnsafeDelta, Operation: "validate delta addition",
				Detail: fmt.Sprintf("%q already exists in trusted baseline %s", leakedPath, leakedDigest), Stage: stage,
			}
			if stage == publisher.DeltaRejectionNoTreeChange {
				cause.Kind = publisher.ErrUnsupportedDelta
			}
			var logs bytes.Buffer
			server := &Server{config: Config{Logger: slog.New(slog.NewJSONHandler(&logs, nil)), MaxResponseBytes: 1 << 20}}
			recorder := httptest.NewRecorder()
			server.writeOperationError(recorder, OperationPublicationPrepare, OperationMetadata{OperationID: "operation"}, "", fmt.Errorf("prepare: %w", cause))

			if recorder.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422", recorder.Code)
			}
			response := decodePreviousErrorEnvelope(t, recorder.Body.Bytes())
			if response.Code != "unsafe_delta" || response.Message != "workspace delta is unsafe or unsupported" || response.Retryable {
				t.Fatalf("response = %+v, want the unchanged unsafe_delta contract", response)
			}
			if got := recorder.Header().Get(DeltaRejectionStageHeader); got != string(stage) {
				t.Fatalf("stage header = %q, want %q", got, stage)
			}
			if !strings.Contains(logs.String(), `"stage":"`+string(stage)+`"`) {
				t.Fatalf("log %s does not record stage %q", logs.String(), stage)
			}
			for _, output := range []string{recorder.Body.String(), logs.String(), recorder.Header().Get(DeltaRejectionStageHeader)} {
				for _, leaked := range []string{leakedPath, "secret-dir", leakedDigest, "trusted baseline"} {
					if strings.Contains(output, leaked) {
						t.Fatalf("output %s leaks %q", output, leaked)
					}
				}
			}
		})
	}
}

func TestOtherPublisherErrorsCarryNoRejectionStage(t *testing.T) {
	for _, err := range []error{
		&publisher.Error{Kind: publisher.ErrUnsafeDelta, Operation: "validate", Detail: "secret/path"},
		&publisher.Error{Kind: publisher.ErrSourceMoved, Operation: "observe", Stage: publisher.DeltaRejectionBaselineAddition},
		errors.New("plain"),
	} {
		_, response, _ := errorResponse(classifyPublisherError(err), OperationMetadata{}, "")
		if response.Stage != "" {
			t.Fatalf("errorResponse(%v) stage = %q, want empty", err, response.Stage)
		}
		server := &Server{config: Config{Logger: slog.New(slog.DiscardHandler), MaxResponseBytes: 1 << 20}}
		recorder := httptest.NewRecorder()
		server.writeOperationError(recorder, OperationPublicationPrepare, OperationMetadata{OperationID: "operation"}, "", err)
		if got := recorder.Header().Values(DeltaRejectionStageHeader); len(got) != 0 {
			t.Fatalf("writeOperationError(%v) stage header = %q, want none", err, got)
		}
	}
}

func TestClientKeepsOnlyKnownUnsafeDeltaStages(t *testing.T) {
	const unsafeBody = `{"code":"unsafe_delta","message":"workspace delta is unsafe or unsupported","retryable":false}`
	cases := []struct {
		name, body, header, want string
	}{
		{"known stage", unsafeBody, "BaselineAddition", "BaselineAddition"},
		{"unknown stage", unsafeBody, "secret/dir/file.go", ""},
		{"stage on another code", `{"code":"source_moved","message":"source ref moved","retryable":false}`, "BaselineAddition", ""},
		{"no stage", unsafeBody, "", ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				if testCase.header != "" {
					writer.Header().Set(DeltaRejectionStageHeader, testCase.header)
				}
				writer.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = writer.Write([]byte(testCase.body))
			}))
			t.Cleanup(server.Close)
			_, err := newTransportTestClient(t, server.URL).Capabilities(context.Background())
			clientErr, ok := errors.AsType[*ClientError](err)
			if !ok {
				t.Fatalf("error = %v, want ClientError", err)
			}
			if clientErr.Response.Stage != testCase.want {
				t.Fatalf("stage = %q, want %q", clientErr.Response.Stage, testCase.want)
			}
			if strings.Contains(clientErr.Error(), "secret") {
				t.Fatalf("client error %q leaks the stage text", clientErr.Error())
			}
		})
	}
}

type previousErrorEnvelope struct {
	Code          string `json:"code"`
	Message       string `json:"message"`
	Retryable     bool   `json:"retryable"`
	OperationID   string `json:"operationId,omitempty"`
	RequestDigest string `json:"requestDigest,omitempty"`
}

func decodePreviousErrorEnvelope(t *testing.T, body []byte) previousErrorEnvelope {
	t.Helper()
	var envelope previousErrorEnvelope
	if err := decodeStrict(body, &envelope); err != nil {
		t.Fatalf("previous strict client cannot decode %s: %v", body, err)
	}
	return envelope
}

type capturedOperationResponse struct {
	http.ResponseWriter
	body *bytes.Buffer
}

func (c capturedOperationResponse) Write(data []byte) (int, error) {
	c.body.Write(data)
	return c.ResponseWriter.Write(data)
}

func TestUnsafeDeltaStageHeaderIsFreshOnlyAndReplayKeepsTheBody(t *testing.T) {
	fixture := newServiceFixture(t)
	type stageRequest struct {
		Metadata OperationMetadata `json:"metadata"`
	}
	var executions int
	var headers []http.Header
	var bodies []string
	operations := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		captured := capturedOperationResponse{ResponseWriter: writer, body: &bytes.Buffer{}}
		fixture.server.serveOperation(captured, request, OperationPublicationPrepare,
			func(body []byte) (OperationMetadata, any, error) {
				var value stageRequest
				if err := decodeStrict(body, &value); err != nil {
					return value.Metadata, nil, invalidRequest("stage request JSON is invalid", err)
				}
				return value.Metadata, value, nil
			},
			func(context.Context, OperationMetadata, string, journalRecord, any) (int, any, error) {
				executions++
				return 0, nil, fmt.Errorf("prepare: %w", &publisher.Error{
					Kind: publisher.ErrUnsafeDelta, Operation: "validate delta addition", Stage: publisher.DeltaRejectionBaselineAddition,
				})
			})
		headers = append(headers, writer.Header().Clone())
		bodies = append(bodies, captured.body.String())
	}))
	t.Cleanup(operations.Close)
	client, err := NewClient(ClientConfig{
		BaseURL: operations.URL, HTTPClient: operations.Client(), BearerToken: fixture.bearer,
		CapabilitySecret: fixture.operationSecret, CapabilityTTL: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	metadata := OperationMetadata{Namespace: testNamespace, OperationID: "prepare-stage-replay", PublicationID: "publication-stage-replay"}

	stages := make([]string, 0, 2)
	for range 2 {
		err := client.post(context.Background(), OperationPublicationPrepare, metadata, stageRequest{Metadata: metadata}, nil)
		clientErr, ok := errors.AsType[*ClientError](err)
		if !ok || clientErr.Response.Code != "unsafe_delta" {
			t.Fatalf("post error = %v, want unsafe_delta ClientError", err)
		}
		stages = append(stages, clientErr.Response.Stage)
	}
	if executions != 1 {
		t.Fatalf("executions = %d, want 1 with the second response replayed from the journal", executions)
	}
	if stages[0] != string(publisher.DeltaRejectionBaselineAddition) || stages[1] != "" {
		t.Fatalf("client stages = %q, want the fresh stage then none on replay", stages)
	}
	if got := headers[0].Get(DeltaRejectionStageHeader); got != string(publisher.DeltaRejectionBaselineAddition) {
		t.Fatalf("fresh stage header = %q", got)
	}
	if got := headers[1].Values(DeltaRejectionStageHeader); len(got) != 0 {
		t.Fatalf("replayed stage header = %q, want none", got)
	}
	if strings.TrimSpace(bodies[0]) != strings.TrimSpace(bodies[1]) {
		t.Fatalf("replayed body changed:\nfresh=%s\nreplay=%s", bodies[0], bodies[1])
	}
	for _, body := range bodies {
		decodePreviousErrorEnvelope(t, []byte(body))
	}
}

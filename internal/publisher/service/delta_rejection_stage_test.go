package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
			var response ErrorResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if response.Code != "unsafe_delta" || response.Message != "workspace delta is unsafe or unsupported" || response.Retryable {
				t.Fatalf("response = %+v, want the unchanged unsafe_delta contract", response)
			}
			if response.Stage != string(stage) {
				t.Fatalf("response stage = %q, want %q", response.Stage, stage)
			}
			if !strings.Contains(logs.String(), `"stage":"`+string(stage)+`"`) {
				t.Fatalf("log %s does not record stage %q", logs.String(), stage)
			}
			for _, output := range []string{recorder.Body.String(), logs.String()} {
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
	}
}

func TestClientKeepsOnlyKnownUnsafeDeltaStages(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"known stage", `{"code":"unsafe_delta","message":"workspace delta is unsafe or unsupported","retryable":false,"stage":"BaselineAddition"}`, "BaselineAddition"},
		{"unknown stage", `{"code":"unsafe_delta","message":"workspace delta is unsafe or unsupported","retryable":false,"stage":"secret/dir/file.go"}`, ""},
		{"stage on another code", `{"code":"source_moved","message":"source ref moved","retryable":false,"stage":"BaselineAddition"}`, ""},
		{"no stage", `{"code":"unsafe_delta","message":"workspace delta is unsafe or unsupported","retryable":false}`, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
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

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

func decodeACPMCPBrokerErrorCode(t *testing.T, response *httptest.ResponseRecorder) harnessv2.MCPBrokerErrorCode {
	t.Helper()
	var body harnessv2.MCPBrokerErrorBody
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("broker error body %q: %v", response.Body.String(), err)
	}
	if body.Error == "" {
		t.Fatalf("broker error body %q has no message", response.Body.String())
	}
	return body.Code
}

func TestACPMCPBrokerErrorResponsesCarryTypedCodes(t *testing.T) {
	effects, fence := newMCPBrokerControlStore(t)
	request, profile := testMCPBrokerRequest(t, harnessv2.MCPToolEffectReadOnly)
	bearer := strings.Repeat("b", 32)
	capability := []byte(strings.Repeat("c", 32))
	promptAllowed, executeErr := true, error(nil)
	resolvedProfile := profile
	broker := &ACPMCPBroker{
		Credentials: ACPMCPBrokerCredentialResolverFunc(func(_ context.Context, got harnessv2.MCPBrokerCallRequest) (ACPMCPBrokerCredentials, error) {
			return ACPMCPBrokerCredentials{
				ControllerBearerToken: bearer, CapabilitySecret: capability,
				ExpectedFence: got.Metadata.Fence, RuntimeProfile: resolvedProfile, ControllerFence: fence,
			}, nil
		}),
		Prompts: ACPMCPPromptAuthorizerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) error {
			if !promptAllowed {
				return store.ErrConflict
			}
			return nil
		}),
		Executor: ACPMCPToolExecutorFunc(func(context.Context, harnessv2.MCPBrokerCallRequest, harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
			if executeErr != nil {
				return nil, executeErr
			}
			return json.RawMessage(acpMCPTestOKBody), nil
		}),
		Effects: effects,
	}

	cases := []struct {
		name   string
		setup  func()
		bearer string
		secret []byte
		status int
		code   harnessv2.MCPBrokerErrorCode
	}{
		{name: "wrong bearer", bearer: strings.Repeat("x", 32), secret: capability, status: http.StatusUnauthorized, code: harnessv2.MCPBrokerErrorAuthenticationFailed},
		{name: "wrong capability", bearer: bearer, secret: []byte(strings.Repeat("x", 32)), status: http.StatusForbidden, code: harnessv2.MCPBrokerErrorOperationNotAuthorized},
		{name: "inactive prompt", setup: func() { promptAllowed = false }, bearer: bearer, secret: capability, status: http.StatusForbidden, code: harnessv2.MCPBrokerErrorPromptInactive},
		{name: "stale policy", setup: func() {
			promptAllowed = true
			resolvedProfile.ToolPolicyDigest = testControllerMCPDigest("stale")
		}, bearer: bearer, secret: capability, status: http.StatusGone, code: harnessv2.MCPBrokerErrorPolicyStale},
		{name: "tool execution failure", setup: func() {
			resolvedProfile = profile
			executeErr = errors.New("private executor diagnostic")
		}, bearer: bearer, secret: capability, status: http.StatusBadGateway, code: harnessv2.MCPBrokerErrorToolExecutionFailed},
	}
	for _, tc := range cases {
		if tc.setup != nil {
			tc.setup()
		}
		response := performMCPBrokerCall(t, broker, request, tc.bearer, tc.secret)
		if response.Code != tc.status {
			t.Fatalf("%s status = %d body=%s, want %d", tc.name, response.Code, response.Body.String(), tc.status)
		}
		if got := decodeACPMCPBrokerErrorCode(t, response); got != tc.code {
			t.Fatalf("%s code = %q, want %q", tc.name, got, tc.code)
		}
		if strings.Contains(response.Body.String(), "private executor diagnostic") {
			t.Fatalf("%s leaked the executor diagnostic: %s", tc.name, response.Body.String())
		}
	}
}

type taskStateACPMCPResolver struct {
	err error
}

func (r taskStateACPMCPResolver) PreAuthenticateACPMCPBroker(context.Context, string, string, string) error {
	return nil
}

func (r taskStateACPMCPResolver) ResolveACPMCPBrokerCredentials(context.Context, harnessv2.MCPBrokerCallRequest) (ACPMCPBrokerCredentials, error) {
	return ACPMCPBrokerCredentials{}, r.err
}

func performPreAuthenticatedMCPBrokerCall(t *testing.T, broker http.Handler, request harnessv2.MCPBrokerCallRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	httpRequest := httptest.NewRequest(http.MethodPost, harnessv2.MCPBrokerCallPath, bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+strings.Repeat("b", 32))
	httpRequest.Header.Set(harnessv2.MCPBrokerPoolNamespaceHeader, request.Namespace)
	httpRequest.Header.Set(harnessv2.MCPBrokerPoolUIDHeader, string(request.Metadata.Fence.RuntimePoolUID))
	response := httptest.NewRecorder()
	broker.ServeHTTP(response, httpRequest)
	return response
}

func repositoryValidationReviewTaskForBrokerTest(namespace string) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: acpDispatcherTestTaskName, Namespace: namespace, UID: types.UID(acpDispatcherTaskUID),
			Labels: map[string]string{labels.LabelCreatedBy: "repository-monitor"},
			Annotations: map[string]string{
				labels.AnnotationRepositoryMonitorName: "monitor",
				labels.AnnotationMonitorRunID:          "run-1",
				labels.AnnotationMonitorItemKind:       repositoryMonitorPullRequestKind,
				labels.AnnotationMonitorItemNumber:     "7",
				labels.AnnotationMonitorHeadSHA:        repositoryMonitorTestHeadSHA,
			},
		},
	}
}

func TestACPMCPBrokerReportsTaskStateRefusalOnlyAfterPoolAuthentication(t *testing.T) {
	effects, _ := newMCPBrokerControlStore(t)
	request, _ := testMCPBrokerRequestForTool(t, harnessv2.MCPToolEffectReadOnly, tools.RunValidationToolName)
	reviewTask := repositoryValidationReviewTaskForBrokerTest(request.Namespace)
	execution := &corev1alpha1.TaskExecutionStatus{RuntimePoolUID: string(request.Metadata.Fence.RuntimePoolUID)}
	stateErr := newACPMCPTaskStateError(harnessv2.MCPBrokerErrorTaskIdentityChanged, reviewTask, execution, errors.New("active MCP task identity does not match request"))
	reader := fake.NewClientBuilder().WithScheme(repositoryMonitorValidationTestScheme(t)).WithObjects(reviewTask).Build()
	broker := &ACPMCPBroker{
		Credentials: taskStateACPMCPResolver{err: stateErr},
		Prompts:     ACPMCPPromptAuthorizerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) error { return nil }),
		Executor: ACPMCPToolExecutorFunc(func(context.Context, harnessv2.MCPBrokerCallRequest, harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
			t.Fatal("tool executed for an inactive task")
			return nil, nil
		}),
		Effects: effects, ValidationRefusals: effects, ValidationReader: reader,
	}

	response := performPreAuthenticatedMCPBrokerCall(t, broker, request)
	if response.Code != http.StatusGone {
		t.Fatalf("identity change status = %d body=%s, want 410", response.Code, response.Body.String())
	}
	if got := decodeACPMCPBrokerErrorCode(t, response); got != harnessv2.MCPBrokerErrorTaskIdentityChanged {
		t.Fatalf("identity change code = %q", got)
	}
	refusal, err := tools.FindRepositoryValidationRefusal(context.Background(), effects, request.Namespace, tools.RepositoryValidationTaskName(reviewTask), string(reviewTask.UID))
	if err != nil || refusal == nil || refusal.Code != string(harnessv2.MCPBrokerErrorTaskIdentityChanged) ||
		!strings.Contains(refusal.Reason, "execution identity changed") {
		t.Fatalf("recorded refusal = %#v, err = %v", refusal, err)
	}

	freshRefusals, _ := newMCPBrokerControlStore(t)
	broker.ValidationRefusals = freshRefusals
	broker.Credentials = ACPMCPBrokerCredentialResolverFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) (ACPMCPBrokerCredentials, error) {
		return ACPMCPBrokerCredentials{}, stateErr
	})
	unauthenticated := performMCPBrokerCall(t, broker, request, strings.Repeat("b", 32), []byte(strings.Repeat("c", 32)))
	if unauthenticated.Code != http.StatusUnauthorized || decodeACPMCPBrokerErrorCode(t, unauthenticated) != harnessv2.MCPBrokerErrorAuthenticationFailed {
		t.Fatalf("task state without pool pre-authentication = %d %s, want authentication failure", unauthenticated.Code, unauthenticated.Body.String())
	}
	if recorded, err := tools.FindRepositoryValidationRefusal(context.Background(), freshRefusals, request.Namespace, tools.RepositoryValidationTaskName(reviewTask), string(reviewTask.UID)); err != nil || recorded != nil {
		t.Fatalf("unauthenticated refusal was recorded: %#v err=%v", recorded, err)
	}

	foreign := newACPMCPTaskStateError(harnessv2.MCPBrokerErrorTaskInactive, reviewTask,
		&corev1alpha1.TaskExecutionStatus{RuntimePoolUID: "other-pool"}, errors.New("active MCP task is not running"))
	if task := foreign.(*acpMCPTaskStateError).attributedTask(request, string(request.Metadata.Fence.RuntimePoolUID)); task != nil {
		t.Fatalf("task bound to another pool was attributed to the caller: %#v", task)
	}
}

func TestACPMCPBrokerRecordsRunValidationRefusals(t *testing.T) {
	cases := []struct {
		name       string
		tool       string
		prompt     bool
		result     string
		wantCode   string
		wantReason string
		execErr    bool
	}{
		{name: "broker refusal", tool: tools.RunValidationToolName, prompt: false,
			wantCode: string(harnessv2.MCPBrokerErrorPromptInactive), wantReason: "no longer active"},
		{name: "tool refusal", tool: tools.RunValidationToolName, prompt: true,
			result:   `{"success":false,"error":"review task validation image does not match the repository monitor","errorType":"validation_not_authorized"}`,
			wantCode: "validation_not_authorized", wantReason: "not authorized to run repository validation"},
		{name: "validation started", tool: tools.RunValidationToolName, prompt: true,
			result: `{"success":true,"data":{"task":"child"}}`},
		{name: "other tool refusal", tool: acpMCPTestToolName, prompt: false},
		{name: "outcome unknown after execution", tool: tools.RunValidationToolName, prompt: true, execErr: true},
		{name: "registry argument refusal", tool: tools.RunValidationToolName, prompt: true,
			result:   `{"isError":true,"code":"invalid_arguments","error":"command must be a string"}`,
			wantCode: "invalid_arguments", wantReason: "command was rejected"},
		{name: "outcome unknown result", tool: tools.RunValidationToolName, prompt: true,
			result: `{"isError":true,"code":"tool_outcome_unknown","error":"The tool may have run. Do not repeat it automatically."}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			effects, fence := newMCPBrokerControlStore(t)
			request, profile := testMCPBrokerRequestForTool(t, harnessv2.MCPToolEffectReadOnly, tc.tool)
			reviewTask := repositoryValidationReviewTaskForBrokerTest(request.Namespace)
			reader := fake.NewClientBuilder().WithScheme(repositoryMonitorValidationTestScheme(t)).WithObjects(reviewTask).Build()
			bearer := strings.Repeat("b", 32)
			capability := []byte(strings.Repeat("c", 32))
			broker := &ACPMCPBroker{
				Credentials: ACPMCPBrokerCredentialResolverFunc(func(_ context.Context, got harnessv2.MCPBrokerCallRequest) (ACPMCPBrokerCredentials, error) {
					return ACPMCPBrokerCredentials{
						ControllerBearerToken: bearer, CapabilitySecret: capability,
						ExpectedFence: got.Metadata.Fence, RuntimeProfile: profile, ControllerFence: fence,
						Task: ACPMCPAuthenticatedTask{Name: reviewTask.Name, Namespace: reviewTask.Namespace, UID: string(reviewTask.UID)},
					}, nil
				}),
				Prompts: ACPMCPPromptAuthorizerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) error {
					if !tc.prompt {
						return store.ErrConflict
					}
					return nil
				}),
				Executor: ACPMCPToolExecutorFunc(func(context.Context, harnessv2.MCPBrokerCallRequest, harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
					if tc.execErr {
						return nil, errors.New("validation task create timed out")
					}
					return json.RawMessage(tc.result), nil
				}),
				Effects: effects, ValidationRefusals: effects, ValidationReader: reader,
			}

			response := performMCPBrokerCall(t, broker, request, bearer, capability)
			if tc.execErr && decodeACPMCPBrokerErrorCode(t, response) != harnessv2.MCPBrokerErrorToolExecutionFailed {
				t.Fatalf("execution failure response = %d %s", response.Code, response.Body.String())
			}
			refusal, err := tools.FindRepositoryValidationRefusal(context.Background(), effects, request.Namespace, tools.RepositoryValidationTaskName(reviewTask), string(reviewTask.UID))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantCode == "" {
				if refusal != nil {
					t.Fatalf("unexpected refusal record %#v", refusal)
				}
				return
			}
			if refusal == nil || refusal.Code != tc.wantCode || !strings.Contains(refusal.Reason, tc.wantReason) {
				t.Fatalf("refusal = %#v, want code %q reason containing %q", refusal, tc.wantCode, tc.wantReason)
			}
		})
	}
}

func TestACPMCPBrokerRefusalLogRedactsTheCause(t *testing.T) {
	var logged strings.Builder
	logger := funcr.New(func(prefix, args string) { logged.WriteString(args + "\n") }, funcr.Options{})
	ctx := log.IntoContext(context.Background(), logger)
	request, _ := testMCPBrokerRequest(t, harnessv2.MCPToolEffectReadOnly)
	outcome := &acpMCPBrokerOutcome{
		status: http.StatusBadGateway, code: harnessv2.MCPBrokerErrorToolExecutionFailed,
		cause: errors.New("tool returned HTTP 500: token=ghp_abcdefghijklmnopqrstuvwxyz0123456789\nforged=\"line\""),
	}
	(&ACPMCPBroker{}).observeOutcome(ctx, outcome, &request)
	text := logged.String()
	if !strings.Contains(text, string(harnessv2.MCPBrokerErrorToolExecutionFailed)) || !strings.Contains(text, "may have run") || strings.Contains(text, "refused") {
		t.Fatalf("refusal log = %q, want the code logged as a failure that may have run, not as a refusal", text)
	}
	if strings.Contains(text, "ghp_abcdefghijklmnopqrstuvwxyz0123456789") || strings.Contains(text, "\\nforged") {
		t.Fatalf("refusal log = %q leaked a credential or a control character", text)
	}
}

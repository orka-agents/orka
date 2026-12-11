//go:build e2e
// +build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/orka-agents/orka/test/utils"
)

var _ = Describe("Human Approval Gate", Ordered, func() {
	const (
		approvalProviderName = "e2e-approval-provider"
		approvalAgentName    = "e2e-approval-agent"
		approvalToolName     = "e2e-dispatch-work-order"
		approvalTaskName     = "e2e-approval-task"
		approvalMockName     = "e2e-approval-mock"
		approvalMockPort     = 8080
		approvalAPIProxyPort = 18123
	)

	var (
		apiBaseURL     string
		portForwardCmd *exec.Cmd
		cancelPF       func()
	)

	BeforeAll(func() {
		By("deploying the in-cluster approval mock service")
		applyApprovalMockService(approvalMockName, approvalToolName, approvalMockPort)

		By("creating a Provider backed by the mock OpenAI-compatible service")
		Expect(createK8sSecret("e2e-approval-openai-secret", namespace, map[string]string{"api-key": "test-key"})).To(Succeed())
		mockBaseURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1", approvalMockName, namespace, approvalMockPort)
		createProviderCRD(approvalProviderName, "openai", "e2e-approval-openai-secret", "api-key", mockBaseURL, "e2e-approval-model")

		By("starting a controller API port-forward for approval decisions")
		var err error
		var cancel context.CancelFunc
		apiBaseURL, cancel, portForwardCmd, err = startControllerAPIPortForward(approvalAPIProxyPort)
		Expect(err).NotTo(HaveOccurred())
		cancelPF = cancel
	})

	AfterAll(func() {
		By("stopping controller API port-forward")
		if cancelPF != nil {
			cancelPF()
		}
		if portForwardCmd != nil && portForwardCmd.Process != nil {
			_ = portForwardCmd.Wait()
		}

		By("cleaning up approval gate e2e resources")
		for _, args := range [][]string{
			{"delete", "task", approvalTaskName, "-n", namespace, "--ignore-not-found"},
			{"delete", "agent", approvalAgentName, "-n", namespace, "--ignore-not-found"},
			{"delete", "tool", approvalToolName, "-n", namespace, "--ignore-not-found"},
			{"delete", "provider", approvalProviderName, "-n", namespace, "--ignore-not-found"},
			{"delete", "secret", "e2e-approval-openai-secret", "-n", namespace, "--ignore-not-found"},
			{"delete", "deployment", approvalMockName, "-n", namespace, "--ignore-not-found"},
			{"delete", "service", approvalMockName, "-n", namespace, "--ignore-not-found"},
			{"delete", "configmap", approvalMockName, "-n", namespace, "--ignore-not-found"},
		} {
			cmd := exec.Command("kubectl", args...)
			_, _ = utils.Run(cmd)
		}
	})

	AfterEach(func() {
		dumpDebugInfo(approvalTaskName)
	})

	It("parks before a gated custom tool and resumes after approval", func() {
		By("creating the approval-gated custom Tool")
		dispatchURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/dispatch", approvalMockName, namespace, approvalMockPort)
		applyApprovalDispatchTool(approvalToolName, dispatchURL)

		By("creating an autonomous agent that requires human approval for the custom Tool")
		agentManifest := fmt.Sprintf(`{
			"apiVersion": "core.orka.ai/v1alpha1",
			"kind": "Agent",
			"metadata": {"name": %q, "namespace": %q},
			"spec": {
				"providerRef": {"name": %q},
				"model": {"name": "e2e-approval-model"},
				"coordination": {
					"enabled": true,
					"autonomous": true,
					"maxIterations": 3,
					"approvalRequiredTools": [%q]
				}
			}
		}`, approvalAgentName, namespace, approvalProviderName, approvalToolName)
		applyManifest(agentManifest)

		By("creating an AI task that will call the gated tool")
		taskManifest := fmt.Sprintf(`{
			"apiVersion": "core.orka.ai/v1alpha1",
			"kind": "Task",
			"metadata": {"name": %q, "namespace": %q},
			"spec": {
				"type": "ai",
				"agentRef": {"name": %q},
				"ai": {
					"prompt": "Dispatch work order inc-1 with the custom tool, then report done.",
					"model": "e2e-approval-model",
					"providerRef": {"name": %q},
					"tools": [%q]
				}
			}
		}`, approvalTaskName, namespace, approvalAgentName, approvalProviderName, approvalToolName)
		applyManifest(taskManifest)

		By("waiting for the worker to request approval and park without executing the tool")
		approvalID := waitForPendingApproval(approvalTaskName, approvalToolName, 3*time.Minute)
		Expect(fetchApprovalMockDispatchCount(approvalMockName, approvalMockPort)).To(Equal(0))

		By("approving the requested action through the controller API")
		token, err := serviceAccountToken()
		Expect(err).NotTo(HaveOccurred())
		decideApproval(apiBaseURL, approvalTaskName, approvalID, "approve", token)

		By("waiting for the task to resume and succeed")
		phase := waitForTaskCompletion(approvalTaskName, 5*time.Minute)
		Expect(phase).To(Equal("Succeeded"))
		Expect(fetchApprovalMockDispatchCount(approvalMockName, approvalMockPort)).To(Equal(1))
	})
})

func applyApprovalMockService(name, toolName string, port int) {
	manifest := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: %[1]s
  namespace: %[2]s
data:
  server.py: |
    import json
    from http.server import BaseHTTPRequestHandler, HTTPServer

    dispatch_count = 0

    def write_json(handler, status, payload):
        body = json.dumps(payload).encode("utf-8")
        handler.send_response(status)
        handler.send_header("Content-Type", "application/json")
        handler.send_header("Content-Length", str(len(body)))
        handler.end_headers()
        handler.wfile.write(body)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            return

        def do_GET(self):
            if self.path == "/readyz":
                write_json(self, 200, {"ready": True})
                return
            if self.path == "/count":
                write_json(self, 200, {"count": dispatch_count})
                return
            write_json(self, 404, {"error": "not found"})

        def do_POST(self):
            global dispatch_count
            raw = self.rfile.read(int(self.headers.get("Content-Length", "0") or "0"))
            if self.path == "/v1/responses":
                write_json(self, 404, {"error": {"message": "responses not supported"}})
                return
            if self.path == "/v1/chat/completions":
                request = json.loads(raw.decode("utf-8") or "{}")
                messages = request.get("messages") or []
                tool_messages = [message for message in messages if message.get("role") == "tool"]
                if any(
                    message.get("name") == "update_plan" or message.get("tool_call_id") == "call-update-plan-1"
                    for message in tool_messages
                ):
                    write_json(self, 200, {
                        "id": "chatcmpl-approval-final",
                        "object": "chat.completion",
                        "created": 1,
                        "model": request.get("model", "e2e-approval-model"),
                        "choices": [{"index": 0, "message": {"role": "assistant", "content": "approval e2e complete"}, "finish_reason": "stop"}],
                        "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
                    })
                    return
                if tool_messages:
                    write_json(self, 200, {
                        "id": "chatcmpl-approval-plan",
                        "object": "chat.completion",
                        "created": 1,
                        "model": request.get("model", "e2e-approval-model"),
                        "choices": [{
                            "index": 0,
                            "message": {
                                "role": "assistant",
                                "content": "",
                                "tool_calls": [{
                                    "id": "call-update-plan-1",
                                    "type": "function",
                                    "function": {
                                        "name": "update_plan",
                                        "arguments": json.dumps({
                                            "summary": "approved dispatch completed",
                                            "progress_pct": 100,
                                            "goal_complete": True,
                                            "plan_document": "# Done",
                                        }),
                                    },
                                }],
                            },
                            "finish_reason": "tool_calls",
                        }],
                        "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
                    })
                    return
                write_json(self, 200, {
                    "id": "chatcmpl-approval-tool",
                    "object": "chat.completion",
                    "created": 1,
                    "model": request.get("model", "e2e-approval-model"),
                    "choices": [{
                        "index": 0,
                        "message": {
                            "role": "assistant",
                            "content": "",
                            "tool_calls": [{
                                "id": "call-dispatch-1",
                                "type": "function",
                                "function": {"name": "%[3]s", "arguments": "{\"incident\":\"inc-1\"}"},
                            }],
                        },
                        "finish_reason": "tool_calls",
                    }],
                    "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
                })
                return
            if self.path == "/dispatch":
                dispatch_count += 1
                write_json(self, 200, {"ok": True, "dispatchCount": dispatch_count})
                return
            write_json(self, 404, {"error": "not found"})

    HTTPServer(("0.0.0.0", %[4]d), Handler).serve_forever()
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  replicas: 1
  selector:
    matchLabels:
      app: %[1]s
  template:
    metadata:
      labels:
        app: %[1]s
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        seccompProfile:
          type: RuntimeDefault
      containers:
      - name: mock
        image: python:3.12-alpine
        imagePullPolicy: IfNotPresent
        command: ["python", "-B", "/app/server.py"]
        ports:
        - containerPort: %[4]d
        securityContext:
          allowPrivilegeEscalation: false
          readOnlyRootFilesystem: true
          capabilities:
            drop: ["ALL"]
        volumeMounts:
        - name: app
          mountPath: /app
          readOnly: true
      volumes:
      - name: app
        configMap:
          name: %[1]s
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  selector:
    app: %[1]s
  ports:
  - port: %[4]d
    targetPort: %[4]d
`, name, namespace, toolName, port)
	applyManifest(manifest)

	Eventually(func(g Gomega) {
		cmd := exec.Command("kubectl", "rollout", "status", "deployment/"+name, "-n", namespace, "--timeout=10s")
		_, err := utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
	}, 2*time.Minute, 5*time.Second).Should(Succeed())
}

func applyApprovalDispatchTool(name, dispatchURL string) {
	manifest := fmt.Sprintf(`{
		"apiVersion": "core.orka.ai/v1alpha1",
		"kind": "Tool",
		"metadata": {"name": %q, "namespace": %q},
		"spec": {
			"description": "Dispatch a work order after human approval.",
			"parameters": {
				"type": "object",
				"properties": {"incident": {"type": "string"}},
				"required": ["incident"]
			},
			"http": {"url": %q, "method": "POST", "timeout": "10s"}
		}
	}`, name, namespace, dispatchURL)
	applyManifest(manifest)
	waitForToolValidated(name)
}

func applyManifest(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}

func waitForPendingApproval(taskName, targetTool string, timeout time.Duration) string {
	var approvalID string
	pattern := regexp.MustCompile(`waiting for approval ([^\s]+) for ` + regexp.QuoteMeta(targetTool))
	Eventually(func(g Gomega) {
		cmd := exec.Command("kubectl", "get", "task", taskName,
			"-o", "jsonpath={.status.message}",
			"-n", namespace,
		)
		message, err := utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		match := pattern.FindStringSubmatch(message)
		g.Expect(match).To(HaveLen(2), "task should be parked on approval for %s, message=%q", targetTool, message)
		approvalID = match[1]
	}, timeout, 2*time.Second).Should(Succeed())
	return approvalID
}

func decideApproval(apiBaseURL, taskName, approvalID, decision, token string) {
	body := []byte(fmt.Sprintf(`{"decision":%q,"reason":"approval gate e2e"}`, decision))
	url := fmt.Sprintf(
		"%s/api/v1/tasks/%s/approvals/%s/decision?namespace=%s",
		strings.TrimRight(apiBaseURL, "/"), taskName, approvalID, namespace,
	)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(http.StatusOK))
}

func fetchApprovalMockDispatchCount(serviceName string, servicePort int) int {
	body, err := fetchServiceProxyBody(namespace, serviceName, servicePort, "/count")
	Expect(err).NotTo(HaveOccurred())
	var payload struct {
		Count int `json:"count"`
	}
	Expect(json.Unmarshal([]byte(body), &payload)).To(Succeed())
	return payload.Count
}

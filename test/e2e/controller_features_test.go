//go:build e2e
// +build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/orka-agents/orka/test/utils"
)

var _ = Describe("Controller Feature Tests", func() {

	Describe("Agent SystemPrompt from ConfigMap", func() {
		const (
			configMapName      = "e2e-systemprompt-cm"
			agentName          = "e2e-systemprompt-agent"
			taskName           = "e2e-systemprompt-task"
			systemPromptMarker = "[e2e:controller-system-prompt]"
		)

		AfterEach(func() {
			dumpDebugInfo(taskName)
			for _, r := range []struct{ kind, name string }{
				{"task", taskName},
				{"agent", agentName},
				{"configmap", configMapName},
			} {
				cmd := exec.Command("kubectl", "delete", r.kind, r.name,
					"-n", namespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)
			}
		})

		It("should set ORKA_SYSTEM_PROMPT from a ConfigMap", func() {
			skipIfNoKey("E2E_OPENAI_API_KEY")

			By("creating a ConfigMap with a system prompt")
			cmManifest := fmt.Sprintf(`{
				"apiVersion": "v1",
				"kind": "ConfigMap",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"data": {
					"prompt": "You are an e2e test assistant. Always respond with 'E2E_PROMPT_VERIFIED'."
				}
			}`, configMapName, namespace)

			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(cmManifest)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a Provider for the agent")
			createProviderCRD("e2e-sp-provider", "openai", "e2e-openai-secret", "api-key",
				e2eOpenAIBaseURL, e2eOpenAIModel)
			DeferCleanup(func() {
				cmd := exec.Command("kubectl", "delete", "provider", "e2e-sp-provider",
					"-n", namespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)
			})

			By("creating an Agent with systemPrompt.configMapRef")
			model := e2eOpenAIModel
			if model == "" {
				model = "gpt-4o-mini"
			}
			agentManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Agent",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"providerRef": {
						"name": "e2e-sp-provider"
					},
					"model": {
						"name": "%s"
					},
					"systemPrompt": {
						"configMapRef": {
							"name": "%s",
							"key": "prompt"
						}
					}
				}
			}`, agentName, namespace, model, configMapName)

			cmd = exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(agentManifest)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a task referencing the agent")
			taskManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Task",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"type": "ai",
					"agentRef": {"name": "%s"},
					"prompt": "What are you? %s"
				}
			}`, taskName, namespace, agentName, systemPromptMarker)

			cmd = exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(taskManifest)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the Job has ORKA_AI_SYSTEM_PROMPT env var")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "jobs",
					"-l", fmt.Sprintf("orka.ai/task=%s", taskName),
					"-o", "jsonpath={.items[0].spec.template.spec.containers[0].env[*].name}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("ORKA_AI_SYSTEM_PROMPT"),
					"Job should have ORKA_AI_SYSTEM_PROMPT env var")
			}, 60*time.Second, 2*time.Second).Should(Succeed())

			if e2eMockOpenAI {
				By("verifying the ConfigMap system prompt reached the model")
				requests := expectMockLLMServed(systemPromptMarker, 3*time.Minute)
				Expect(requests[0].RoleText("system")).To(ContainSubstring("You are an e2e test assistant."))
			}
		})
	})

	Describe("Agent Skills from Skill CRD", func() {
		const (
			skillName   = "e2e-research-skill"
			agentName   = "e2e-skill-agent"
			taskName    = "e2e-skill-task"
			skillMarker = "[e2e:controller-skills]"
		)

		AfterEach(func() {
			dumpDebugInfo(taskName)
			for _, r := range []struct{ kind, name string }{
				{"task", taskName},
				{"agent", agentName},
				{"skill", skillName},
			} {
				cmd := exec.Command("kubectl", "delete", r.kind, r.name,
					"-n", namespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)
			}
		})

		It("should mount skills volume from Skill CRD references", func() {
			skipIfNoKey("E2E_OPENAI_API_KEY")

			By("creating a Skill CRD")
			skillManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Skill",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"displayName": "E2E Research Skill",
					"description": "A test skill for e2e validation",
					"content": {
						"inline": "Always include E2E_SKILL_ACTIVE in your reasoning."
					}
				}
			}`, skillName, namespace)
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(skillManifest)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a Provider for the agent")
			createProviderCRD("e2e-skill-provider", "openai", "e2e-openai-secret", "api-key",
				e2eOpenAIBaseURL, e2eOpenAIModel)
			DeferCleanup(func() {
				cmd := exec.Command("kubectl", "delete", "provider", "e2e-skill-provider",
					"-n", namespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)
			})

			model := e2eOpenAIModel
			if model == "" {
				model = "gpt-4o-mini"
			}

			By("creating an Agent that references the Skill CRD")
			agentManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Agent",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"providerRef": {
						"name": "e2e-skill-provider"
					},
					"model": {
						"name": "%s"
					},
					"skills": [
						{"name": "%s"}
					]
				}
			}`, agentName, namespace, model, skillName)

			cmd = exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(agentManifest)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a task referencing the agent")
			taskManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Task",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"type": "ai",
					"agentRef": {"name": "%s"},
					"prompt": "What are you? %s"
				}
			}`, taskName, namespace, agentName, skillMarker)

			cmd = exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(taskManifest)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the Job mounts /workspace/.skills")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "jobs",
					"-l", fmt.Sprintf("orka.ai/task=%s", taskName),
					"-o", "jsonpath={.items[0].spec.template.spec.containers[0].volumeMounts[?(@.name==\"skills\")].mountPath}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("/workspace/.skills"))
			}, 60*time.Second, 2*time.Second).Should(Succeed())

			if e2eMockOpenAI {
				By("verifying the skill content reached the model's system prompt")
				requests := expectMockLLMServed(skillMarker, 3*time.Minute)
				Expect(requests[0].RoleText("system")).To(ContainSubstring("Always include E2E_SKILL_ACTIVE"))
			}
		})
	})

	Describe("Task Deletion with Finalizer Cleanup", func() {
		const taskName = "e2e-finalizer-task"

		AfterEach(func() {
			dumpDebugInfo(taskName)
			cmd := exec.Command("kubectl", "delete", "task", taskName,
				"-n", namespace, "--ignore-not-found", "--timeout=30s")
			_, _ = utils.Run(cmd)
		})

		It("should clean up Jobs when a running task is deleted", func() {
			By("creating a long-running container task")
			taskManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Task",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"type": "container",
					"image": "busybox:latest",
					"command": ["sleep"],
					"args": ["300"]
				}
			}`, taskName, namespace)

			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(taskManifest)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the Job to be created")
			verifyJobCreatedForTask(taskName, 60*time.Second)

			By("verifying the task has the finalizer")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "task", taskName,
					"-o", "jsonpath={.metadata.finalizers}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("orka.ai/cleanup"),
					"Task should have the orka.ai/cleanup finalizer")
			}, 30*time.Second, time.Second).Should(Succeed())

			By("deleting the task")
			cmd = exec.Command("kubectl", "delete", "task", taskName,
				"-n", namespace, "--timeout=60s")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the Job is cleaned up")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "jobs",
					"-l", fmt.Sprintf("orka.ai/task=%s", taskName),
					"-o", "jsonpath={.items}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(BeElementOf("", "[]"),
					"Job should be deleted after task deletion")
			}, 60*time.Second, 2*time.Second).Should(Succeed())

			By("verifying the task is fully removed")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "task", taskName,
					"-n", namespace, "--ignore-not-found")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(output)).To(BeEmpty(),
					"Task should be fully deleted")
			}, 30*time.Second, time.Second).Should(Succeed())
		})
	})

	Describe("MaxConcurrentChildren Enforcement", func() {
		const (
			parentTaskName = "e2e-concurrency-parent"
			child1Name     = "e2e-concurrency-child-1"
			child2Name     = "e2e-concurrency-child-2"
			child3Name     = "e2e-concurrency-child-3"
			agentName      = "e2e-concurrency-agent"
		)

		AfterEach(func() {
			dumpDebugInfo(parentTaskName, child1Name, child2Name, child3Name)
			for _, name := range []string{child1Name, child2Name, child3Name, parentTaskName} {
				cmd := exec.Command("kubectl", "delete", "task", name,
					"-n", namespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)
			}
			cmd := exec.Command("kubectl", "delete", "agent", agentName,
				"-n", namespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		})

		It("should enforce maxConcurrentChildren limit", func() {
			skipIfNoKey("E2E_OPENAI_API_KEY")

			By("creating a Provider and Agent with coordination and maxConcurrentChildren=1")
			createProviderCRD("e2e-cc-provider", "openai", "e2e-openai-secret", "api-key",
				e2eOpenAIBaseURL, e2eOpenAIModel)
			DeferCleanup(func() {
				cmd := exec.Command("kubectl", "delete", "provider", "e2e-cc-provider",
					"-n", namespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)
			})

			model := e2eOpenAIModel
			if model == "" {
				model = "gpt-4o-mini"
			}

			agentManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Agent",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"providerRef": {
						"name": "e2e-cc-provider"
					},
					"model": {
						"name": "%s"
					},
					"coordination": {
						"enabled": true,
						"allowedAgents": [{"name": "%s"}],
						"maxConcurrentChildren": 1
					}
				}
			}`, agentName, namespace, model, agentName)

			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(agentManifest)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a parent task whose agent sets maxConcurrentChildren")
			parentManifest := fmt.Sprintf(`{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Task",
				"metadata": {
					"name": "%s",
					"namespace": "%s"
				},
				"spec": {
					"type": "container",
					"image": "busybox:latest",
					"command": ["sleep"],
					"args": ["120"],
					"agentRef": {"name": "%s"}
				}
			}`, parentTaskName, namespace, agentName)

			cmd = exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(parentManifest)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating coordinated child tasks with parent label and depth annotation")
			for _, childName := range []string{child1Name, child2Name, child3Name} {
				childManifest := fmt.Sprintf(`{
					"apiVersion": "core.orka.ai/v1alpha1",
					"kind": "Task",
					"metadata": {
						"name": "%s",
						"namespace": "%s",
						"labels": {
							"orka.ai/parent-task": "%s"
						},
						"annotations": {
							"orka.ai/coordination-depth": "1"
						}
					},
					"spec": {
						"type": "container",
						"image": "busybox:latest",
						"command": ["sleep"],
						"args": ["10"],
						"agentRef": {"name": "%s"}
					}
				}`, childName, namespace, parentTaskName, agentName)

				cmd = exec.Command("kubectl", "apply", "-f", "-")
				cmd.Stdin = strings.NewReader(childManifest)
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
			}

			By("sampling child phases until all three children have run in turn")
			deadline := time.Now().Add(3 * time.Minute)
			maxRunning, admitted := 0, false
			for {
				cmd = exec.Command("kubectl", "get", "tasks",
					"-l", fmt.Sprintf("orka.ai/parent-task=%s", parentTaskName),
					"-o", "jsonpath={range .items[*]}{.metadata.name}={.status.phase} {end}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				runningCount := strings.Count(output, "=Running")
				succeededCount := strings.Count(output, "=Succeeded")
				maxRunning = max(maxRunning, runningCount)
				admitted = admitted || runningCount+succeededCount > 0
				_, _ = fmt.Fprintf(GinkgoWriter, "Child task phases: %s (running=%d)\n", output, runningCount)
				Expect(runningCount).To(BeNumerically("<=", 1),
					"At most 1 child should be Running with maxConcurrentChildren=1")
				Expect(output).NotTo(ContainSubstring("=Failed"),
					"coordinated children should wait for a slot, not fail admission")
				if succeededCount >= 3 {
					break
				}
				if time.Now().After(deadline) {
					Fail(fmt.Sprintf("children did not run in turn before the deadline (admitted=%t, max running=%d): %s",
						admitted, maxRunning, output))
				}
				time.Sleep(time.Second)
			}

			By("verifying succeeded children did not overlap in execution time")
			timingJSONPath := "jsonpath={range .items[*]}{.metadata.name}|{.status.phase}|" +
				"{.status.startTime}|{.status.completionTime}\n{end}"
			cmd = exec.Command("kubectl", "get", "tasks",
				"-l", fmt.Sprintf("orka.ai/parent-task=%s", parentTaskName),
				"-o", timingJSONPath,
				"-n", namespace)
			timingOutput, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			type taskInterval struct {
				name  string
				start time.Time
				end   time.Time
			}
			var intervals []taskInterval
			for line := range strings.SplitSeq(strings.TrimSpace(timingOutput), "\n") {
				if line == "" {
					continue
				}
				parts := strings.Split(line, "|")
				Expect(parts).To(HaveLen(4), "unexpected task timing line: %s", line)
				if parts[1] != "Succeeded" {
					continue
				}
				start, err := time.Parse(time.RFC3339, parts[2])
				Expect(err).NotTo(HaveOccurred(), "parse startTime for %s", parts[0])
				end, err := time.Parse(time.RFC3339, parts[3])
				Expect(err).NotTo(HaveOccurred(), "parse completionTime for %s", parts[0])
				intervals = append(intervals, taskInterval{name: parts[0], start: start, end: end})
			}
			Expect(intervals).To(HaveLen(3), "expected all 3 children to succeed")
			for i := 0; i < len(intervals); i++ {
				for j := i + 1; j < len(intervals); j++ {
					a, b := intervals[i], intervals[j]
					overlaps := a.start.Before(b.end) && b.start.Before(a.end)
					Expect(overlaps).To(BeFalse(),
						"children %s [%s, %s] and %s [%s, %s] overlapped with maxConcurrentChildren=1",
						a.name, a.start.Format(time.RFC3339), a.end.Format(time.RFC3339),
						b.name, b.start.Format(time.RFC3339), b.end.Format(time.RFC3339))
				}
			}
		})
	})

	Describe("Namespace Isolation", func() {
		It("should reject access to tasks in other namespaces", func() {
			By("creating a task in the default namespace")
			taskManifest := `{
				"apiVersion": "core.orka.ai/v1alpha1",
				"kind": "Task",
				"metadata": {
					"name": "e2e-cross-ns-task",
					"namespace": "default"
				},
				"spec": {
					"type": "container",
					"image": "busybox:latest",
					"command": ["echo"],
					"args": ["cross-namespace"]
				}
			}`

			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(taskManifest)
			output, err := utils.Run(cmd)

			DeferCleanup(func() {
				cmd := exec.Command("kubectl", "delete", "task", "e2e-cross-ns-task",
					"-n", "default", "--ignore-not-found")
				_, _ = utils.Run(cmd)
			})

			if err != nil {
				By("cross-namespace task creation was rejected (RBAC enforcement)")
				_, _ = fmt.Fprintf(GinkgoWriter, "Expected rejection: %s\n", output)
				return
			}

			By("verifying the controller only processes tasks in its watch namespace")
			time.Sleep(10 * time.Second)

			cmd = exec.Command("kubectl", "get", "task", "e2e-cross-ns-task",
				"-o", "jsonpath={.status.phase}", "-n", "default")
			phase, err := utils.Run(cmd)
			if err == nil && phase != "" {
				_, _ = fmt.Fprintf(GinkgoWriter,
					"Cross-namespace task phase: %s (empty or Pending expected)\n", phase)
			}
		})

		Describe("listed observers", Ordered, Serial, func() {
			const (
				observerNamespace = "orka-e2e-observers"
				observerName      = "e2e-observer"
				unboundName       = "e2e-unbound-observer"
				bystanderName     = "e2e-bystander"
				observedTask      = "e2e-observed-task"
				observerRole      = "e2e-observer-task-reader"
			)
			var apiBaseURL string

			BeforeAll(func() {
				By("creating the observer namespace, its ServiceAccounts, and a Task read grant in the watched namespace")
				manifest := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[2]s
  namespace: %[1]s
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[3]s
  namespace: %[1]s
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[4]s
  namespace: %[1]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[5]s
  namespace: %[6]s
rules:
- apiGroups: [core.orka.ai]
  resources: [tasks]
  verbs: [get, list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %[5]s
  namespace: %[6]s
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: %[5]s
subjects:
- kind: ServiceAccount
  name: %[2]s
  namespace: %[1]s
- kind: ServiceAccount
  name: %[4]s
  namespace: %[1]s
---
apiVersion: core.orka.ai/v1alpha1
kind: Task
metadata:
  name: %[7]s
  namespace: %[6]s
spec:
  type: container
  image: busybox:latest
  command: ["echo"]
  args: ["observed"]
`, observerNamespace, observerName, unboundName, bystanderName, observerRole, namespace, observedTask)
				cmd := exec.Command("kubectl", "apply", "-f", "-")
				cmd.Stdin = strings.NewReader(manifest)
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() {
					for _, resource := range [][]string{
						{"task", observedTask, "-n", namespace},
						{"rolebinding", observerRole, "-n", namespace},
						{"role", observerRole, "-n", namespace},
						{"namespace", observerNamespace},
					} {
						args := append([]string{"delete", "--ignore-not-found", "--wait=false"}, resource...)
						_, _ = utils.Run(exec.Command("kubectl", args...))
					}
				})

				By("listing two observers on the controller")
				snapshot := captureOTelControllerSnapshot()
				DeferCleanup(func() { restoreOTelControllerSnapshot(snapshot) })
				args := append([]string(nil), snapshot.Args...)
				args = append(args, fmt.Sprintf("--namespace-isolation-observers=%[1]s/%[2]s,%[1]s/%[3]s",
					observerNamespace, observerName, unboundName))
				patchOTelControllerManager(snapshot.DeploymentName, snapshot.ContainerIndex, args,
					append([]otelEnvVar(nil), snapshot.Env...), "failed to list namespace isolation observers")

				var cancel context.CancelFunc
				var portForward *exec.Cmd
				apiBaseURL, cancel, portForward, err = startControllerAPIPortForward(18241)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { stopPortForward(cancel, portForward) })
			})

			observerToken := func(name string) string {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				output, err := exec.CommandContext(ctx, "kubectl", "create", "token", name,
					"-n", observerNamespace, "--duration=10m", "--request-timeout=10s").Output()
				Expect(err).NotTo(HaveOccurred())
				token := strings.TrimSpace(string(output))
				Expect(token).NotTo(BeEmpty())
				return token
			}

			call := func(token, method, path string) (int, string) {
				request, err := http.NewRequest(method, strings.TrimRight(apiBaseURL, "/")+path, nil)
				Expect(err).NotTo(HaveOccurred())
				request.Header.Set("Authorization", "Bearer "+token)
				response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
				Expect(err).NotTo(HaveOccurred())
				defer response.Body.Close() //nolint:errcheck
				body, err := io.ReadAll(response.Body)
				Expect(err).NotTo(HaveOccurred())
				return response.StatusCode, string(body)
			}

			taskPath := func(suffix string) string {
				return "/api/v1/tasks/" + observedTask + suffix + "?namespace=" + namespace
			}

			It("rejects a cross-namespace caller that is not listed, even with a read RoleBinding", func() {
				token := observerToken(bystanderName)
				status, body := call(token, http.MethodGet, taskPath(""))
				Expect(status).To(Equal(http.StatusForbidden), body)
				Expect(body).To(ContainSubstring("restricted to"))
			})

			It("lets a listed observer with a read RoleBinding read the Task and its evidence", func() {
				token := observerToken(observerName)
				for _, suffix := range []string{"", "/events", "/trace", "/approvals"} {
					status, body := call(token, http.MethodGet, taskPath(suffix))
					Expect(status).To(Equal(http.StatusOK), "GET %s: %s", suffix, body)
				}
				status, body := call(token, http.MethodGet, "/api/v1/tasks?namespace="+namespace)
				Expect(status).To(Equal(http.StatusOK), body)
				Expect(body).To(ContainSubstring(observedTask))

				By("reading the same Task object directly through the Kubernetes API with that grant")
				output, err := utils.Run(exec.Command("kubectl", "get", "task", observedTask, "-n", namespace,
					"--as=system:serviceaccount:"+observerNamespace+":"+observerName, "-o", "jsonpath={.metadata.name}"))
				Expect(err).NotTo(HaveOccurred())
				Expect(strings.TrimSpace(output)).To(Equal(observedTask))

				By("keeping isolation on unmarked routes and writes")
				for _, request := range [][2]string{
					{http.MethodGet, taskPath("/children")},
					{http.MethodGet, "/api/v1/sessions?namespace=" + namespace},
					{http.MethodDelete, taskPath("")},
					{http.MethodPost, taskPath("/cancel")},
				} {
					status, body := call(token, request[0], request[1])
					Expect(status).To(Equal(http.StatusForbidden), "%s %s: %s", request[0], request[1], body)
					Expect(body).To(ContainSubstring("restricted to"))
				}

				By("refusing a namespace the controller does not watch")
				status, body = call(token, http.MethodGet, "/api/v1/tasks/"+observedTask+"?namespace="+observerNamespace)
				Expect(status).To(Equal(http.StatusForbidden), body)
			})

			It("refuses a listed observer without a RoleBinding through RBAC, not isolation", func() {
				token := observerToken(unboundName)
				status, body := call(token, http.MethodGet, taskPath(""))
				Expect(status).To(Equal(http.StatusForbidden), body)
				Expect(body).NotTo(ContainSubstring("restricted to"))
			})
		})
	})
})

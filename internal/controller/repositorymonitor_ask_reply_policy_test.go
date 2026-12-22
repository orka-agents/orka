package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/replypolicy"
	"github.com/orka-agents/orka/internal/store"
)

const (
	gatedAskID             = "cmd-ask-gated"
	gatedAskPolicySecret   = "ask-reply-policy"
	gatedAskPublicRepo     = `{"full_name":"orka-agents/orka","visibility":"public","private":false}`
	gatedAskPrivateRepo    = `{"full_name":"orka-agents/orka","visibility":"private","private":true}`
	gatedAskRepositoryPath = "/repos/orka-agents/orka"
)

type gatedAskRepositoryTransport struct {
	status int
	body   string
}

func (g *gatedAskRepositoryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Path != gatedAskRepositoryPath {
		return http.DefaultTransport.RoundTrip(req)
	}
	return &http.Response{
		StatusCode: g.status, Status: http.StatusText(g.status), Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(g.body)), Request: req,
	}, nil
}

type gatedAskTestEnv struct {
	*askTestEnv
	repository *gatedAskRepositoryTransport
}

func newGatedAskTestEnv(t *testing.T) *gatedAskTestEnv {
	t.Helper()
	env := &gatedAskTestEnv{askTestEnv: newAskTestEnv(t), repository: &gatedAskRepositoryTransport{status: http.StatusOK, body: gatedAskPublicRepo}}
	env.reconciler.HTTPClient = &http.Client{Transport: env.repository}
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = &corev1.LocalObjectReference{Name: gatedAskPolicySecret}
	if err := env.reconciler.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: gatedAskPolicySecret, Namespace: env.monitor.Namespace},
		Data: map[string][]byte{
			replypolicy.DeniedTermsKey:        []byte("Project Nightfall\n"),
			replypolicy.IdentifierPatternsKey: []byte("EMP-[0-9]{6}\n"),
		},
	}); err != nil {
		t.Fatalf("create policy Secret: %v", err)
	}
	return env
}

func (e *gatedAskTestEnv) queue(t *testing.T) {
	t.Helper()
	e.updateLiveMonitor(t, func(live *corev1alpha1.RepositoryMonitor) {
		live.Spec = e.monitor.DeepCopy().Spec
	})
	e.addAsk(t, gatedAskID, repositoryMonitorIssueKind, 77, "summarize")
	e.updateCommand(t, func(command *store.CommandEvent) { command.AuthorAssociation = "MEMBER" })
}

func (e *gatedAskTestEnv) start(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	e.queue(t)
	e.reconcile(t)
	tasks := e.tasks(t)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, action = %#v, want one ask Task", len(tasks), e.action(t, gatedAskID))
	}
	return &tasks[0]
}

func (e *gatedAskTestEnv) answer(t *testing.T, task *corev1alpha1.Task, answer string) {
	t.Helper()
	result, err := json.Marshal(map[string]string{"answer": answer})
	if err != nil {
		t.Fatalf("encode answer: %v", err)
	}
	e.bindTask(t, task.Name, nil)
	e.finishTask(t, task.Name, corev1alpha1.TaskPhaseSucceeded, string(result))
}

func (e *gatedAskTestEnv) updateCommand(t *testing.T, change func(*store.CommandEvent)) {
	t.Helper()
	command := e.command(t, gatedAskID)
	change(command)
	if err := e.store.UpdateCommandEvent(context.Background(), command); err != nil {
		t.Fatalf("UpdateCommandEvent() error = %v", err)
	}
}

func (e *gatedAskTestEnv) updatePolicy(t *testing.T, change func(*corev1.Secret)) {
	t.Helper()
	var secret corev1.Secret
	if err := e.reconciler.Get(context.Background(), types.NamespacedName{Namespace: e.monitor.Namespace, Name: gatedAskPolicySecret}, &secret); err != nil {
		t.Fatalf("get policy Secret: %v", err)
	}
	change(&secret)
	if err := e.reconciler.Update(context.Background(), &secret); err != nil {
		t.Fatalf("update policy Secret: %v", err)
	}
}

func (e *gatedAskTestEnv) deletePolicy(t *testing.T) {
	t.Helper()
	if err := e.reconciler.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: gatedAskPolicySecret, Namespace: e.monitor.Namespace}}); err != nil {
		t.Fatalf("delete policy Secret: %v", err)
	}
}

func (e *gatedAskTestEnv) updateResearcher(t *testing.T, change func(*corev1alpha1.Agent)) {
	t.Helper()
	var agent corev1alpha1.Agent
	if err := e.reconciler.Get(context.Background(), types.NamespacedName{Namespace: e.monitor.Namespace, Name: "researcher"}, &agent); err != nil {
		t.Fatalf("get researcher: %v", err)
	}
	change(&agent)
	if err := e.reconciler.Update(context.Background(), &agent); err != nil {
		t.Fatalf("update researcher: %v", err)
	}
}

func (e *gatedAskTestEnv) withheldEvents(t *testing.T) []store.MonitorEvent {
	t.Helper()
	events, _, err := e.store.ListMonitorEvents(context.Background(), store.MonitorEventFilter{
		Namespace: e.monitor.Namespace, MonitorName: e.monitor.Name, EventType: repositoryMonitorEventAskReplyWithheld, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMonitorEvents() error = %v", err)
	}
	return events
}

func (e *gatedAskTestEnv) requireNoReplies(t *testing.T) {
	t.Helper()
	if replies := e.github.replyBodies(); len(replies) != 0 {
		t.Fatalf("replies = %d, want none", len(replies))
	}
}

func (e *gatedAskTestEnv) decision(t *testing.T) (*store.GitHubMutationRecord, repositoryMonitorAskReplyProvenance) {
	t.Helper()
	mutation, err := e.store.GetGitHubMutationRecord(context.Background(), e.monitor.Namespace, repositoryMonitorAskReplyMutationID(&store.CommandEvent{ID: gatedAskID}))
	if err != nil {
		t.Fatalf("GetGitHubMutationRecord() error = %v", err)
	}
	var provenance repositoryMonitorAskReplyProvenance
	if err := json.Unmarshal([]byte(mutation.ProvenanceJSON), &provenance); err != nil {
		t.Fatalf("decode provenance: %v", err)
	}
	return mutation, provenance
}

func (e *gatedAskTestEnv) requireNothingSent(t *testing.T) {
	t.Helper()
	e.requireNoReplies(t)
	mutationID := repositoryMonitorAskReplyMutationID(&store.CommandEvent{ID: gatedAskID})
	if _, err := e.store.GetGitHubMutationRecord(context.Background(), e.monitor.Namespace, mutationID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetGitHubMutationRecord() error = %v, want no started mutation", err)
	}
}

func (e *gatedAskTestEnv) requireWithheld(t *testing.T) {
	t.Helper()
	if e.reconcile(t) {
		t.Fatal("a withheld reply must finish the ask and free its slot")
	}
	e.requireNoReplies(t)
	mutation, provenance := e.decision(t)
	if mutation.Status != repositoryMonitorAutomergeStateBlocked || mutation.RequestDigest != "" || mutation.Error != "" {
		t.Fatalf("mutation status = %q request digest = %q error = %q, want blocked without a request or reason", mutation.Status, mutation.RequestDigest, mutation.Error)
	}
	if provenance.Result != repositoryMonitorAskReplyResultDenied || len(provenance.Rules) == 0 {
		t.Fatalf("provenance result = %q rules = %q, want a denial that names its rules", provenance.Result, provenance.Rules)
	}
	action, command := e.action(t, gatedAskID), e.command(t, gatedAskID)
	if action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != "" || action.Error != "" {
		t.Fatalf("action status = %q reason = %q, want blocked without a reason", action.Status, action.BlockedReason)
	}
	if command.Status != repositoryMonitorCommandProcessed || command.Error != "" {
		t.Fatalf("command status = %q error = %q, want processed without a reason", command.Status, command.Error)
	}
	if events := e.withheldEvents(t); len(events) != 1 {
		t.Fatalf("withheld events = %d, want one", len(events))
	}
}

func TestRepositoryMonitorGatedAskWithholdsDisallowedAnswers(t *testing.T) {
	credential := "api_key=" + strings.Repeat("a1B2", 8)
	for name, tc := range map[string]struct {
		answer, disallowed string
		rule               replypolicy.Rule
	}{
		"credential":                      {answer: "Set " + credential, disallowed: credential, rule: replypolicy.RuleCredential},
		"credential the sanitizer cut":    {answer: "Fixed. <!-- " + credential + " -->", disallowed: credential, rule: replypolicy.RuleCredential},
		"nothing left after sanitization": {answer: "<!-- " + credential + " -->", disallowed: credential, rule: replypolicy.RuleCredential},
		"identifier":                      {answer: "Ask EMP-123456.", disallowed: "EMP-123456", rule: replypolicy.RulePersonalIdentifier},
		"denied term":                     {answer: "Part of project nightfall.", disallowed: "nightfall", rule: replypolicy.RuleDeniedTerm},
		"term joined by the sanitizer":    {answer: "Part of Project Night<!-- x -->fall.", disallowed: "Night", rule: replypolicy.RuleDeniedTerm},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.answer(t, env.start(t), tc.answer)
			env.requireWithheld(t)
			mutation, provenance := env.decision(t)
			if !slices.Contains(provenance.Rules, tc.rule) {
				t.Fatalf("provenance rules = %q, want %q", provenance.Rules, tc.rule)
			}
			for _, private := range []string{tc.disallowed, tc.answer, "Nightfall", gatedAskPolicySecret} {
				if strings.Contains(mutation.ProvenanceJSON, private) {
					t.Fatalf("provenance contains %q", private)
				}
			}
			event := env.withheldEvents(t)[0]
			record, err := json.Marshal([]any{event, mutation, env.action(t, gatedAskID), env.command(t, gatedAskID)})
			if err != nil {
				t.Fatalf("encode records: %v", err)
			}
			for _, private := range []string{
				tc.disallowed, string(replypolicy.RuleCredential), string(replypolicy.RulePersonalIdentifier), string(replypolicy.RuleDeniedTerm),
			} {
				if strings.Contains(string(record), private) {
					t.Fatalf("records for a withheld reply contain %q", private)
				}
			}
		})
	}
}

func TestRepositoryMonitorGatedAskPostsAnswersThatOnlyLoseLinks(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), "It keeps the last field. See https://example.com/a, [the guide](https://example.com/b) and ![a chart](https://example.com/c.png).")
	if env.reconcile(t) {
		t.Fatal("an answered ask must not stay pending")
	}
	replies := env.github.replyBodies()
	if len(replies) != 1 || !strings.Contains(replies[0], "It keeps the last field.") || strings.Contains(replies[0], "example.com") {
		t.Fatalf("replies = %q, want the sanitized answer once", replies)
	}
	if events := env.withheldEvents(t); len(events) != 0 {
		t.Fatalf("withheld events = %d, want none", len(events))
	}
}

func TestRepositoryMonitorUngatedAskKeepsRedactingAnswers(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
	env.repository.status = http.StatusInternalServerError
	credential := "api_key=" + strings.Repeat("a1B2", 8)
	env.answer(t, env.start(t), "Set "+credential)
	env.reconcile(t)
	if replies := env.github.replyBodies(); len(replies) != 1 || strings.Contains(replies[0], credential) {
		t.Fatalf("replies = %d, want one redacted reply", len(replies))
	}
}

func TestRepositoryMonitorGatedAskWithholdsWhenAnInputCannotBeVerified(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *gatedAskTestEnv, *corev1alpha1.Task){
		"policy deleted": func(t *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) { env.deletePolicy(t) },
		"policy invalid": func(t *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.updatePolicy(t, func(secret *corev1.Secret) { secret.Data["denied-term"] = []byte("typo") })
		},
		"policy reference without a name": func(_ *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.monitor.Spec.Policy.AskReplyPolicySecretRef.Name = ""
		},
		"visibility read fails": func(_ *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.repository.status = http.StatusInternalServerError
		},
		"visibility missing": func(_ *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.repository.body = `{"full_name":"orka-agents/orka"}`
		},
		"visibility contradicts itself": func(_ *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.repository.body = `{"full_name":"orka-agents/orka","visibility":"private","private":false}`
		},
		"another repository answers": func(_ *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.repository.body = `{"full_name":"orka-agents/renamed","visibility":"public","private":false}`
		},
		"author association unknown": func(t *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.updateCommand(t, func(command *store.CommandEvent) { command.AuthorAssociation = "" })
		},
		"comment on another issue": func(t *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.updateCommand(t, func(command *store.CommandEvent) {
				command.CommentURL = "https://github.com/orka-agents/orka/issues/78#issuecomment-555"
			})
		},
		"tools beyond the read-only preset": func(t *testing.T, env *gatedAskTestEnv, task *corev1alpha1.Task) {
			task.Spec.AgentRuntime.AllowedTools = append(task.Spec.AgentRuntime.AllowedTools, "WebFetch")
			if err := env.reconciler.Update(context.Background(), task); err != nil {
				t.Fatalf("update task: %v", err)
			}
		},
		"researcher switched to codex": func(t *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.updateResearcher(t, func(agent *corev1alpha1.Agent) { agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex })
		},
		"researcher gained an unlabelled prompt": func(t *testing.T, env *gatedAskTestEnv, _ *corev1alpha1.Task) {
			env.updateResearcher(t, func(agent *corev1alpha1.Agent) {
				agent.Spec.SystemPrompt = &corev1alpha1.PromptSource{Inline: "Be brief."}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			task := env.start(t)
			change(t, env, task)
			env.answer(t, task, "It keeps the last field.")
			env.requireWithheld(t)
		})
	}
}

func TestRepositoryMonitorGatedAskChecksConfigurationAgainstVisibility(t *testing.T) {
	for name, tc := range map[string]struct {
		repository string
		posted     bool
	}{
		"public repository":                     {repository: gatedAskPublicRepo},
		"private repository":                    {repository: gatedAskPrivateRepo, posted: true},
		"internal repository":                   {repository: `{"full_name":"orka-agents/orka","visibility":"internal","private":false}`, posted: true},
		"internal repository with private flag": {repository: `{"full_name":"orka-agents/orka","visibility":"internal","private":true}`, posted: true},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.repository.body = tc.repository
			env.updateResearcher(t, func(agent *corev1alpha1.Agent) {
				agent.Spec.SystemPrompt = &corev1alpha1.PromptSource{Inline: "Be brief."}
			})
			env.updatePolicy(t, func(secret *corev1.Secret) {
				secret.Data[replypolicy.AgentConfigurationKey] = []byte(replypolicy.ConfigurationInternal)
			})
			env.answer(t, env.start(t), "It keeps the last field.")
			if !tc.posted {
				env.requireWithheld(t)
				return
			}
			env.reconcile(t)
			if replies := env.github.replyBodies(); len(replies) != 1 {
				t.Fatalf("replies = %d, want one", len(replies))
			}
		})
	}
}

func TestRepositoryMonitorGatedAskRefusesToStart(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *gatedAskTestEnv)
		want   string
	}{
		"policy missing": {
			change: func(t *testing.T, env *gatedAskTestEnv) { env.deletePolicy(t) }, want: repositoryMonitorAskPolicyUnusableReason,
		},
		"policy invalid": {
			change: func(t *testing.T, env *gatedAskTestEnv) {
				env.updatePolicy(t, func(secret *corev1.Secret) { secret.Data = nil })
			},
			want: repositoryMonitorAskPolicyUnusableReason,
		},
		"codex researcher": {
			change: func(t *testing.T, env *gatedAskTestEnv) {
				env.updateResearcher(t, func(agent *corev1alpha1.Agent) { agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex })
			},
			want: repositoryMonitorAskPolicyRuntimeReason,
		},
		"unlabelled system prompt": {
			change: func(t *testing.T, env *gatedAskTestEnv) {
				env.updateResearcher(t, func(agent *corev1alpha1.Agent) {
					agent.Spec.SystemPrompt = &corev1alpha1.PromptSource{Inline: "Be brief."}
				})
			},
			want: repositoryMonitorAskPolicyConfigReason,
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			tc.change(t, env)
			env.queue(t)
			env.reconcile(t)
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want none", len(tasks))
			}
			if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != tc.want {
				t.Fatalf("action status = %q reason = %q, want blocked: %q", action.Status, action.BlockedReason, tc.want)
			}
		})
	}
}

func TestRepositoryMonitorGatedAskSendsNothingWhileItsEventCannotBeStored(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), "Part of Project Nightfall.")
	env.reconciler.Store = failingMonitorEventStore{RepositoryMonitorStore: env.store, failEventType: repositoryMonitorEventAskReplyWithheld}
	if !env.reconcile(t) {
		t.Fatal("an ask whose withheld event was not stored must stay pending")
	}
	env.requireNoReplies(t)
	if mutation, _ := env.decision(t); mutation.Status != repositoryMonitorAutomergeStateBlocked {
		t.Fatalf("mutation status = %q, want the denial stored before its event", mutation.Status)
	}
	if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusRunning {
		t.Fatalf("action status = %q, want still running", action.Status)
	}
	env.reconciler.Store = env.store
	env.requireWithheld(t)
}

type askFailingBlockedStore struct {
	store.RepositoryMonitorStore
}

func (s askFailingBlockedStore) UpdateWorkAction(ctx context.Context, action *store.WorkAction) error {
	if action.Status == repositoryMonitorWorkActionStatusBlocked {
		return errors.New("injected blocked write failure")
	}
	return s.RepositoryMonitorStore.UpdateWorkAction(ctx, action)
}

func TestRepositoryMonitorGatedAskNeverReleasesAWithheldReply(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), "Part of Project Nightfall.")
	env.reconciler.Store = askFailingBlockedStore{RepositoryMonitorStore: env.store}
	if !env.reconcile(t) {
		t.Fatal("an ask whose outcome was not stored must stay pending")
	}
	env.updatePolicy(t, func(secret *corev1.Secret) {
		secret.Data[replypolicy.DeniedTermsKey] = []byte("an unrelated term")
	})
	env.reconciler.Store = env.store
	env.requireWithheld(t)
}

func TestRepositoryMonitorGatedAskRetainsPolicyRequirement(t *testing.T) {
	for name, retry := range map[string]bool{"before first decision": false, "after withheld outcome write failed": true} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.answer(t, env.start(t), "Part of Project Nightfall.")
			if retry {
				env.reconciler.Store = askFailingBlockedStore{RepositoryMonitorStore: env.store}
				if !env.reconcile(t) {
					t.Fatal("expected retry after a failed outcome write")
				}
				env.reconciler.Store = env.store
			}
			env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
			env.requireWithheld(t)
		})
	}
	t.Run("replacement policy allows the answer", func(t *testing.T) {
		env := newGatedAskTestEnv(t)
		env.answer(t, env.start(t), "Part of Project Nightfall.")
		replacement := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: env.monitor.Namespace}, Data: map[string][]byte{replypolicy.DeniedTermsKey: []byte("an unrelated term")}}
		if err := env.reconciler.Create(t.Context(), replacement); err != nil {
			t.Fatal(err)
		}
		env.monitor.Spec.Policy.AskReplyPolicySecretRef.Name = replacement.Name
		env.requireWithheld(t)
	})
}

func TestRepositoryMonitorGatedAskRechecksBeforeAdoption(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *gatedAskTestEnv){
		"policy removed": func(t *testing.T, e *gatedAskTestEnv) { e.deletePolicy(t) },
		"researcher changed": func(t *testing.T, e *gatedAskTestEnv) {
			e.updateResearcher(t, func(a *corev1alpha1.Agent) { a.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex })
		},
		"unlabelled prompt": func(t *testing.T, e *gatedAskTestEnv) {
			e.updateResearcher(t, func(a *corev1alpha1.Agent) {
				a.Spec.SystemPrompt = &corev1alpha1.PromptSource{Inline: "Answer briefly."}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.reconciler.Store = &askFailingRunningStore{RepositoryMonitorStore: env.store, fail: true}
			env.start(t)
			env.reconciler.Store = env.store
			change(t, env)
			env.reconcile(t)
			env.requireNothingSent(t)
			if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusBlocked {
				t.Fatalf("recovered action status = %s, want blocked", action.Status)
			}
			if len(env.tasks(t)) != 0 {
				t.Fatal("invalid queued task was retained")
			}
		})
	}
}

func TestRepositoryMonitorGatedAskChecksRenderedBodyAndResearcher(t *testing.T) {
	t.Run("template text", func(t *testing.T) {
		env := newGatedAskTestEnv(t)
		env.updatePolicy(t, func(secret *corev1.Secret) { secret.Data[replypolicy.DeniedTermsKey] = []byte("Orka's answer") })
		env.answer(t, env.start(t), "The file is ready.")
		env.requireWithheld(t)
	})
	for _, mismatch := range []string{"name", "namespace"} {
		t.Run(mismatch, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.answer(t, env.start(t), "The file is ready.")
			if mismatch == "name" {
				env.monitor.Spec.Agents.Researcher.Name = "other"
			} else {
				env.monitor.Spec.Agents.Researcher.Namespace = "other"
			}
			env.requireWithheld(t)
		})
	}
}

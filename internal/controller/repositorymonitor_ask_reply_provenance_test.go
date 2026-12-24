package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/replypolicy"
	"github.com/orka-agents/orka/internal/store"
)

const gatedAskPlainAnswer = "It keeps the last field."

type askReplyPostObserver struct {
	next    http.RoundTripper
	observe func(string)
}

func (o askReplyPostObserver) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		var payload struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(body).Decode(&payload); err != nil {
			return nil, err
		}
		o.observe(payload.Body)
	}
	return o.next.RoundTrip(req)
}

type askReplyCreateStore struct {
	store.RepositoryMonitorStore
	create func(context.Context, *store.GitHubMutationRecord) error
}

func (s askReplyCreateStore) CreateGitHubMutationRecord(ctx context.Context, record *store.GitHubMutationRecord) error {
	return s.create(ctx, record)
}

func (e *gatedAskTestEnv) interceptDecision(create func(context.Context, *store.GitHubMutationRecord) error) {
	e.reconciler.Store = askReplyCreateStore{RepositoryMonitorStore: e.store, create: create}
}

func (e *gatedAskTestEnv) allowEveryAnswer(t *testing.T) {
	t.Helper()
	e.updatePolicy(t, func(secret *corev1.Secret) {
		secret.Data[replypolicy.DeniedTermsKey] = []byte("an unrelated term")
	})
}

func TestRepositoryMonitorGatedAskStoresItsApprovalBeforePosting(t *testing.T) {
	env := newGatedAskTestEnv(t)
	task := env.start(t)
	env.answer(t, task, gatedAskPlainAnswer)
	posts, approval := 0, ""
	env.reconciler.HTTPClient = &http.Client{Transport: askReplyPostObserver{next: env.repository, observe: func(body string) {
		posts++
		mutation, provenance := env.decision(t)
		approval = mutation.ProvenanceJSON
		digest := store.CanonicalBytesDigest([]byte(body))
		if mutation.Status != repositoryMonitorAutomergeStateStarted || mutation.RequestDigest != digest || provenance.ReplyDigest != digest {
			t.Errorf("mutation status = %q request digest = %q reply digest = %q, want started for %q", mutation.Status, mutation.RequestDigest, provenance.ReplyDigest, digest)
		}
		if provenance.SchemaVersion != repositoryMonitorAskReplyProvenanceVersion || provenance.GateVersion != replypolicy.Version ||
			provenance.Result != repositoryMonitorAskReplyResultAllowed || provenance.Rules == nil || len(provenance.Rules) != 0 ||
			provenance.CommandEventID != gatedAskID || provenance.TaskUID != task.UID {
			t.Errorf("provenance = %#v, want a versioned approval for this ask", provenance)
		}
		for field, value := range map[string]string{
			"binding": provenance.BindingDigest, "input": provenance.InputDigest, "policy": provenance.PolicyDigest, "label": provenance.LabelDigest,
		} {
			if err := store.ValidateCanonicalDigest(field, value); err != nil {
				t.Errorf("provenance digest: %v", err)
			}
		}
		for _, private := range []string{gatedAskPlainAnswer, "Nightfall", "EMP-", gatedAskPolicySecret} {
			if strings.Contains(approval, private) {
				t.Errorf("provenance contains %q", private)
			}
		}
	}}}
	if env.reconcile(t) {
		t.Fatal("an answered ask must not stay pending")
	}
	if posts != 1 || len(env.github.replyBodies()) != 1 {
		t.Fatalf("posts = %d, want one", posts)
	}
	mutation, _ := env.decision(t)
	if mutation.Status != repositoryMonitorRunPhaseSucceeded || mutation.ProvenanceJSON != approval {
		t.Fatalf("mutation status = %q, want succeeded with the approval kept", mutation.Status)
	}
}

func TestRepositoryMonitorUngatedAskHasNoProvenance(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
	env.answer(t, env.start(t), gatedAskPlainAnswer)
	env.reconcile(t)
	replies := env.github.replyBodies()
	if len(replies) != 1 {
		t.Fatalf("replies = %d, want one", len(replies))
	}
	mutation, err := env.store.GetGitHubMutationRecord(t.Context(), env.monitor.Namespace, repositoryMonitorAskReplyMutationID(&store.CommandEvent{ID: gatedAskID}))
	if err != nil {
		t.Fatalf("GetGitHubMutationRecord() error = %v", err)
	}
	if mutation.ProvenanceJSON != "" || mutation.RequestDigest != store.CanonicalBytesDigest([]byte(replies[0])) {
		t.Fatalf("mutation provenance = %q request digest = %q, want only the reply digest", mutation.ProvenanceJSON, mutation.RequestDigest)
	}
}

func TestRepositoryMonitorGatedAskSendsNothingWithoutAStoredApproval(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), gatedAskPlainAnswer)
	env.interceptDecision(func(context.Context, *store.GitHubMutationRecord) error { return errors.New("injected record failure") })
	if !env.reconcile(t) {
		t.Fatal("an ask whose approval was not stored must stay pending")
	}
	env.requireNothingSent(t)
	env.reconciler.Store = env.store
	env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
	env.requireWithheld(t)
	if _, provenance := env.decision(t); !slices.Equal(provenance.Rules, []replypolicy.Rule{replypolicy.RuleGateError}) {
		t.Fatalf("provenance rules = %q, want a withheld interrupted approval", provenance.Rules)
	}
}

func TestRepositoryMonitorGatedAskDropsAReplyWithAnUncertainApproval(t *testing.T) {
	for name, create := range map[string]func(*gatedAskTestEnv, context.Context, *store.GitHubMutationRecord) error{
		"response lost": func(env *gatedAskTestEnv, ctx context.Context, record *store.GitHubMutationRecord) error {
			if err := env.store.CreateGitHubMutationRecord(ctx, record); err != nil {
				return err
			}
			return errors.New("injected lost response")
		},
		"store ignores provenance": func(env *gatedAskTestEnv, ctx context.Context, record *store.GitHubMutationRecord) error {
			stripped := *record
			stripped.ProvenanceJSON = ""
			return env.store.CreateGitHubMutationRecord(ctx, &stripped)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.answer(t, env.start(t), gatedAskPlainAnswer)
			env.interceptDecision(func(ctx context.Context, record *store.GitHubMutationRecord) error { return create(env, ctx, record) })
			if !env.reconcile(t) {
				t.Fatal("an ask with an uncertain approval must stay pending")
			}
			env.requireNoReplies(t)
			env.reconciler.Store = env.store
			if env.reconcile(t) {
				t.Fatal("an unfinished reply attempt must settle")
			}
			env.requireNoReplies(t)
			if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusFailed {
				t.Fatalf("action status = %q, want failed without a retry", action.Status)
			}
		})
	}
}

func TestRepositoryMonitorGatedAskKeepsADenialWhoseRecordFailed(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), "Part of Project Nightfall.")
	env.interceptDecision(func(context.Context, *store.GitHubMutationRecord) error { return errors.New("injected record failure") })
	if !env.reconcile(t) {
		t.Fatal("an ask whose denial was not recorded must stay pending")
	}
	env.requireNothingSent(t)
	env.allowEveryAnswer(t)
	env.reconciler.Store = env.store
	env.requireWithheld(t)
	if _, provenance := env.decision(t); !slices.Equal(provenance.Rules, []replypolicy.Rule{replypolicy.RuleGateError}) {
		t.Fatalf("provenance rules = %q, want the earlier denial kept as a gate error", provenance.Rules)
	}
}

func TestRepositoryMonitorGatedAskKeepsADenialAfterItsInputsAreGone(t *testing.T) {
	env := newGatedAskTestEnv(t)
	task := env.start(t)
	env.answer(t, task, "Part of Project Nightfall.")
	env.reconciler.Store = failingMonitorEventStore{RepositoryMonitorStore: env.store, failEventType: repositoryMonitorEventAskReplyWithheld}
	if !env.reconcile(t) {
		t.Fatal("an ask whose withheld event was not stored must stay pending")
	}
	denial, _ := env.decision(t)
	env.allowEveryAnswer(t)
	if err := env.reconciler.Delete(t.Context(), task); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	env.reconciler.Store = env.store
	env.requireWithheld(t)
	if kept, _ := env.decision(t); kept.ProvenanceJSON != denial.ProvenanceJSON {
		t.Fatal("the stored denial changed on retry")
	}
}

func TestRepositoryMonitorGatedAskNeverPostsOverACompetingDenial(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.answer(t, env.start(t), gatedAskPlainAnswer)
	denial, err := json.Marshal(repositoryMonitorAskReplyProvenance{
		Result: repositoryMonitorAskReplyResultDenied, Rules: []replypolicy.Rule{replypolicy.RuleDeniedTerm},
	})
	if err != nil {
		t.Fatalf("encode denial: %v", err)
	}
	env.interceptDecision(func(ctx context.Context, record *store.GitHubMutationRecord) error {
		competing := *record
		competing.Status, competing.RequestDigest, competing.ProvenanceJSON = repositoryMonitorAutomergeStateBlocked, "", string(denial)
		if err := env.store.CreateGitHubMutationRecord(ctx, &competing); err != nil {
			return err
		}
		return env.store.CreateGitHubMutationRecord(ctx, record)
	})
	if !env.reconcile(t) {
		t.Fatal("an ask that lost to a denial must stay pending until it settles")
	}
	env.requireNoReplies(t)
	env.reconciler.Store = env.store
	env.requireWithheld(t)
}

func TestRepositoryMonitorGatedAskDenialSettlesFromACompetingAttempt(t *testing.T) {
	for status, want := range map[string]string{
		repositoryMonitorAutomergeStateStarted: repositoryMonitorWorkActionStatusFailed,
		repositoryMonitorRunPhaseSucceeded:     repositoryMonitorWorkActionStatusSucceeded,
	} {
		t.Run(status, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.answer(t, env.start(t), "Part of Project Nightfall.")
			env.interceptDecision(func(ctx context.Context, record *store.GitHubMutationRecord) error {
				competing := *record
				competing.Status = status
				if err := env.store.CreateGitHubMutationRecord(ctx, &competing); err != nil {
					return err
				}
				return env.store.CreateGitHubMutationRecord(ctx, record)
			})
			if env.reconcile(t) {
				t.Fatal("the ask must settle from the competing attempt")
			}
			env.requireNoReplies(t)
			if mutation, _ := env.decision(t); mutation.Status != status {
				t.Fatalf("mutation status = %q, want %q kept", mutation.Status, status)
			}
			if action := env.action(t, gatedAskID); action.Status != want {
				t.Fatalf("action status = %q, want %q", action.Status, want)
			}
			if events := env.withheldEvents(t); len(events) != 0 {
				t.Fatalf("withheld events = %d, want none for another attempt's reply", len(events))
			}
		})
	}
}

func TestRepositoryMonitorAskReplyProvenanceDigestsItsInputs(t *testing.T) {
	reply := repositoryMonitorAskReply{command: &store.CommandEvent{ID: gatedAskID}, task: &corev1alpha1.Task{}, posted: "posted"}
	evaluate := func(change func(*repositoryMonitorAskReplyEvaluation)) repositoryMonitorAskReplyProvenance {
		t.Helper()
		evaluation := repositoryMonitorAskReplyEvaluation{input: replypolicy.Input{
			Raw: "raw", Posted: reply.posted, InScope: true, RepositoryVisibility: replypolicy.VisibilityPublic, AuthorAssociation: "MEMBER",
		}}
		change(&evaluation)
		encoded, err := evaluation.provenanceJSON(reply)
		if err != nil {
			t.Fatalf("provenanceJSON() error = %v", err)
		}
		var provenance repositoryMonitorAskReplyProvenance
		if err := json.Unmarshal([]byte(encoded), &provenance); err != nil {
			t.Fatalf("decode provenance: %v", err)
		}
		return provenance
	}
	base := evaluate(func(*repositoryMonitorAskReplyEvaluation) {})
	for name, tc := range map[string]struct {
		change func(*repositoryMonitorAskReplyEvaluation)
		label  bool
	}{
		"answer":     {change: func(e *repositoryMonitorAskReplyEvaluation) { e.input.Raw = "other" }},
		"scope":      {change: func(e *repositoryMonitorAskReplyEvaluation) { e.input.InScope = false }},
		"agent":      {change: func(e *repositoryMonitorAskReplyEvaluation) { e.input.AgentConfigured = true }},
		"visibility": {change: func(e *repositoryMonitorAskReplyEvaluation) { e.input.RepositoryVisibility = "" }, label: true},
		"author":     {change: func(e *repositoryMonitorAskReplyEvaluation) { e.input.AuthorAssociation = "NONE" }, label: true},
	} {
		t.Run(name, func(t *testing.T) {
			changed := evaluate(tc.change)
			if changed.InputDigest == base.InputDigest || (changed.LabelDigest != base.LabelDigest) != tc.label || changed.ReplyDigest != base.ReplyDigest {
				t.Fatalf("provenance = %#v, want only the digests of what changed to differ from %#v", changed, base)
			}
		})
	}
}

func TestRepositoryMonitorAskReplyPolicyDigestFollowsTheSecretVersion(t *testing.T) {
	env := newGatedAskTestEnv(t)
	_, before, err := env.reconciler.loadRepositoryMonitorAskReplyPolicy(t.Context(), env.monitor)
	if err != nil {
		t.Fatalf("loadRepositoryMonitorAskReplyPolicy() error = %v", err)
	}
	env.allowEveryAnswer(t)
	_, after, err := env.reconciler.loadRepositoryMonitorAskReplyPolicy(t.Context(), env.monitor)
	if err != nil {
		t.Fatalf("loadRepositoryMonitorAskReplyPolicy() error = %v", err)
	}
	if before == "" || after == "" || before == after {
		t.Fatalf("policy digests = %q and %q, want one per Secret version", before, after)
	}
}

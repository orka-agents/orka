package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	acpReadinessTestIssuer  = "https://login.example.org"
	acpReadinessTestSubject = "4127"
	acpReadinessTestEntry   = "entry-1"
	acpReadinessTestTool    = "cluster-status"
	acpReadinessTestCharter = "Watch the project and report failures.\n"
	acpReadinessTestRepo    = "https://github.com/example/project"
)

type acpReadinessTestInbox struct {
	storagev1.TeammateInboxStore
	claim    storagev1.TeammateClaim
	turn     storagev1.TeammateTurn
	claimErr error
	turnErr  error
	claims   []storagev1.TeammateClaimRequest
	turns    []storagev1.TeammateTurnRequest
}

func (i *acpReadinessTestInbox) ReconcileTeammateClaim(
	_ context.Context, request storagev1.TeammateClaimRequest,
) (storagev1.TeammateClaim, error) {
	i.claims = append(i.claims, request)
	return i.claim, i.claimErr
}

func (i *acpReadinessTestInbox) AdvanceTeammateTurn(
	_ context.Context, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	i.turns = append(i.turns, request)
	return i.turn, i.turnErr
}

type acpReadinessTestEpochs struct {
	fence store.ControllerEpochFence
	err   error
}

func (e *acpReadinessTestEpochs) CurrentFence(context.Context) (store.ControllerEpochFence, error) {
	return e.fence, e.err
}

type acpReadinessFixture struct {
	teammate *corev1alpha1.Teammate
	task     *corev1alpha1.Task
	agent    *corev1alpha1.Agent
	account  *corev1.ServiceAccount
	charter  *corev1.ConfigMap
	tool     *corev1alpha1.Tool
	extra    []client.Object

	inbox    *acpReadinessTestInbox
	epochs   *acpReadinessTestEpochs
	owners   []teammatepolicy.Enrollment
	enabled  bool
	hosted   string
	status   int
	contacts atomic.Int32
	input    ACPTeammateReadiness
}

func acpReadinessTestMeta(name, uid string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID(uid), Generation: 1}
}

func newACPReadinessFixture() *acpReadinessFixture {
	dedicated := map[string]string{acpTeammateOnlyAnnotation: booleanTrueValue}
	f := &acpReadinessFixture{
		teammate: &corev1alpha1.Teammate{ObjectMeta: acpReadinessTestMeta("installation", "teammate-uid")},
		task:     &corev1alpha1.Task{ObjectMeta: acpReadinessTestMeta("teammate-turn-1", "task-uid")},
		agent: &corev1alpha1.Agent{ObjectMeta: acpReadinessTestMeta("installation-reader", "agent-uid"), Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: "model"},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type: corev1alpha1.AgentRuntimeClaude, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
			},
		}},
		account: &corev1.ServiceAccount{
			ObjectMeta: acpReadinessTestMeta("installation-account", "account-uid"), AutomountServiceAccountToken: new(false),
		},
		charter: &corev1.ConfigMap{
			ObjectMeta: acpReadinessTestMeta("installation-charter", "charter-uid"),
			Data:       map[string]string{"charter.md": acpReadinessTestCharter},
		},
		tool: &corev1alpha1.Tool{ObjectMeta: acpReadinessTestMeta(acpReadinessTestTool, "tool-uid"), Spec: corev1alpha1.ToolSpec{
			Description: "Read cluster status", BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassRead,
			HTTP: &corev1alpha1.HTTPExecution{URL: "https://tools.example.org/status", Method: http.MethodGet},
		}},
		inbox: &acpReadinessTestInbox{
			claim: storagev1.TeammateClaim{
				UID: "teammate-uid", AgentUID: "agent-uid", ServiceAccountUID: "account-uid", State: acpTeammateClaimHeld,
				ActiveEntryID: acpReadinessTestEntry, Generation: 3, StopGeneration: 1, Epoch: 2,
			},
			turn: storagev1.TeammateTurn{
				EntryID: acpReadinessTestEntry, TaskName: "teammate-turn-1", TaskUID: "task-uid", State: acpTeammateTurnBound,
				ClaimGeneration: 4, StopGeneration: 1, Epoch: 2, LeaseUntil: time.Now().Add(time.Hour),
			},
		},
		epochs: &acpReadinessTestEpochs{
			fence: store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 7, HolderID: "controller"},
		},
		owners:  []teammatepolicy.Enrollment{{Issuer: acpReadinessTestIssuer, Subject: acpReadinessTestSubject}},
		enabled: true, hosted: "[]", status: http.StatusOK,
	}
	f.agent.Annotations, f.account.Annotations = dedicated, dedicated
	spec := &f.teammate.Spec
	spec.Owner = corev1alpha1.TeammateOwner{Issuer: acpReadinessTestIssuer, Subject: acpReadinessTestSubject}
	spec.AgentRef.Name, spec.ServiceAccountName = f.agent.Name, f.account.Name
	spec.Charter.ConfigMapRef = corev1alpha1.TeammateConfigMapReference{Name: f.charter.Name, Key: "charter.md"}
	spec.Charter.Digest = agentcontext.Digest(acpReadinessTestCharter)
	spec.Purview.Tools = []string{f.tool.Name}
	f.task.Labels = map[string]string{acpTeammateLabel: f.teammate.Name}
	f.task.Annotations = map[string]string{acpTeammateEntryAnnotation: acpReadinessTestEntry}
	f.task.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(f.teammate, corev1alpha1.GroupVersion.WithKind(acpTeammateKind)),
	}
	f.task.Spec.Type = corev1alpha1.TaskTypeAgent
	f.task.Spec.AgentRef = &corev1alpha1.AgentReference{Name: f.agent.Name}
	f.task.Spec.AgentRuntime = &corev1alpha1.AgentRuntimeSpec{AllowedTools: []string{f.tool.Name}, AllowBash: new(false)}
	return f
}

func (f *acpReadinessFixture) addCheckout() {
	f.extra = append(f.extra, &corev1alpha1.RepositoryMonitor{
		ObjectMeta: acpReadinessTestMeta("project", "monitor-uid"),
		Spec:       corev1alpha1.RepositoryMonitorSpec{RepoURL: acpReadinessTestRepo, Branch: "main"},
	})
	f.teammate.Spec.Purview.Monitors = []string{"project"}
	f.teammate.Spec.Purview.TurnWorkspace = &corev1alpha1.TeammateTurnWorkspace{Monitor: "project"}
	f.task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{
		Intent: corev1alpha1.WorkspaceIntentRead, GitRepo: acpReadinessTestRepo + ".git", Branch: "main",
	}
	f.task.Spec.AgentRuntime.AllowedTools = []string{"Glob", "Grep", "Read", f.tool.Name}
}

func (f *acpReadinessFixture) reader(t *testing.T) client.Client {
	t.Helper()
	objects := append([]client.Object{f.teammate, f.task, f.agent, f.account, f.charter, f.tool}, f.extra...)
	return fake.NewClientBuilder().WithScheme(newGatewayBindingTestScheme(t)).WithObjects(objects...).Build()
}

func (f *acpReadinessFixture) dependencies(t *testing.T) ACPTeammateTurnDependencies {
	t.Helper()
	owners, err := teammatepolicy.NewRegistry(f.owners...)
	require.NoError(t, err)
	return ACPTeammateTurnDependencies{
		Enabled: f.enabled, Store: f.inbox, Epochs: f.epochs, Reader: f.reader(t), Owners: owners,
		ReviewAccess: func(
			_ context.Context, spec authorizationv1.SubjectAccessReviewSpec,
		) (authorizationv1.SubjectAccessReviewStatus, error) {
			attributes := spec.ResourceAttributes
			return authorizationv1.SubjectAccessReviewStatus{
				Allowed: attributes.Resource == "repositorymonitors" && (attributes.Verb == "get" || attributes.Verb == "list"),
			}, nil
		},
	}
}

func (f *acpReadinessFixture) start(t *testing.T, change func(*acpReadinessFixture)) *ACPTeammateTurns {
	t.Helper()
	plan, err := PlanACPRuntime(f.task, f.agent, ACPRuntimeImages{
		Claude: "docker.io/example/claude@sha256:" + strings.Repeat("a", 64),
	})
	require.NoError(t, err)
	configuration, err := buildRuntimeSessionMCPConfiguration(t.Context(), f.reader(t), f.task, f.agent, plan.Profile)
	require.NoError(t, err)
	digest, err := harnessv2.CanonicalProfileDigest(plan.Profile)
	require.NoError(t, err)
	body, err := json.Marshal(harnessv2.CapabilitiesResponse{
		Protocol: harnessv2.ProtocolVersion, Transport: "http+ndjson", ACPVersion: harnessv2.ACPProfileV1,
		RuntimeProfileDigest: digest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		AdapterDigests: plan.Profile.AdapterDigests, Limits: harnessv2.DefaultProtocolLimits(),
		Provider: harnessv2.ProviderCapabilities{
			ProviderKinds: []string{plan.Profile.ProviderKind}, SupportsCancel: true, SupportsPermissions: true, SupportsTools: true,
		},
		WorkspaceGovernance: harnessv2.StrictWorkspaceGovernanceCapabilities(),
	})
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.contacts.Add(1)
		if r.URL.Path != harnessv2.CapabilitiesPath || r.Header.Get(harnessv2.ProviderHostedToolsHeader) != "1" {
			t.Errorf("runtime request %q did not opt in to provider-hosted tools", r.URL.Path)
		}
		response := string(body)
		if f.hosted != "" {
			response = `{"providerHostedTools":` + f.hosted + "," + strings.TrimPrefix(response, "{")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(server.Close)
	runtimeClient, err := harnessv2.NewClient(server.URL)
	require.NoError(t, err)
	ref, ok := acpTeammateTurnReference(f.task)
	require.True(t, ok)
	f.input = ACPTeammateReadiness{
		ACPTeammateTurnRef: ref, AgentName: f.agent.Name, AgentUID: string(f.agent.UID), ServiceAccountUID: string(f.account.UID),
		RuntimeClient: runtimeClient, Profile: plan.Profile, MCPConfiguration: configuration,
	}
	if change != nil {
		change(f)
	}
	turns, err := NewACPTeammateTurns(f.dependencies(t))
	require.NoError(t, err)
	require.True(t, turns.configured())
	return turns
}

func TestNewACPTeammateTurnsRequiresEveryDependency(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(*ACPTeammateTurnDependencies){
		"store":  func(d *ACPTeammateTurnDependencies) { d.Store = nil },
		"epochs": func(d *ACPTeammateTurnDependencies) { d.Epochs = nil },
		"reader": func(d *ACPTeammateTurnDependencies) { d.Reader = nil },
		"access": func(d *ACPTeammateTurnDependencies) { d.ReviewAccess = nil },
		"owners": func(d *ACPTeammateTurnDependencies) { d.Owners = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dependencies := newACPReadinessFixture().dependencies(t)
			remove(&dependencies)
			turns, err := NewACPTeammateTurns(dependencies)
			require.Error(t, err)
			require.Nil(t, turns)
		})
	}
}

func TestACPTeammateReadinessAcceptsVerifiedTurn(t *testing.T) {
	t.Parallel()
	for name, checkout := range map[string]bool{"brokered tools": false, "read-only checkout": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newACPReadinessFixture()
			if checkout {
				f.addCheckout()
			}
			turns := f.start(t, nil)
			require.NoError(t, turns.Ready(t.Context(), f.input))
			require.EqualValues(t, 1, f.contacts.Load())
			require.Equal(t, []storagev1.TeammateClaimRequest{{
				TeammateScope: storagev1.TeammateScope{Namespace: "default", UID: "teammate-uid"}, Action: acpTeammateActionInspect,
			}}, f.inbox.claims)
			require.Equal(t, []storagev1.TeammateTurnRequest{{
				TeammateScope: storagev1.TeammateScope{
					Namespace: "default", UID: "teammate-uid", Issuer: acpReadinessTestIssuer, Subject: acpReadinessTestSubject,
					Generation: 3, Fence: f.epochs.fence,
				},
				Action: acpTeammateActionInspect, EntryID: acpReadinessTestEntry,
			}}, f.inbox.turns)
		})
	}
}

func TestACPTeammateReadinessRefusesBeforeContactingRuntime(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*acpReadinessFixture){
		"disabled":           func(f *acpReadinessFixture) { f.enabled = false },
		"revoked enrollment": func(f *acpReadinessFixture) { f.owners = nil },
		"other owner":        func(f *acpReadinessFixture) { f.teammate.Spec.Owner.Subject = "9000" },
		"replaced Teammate":  func(f *acpReadinessFixture) { f.teammate.UID = "replacement" },
		"replaced Task":      func(f *acpReadinessFixture) { f.task.UID = "replacement" },
		"forged label":       func(f *acpReadinessFixture) { f.task.OwnerReferences = nil },
		"finished Task":      func(f *acpReadinessFixture) { f.task.Status.Phase = corev1alpha1.TaskPhaseSucceeded },
		"pending claim":      func(f *acpReadinessFixture) { f.inbox.claim.State = teammateClaimPending },
		"suspended claim":    func(f *acpReadinessFixture) { f.inbox.claim.State = teammateClaimSuspended },
		"missing claim":      func(f *acpReadinessFixture) { f.inbox.claimErr = store.ErrNotFound },
		"other entry":        func(f *acpReadinessFixture) { f.inbox.claim.ActiveEntryID = "entry-2" },
		"stopped turn":       func(f *acpReadinessFixture) { f.inbox.claim.StopGeneration++ },
		"rotated epoch":      func(f *acpReadinessFixture) { f.inbox.claim.Epoch++ },
		"other bound Task":   func(f *acpReadinessFixture) { f.inbox.turn.TaskUID = "replacement" },
		"unbound turn":       func(f *acpReadinessFixture) { f.inbox.turn.State = acpTeammateTurnClaimed },
		"expired lease":      func(f *acpReadinessFixture) { f.inbox.turn.LeaseUntil = time.Now().Add(-time.Second) },
		"missing lease":      func(f *acpReadinessFixture) { f.inbox.turn.LeaseUntil = time.Time{} },
		"scope conflict":     func(f *acpReadinessFixture) { f.inbox.turnErr = store.ErrConflict },
		"other Agent":        func(f *acpReadinessFixture) { f.input.AgentUID = "replacement" },
		"other account":      func(f *acpReadinessFixture) { f.input.ServiceAccountUID = "replacement" },
		"missing client":     func(f *acpReadinessFixture) { f.input.RuntimeClient = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newACPReadinessFixture()
			turns := f.start(t, change)
			require.ErrorIs(t, turns.Ready(t.Context(), f.input), ErrACPTeammateTurnRefused)
			require.Zero(t, f.contacts.Load())
		})
	}
}

func TestACPTeammateReadinessRefusesIneligibleRuntime(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*acpReadinessFixture){
		"hosted tools absent":    func(f *acpReadinessFixture) { f.hosted = "" },
		"hosted tools null":      func(f *acpReadinessFixture) { f.hosted = "null" },
		"hosted tools present":   func(f *acpReadinessFixture) { f.hosted = `["web_search"]` },
		"hosted tools malformed": func(f *acpReadinessFixture) { f.hosted = `"web_search"` },
		"undedicated Agent":      func(f *acpReadinessFixture) { f.agent.Annotations = nil },
		"replaced Agent":         func(f *acpReadinessFixture) { f.agent.UID = "replacement" },
		"mounted account token":  func(f *acpReadinessFixture) { f.account.AutomountServiceAccountToken = nil },
		"shell runtime":          func(f *acpReadinessFixture) { f.agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex },
		"write Tool": func(f *acpReadinessFixture) {
			f.tool.Spec.BrokeredToolClass = corev1alpha1.AgentRuntimeBrokeredToolClassWrite
		},
		"tool outside purview": func(f *acpReadinessFixture) { f.teammate.Spec.Purview.Tools = nil },
		"tool outside ceiling": func(f *acpReadinessFixture) {
			f.agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowedTools: []string{"Read"}}
		},
		"shell allowed":        func(f *acpReadinessFixture) { f.input.MCPConfiguration.ToolPolicy.AllowBash = true },
		"unrestricted tools":   func(f *acpReadinessFixture) { f.input.MCPConfiguration.ToolPolicy.AllowedToolNames = nil },
		"other profile":        func(f *acpReadinessFixture) { f.input.Profile.Model = "replacement" },
		"unexpected external":  func(f *acpReadinessFixture) { f.input.ExternalRuntime = true },
		"checkout not granted": func(f *acpReadinessFixture) { f.teammate.Spec.Purview.TurnWorkspace = nil },
		"another repository":   func(f *acpReadinessFixture) { f.task.Spec.Workspace.GitRepo = "https://github.com/example/other" },
		"ordinary producer": func(f *acpReadinessFixture) {
			f.extra = append(f.extra, &corev1alpha1.Task{
				ObjectMeta: acpReadinessTestMeta("ordinary", "ordinary-uid"),
				Spec: corev1alpha1.TaskSpec{
					Type: corev1alpha1.TaskTypeAgent, AgentRef: &corev1alpha1.AgentReference{Name: f.agent.Name},
				},
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newACPReadinessFixture()
			f.addCheckout()
			turns := f.start(t, change)
			require.ErrorIs(t, turns.Ready(t.Context(), f.input), ErrACPTeammateTurnRefused)
			require.EqualValues(t, 1, f.contacts.Load())
		})
	}
}

func TestACPTeammateReadinessRetriesUnavailableEvidence(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*acpReadinessFixture){
		"epoch unavailable":  func(f *acpReadinessFixture) { f.epochs.err = errors.New("not acquired") },
		"missing epoch":      func(f *acpReadinessFixture) { f.epochs.fence = store.ControllerEpochFence{} },
		"stale epoch":        func(f *acpReadinessFixture) { f.inbox.turnErr = store.FencedErrorf("epoch changed") },
		"store unavailable":  func(f *acpReadinessFixture) { f.inbox.claimErr = store.ErrUnavailable },
		"requested suspend":  func(f *acpReadinessFixture) { f.teammate.Spec.Suspend = true },
		"runtime restarting": func(f *acpReadinessFixture) { f.status = http.StatusServiceUnavailable },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newACPReadinessFixture()
			turns := f.start(t, change)
			err := turns.Ready(t.Context(), f.input)
			require.ErrorIs(t, err, store.ErrNotReady)
			require.NotErrorIs(t, err, ErrACPTeammateTurnRefused)
			require.ErrorIs(t, acpTeammateReadinessError(err), store.ErrNotReady)
		})
	}

	f := newACPReadinessFixture()
	turns := f.start(t, func(f *acpReadinessFixture) { f.epochs.err = &store.StorageHoldError{} })
	var hold *store.StorageHoldError
	require.ErrorAs(t, turns.Ready(t.Context(), f.input), &hold)
}

func TestACPTeammateReadinessReportsRevokedEnrollment(t *testing.T) {
	t.Parallel()
	f := newACPReadinessFixture()
	turns := f.start(t, func(f *acpReadinessFixture) { f.owners = nil })
	err := acpTeammateReadinessError(turns.Ready(t.Context(), f.input))
	require.ErrorIs(t, err, errACPTeammateOwnerNotEnrolled)
	_, err = turns.Charter(t.Context(), f.input.ACPTeammateTurnRef)
	require.ErrorIs(t, err, errACPTeammateOwnerNotEnrolled)
}

func TestACPTeammateScopeSupportsSettlement(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*acpReadinessFixture){
		"held":               nil,
		"suspended":          func(f *acpReadinessFixture) { f.inbox.claim.State = teammateClaimSuspended },
		"disabled":           func(f *acpReadinessFixture) { f.enabled = false },
		"revoked enrollment": func(f *acpReadinessFixture) { f.owners = nil },
		"retiring": func(f *acpReadinessFixture) {
			now := metav1.Now()
			f.teammate.DeletionTimestamp, f.teammate.Finalizers = &now, []string{TeammateFinalizer}
			f.inbox.claim.State = teammateClaimRetiring
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newACPReadinessFixture()
			turns := f.start(t, change)
			scope, err := turns.Scope(t.Context(), f.input.ACPTeammateTurnRef)
			require.NoError(t, err)
			require.Equal(t, ACPTeammateTurnScope{
				TeammateScope: storagev1.TeammateScope{
					Namespace: "default", UID: "teammate-uid", Issuer: acpReadinessTestIssuer, Subject: acpReadinessTestSubject,
					Generation: 3, Fence: f.epochs.fence,
				},
				AgentUID: "agent-uid", ServiceAccountUID: "account-uid",
			}, scope)
			require.Empty(t, f.inbox.turns)
		})
	}
}

func TestACPTeammateScopeRefusesUnprovenClaims(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*acpReadinessFixture){
		"replaced Teammate":  func(f *acpReadinessFixture) { f.teammate.UID = "replacement" },
		"missing Teammate":   func(f *acpReadinessFixture) { f.input.TeammateName = "absent" },
		"missing owner":      func(f *acpReadinessFixture) { f.teammate.Spec.Owner.Subject = "" },
		"pending claim":      func(f *acpReadinessFixture) { f.inbox.claim.State = teammateClaimPending },
		"unknown state":      func(f *acpReadinessFixture) { f.inbox.claim.State = "" },
		"other claimant":     func(f *acpReadinessFixture) { f.inbox.claim.UID = "other" },
		"missing generation": func(f *acpReadinessFixture) { f.inbox.claim.Generation = 0 },
		"missing account":    func(f *acpReadinessFixture) { f.inbox.claim.ServiceAccountUID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newACPReadinessFixture()
			turns := f.start(t, change)
			scope, err := turns.Scope(t.Context(), f.input.ACPTeammateTurnRef)
			require.ErrorIs(t, err, ErrACPTeammateTurnRefused)
			require.Zero(t, scope)
		})
	}
}

func TestACPTeammateCharterRequiresPinnedBytes(t *testing.T) {
	t.Parallel()
	f := newACPReadinessFixture()
	turns := f.start(t, nil)
	charter, err := turns.Charter(t.Context(), f.input.ACPTeammateTurnRef)
	require.NoError(t, err)
	require.Equal(t, ACPTeammateCharter{Text: acpReadinessTestCharter, Digest: f.teammate.Spec.Charter.Digest}, charter)
	require.Zero(t, f.contacts.Load())

	for name, change := range map[string]func(*acpReadinessFixture){
		"changed bytes":  func(f *acpReadinessFixture) { f.charter.Data["charter.md"] = "changed" },
		"missing key":    func(f *acpReadinessFixture) { f.charter.Data = nil },
		"missing source": func(f *acpReadinessFixture) { f.teammate.Spec.Charter.ConfigMapRef.Name = "absent" },
		"missing digest": func(f *acpReadinessFixture) { f.teammate.Spec.Charter.Digest = "" },
		"blank text": func(f *acpReadinessFixture) {
			f.charter.Data["charter.md"] = "\n"
			f.teammate.Spec.Charter.Digest = agentcontext.Digest("\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newACPReadinessFixture()
			turns := f.start(t, change)
			charter, err := turns.Charter(t.Context(), f.input.ACPTeammateTurnRef)
			require.ErrorIs(t, err, errACPTeammateConfigurationConflict)
			require.Zero(t, charter)
		})
	}
}

package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

const (
	roomPoolTestSession = "gateway-session-room-a"
	roomPoolTestOther   = "gateway-session-room-b"
)

func roomPoolTestIdentity(t *testing.T, sessionName string) string {
	t.Helper()
	identity, err := roomRuntimePoolTrustIdentity(sessionName)
	require.NoError(t, err)
	return identity
}

func roomPoolTestPlan(t *testing.T, sessionName, image string) ACPRuntimePlan {
	t.Helper()
	plan := teammatePoolTestPlan(t, "", image)
	plan.Room = roomPoolTestIdentity(t, sessionName)
	plan, err := acpRuntimePlanWithImage(plan, image)
	require.NoError(t, err)
	return plan
}

func roomRuntimePoolTestObject(t *testing.T) *corev1alpha1.RuntimePool {
	t.Helper()
	pool := teammateRuntimePoolTestClaudePool(t, 1)
	plan := teammateRuntimePoolTestPlan(t, pool)
	plan.Room = roomPoolTestIdentity(t, roomPoolTestSession)
	plan, err := planRoomRuntimePool(plan)
	require.NoError(t, err)
	pool.Name = plan.PoolName
	pool.UID = "room-pool-uid"
	pool.Spec.TrustDomain.Identity = plan.Room
	return pool
}

func roomRuntimePoolTestReconciler(
	t *testing.T,
	supervisor RuntimePoolSupervisorClient,
	pool *corev1alpha1.RuntimePool,
) *RuntimePoolReconciler {
	t.Helper()
	r := teammateRuntimePoolTestReconciler(t, supervisor, pool)
	r.TeammateRuntimePools = false
	return r
}

func ordinaryRoomRuntimePoolTestPeer(t *testing.T, pool *corev1alpha1.RuntimePool) {
	t.Helper()
	pool.Name = teammateRuntimePoolTestPlan(t, pool).PoolName
	pool.Spec.TrustDomain.Identity = "namespace:" + pool.Namespace
}

func roomRuntimePoolTestTask(pool *corev1alpha1.RuntimePool, state corev1alpha1.TaskExecutionState) corev1alpha1.Task {
	task := corev1alpha1.Task{}
	task.Namespace, task.Name = pool.Namespace, "room-turn"
	task.Labels = map[string]string{acpRuntimeTaskPoolLabel: pool.Name}
	task.Status.Execution = &corev1alpha1.TaskExecutionStatus{State: state}
	return task
}

func reapRoomRuntimePoolForTest(
	t *testing.T,
	pool *corev1alpha1.RuntimePool,
	idle time.Duration,
	tasks ...corev1alpha1.Task,
) *corev1alpha1.RuntimePool {
	t.Helper()
	pool.Annotations = map[string]string{
		acpRuntimeLastDemandAnnotation: time.Now().UTC().Add(-idle).Format(time.RFC3339Nano),
	}
	kubeClient := fake.NewClientBuilder().WithScheme(runtimePoolTestScheme(t)).
		WithStatusSubresource(&corev1alpha1.RuntimePool{}).WithObjects(pool).Build()
	epochs := NewControllerEpochManager(nil, "room-pool-test")
	epochs.current = &store.ControllerEpoch{Name: store.DefaultControllerEpochName, Epoch: 1, HolderID: "room-pool-test"}
	close(epochs.ready)
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: kubeClient, Epochs: epochs, IdlePoolTTL: time.Minute,
		ACPRuntimeImages: ACPRuntimeImages{Claude: pool.Spec.Runtime.Image},
	}
	require.NoError(t, dispatcher.reapIdlePools(t.Context(), tasks))
	var pools corev1alpha1.RuntimePoolList
	require.NoError(t, kubeClient.List(t.Context(), &pools))
	if len(pools.Items) == 0 {
		return nil
	}
	require.Len(t, pools.Items, 1)
	return &pools.Items[0]
}

func TestReapIdlePoolsScalesDownIdleRoomPoolWithResidentSession(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		idle         time.Duration
		state        corev1alpha1.TaskExecutionState
		mutate       func(*testing.T, *corev1alpha1.RuntimePool)
		wantReplicas int32
	}{
		"idle":          {idle: 90 * time.Second},
		"within TTL":    {idle: 10 * time.Second, wantReplicas: 1},
		"queued Task":   {idle: time.Hour, state: corev1alpha1.TaskExecutionStateQueued, wantReplicas: 1},
		"running Task":  {idle: time.Hour, state: corev1alpha1.TaskExecutionStateRunning, wantReplicas: 1},
		"settling Task": {idle: time.Hour, state: corev1alpha1.TaskExecutionStateSettling, wantReplicas: 1},
		"running prompt": {idle: time.Hour, wantReplicas: 1, mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Status.Capacity.RunningPrompts = 1
		}},
		"ordinary pool": {idle: time.Hour, wantReplicas: 1, mutate: ordinaryRoomRuntimePoolTestPeer},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := roomRuntimePoolTestObject(t)
			pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleServing
			pool.Status.Capacity.ResidentSessions = 1
			if test.mutate != nil {
				test.mutate(t, pool)
			}
			var tasks []corev1alpha1.Task
			if test.state != "" {
				tasks = append(tasks, roomRuntimePoolTestTask(pool, test.state))
			}
			got := reapRoomRuntimePoolForTest(t, pool, test.idle, tasks...)
			require.NotNil(t, got)
			require.Equal(t, test.wantReplicas, got.Spec.DesiredReplicas)
		})
	}
}

func TestRoomRuntimePoolActiveDemandIgnoresOnlyResidentSessions(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		capacity corev1alpha1.RuntimePoolCapacityStatus
		tasks    int
		want     bool
	}{
		"resident session":   {capacity: corev1alpha1.RuntimePoolCapacityStatus{ResidentSessions: 1}},
		"active Task":        {tasks: 1, want: true},
		"running prompt":     {capacity: corev1alpha1.RuntimePoolCapacityStatus{RunningPrompts: 1}, want: true},
		"reserved session":   {capacity: corev1alpha1.RuntimePoolCapacityStatus{ReservedSessions: 1}, want: true},
		"reserved prompt":    {capacity: corev1alpha1.RuntimePoolCapacityStatus{ReservedPrompts: 1}, want: true},
		"finalizing session": {capacity: corev1alpha1.RuntimePoolCapacityStatus{FinalizingSessions: 1}, want: true},
		"pending permission": {capacity: corev1alpha1.RuntimePoolCapacityStatus{PendingPermissions: 1}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := roomRuntimePoolTestObject(t)
			pool.Status.Capacity = test.capacity
			require.Equal(t, test.want, runtimePoolHasActiveDemand(pool, test.tasks))
		})
	}
}

func TestReapIdlePoolsDeletesStoppedRoomPoolOnCurrentImage(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		idle        time.Duration
		state       corev1alpha1.TaskExecutionState
		mutate      func(*testing.T, *corev1alpha1.RuntimePool)
		wantDeleted bool
	}{
		"stopped past grace": {idle: 3 * time.Minute, wantDeleted: true},
		"within grace":       {idle: 90 * time.Second},
		"queued Task":        {idle: time.Hour, state: corev1alpha1.TaskExecutionStateQueued},
		"settling Task":      {idle: time.Hour, state: corev1alpha1.TaskExecutionStateSettling},
		"still draining": {idle: time.Hour, mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleDraining
		}},
		"unauthenticated drain": {idle: time.Hour, mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleDegraded
		}},
		"stale status": {idle: time.Hour, mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Status.ObservedGeneration = pool.Generation - 1
		}},
		"active instance": {idle: time.Hour, mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Status.ActiveInstance = &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "room-instance"}
		}},
		"ordinary pool": {idle: time.Hour, mutate: ordinaryRoomRuntimePoolTestPeer},
		"wrong room name": {idle: time.Hour, mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Name = "unrelated-pool"
		}},
		"stale room identity": {idle: time.Hour, mutate: func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Identity = roomPoolTestIdentity(t, "another-thread")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := roomRuntimePoolTestObject(t)
			pool.Spec.DesiredReplicas = 0
			pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStopped
			pool.Status.ObservedGeneration = pool.Generation
			if test.mutate != nil {
				test.mutate(t, pool)
			}
			var tasks []corev1alpha1.Task
			if test.state != "" {
				tasks = append(tasks, roomRuntimePoolTestTask(pool, test.state))
			}
			got := reapRoomRuntimePoolForTest(t, pool, test.idle, tasks...)
			require.Equal(t, test.wantDeleted, got == nil)
		})
	}
}

func TestACPRoomPoolPlansStaySeparated(t *testing.T) {
	t.Parallel()
	image := teammatePoolTestImage("a")
	plans := map[string]ACPRuntimePlan{
		"ordinary": teammatePoolTestPlan(t, "", image),
		"teammate": teammatePoolTestPlan(t, teammatePoolTestUID, image),
		"room":     roomPoolTestPlan(t, roomPoolTestSession, image),
		"other":    roomPoolTestPlan(t, roomPoolTestOther, image),
	}
	for planName, plan := range plans {
		wantRoom := planName == "room" || planName == "other"
		require.Equal(t, wantRoom, strings.HasPrefix(plan.PoolName, roomRuntimePoolNamePrefix), plan.PoolName)
		require.Equal(t, plans["ordinary"].Digest, plan.Digest)
		for poolName, poolPlan := range plans {
			pool := teammatePoolTestPool(t, poolPlan)
			if err := requireACPRuntimePoolTrustDomain(pool, plan); (err == nil) != (planName == poolName) {
				t.Errorf("%s plan with %s pool: %v", planName, poolName, err)
			}
			if _, err := acpRuntimeDeliveryPlanForSelectedPool(plan, pool); (err == nil) != (planName == poolName) {
				t.Errorf("%s plan selecting %s pool: %v", planName, poolName, err)
			}
		}
	}
	require.Equal(t, plans["room"].PoolName, roomPoolTestPlan(t, roomPoolTestSession, image).PoolName)
	require.NotContains(t, plans["room"].Room, roomPoolTestSession)
	require.Empty(t, acpRuntimePoolOwnerReferences(plans["room"]))

	disguised := teammatePoolTestPool(t, plans["room"])
	disguised.Spec.TrustDomain.Identity = "namespace:default"
	for _, planName := range []string{"ordinary", "teammate", "room"} {
		require.Error(t, requireACPRuntimePoolTrustDomain(disguised, plans[planName]), planName)
	}
	foreign := teammatePoolTestPool(t, plans["room"])
	foreign.Spec.TrustDomain.Namespace = "tenant-b"
	require.Error(t, requireACPRuntimePoolTrustDomain(foreign, plans["room"]))

	mismatched := plans["room"]
	mismatched.PoolName = plans["ordinary"].PoolName
	_, err := acpRuntimePoolTrustIdentity("default", mismatched)
	require.Error(t, err)
}

func TestACPRoomPoolSurvivesImageRotation(t *testing.T) {
	t.Parallel()
	oldImage, newImage := teammatePoolTestImage("a"), teammatePoolTestImage("b")
	plan := roomPoolTestPlan(t, roomPoolTestSession, oldImage)
	selection, err := currentACPRuntimeDeliveryPlan(plan, ACPRuntimeImages{Claude: newImage})
	require.NoError(t, err)
	want := roomPoolTestPlan(t, roomPoolTestSession, newImage)
	require.True(t, selection.allowPoolCreation)
	require.Equal(t, want, selection.plan)
	require.NotEqual(t, plan.PoolName, selection.plan.PoolName)

	pool := teammatePoolTestPool(t, plan)
	require.True(t, acpRuntimePoolImageSuperseded(pool, ACPRuntimeImages{Claude: newImage}))
	require.False(t, acpRuntimePoolImageSuperseded(pool, ACPRuntimeImages{Claude: oldImage}))
	selected, err := acpRuntimeDeliveryPlanForSelectedPool(selection.plan, pool)
	require.NoError(t, err)
	require.Equal(t, plan, selected)
}

func TestPlanRoomRuntimePoolFailsClosed(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		mutate func(*ACPRuntimePlan)
		want   string
	}{
		"missing identity":    {func(p *ACPRuntimePlan) { p.Room = "" }, "valid room identity"},
		"malformed identity":  {func(p *ACPRuntimePlan) { p.Room = roomRuntimePoolIdentityPrefix + "raw-name" }, "valid room identity"},
		"Teammate":            {func(p *ACPRuntimePlan) { p.Teammate.UID = teammatePoolTestUID }, "both a room and a Teammate"},
		"execution workspace": {func(p *ACPRuntimePlan) { p.Workspace = &ACPRuntimeWorkspaceBinding{} }, "execution workspaces"},
		"other provider":      {func(p *ACPRuntimePlan) { p.Profile.ProviderKind = runtimePoolProviderCodex }, "require provider"},
		"write intent":        {func(p *ACPRuntimePlan) { p.Profile.WorkspaceIntent = harnessv2.WorkspaceIntentWrite }, "read-only"},
		"toolboxes":           {func(p *ACPRuntimePlan) { p.Profile.Toolboxes = runtimePoolTestToolboxes() }, "toolboxes or skills"},
		"skills":              {func(p *ACPRuntimePlan) { p.Profile.Skills = runtimePoolTestSkills() }, "toolboxes or skills"},
		"stale digest":        {func(p *ACPRuntimePlan) { p.Profile.Model = runtimePoolTestNextModel }, "digest does not match"},
		"unpinned image":      {func(p *ACPRuntimePlan) { p.Image = runtimePoolTestTamperedImage }, "digest-pinned"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan := roomPoolTestPlan(t, roomPoolTestSession, teammatePoolTestImage("a"))
			test.mutate(&plan)
			_, err := planRoomRuntimePool(plan)
			require.ErrorContains(t, err, test.want)
		})
	}
	for _, name := range []string{"", " ", roomPoolTestSession + " "} {
		_, err := roomRuntimePoolTrustIdentity(name)
		require.Error(t, err, "session name %q", name)
	}
}

func TestPlanACPRoomIdentityRequiresSessionWithoutWorkspace(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		mutate func(*corev1alpha1.Task)
		want   string
	}{
		"valid":           {mutate: func(*corev1alpha1.Task) {}},
		"missing session": {func(task *corev1alpha1.Task) { task.Spec.SessionRef = nil }, "sessionRef"},
		"empty session":   {func(task *corev1alpha1.Task) { task.Spec.SessionRef.Name = "" }, "session name"},
		"read workspace": {func(task *corev1alpha1.Task) {
			task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentRead}
		}, "do not support workspaces"},
		"execution workspace": {func(task *corev1alpha1.Task) {
			task.Spec.Execution = &corev1alpha1.ExecutionSpec{Workspace: &corev1alpha1.ExecutionWorkspaceSpec{}}
		}, "do not support workspaces"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := bindingTestTask()
			task.Spec.Workspace = nil
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: roomPoolTestSession}
			test.mutate(task)
			identity, err := planACPRoomIdentity(task)
			if test.want == "" {
				require.NoError(t, err)
				require.Equal(t, roomPoolTestIdentity(t, roomPoolTestSession), identity)
				return
			}
			require.ErrorContains(t, err, test.want)
			require.True(t, isPermanentACPAgentConfigurationError(err))
		})
	}
}

func TestRuntimePoolHostedToolsDenialIsRenderedForRoomPools(t *testing.T) {
	pool := roomRuntimePoolTestObject(t)
	r := roomRuntimePoolTestReconciler(t, nil, pool)
	cfg, err := r.runtimePoolConfig(pool)
	require.NoError(t, err)
	var got []string
	for _, variable := range r.runtimePoolPodTemplate(pool, cfg, nil, "auth", "provider").Spec.Containers[0].Env {
		if variable.Name == runtimePoolHostedToolsDeniedDigestEnv {
			got = append(got, variable.Value)
		}
	}
	require.Equal(t, []string{pool.Spec.Runtime.Profile.Digest}, got)
}

func TestRuntimePoolConfigRejectsMalformedRoomPools(t *testing.T) {
	rename := func(t *testing.T, pool *corev1alpha1.RuntimePool) {
		t.Helper()
		runtimePoolTestRefreshProfileDigest(t, pool)
		name, err := roomRuntimePoolName(pool.Spec.Runtime.Profile.Digest, pool.Spec.Runtime.Image, pool.Spec.TrustDomain.Identity)
		require.NoError(t, err)
		pool.Name = name
	}
	for name, test := range map[string]struct {
		mutate func(*testing.T, *corev1alpha1.RuntimePool)
		want   string
	}{
		"reserved name without room identity": {func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Identity = "namespace:" + pool.Namespace
		}, "reserved"},
		"ordinary pool name": {func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Name = teammateRuntimePoolTestPlan(t, pool).PoolName
		}, "name does not match"},
		"another room": {func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Identity = roomPoolTestIdentity(t, roomPoolTestOther)
		}, "name does not match"},
		"malformed identity": {func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Identity = roomRuntimePoolIdentityPrefix
			rename(t, pool)
		}, "valid room identity"},
		"another trust namespace": {func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Namespace = "tenant-b"
		}, "trust domain must match"},
		"unsupported provider": {func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.Runtime.Profile.ProviderKind = runtimePoolProviderCodex
			rename(t, pool)
		}, "require provider"},
		"write intent": {func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.Runtime.Profile.WorkspaceIntent = corev1alpha1.WorkspaceIntentWrite
			rename(t, pool)
		}, "read-only"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := roomRuntimePoolTestObject(t)
			test.mutate(t, pool)
			r := roomRuntimePoolTestReconciler(t, nil, pool)
			_, err := r.runtimePoolConfig(pool)
			require.ErrorContains(t, err, test.want)
			runtimePoolReconcile(t, r, pool)
			assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleDegraded, corev1alpha1.RuntimePoolAdmissionClosed)
		})
	}
}

func TestRoomRuntimePoolAdmitsOnlyExplicitlyEmptyHostedTools(t *testing.T) {
	for name, test := range map[string]struct {
		hostedTools harnessv2.ProviderHostedTools
		want        string
	}{
		"empty":    {hostedTools: harnessv2.EnumeratedProviderHostedTools()},
		"absent":   {want: harnessv2.ErrProviderHostedToolsUnknown.Error()},
		"nonempty": {hostedTools: harnessv2.EnumeratedProviderHostedTools("web_search"), want: harnessv2.ErrProviderHostedToolsPresent.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			pool := roomRuntimePoolTestObject(t)
			supervisor := &fakeRuntimePoolSupervisorClient{}
			r := roomRuntimePoolTestReconciler(t, supervisor, pool)
			teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, test.hostedTools)
			if test.want == "" {
				assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)
				return
			}
			got := assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleDegraded, corev1alpha1.RuntimePoolAdmissionClosed)
			require.Nil(t, got.Status.ActiveInstance)
			require.Contains(t, got.Status.Message, test.want)
		})
	}
}

func TestRoomRuntimePoolClosesAdmissionWhenHostedToolProofIsLost(t *testing.T) {
	pool := roomRuntimePoolTestObject(t)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := roomRuntimePoolTestReconciler(t, supervisor, pool)
	pod := teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, harnessv2.EnumeratedProviderHostedTools())
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)

	supervisor.probe = teammateRuntimePoolTestProbe(pool, &pod, false, harnessv2.ProviderHostedTools{})
	runtimePoolReconcile(t, r, pool)
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleDegraded, corev1alpha1.RuntimePoolAdmissionClosed)
}

func TestRuntimePoolProbeNegotiatesHostedToolsForRoomPools(t *testing.T) {
	pool := roomRuntimePoolTestObject(t)
	var headers []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != harnessv2.CapabilitiesPath {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		headers = append(headers, request.Header.Values(harnessv2.ProviderHostedToolsHeader)...)
		pod := &corev1.Pod{}
		pod.UID = "room-pod-uid"
		probe := teammateRuntimePoolTestProbe(pool, pod, false, harnessv2.EnumeratedProviderHostedTools())
		_ = json.NewEncoder(w).Encode(probe.Capabilities)
	}))
	defer server.Close()

	r := roomRuntimePoolTestReconciler(t, nil, pool)
	r.Now = time.Now
	result, err := r.supervisorClientForPool(pool).Probe(t.Context(), server.URL, "token", []byte(strings.Repeat("s", 32)))
	require.Error(t, err)
	require.Equal(t, []string{"1"}, headers)
	require.NoError(t, requireRuntimePoolHostedToolsDenied(pool, result.Capabilities))
}

func TestSupersededRoomRuntimePoolRequiresDeniedTemplateProvenance(t *testing.T) {
	pool := roomRuntimePoolTestObject(t)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := roomRuntimePoolTestReconciler(t, supervisor, pool)
	teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, harnessv2.EnumeratedProviderHostedTools())
	r.AllowedImages.Claude = "docker.io/sozercan/orka-acp@sha256:" + strings.Repeat("9", 64)
	runtimePoolReconcile(t, r, pool)
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)

	cfg, err := r.runtimePoolConfigForDrain(pool)
	require.NoError(t, err)
	template := runtimePoolTestDeployment(t, r, pool.Namespace, cfg.baseName).Spec.Template
	require.True(t, historicalRuntimePoolTemplateMatches(pool, cfg, template))
	container := &template.Spec.Containers[0]
	container.Env = slices.DeleteFunc(container.Env, func(variable corev1.EnvVar) bool {
		return variable.Name == runtimePoolHostedToolsDeniedDigestEnv
	})
	require.False(t, historicalRuntimePoolTemplateMatches(pool, cfg, template))
}

func roomSnapshotTestBody(t *testing.T, allowed []string) (*agentExecutionCandidate, agentExecutionSnapshotBody) {
	t.Helper()
	r, task, agent := acpReplyPlanningFixture(t, true)
	task.Spec.Workspace = nil
	agent.Spec.Runtime.DefaultAllowedTools = allowed
	candidate, err := r.resolveAgentExecutionCandidate(t.Context(), task, agent)
	require.NoError(t, err)
	body, err := decodeAgentExecutionSnapshot(candidate.snapshotBody)
	require.NoError(t, err)
	body.Room = true
	plan, err := acpRuntimePlanWithImage(ACPRuntimePlan{
		Profile: body.RuntimeProfile, Digest: harnessv2.ProfileDigest(body.ProfileDigest),
		Room: roomPoolTestIdentity(t, body.SessionRef.Name),
	}, body.RuntimeImage)
	require.NoError(t, err)
	body.PoolName = plan.PoolName
	return candidate, body
}

func validateRoomSnapshotForTest(
	t *testing.T,
	candidate *agentExecutionCandidate,
	body agentExecutionSnapshotBody,
) (ACPRuntimePlan, error) {
	t.Helper()
	encoded, err := canonicalAgentExecutionSnapshotBody(body)
	require.NoError(t, err)
	decoded, err := decodeAgentExecutionSnapshot(encoded)
	require.NoError(t, err)
	binding := candidate.binding.DeepCopy()
	key := store.AgentExecutionSnapshotKey{
		TaskUID: string(binding.Task.UID), Digest: store.CanonicalAgentExecutionSnapshotDigest(encoded),
	}
	binding.Snapshot.ID, binding.Snapshot.Digest = key.ID(), key.Digest
	plan, _, _, err := validateAgentExecutionSnapshot(binding, &store.AgentExecutionSnapshot{
		TaskUID: key.TaskUID, Digest: key.Digest, SchemaVersion: binding.Snapshot.SchemaVersion, Body: encoded,
	}, decoded)
	return plan, err
}

func TestFrozenACPRoomRecomputesDedicatedPool(t *testing.T) {
	candidate, body := roomSnapshotTestBody(t, []string{aitools.GatewayReplyToolName})
	plan, err := validateRoomSnapshotForTest(t, candidate, body)
	require.NoError(t, err)
	require.Equal(t, roomPoolTestIdentity(t, body.SessionRef.Name), plan.Room)
	require.Equal(t, body.PoolName, plan.PoolName)
	require.True(t, strings.HasPrefix(plan.PoolName, roomRuntimePoolNamePrefix))

	ordinary := body
	ordinary.Room = false
	_, err = validateRoomSnapshotForTest(t, candidate, ordinary)
	require.ErrorContains(t, err, "RuntimePool identity is inconsistent")

	moved := body
	moved.SessionRef = body.SessionRef.DeepCopy()
	moved.SessionRef.Name = roomPoolTestOther
	_, err = validateRoomSnapshotForTest(t, candidate, moved)
	require.ErrorContains(t, err, "RuntimePool identity is inconsistent")

	workspace := body
	workspace.Workspace = &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentRead}
	_, err = validateRoomSnapshotForTest(t, candidate, workspace)
	require.ErrorContains(t, err, "do not support workspaces")
}

func TestFrozenACPRoomRejectsUnsupportedAuthority(t *testing.T) {
	_, body := roomSnapshotTestBody(t, []string{aitools.GatewayReplyToolName})
	_, err := frozenACPRoomIdentity(body)
	require.NoError(t, err)
	for name, test := range map[string]struct {
		mutate func(*agentExecutionSnapshotBody)
		want   string
	}{
		"external backend": {func(b *agentExecutionSnapshotBody) {
			b.Backend = string(corev1alpha1.AgentExecutionBackendExternalEndpoint)
		}, "built-in Claude"},
		"external runtime": {func(b *agentExecutionSnapshotBody) {
			b.ExternalRuntime = &agentExecutionSnapshotExternalRuntime{}
		}, "built-in Claude"},
		"other runtime": {func(b *agentExecutionSnapshotBody) {
			b.RuntimeType = string(corev1alpha1.AgentRuntimeCodex)
		}, "built-in Claude"},
		"Teammate": {func(b *agentExecutionSnapshotBody) {
			b.Teammate = &agentExecutionSnapshotTeammate{Name: teammatePoolTestName, UID: teammatePoolTestUID, EntryID: teammatePoolTestEntry}
		}, "Teammate"},
		"execution workspace": {func(b *agentExecutionSnapshotBody) {
			b.ExecutionWorkspace = &agentExecutionSnapshotWorkspaceBinding{}
		}, "do not support workspaces"},
		"missing session": {func(b *agentExecutionSnapshotBody) { b.SessionRef = nil }, "sessionRef"},
		"empty session": {func(b *agentExecutionSnapshotBody) {
			b.SessionRef = &corev1alpha1.SessionReference{}
		}, "session name"},
		"missing policy": {func(b *agentExecutionSnapshotBody) { b.MCPConfiguration = nil }, "tool policy"},
	} {
		t.Run(name, func(t *testing.T) {
			changed := body
			test.mutate(&changed)
			_, err := frozenACPRoomIdentity(changed)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestFrozenACPRoomRequiresReplyWithoutWebTools(t *testing.T) {
	for name, test := range map[string]struct {
		allowed []string
		want    string
	}{
		"reply missing":  {[]string{providerNativeToolRead}, aitools.GatewayReplyToolName},
		"web fetch":      {[]string{providerNativeToolWebFetch, aitools.GatewayReplyToolName}, "provider-hosted"},
		"web search":     {[]string{providerNativeToolWebSearch, aitools.GatewayReplyToolName}, "provider-hosted"},
		"implicit tools": {nil, "provider-hosted"},
	} {
		t.Run(name, func(t *testing.T) {
			candidate, body := roomSnapshotTestBody(t, test.allowed)
			_, err := validateRoomSnapshotForTest(t, candidate, body)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestOrdinaryACPSnapshotOmitsRoom(t *testing.T) {
	t.Parallel()
	task, agent := bindingTestTask(), bindingTestAgent()
	r, _ := newBindingTestReconciler(t, task, bindingTestNamespace())
	candidate, err := r.resolveAgentExecutionCandidate(t.Context(), task, agent)
	require.NoError(t, err)
	require.NotContains(t, string(candidate.snapshotBody), `"room"`)
	require.NoError(t, requireFrozenACPRoom(task, false))
	require.ErrorIs(t, requireFrozenACPRoom(task, true), errACPRoomBindingChanged)
}

func TestChangedACPRoomBindingSettlesTask(t *testing.T) {
	t.Parallel()
	f := newTeammatePoolFixture(t, func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) { stripTeammatePoolMetadata(task) })
	task := f.bind(t)
	_, err := f.reconciler.handleAgentExecutionBindingVerificationFailure(
		f.ctx, task, fmt.Errorf("verify: %w", errACPRoomBindingChanged), "bound execution verification failed",
	)
	require.NoError(t, err)
	requireTeammatePoolFailure(t, f.live(t), acpInvalidRuntimeProfileReason)
	require.Empty(t, f.pools(t))
}

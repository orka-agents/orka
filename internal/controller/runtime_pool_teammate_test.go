package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const (
	teammateRuntimePoolTestUID      = types.UID("3f0c1f5e-8a55-4c1e-9d1b-1d2f6f6a7b10")
	teammateRuntimePoolTestOtherUID = types.UID("7b2d9c44-0f0e-4f4b-8a57-52a3c1f0d9e2")
	teammateRuntimePoolTestAdapter  = "claude-agent-acp"
)

func teammateRuntimePoolTestClaudePool(t *testing.T, replicas int32) *corev1alpha1.RuntimePool {
	t.Helper()
	pool := runtimePoolTestObject(replicas)
	pool.Spec.Runtime.Profile.ProviderKind = runtimePoolProviderClaude
	pool.Spec.Runtime.Profile.AdapterDigests = map[string]string{teammateRuntimePoolTestAdapter: "sha256:" + strings.Repeat("b", 64)}
	runtimePoolTestRefreshProfileDigest(t, pool)
	return pool
}

func teammateRuntimePoolTestPlan(t *testing.T, pool *corev1alpha1.RuntimePool) ACPRuntimePlan {
	t.Helper()
	profile, err := runtimePoolHarnessProfile(pool.Spec.Runtime.Profile)
	if err != nil {
		t.Fatal(err)
	}
	digest := harnessv2.ProfileDigest(pool.Spec.Runtime.Profile.Digest)
	identity, err := acpDomainDigest("runtime-pool-identity", map[string]string{
		acpRuntimePoolIdentityProfileDigestKey: string(digest),
		acpRuntimePoolIdentityRuntimeImageKey:  pool.Spec.Runtime.Image,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ACPRuntimePlan{
		PoolName: acpRuntimePoolName(profile.ProviderKind, harnessv2.ProfileDigest(identity)),
		Image:    pool.Spec.Runtime.Image, Profile: profile, Digest: digest,
	}
}

func teammateRuntimePoolTestObject(t *testing.T, replicas int32) (*corev1alpha1.RuntimePool, TeammateRuntimePoolPlan) {
	t.Helper()
	pool := teammateRuntimePoolTestClaudePool(t, replicas)
	plan, err := PlanTeammateRuntimePool(teammateRuntimePoolTestPlan(t, pool), teammateRuntimePoolTestUID)
	if err != nil {
		t.Fatal(err)
	}
	pool.Name = plan.PoolName
	pool.UID = types.UID(pool.Namespace + "-teammate-pool-uid")
	pool.Spec.TrustDomain.Identity = plan.TrustIdentity
	return pool, plan
}

func teammateRuntimePoolTestReconciler(
	t *testing.T,
	supervisor RuntimePoolSupervisorClient,
	pool *corev1alpha1.RuntimePool,
) *RuntimePoolReconciler {
	t.Helper()
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	r.AllowedImages.Claude = pool.Spec.Runtime.Image
	r.TeammateRuntimePools = true
	return r
}

func teammateRuntimePoolTestProbe(
	pool *corev1alpha1.RuntimePool,
	pod *corev1.Pod,
	draining bool,
	hostedTools harnessv2.ProviderHostedTools,
) RuntimePoolProbeResult {
	probe := runtimePoolValidProbe(pool, pod, "teammate-boot", draining)
	probe.Capabilities.AdapterDigests = cloneStringMap(pool.Spec.Runtime.Profile.AdapterDigests)
	probe.Capabilities.Provider.ProviderKinds = []string{pool.Spec.Runtime.Profile.ProviderKind}
	probe.Capabilities.ProviderHostedTools = hostedTools
	return probe
}

func teammateRuntimePoolTestReconcileProbe(
	t *testing.T,
	r *RuntimePoolReconciler,
	pool *corev1alpha1.RuntimePool,
	supervisor *fakeRuntimePoolSupervisorClient,
	hostedTools harnessv2.ProviderHostedTools,
) corev1.Pod {
	t.Helper()
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, runtimePoolResourceName(pool.Namespace, pool.Name))
	pod := runtimePoolReadyPodForDeployment(pool, deployment, "teammate-pod", "teammate-pod-uid", "10.0.0.120")
	runtimePoolTestCreatePod(t, r, &pod)
	supervisor.probe = teammateRuntimePoolTestProbe(pool, &pod, false, hostedTools)
	runtimePoolReconcile(t, r, pool)
	return pod
}

func assertTeammateRuntimePoolStatus(
	t *testing.T,
	r *RuntimePoolReconciler,
	pool *corev1alpha1.RuntimePool,
	lifecycle corev1alpha1.RuntimePoolLifecycle,
	admission corev1alpha1.RuntimePoolAdmissionState,
) corev1alpha1.RuntimePool {
	t.Helper()
	got := runtimePoolTestGetPool(t, r, pool)
	if got.Status.Lifecycle != lifecycle || got.Status.AdmissionState != admission {
		t.Fatalf("status = %s/%s (%s), want %s/%s", got.Status.Lifecycle, got.Status.AdmissionState, got.Status.Message, lifecycle, admission)
	}
	return got
}

func TestPlanTeammateRuntimePoolSeparatesTrustDomains(t *testing.T) {
	pool, plan := teammateRuntimePoolTestObject(t, 1)
	ordinary := teammateRuntimePoolTestPlan(t, pool)
	other, err := PlanTeammateRuntimePool(ordinary, teammateRuntimePoolTestOtherUID)
	if err != nil {
		t.Fatal(err)
	}
	if plan.PoolName == ordinary.PoolName || plan.PoolName == other.PoolName || plan.TrustIdentity == other.TrustIdentity {
		t.Fatalf("pool identities overlap: ordinary %q, Teammate %q, other Teammate %q", ordinary.PoolName, plan.PoolName, other.PoolName)
	}
	if plan.Digest != ordinary.Digest || plan.Image != ordinary.Image {
		t.Fatal("dedicated plan changed the runtime profile or image")
	}
	if repeated, err := PlanTeammateRuntimePool(plan.ACPRuntimePlan, teammateRuntimePoolTestUID); err != nil || repeated.PoolName != plan.PoolName {
		t.Fatalf("repeated plan = %q, %v, want %q", repeated.PoolName, err, plan.PoolName)
	}
	if err := RequireTeammateRuntimePool(pool, plan); err != nil {
		t.Fatalf("exact dedicated pool rejected: %v", err)
	}

	shared := teammateRuntimePoolTestClaudePool(t, 1)
	shared.Name = ordinary.PoolName
	for name, candidate := range map[string]struct {
		pool *corev1alpha1.RuntimePool
		plan TeammateRuntimePoolPlan
	}{
		"missing pool":     {plan: plan},
		"ordinary pool":    {pool: shared, plan: plan},
		"other Teammate":   {pool: pool, plan: other},
		"unidentified use": {pool: shared, plan: TeammateRuntimePoolPlan{ACPRuntimePlan: ordinary, TrustIdentity: shared.Spec.TrustDomain.Identity}},
	} {
		if err := RequireTeammateRuntimePool(candidate.pool, candidate.plan); err == nil {
			t.Errorf("%s was accepted for a Teammate", name)
		}
	}
}

func TestPlanTeammateRuntimePoolFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name   string
		uid    types.UID
		mutate func(*ACPRuntimePlan)
		want   string
	}{
		{name: "missing UID", want: "valid Teammate UID"},
		{name: "malformed UID", uid: "teammate/uid", want: "valid Teammate UID"},
		{name: "other provider", uid: teammateRuntimePoolTestUID, mutate: func(p *ACPRuntimePlan) { p.Profile.ProviderKind = runtimePoolProviderCopilot }, want: "require provider"},
		{name: "write intent", uid: teammateRuntimePoolTestUID, mutate: func(p *ACPRuntimePlan) { p.Profile.WorkspaceIntent = harnessv2.WorkspaceIntentWrite }, want: "read-only"},
		{name: "toolboxes", uid: teammateRuntimePoolTestUID, mutate: func(p *ACPRuntimePlan) { p.Profile.Toolboxes = runtimePoolTestToolboxes() }, want: "toolboxes or skills"},
		{name: "skills", uid: teammateRuntimePoolTestUID, mutate: func(p *ACPRuntimePlan) { p.Profile.Skills = runtimePoolTestSkills() }, want: "toolboxes or skills"},
		{name: "execution workspace", uid: teammateRuntimePoolTestUID, mutate: func(p *ACPRuntimePlan) { p.Workspace = &ACPRuntimeWorkspaceBinding{} }, want: "execution workspaces"},
		{name: "stale digest", uid: teammateRuntimePoolTestUID, mutate: func(p *ACPRuntimePlan) { p.Profile.Model = runtimePoolTestNextModel }, want: "digest does not match"},
		{name: "unpinned image", uid: teammateRuntimePoolTestUID, mutate: func(p *ACPRuntimePlan) { p.Image = runtimePoolTestTamperedImage }, want: "digest-pinned"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := teammateRuntimePoolTestPlan(t, teammateRuntimePoolTestClaudePool(t, 1))
			if test.mutate != nil {
				test.mutate(&plan)
			}
			if _, err := PlanTeammateRuntimePool(plan, test.uid); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("PlanTeammateRuntimePool() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestRuntimePoolHostedToolsDenialIsOnlyRenderedForTeammatePools(t *testing.T) {
	dedicated, _ := teammateRuntimePoolTestObject(t, 1)
	for name, test := range map[string]struct {
		pool *corev1alpha1.RuntimePool
		want []string
	}{
		"dedicated Claude": {pool: dedicated, want: []string{dedicated.Spec.Runtime.Profile.Digest}},
		"ordinary Claude":  {pool: teammateRuntimePoolTestClaudePool(t, 1)},
		"ordinary Codex":   {pool: runtimePoolTestObject(1)},
	} {
		t.Run(name, func(t *testing.T) {
			r := teammateRuntimePoolTestReconciler(t, nil, test.pool)
			cfg, err := r.runtimePoolConfig(test.pool)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, variable := range r.runtimePoolPodTemplate(test.pool, cfg, nil, "auth", "provider").Spec.Containers[0].Env {
				if variable.Name == runtimePoolHostedToolsDeniedDigestEnv {
					got = append(got, variable.Value)
				}
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("denied profile digests = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRuntimePoolConfigRejectsMalformedTeammatePools(t *testing.T) {
	rename := func(t *testing.T, pool *corev1alpha1.RuntimePool) {
		t.Helper()
		runtimePoolTestRefreshProfileDigest(t, pool)
		name, err := teammateRuntimePoolName(pool.Spec.Runtime.Profile.Digest, pool.Spec.Runtime.Image, pool.Spec.TrustDomain.Identity)
		if err != nil {
			t.Fatal(err)
		}
		pool.Name = name
	}
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, *corev1alpha1.RuntimePool)
		want   string
	}{
		{name: "reserved name without Teammate identity", mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Identity = "namespace:" + pool.Namespace
		}, want: "reserved"},
		{name: "ordinary pool name", mutate: func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Name = teammateRuntimePoolTestPlan(t, pool).PoolName
		}, want: "name does not match"},
		{name: "other Teammate", mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Identity = teammateRuntimePoolIdentityPrefix + string(teammateRuntimePoolTestOtherUID)
		}, want: "name does not match"},
		{name: "missing Teammate UID", mutate: func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Identity = teammateRuntimePoolIdentityPrefix
			rename(t, pool)
		}, want: "valid Teammate UID"},
		{name: "other trust namespace", mutate: func(_ *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.TrustDomain.Namespace = "tenant-b"
		}, want: "trust domain must match"},
		{name: "unsupported provider", mutate: func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.Runtime.Profile.ProviderKind = runtimePoolProviderCodex
			rename(t, pool)
		}, want: "require provider"},
		{name: "write intent", mutate: func(t *testing.T, pool *corev1alpha1.RuntimePool) {
			pool.Spec.Runtime.Profile.WorkspaceIntent = corev1alpha1.WorkspaceIntentWrite
			rename(t, pool)
		}, want: "read-only"},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool, _ := teammateRuntimePoolTestObject(t, 1)
			test.mutate(t, pool)
			r := teammateRuntimePoolTestReconciler(t, nil, pool)
			if _, err := r.runtimePoolConfig(pool); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("runtimePoolConfig() error = %v, want %q", err, test.want)
			}
			runtimePoolReconcile(t, r, pool)
			assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleDegraded, corev1alpha1.RuntimePoolAdmissionClosed)
		})
	}
}

func TestTeammateRuntimePoolAdmitsOnlyExplicitlyEmptyHostedTools(t *testing.T) {
	var null harnessv2.ProviderHostedTools
	if err := json.Unmarshal([]byte("null"), &null); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		hostedTools harnessv2.ProviderHostedTools
		wantMessage string
	}{
		{name: "empty", hostedTools: harnessv2.EnumeratedProviderHostedTools()},
		{name: "absent", wantMessage: harnessv2.ErrProviderHostedToolsUnknown.Error()},
		{name: "null", hostedTools: null, wantMessage: harnessv2.ErrProviderHostedToolsUnknown.Error()},
		{name: "nonempty", hostedTools: harnessv2.EnumeratedProviderHostedTools("web_search"), wantMessage: harnessv2.ErrProviderHostedToolsPresent.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool, _ := teammateRuntimePoolTestObject(t, 1)
			supervisor := &fakeRuntimePoolSupervisorClient{}
			r := teammateRuntimePoolTestReconciler(t, supervisor, pool)
			teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, test.hostedTools)
			if test.wantMessage == "" {
				assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)
				return
			}
			got := assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleDegraded, corev1alpha1.RuntimePoolAdmissionClosed)
			if got.Status.ActiveInstance != nil || !strings.Contains(got.Status.Message, test.wantMessage) {
				t.Fatalf("unproven runtime = instance %#v, message %q, want %q", got.Status.ActiveInstance, got.Status.Message, test.wantMessage)
			}
		})
	}
}

func TestTeammateRuntimePoolClosesAdmissionWhenHostedToolProofIsLost(t *testing.T) {
	pool, _ := teammateRuntimePoolTestObject(t, 1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := teammateRuntimePoolTestReconciler(t, supervisor, pool)
	pod := teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, harnessv2.EnumeratedProviderHostedTools())
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)

	supervisor.probe = teammateRuntimePoolTestProbe(pool, &pod, false, harnessv2.ProviderHostedTools{})
	runtimePoolReconcile(t, r, pool)
	got := assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleDegraded, corev1alpha1.RuntimePoolAdmissionClosed)
	if !runtimePoolActiveInstanceMatchesPod(got.Status.ActiveInstance, &pod) {
		t.Fatal("closing admission discarded the exact instance fence")
	}
}

func TestOrdinaryClaudePoolDoesNotRequireHostedToolProof(t *testing.T) {
	pool := teammateRuntimePoolTestClaudePool(t, 1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := teammateRuntimePoolTestReconciler(t, supervisor, pool)
	r.TeammateRuntimePools = false
	teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, harnessv2.ProviderHostedTools{})
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)
}

func TestRuntimePoolProbeNegotiatesHostedToolsOnlyForTeammatePools(t *testing.T) {
	dedicated, _ := teammateRuntimePoolTestObject(t, 1)
	for name, test := range map[string]struct {
		pool *corev1alpha1.RuntimePool
		want []string
	}{
		"dedicated": {pool: dedicated, want: []string{"1"}},
		"ordinary":  {pool: teammateRuntimePoolTestClaudePool(t, 1)},
	} {
		t.Run(name, func(t *testing.T) {
			var capabilityHeaders, statusHeaders []string
			statusRequests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				values := request.Header.Values(harnessv2.ProviderHostedToolsHeader)
				if request.URL.Path != harnessv2.CapabilitiesPath {
					statusRequests++
					statusHeaders = append(statusHeaders, values...)
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				capabilityHeaders = append(capabilityHeaders, values...)
				pod := &corev1.Pod{}
				pod.UID = "teammate-pod-uid"
				probe := teammateRuntimePoolTestProbe(test.pool, pod, false, harnessv2.EnumeratedProviderHostedTools())
				_ = json.NewEncoder(w).Encode(probe.Capabilities)
			}))
			defer server.Close()

			r := teammateRuntimePoolTestReconciler(t, nil, test.pool)
			r.Now = time.Now
			result, err := r.supervisorClientForPool(test.pool).Probe(t.Context(), server.URL, "token", []byte(strings.Repeat("s", 32)))
			if err == nil || statusRequests != 1 {
				t.Fatalf("probe error = %v after %d status requests, want one failed status request", err, statusRequests)
			}
			if !slices.Equal(capabilityHeaders, test.want) || len(statusHeaders) != 0 {
				t.Fatalf("negotiation headers = capabilities %q, status %q, want %q only on capabilities", capabilityHeaders, statusHeaders, test.want)
			}
			if err := requireTeammateRuntimePoolCapabilities(test.pool, result.Capabilities); err != nil {
				t.Fatalf("explicit empty list was not decoded: %v", err)
			}
		})
	}
}

func TestDisabledTeammateRuntimePoolIsNotMaterialized(t *testing.T) {
	for _, test := range []struct {
		name      string
		replicas  int32
		lifecycle corev1alpha1.RuntimePoolLifecycle
	}{
		{name: "demanded", replicas: 1, lifecycle: corev1alpha1.RuntimePoolLifecycleDegraded},
		{name: "idle", lifecycle: corev1alpha1.RuntimePoolLifecycleStopped},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool, _ := teammateRuntimePoolTestObject(t, test.replicas)
			r := teammateRuntimePoolTestReconciler(t, &fakeRuntimePoolSupervisorClient{}, pool)
			r.TeammateRuntimePools = false
			runtimePoolReconcile(t, r, pool)
			got := assertTeammateRuntimePoolStatus(t, r, pool, test.lifecycle, corev1alpha1.RuntimePoolAdmissionClosed)
			if got.Status.Message != runtimePoolMessageTeammateDisabled {
				t.Fatalf("message = %q, want operator opt-in message", got.Status.Message)
			}
			for _, list := range []client.ObjectList{
				&appsv1.DeploymentList{}, &corev1.PodList{}, &corev1.SecretList{},
				&corev1.ServiceList{}, &networkingv1.NetworkPolicyList{},
			} {
				if err := r.List(t.Context(), list); err != nil {
					t.Fatal(err)
				}
				items, err := meta.ExtractList(list)
				if err != nil {
					t.Fatal(err)
				}
				if len(runtimePoolTestWithoutAddressServices(items)) != 0 {
					t.Fatalf("disabled dedicated pool created %T resources", list)
				}
			}
		})
	}
}

func TestDisablingTeammateRuntimePoolsDrainsWithoutHostedToolProof(t *testing.T) {
	pool, _ := teammateRuntimePoolTestObject(t, 1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := teammateRuntimePoolTestReconciler(t, supervisor, pool)
	pod := teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, harnessv2.EnumeratedProviderHostedTools())
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)

	r.TeammateRuntimePools = false
	supervisor.probe = teammateRuntimePoolTestProbe(pool, &pod, false, harnessv2.ProviderHostedTools{})
	runtimePoolReconcile(t, r, pool)
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleDraining, corev1alpha1.RuntimePoolAdmissionDraining)
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want 1", supervisor.drainCalls)
	}

	supervisor.probe = teammateRuntimePoolTestProbe(pool, &pod, true, harnessv2.ProviderHostedTools{})
	runtimePoolReconcile(t, r, pool)
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleQuiescent, corev1alpha1.RuntimePoolAdmissionDraining)
	runtimePoolReconcile(t, r, pool)
	got := assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleStopping, corev1alpha1.RuntimePoolAdmissionClosed)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, runtimePoolResourceName(pool.Namespace, pool.Name))
	if replicas := ptr.Deref(deployment.Spec.Replicas, -1); replicas != 0 {
		t.Fatalf("disabled dedicated Deployment replicas = %d, want 0", replicas)
	}
	if got.Spec.DesiredReplicas != 1 {
		t.Fatalf("operator opt-out rewrote pool demand to %d", got.Spec.DesiredReplicas)
	}
}

func TestSupersededTeammateRuntimePoolRequiresDeniedTemplateProvenance(t *testing.T) {
	pool, _ := teammateRuntimePoolTestObject(t, 1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := teammateRuntimePoolTestReconciler(t, supervisor, pool)
	teammateRuntimePoolTestReconcileProbe(t, r, pool, supervisor, harnessv2.EnumeratedProviderHostedTools())
	r.AllowedImages.Claude = "docker.io/sozercan/orka-acp@sha256:" + strings.Repeat("9", 64)
	runtimePoolReconcile(t, r, pool)
	assertTeammateRuntimePoolStatus(t, r, pool, corev1alpha1.RuntimePoolLifecycleServing, corev1alpha1.RuntimePoolAdmissionAccepting)

	cfg, err := r.runtimePoolConfigForDrain(pool)
	if err != nil {
		t.Fatal(err)
	}
	template := runtimePoolTestDeployment(t, r, pool.Namespace, cfg.baseName).Spec.Template
	if !historicalRuntimePoolTemplateMatches(pool, cfg, template) {
		t.Fatal("dedicated template lost its historical provenance")
	}
	container := &template.Spec.Containers[0]
	container.Env = slices.DeleteFunc(container.Env, func(variable corev1.EnvVar) bool {
		return variable.Name == runtimePoolHostedToolsDeniedDigestEnv
	})
	if historicalRuntimePoolTemplateMatches(pool, cfg, template) {
		t.Fatal("template without hosted-tool denial was accepted as a dedicated runtime")
	}
}

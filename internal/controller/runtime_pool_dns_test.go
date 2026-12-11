package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	runtimePoolTestControllerServiceIP = "10.96.0.10"
	runtimePoolTestProxyServiceIP      = "10.96.0.20"
)

var (
	runtimePoolTestControllerServiceKey = types.NamespacedName{Namespace: "default", Name: "orka-api"}
	runtimePoolTestProxyServiceKey      = types.NamespacedName{Namespace: "orka-system", Name: "provider-auth-proxy"}
)

func runtimePoolTestAddressService(key types.NamespacedName, clusterIPs ...string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: clusterIPs[0], ClusterIPs: clusterIPs},
	}
}

func runtimePoolTestIsAddressService(object client.Object) bool {
	_, service := object.(*corev1.Service)
	key := client.ObjectKeyFromObject(object)
	return service && (key == runtimePoolTestControllerServiceKey || key == runtimePoolTestProxyServiceKey)
}

func runtimePoolTestWithoutAddressServices(items []k8sruntime.Object) []k8sruntime.Object {
	result := make([]k8sruntime.Object, 0, len(items))
	for _, item := range items {
		if object, ok := item.(client.Object); ok && runtimePoolTestIsAddressService(object) {
			continue
		}
		result = append(result, item)
	}
	return result
}

func runtimePoolTestWithServiceAddresses(objects []client.Object) []client.Object {
	result := make([]client.Object, 0, len(objects)+2)
	for _, service := range []*corev1.Service{
		runtimePoolTestAddressService(runtimePoolTestControllerServiceKey, runtimePoolTestControllerServiceIP),
		runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, runtimePoolTestProxyServiceIP),
	} {
		if !slices.ContainsFunc(objects, func(object client.Object) bool {
			_, isService := object.(*corev1.Service)
			return isService && client.ObjectKeyFromObject(object) == client.ObjectKeyFromObject(service)
		}) {
			result = append(result, service)
		}
	}
	return append(result, objects...)
}

func runtimePoolTestReplaceService(t *testing.T, r *RuntimePoolReconciler, replacement *corev1.Service) {
	t.Helper()
	current := &corev1.Service{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(replacement), current); err == nil {
		if err := r.Delete(context.Background(), current); err != nil {
			t.Fatalf("delete Service: %v", err)
		}
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get Service: %v", err)
	}
	if err := r.Create(context.Background(), replacement); err != nil {
		t.Fatalf("create Service: %v", err)
	}
}

func runtimePoolTestDeleteService(t *testing.T, r *RuntimePoolReconciler, key types.NamespacedName) {
	t.Helper()
	if err := r.Delete(context.Background(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}); err != nil {
		t.Fatalf("delete Service: %v", err)
	}
}

func runtimePoolTestWantAliases(proxyIP string) []corev1.HostAlias {
	return []corev1.HostAlias{
		{IP: runtimePoolTestControllerServiceIP, Hostnames: []string{"orka-api.default.svc"}},
		{IP: proxyIP, Hostnames: []string{"provider-auth-proxy.orka-system.svc"}},
	}
}

func assertRuntimePoolDNSIsolated(t *testing.T, spec corev1.PodSpec, want []corev1.HostAlias) {
	t.Helper()
	if spec.DNSPolicy != corev1.DNSNone {
		t.Fatalf("dnsPolicy = %q, want None", spec.DNSPolicy)
	}
	if spec.DNSConfig == nil || !reflect.DeepEqual(spec.DNSConfig.Nameservers, []string{"127.0.0.1"}) ||
		len(spec.DNSConfig.Searches) != 0 || len(spec.DNSConfig.Options) != 0 {
		t.Fatalf("dnsConfig = %#v, want only the unserved loopback nameserver", spec.DNSConfig)
	}
	if !reflect.DeepEqual(spec.HostAliases, want) {
		t.Fatalf("hostAliases = %#v, want %#v", spec.HostAliases, want)
	}
}

func assertRuntimePoolEgressOmitsDNS(t *testing.T, rules []networkingv1.NetworkPolicyEgressRule) {
	t.Helper()
	for _, rule := range rules {
		for _, port := range rule.Ports {
			if port.Port != nil && port.Port.IntVal == 53 {
				t.Fatalf("egress rule grants port 53: %#v", rule)
			}
		}
		for _, peer := range rule.To {
			if peer.PodSelector != nil && peer.PodSelector.MatchLabels["k8s-app"] == "kube-dns" {
				t.Fatalf("egress rule selects cluster DNS: %#v", rule)
			}
		}
	}
}

func TestRuntimePoolNetworkPoliciesGrantNoDNSEgress(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	policies := r.runtimePoolNetworkPolicies(cfg)
	names := make([]string, 0, len(policies))
	for _, policy := range policies {
		names = append(names, strings.TrimPrefix(policy.Name, cfg.baseName+"-"))
		assertRuntimePoolEgressOmitsDNS(t, policy.Spec.Egress)
	}
	slices.Sort(names)
	if !reflect.DeepEqual(names, []string{"control-in", "controller-egress", "deny-all", "provider-proxy-egress"}) {
		t.Fatalf("NetworkPolicies = %v", names)
	}
}

func TestRuntimePoolNetworkPoliciesGrantClusterDNSEgressWhenEnabled(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	r.ClusterDNS = true
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	want := runtimePoolClusterDNSEgressPolicy(cfg)
	if !slices.ContainsFunc(r.runtimePoolNetworkPolicies(cfg), func(policy networkingv1.NetworkPolicy) bool {
		return policy.Name == want.Name && reflect.DeepEqual(policy.Spec, want.Spec)
	}) {
		t.Fatal("cluster DNS option did not render the DNS egress policy")
	}
}

func TestRuntimePoolPodsResolveOnlyControllerAndProviderProxyServices(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool,
		runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, runtimePoolTestProxyServiceIP, "fd00::20"))
	r.ProviderProxy.BaseURL = "http://provider-auth-proxy.orka-system.svc.cluster.local:8080"
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, runtimePoolResourceName(pool.Namespace, pool.Name))
	assertRuntimePoolDNSIsolated(t, deployment.Spec.Template.Spec, []corev1.HostAlias{
		{IP: runtimePoolTestControllerServiceIP, Hostnames: []string{"orka-api.default.svc"}},
		{IP: runtimePoolTestProxyServiceIP, Hostnames: []string{"provider-auth-proxy.orka-system.svc.cluster.local"}},
		{IP: "fd00::20", Hostnames: []string{"provider-auth-proxy.orka-system.svc.cluster.local"}},
	})
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &networkingv1.NetworkPolicy{}
	err = r.Get(context.Background(), types.NamespacedName{Namespace: cfg.namespace, Name: runtimePoolChildName(cfg.baseName, runtimePoolClusterDNSPolicyName)}, legacy)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("cluster DNS egress policy lookup = %v, want NotFound", err)
	}
}

func TestRuntimePoolHostAliasesSkipIPAddressEndpoints(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	r.ControllerAPIURL = "http://10.96.0.99:8080"
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	aliases, err := r.runtimePoolHostAliases(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if want := runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP)[1:]; !reflect.DeepEqual(aliases, want) {
		t.Fatalf("aliases = %#v, want %#v", aliases, want)
	}
}

func TestRuntimePoolFailsClosedWhenServiceAddressIsUnavailable(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		mutate func(*testing.T, *RuntimePoolReconciler)
		want   string
	}{
		"missing controller Service": {
			mutate: func(t *testing.T, r *RuntimePoolReconciler) {
				runtimePoolTestDeleteService(t, r, runtimePoolTestControllerServiceKey)
			},
			want: "not found",
		},
		"headless provider proxy Service": {
			mutate: func(t *testing.T, r *RuntimePoolReconciler) {
				runtimePoolTestReplaceService(t, r, runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, corev1.ClusterIPNone))
			},
			want: "headless",
		},
		"ExternalName provider proxy Service": {
			mutate: func(t *testing.T, r *RuntimePoolReconciler) {
				service := runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, runtimePoolTestProxyServiceIP)
				service.Spec = corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "proxy.example.com"}
				runtimePoolTestReplaceService(t, r, service)
			},
			want: "ExternalName",
		},
		"controller URL without a Service name": {
			mutate: func(_ *testing.T, r *RuntimePoolReconciler) { r.ControllerAPIURL = "http://orka-api:8080" },
			want:   "Service name or an IP address",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := runtimePoolTestObject(1)
			r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
			test.mutate(t, r)
			runtimePoolReconcile(t, r, pool)
			status := runtimePoolTestGetPool(t, r, pool).Status
			if status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDegraded || status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed ||
				!strings.Contains(status.Message, "runtime Service addresses are unavailable") || !strings.Contains(status.Message, test.want) {
				t.Fatalf("status = %s/%s %q, want Degraded/Closed naming %q", status.Lifecycle, status.AdmissionState, status.Message, test.want)
			}
			deployment := &appsv1.Deployment{}
			err := r.Get(context.Background(), types.NamespacedName{Namespace: pool.Namespace, Name: runtimePoolResourceName(pool.Namespace, pool.Name)}, deployment)
			if !apierrors.IsNotFound(err) {
				t.Fatalf("Deployment lookup = %v, want NotFound", err)
			}
		})
	}
}

func TestRuntimePoolKeepsDeployedTemplateWhenServiceDisappears(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	deployment, _ := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-pod", "dns-pod-uid", "10.0.0.81", "dns-boot")
	runtimePoolTestDeleteService(t, r, runtimePoolTestProxyServiceKey)
	runtimePoolReconcile(t, r, pool)
	status := runtimePoolTestGetPool(t, r, pool).Status
	if status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDegraded || status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed || status.ActiveInstance != nil {
		t.Fatalf("status = %s/%s active=%#v, want Degraded/Closed without an active instance", status.Lifecycle, status.AdmissionState, status.ActiveInstance)
	}
	current := runtimePoolTestDeployment(t, r, deployment.Namespace, deployment.Name)
	if !reflect.DeepEqual(current.Spec.Template, deployment.Spec.Template) {
		t.Fatal("Deployment template changed while a Service address was unavailable")
	}
	assertRuntimePoolDNSIsolated(t, current.Spec.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))
}

func TestRuntimePoolRollsWhenServiceClusterIPChanges(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	oldDeployment, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-old-pod", "dns-old-uid", "10.0.0.82", "dns-old-boot")
	oldRevision := oldDeployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation]
	assertRuntimePoolDNSIsolated(t, oldDeployment.Spec.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))

	runtimePoolTestReplaceService(t, r, runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, "10.96.0.21"))
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-old-boot", false)
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] != oldRevision {
		t.Fatal("live template changed before the authenticated drain")
	}
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want 1", supervisor.drainCalls)
	}

	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-old-boot", true)
	runtimePoolReconcile(t, r, pool)
	runtimePoolReconcile(t, r, pool)
	if err := r.Delete(context.Background(), &oldPod); err != nil {
		t.Fatalf("delete old Pod: %v", err)
	}
	runtimePoolReconcile(t, r, pool)
	deployment = runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] == oldRevision {
		t.Fatal("ClusterIP change did not produce a new Pod template revision")
	}
	assertRuntimePoolDNSIsolated(t, deployment.Spec.Template.Spec, runtimePoolTestWantAliases("10.96.0.21"))
}

func TestRuntimePoolTemplateRevisionTracksHostAliases(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	cfg.hostAliases = runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP)
	before := r.runtimePoolPodTemplate(pool, cfg, nil, "auth", "provider")
	cfg.hostAliases = runtimePoolTestWantAliases("10.96.0.21")
	after := r.runtimePoolPodTemplate(pool, cfg, nil, "auth", "provider")
	if before.Annotations[runtimePoolTemplateRevisionAnnotation] == after.Annotations[runtimePoolTemplateRevisionAnnotation] {
		t.Fatal("template revision ignores host aliases")
	}
}

func TestRuntimePoolPrunesClusterDNSPolicyOnlyAfterPodsUseCurrentTemplate(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	runtimePoolReconcile(t, r, pool)
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	legacy := runtimePoolClusterDNSEgressPolicy(cfg)
	legacy.Labels = cloneStringMap(cfg.labels)
	if err := r.setRuntimePoolControllerReference(pool, &legacy); err != nil {
		t.Fatal(err)
	}
	if err := r.Create(context.Background(), &legacy); err != nil {
		t.Fatal(err)
	}
	stale := runtimePoolPendingPod(pool, cfg.namespace, "dns-stale-pod", "dns-stale-uid")
	stale.Annotations[runtimePoolTemplateRevisionAnnotation] = "sha256:" + strings.Repeat("0", 64)
	runtimePoolTestCreatePod(t, r, &stale)
	runtimePoolReconcile(t, r, pool)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&legacy), &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("cluster DNS egress policy was removed while a Pod used an earlier template: %v", err)
	}
	stale.Status.Phase = corev1.PodFailed
	if err := r.Status().Update(context.Background(), &stale); err != nil {
		t.Fatal(err)
	}
	runtimePoolReconcile(t, r, pool)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&legacy), &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("cluster DNS egress policy lookup with only a failed earlier Pod = %v, want NotFound", err)
	}
}

func TestExternalRuntimePoolPublishesDNSIsolatedPodWorkload(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	cfg, err := f.r.runtimePoolConfig(runtimePoolTestGetPoolPointer(t, f.r, f.pool))
	if err != nil {
		t.Fatal(err)
	}
	legacy := runtimePoolClusterDNSEgressPolicy(cfg)
	legacy.Labels = cloneStringMap(cfg.labels)
	if err := f.r.setRuntimePoolControllerReference(f.pool, &legacy); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Create(context.Background(), &legacy); err != nil {
		t.Fatal(err)
	}
	runtime := f.publish(t).Spec.Workload.Runtime
	assertRuntimePoolDNSIsolated(t, runtime.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))
	if runtime.NetworkPolicy == nil || len(runtime.NetworkPolicy.Egress) != 2 {
		t.Fatalf("Pod-backed workload network = %#v, want controller and provider proxy egress only", runtime.NetworkPolicy)
	}
	assertRuntimePoolEgressOmitsDNS(t, runtime.NetworkPolicy.Egress)
	if err := f.r.Get(context.Background(), client.ObjectKeyFromObject(&legacy), &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("cluster DNS egress policy lookup = %v, want NotFound", err)
	}
	f.serve(t)
}

func TestExternalRuntimePoolNativeProcessKeepsProviderResolvedNetwork(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.advertiseNativeProcess(t)
	runtimePoolTestDeleteService(t, f.r, runtimePoolTestControllerServiceKey)
	runtime := f.publish(t).Spec.Workload.Runtime
	spec := runtime.Template.Spec
	if spec.DNSPolicy != "" || spec.DNSConfig != nil || len(spec.HostAliases) != 0 {
		t.Fatalf("native-process template carries Pod DNS settings: %q %#v %#v", spec.DNSPolicy, spec.DNSConfig, spec.HostAliases)
	}
	cfg, err := f.r.runtimePoolConfig(runtimePoolTestGetPoolPointer(t, f.r, f.pool))
	if err != nil {
		t.Fatal(err)
	}
	dns := runtimePoolClusterDNSEgressPolicy(cfg).Spec.Egress[0]
	if runtime.NetworkPolicy == nil || !slices.ContainsFunc(runtime.NetworkPolicy.Egress, func(rule networkingv1.NetworkPolicyEgressRule) bool {
		return reflect.DeepEqual(rule, dns)
	}) {
		t.Fatalf("native-process network = %#v, want its provider-enforced resolver rule", runtime.NetworkPolicy)
	}
}

func TestExternalRuntimePoolFailsClosedWithoutServiceAddress(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	runtimePoolTestDeleteService(t, f.r, runtimePoolTestProxyServiceKey)
	for range 4 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if f.currentWorkspace(t).Spec.Workload != nil {
		t.Fatal("workload published without a resolved provider proxy Service address")
	}
	status := runtimePoolTestGetPool(t, f.r, f.pool).Status
	if status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDegraded || status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed ||
		!strings.Contains(status.Message, "runtime Service addresses are unavailable") {
		t.Fatalf("status = %s/%s %q, want Degraded/Closed", status.Lifecycle, status.AdmissionState, status.Message)
	}
}

func TestExternalRuntimePoolRetiresWorkloadWhenServiceClusterIPChanges(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.serve(t)
	runtimePoolTestReplaceService(t, f.r, runtimePoolTestAddressService(runtimePoolTestControllerServiceKey, "10.96.0.11"))
	runtimePoolReconcile(t, f.r, f.pool)
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Annotations["orka.ai/external-runtime-retirement-requested"] != "true" {
		t.Fatalf("pool annotations = %#v, want retirement requested", pool.Annotations)
	}
	if pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDraining || !strings.Contains(pool.Status.Message, "Service addresses changed") {
		t.Fatalf("status = %s %q, want Draining for changed Service addresses", pool.Status.Lifecycle, pool.Status.Message)
	}
	if slices.Contains(f.currentWorkspace(t).Spec.Workload.Runtime.RequiredFeatures, workspacev1alpha1.WorkspaceFeatureNativeProcess) {
		t.Fatal("fixture unexpectedly published a native-process workload")
	}
}

func TestExternalRuntimePoolRepublishesWithChangedServiceAddresses(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	workspace, pod := f.serve(t)
	oldSequence := workspace.Spec.Workload.Sequence
	runtimePoolTestReplaceService(t, f.r, runtimePoolTestAddressService(runtimePoolTestControllerServiceKey, "10.96.0.11"))
	f.retireExternalPoolInstance(t, &pod)
	workspace = f.currentWorkspace(t)
	workspace.Status.Allocation.State = workspacev1alpha1.AllocationStopped
	workspace.Status.Allocation.Startup = nil
	workspace.Status.ObservedGeneration = workspace.Generation
	if err := f.r.Status().Update(context.Background(), workspace); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Delete(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		runtimePoolReconcile(t, f.r, f.pool)
		if workspace = f.currentWorkspace(t); workspace.Spec.Workload.Sequence > oldSequence {
			break
		}
	}
	if workspace.Spec.Workload.Sequence != oldSequence+1 {
		t.Fatalf("workload sequence = %d, want a republished successor of %d: %#v", workspace.Spec.Workload.Sequence, oldSequence, runtimePoolTestGetPool(t, f.r, f.pool).Status)
	}
	assertRuntimePoolDNSIsolated(t, workspace.Spec.Workload.Runtime.Template.Spec, []corev1.HostAlias{
		{IP: "10.96.0.11", Hostnames: []string{"orka-api.default.svc"}},
		{IP: runtimePoolTestProxyServiceIP, Hostnames: []string{"provider-auth-proxy.orka-system.svc"}},
	})
}

func TestExternalRuntimePoolServingWithoutServiceAddressClosesAdmission(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.serve(t)
	runtimePoolTestDeleteService(t, f.r, runtimePoolTestControllerServiceKey)
	runtimePoolReconcile(t, f.r, f.pool)
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDegraded || pool.Status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed ||
		!strings.Contains(pool.Status.Message, "runtime Service addresses are unavailable") {
		t.Fatalf("status = %s/%s %q, want Degraded/Closed", pool.Status.Lifecycle, pool.Status.AdmissionState, pool.Status.Message)
	}
	if pool.Annotations["orka.ai/external-runtime-retirement-requested"] != "" {
		t.Fatal("a missing Service retired the running workload instead of holding it closed")
	}
}

type runtimePoolServiceReadFailure struct {
	client.Reader
	err error
}

func (r runtimePoolServiceReadFailure) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*corev1.Service); ok {
		return r.err
	}
	return r.Reader.Get(ctx, key, object, opts...)
}

func TestRuntimePoolRetriesTransientServiceReadWithoutDegrading(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	deployment, _ := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-transient-pod", "dns-transient-uid", "10.0.0.84", "dns-transient-boot")
	before := runtimePoolTestGetPool(t, r, pool).Status
	r.APIReader = runtimePoolServiceReadFailure{Reader: r.APIReader, err: apierrors.NewTimeoutError("service read", 1)}
	runtimePoolTestSyncBootEpoch(t, r)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)})
	if err == nil || runtimePoolServiceAddressUnavailable(err) {
		t.Fatalf("Reconcile error = %v, want a retried transient read error", err)
	}
	after := runtimePoolTestGetPool(t, r, pool).Status
	if after.Lifecycle != before.Lifecycle || after.AdmissionState != before.AdmissionState || !reflect.DeepEqual(after.ActiveInstance, before.ActiveInstance) {
		t.Fatalf("transient read changed status from %s/%s to %s/%s", before.Lifecycle, before.AdmissionState, after.Lifecycle, after.AdmissionState)
	}
	if current := runtimePoolTestDeployment(t, r, deployment.Namespace, deployment.Name); !reflect.DeepEqual(current.Spec.Template, deployment.Spec.Template) {
		t.Fatal("transient read changed the Deployment template")
	}
	r.APIReader = runtimePoolServiceReadFailure{Reader: r.Client, err: apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "orka-api", errors.New("denied"))}
	runtimePoolReconcile(t, r, pool)
	if status := runtimePoolTestGetPool(t, r, pool).Status; status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDegraded || !strings.Contains(status.Message, "forbidden") {
		t.Fatalf("status = %s %q, want Degraded naming the forbidden read", status.Lifecycle, status.Message)
	}
}

func TestRuntimePoolServiceAddressParsing(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]bool{
		"orka-api.orka-system.svc":               true,
		"orka-api.orka-system.svc.cluster.local": true,
		"orka-api.orka-system.svc.":              false,
		"orka-api.orka-system":                   false,
		"orka-api":                               false,
		"orka.api.orka-system.svc":               false,
		"proxy.example.com":                      false,
	} {
		if _, ok := runtimePoolServiceForHost(host); ok != want {
			t.Errorf("runtimePoolServiceForHost(%q) = %v, want %v", host, ok, want)
		}
	}
	deleting := runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, runtimePoolTestProxyServiceIP)
	deleting.DeletionTimestamp = &metav1.Time{Time: runtimePoolTestNow}
	deleting.Finalizers = []string{"example.com/hold"}
	for name, test := range map[string]struct {
		service *corev1.Service
		want    []string
		fails   bool
	}{
		"IPv4-mapped IPv6": {service: runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, "::ffff:10.96.0.30"), want: []string{"10.96.0.30"}},
		"legacy single IP": {service: &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: runtimePoolTestProxyServiceKey.Namespace, Name: runtimePoolTestProxyServiceKey.Name},
			Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.31"}}, want: []string{"10.96.0.31"}},
		"no ClusterIP":   {service: &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: runtimePoolTestProxyServiceKey.Namespace, Name: runtimePoolTestProxyServiceKey.Name}}, fails: true},
		"invalid IP":     {service: runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, "10.96.0"), fails: true},
		"unspecified IP": {service: runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, "0.0.0.0"), fails: true},
		"being deleted":  {service: deleting, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, test.service)
			got, err := r.runtimePoolServiceClusterIPs(context.Background(), runtimePoolTestProxyServiceKey)
			if test.fails {
				if !runtimePoolServiceAddressUnavailable(err) {
					t.Fatalf("error = %v, want an unavailable Service address", err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("addresses = %v, %v; want %v", got, err, test.want)
			}
		})
	}
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	r.ControllerAPIURL = "http://ORKA-API.Default.SVC:8080"
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	aliases, err := r.runtimePoolHostAliases(context.Background(), cfg)
	if err != nil || !reflect.DeepEqual(aliases, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP)) {
		t.Fatalf("aliases = %#v, %v; want lower-case exact host aliases", aliases, err)
	}
}

func runtimePoolTestGetPoolPointer(t *testing.T, r *RuntimePoolReconciler, pool *corev1alpha1.RuntimePool) *corev1alpha1.RuntimePool {
	t.Helper()
	current := runtimePoolTestGetPool(t, r, pool)
	return &current
}

func assertRuntimePoolUsesClusterDNS(t *testing.T, spec corev1.PodSpec) {
	t.Helper()
	if spec.DNSPolicy == corev1.DNSNone || spec.DNSConfig != nil || len(spec.HostAliases) != 0 {
		t.Fatalf("Pod DNS = %q %#v %#v, want the cluster resolver without host aliases", spec.DNSPolicy, spec.DNSConfig, spec.HostAliases)
	}
}

func TestRuntimePoolClusterDNSOptionRestoresClusterResolution(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	r.ClusterDNS = true
	runtimePoolTestDeleteService(t, r, runtimePoolTestControllerServiceKey)
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, runtimePoolResourceName(pool.Namespace, pool.Name))
	assertRuntimePoolUsesClusterDNS(t, deployment.Spec.Template.Spec)
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	want := runtimePoolClusterDNSEgressPolicy(cfg)
	policy := &networkingv1.NetworkPolicy{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&want), policy); err != nil {
		t.Fatalf("cluster DNS egress policy: %v", err)
	}
	if !reflect.DeepEqual(policy.Spec, want.Spec) {
		t.Fatalf("cluster DNS egress policy = %#v, want %#v", policy.Spec, want.Spec)
	}
	if status := runtimePoolTestGetPool(t, r, pool).Status; strings.Contains(status.Message, "Service addresses") {
		t.Fatalf("status = %q, want no Service address lookup with cluster DNS", status.Message)
	}
}

func TestRuntimePoolClusterDNSOptionChangeRollsThroughDrain(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	oldDeployment, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-option-pod", "dns-option-uid", "10.0.0.85", "dns-option-boot")
	oldRevision := oldDeployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation]
	assertRuntimePoolDNSIsolated(t, oldDeployment.Spec.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))

	r.ClusterDNS = true
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-option-boot", false)
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] != oldRevision {
		t.Fatal("live template changed before the authenticated drain")
	}
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want 1", supervisor.drainCalls)
	}

	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-option-boot", true)
	runtimePoolReconcile(t, r, pool)
	runtimePoolReconcile(t, r, pool)
	if err := r.Delete(context.Background(), &oldPod); err != nil {
		t.Fatalf("delete old Pod: %v", err)
	}
	runtimePoolReconcile(t, r, pool)
	deployment = runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] == oldRevision {
		t.Fatal("cluster DNS option change did not produce a new Pod template revision")
	}
	assertRuntimePoolUsesClusterDNS(t, deployment.Spec.Template.Spec)
}

func TestExternalRuntimePoolClusterDNSOptionPublishesClusterResolvedWorkload(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.r.ClusterDNS = true
	runtime := f.publish(t).Spec.Workload.Runtime
	assertRuntimePoolUsesClusterDNS(t, runtime.Template.Spec)
	cfg, err := f.r.runtimePoolConfig(runtimePoolTestGetPoolPointer(t, f.r, f.pool))
	if err != nil {
		t.Fatal(err)
	}
	dns := runtimePoolClusterDNSEgressPolicy(cfg).Spec.Egress[0]
	if runtime.NetworkPolicy == nil || len(runtime.NetworkPolicy.Egress) != 3 || !slices.ContainsFunc(runtime.NetworkPolicy.Egress, func(rule networkingv1.NetworkPolicyEgressRule) bool {
		return reflect.DeepEqual(rule, dns)
	}) {
		t.Fatalf("Pod-backed workload network = %#v, want controller, provider proxy and cluster DNS egress", runtime.NetworkPolicy)
	}
}

func TestExternalRuntimePoolRetiresIsolatedWorkloadWhenClusterDNSIsEnabled(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.serve(t)
	f.r.ClusterDNS = true
	runtimePoolReconcile(t, f.r, f.pool)
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Annotations["orka.ai/external-runtime-retirement-requested"] != "true" {
		t.Fatalf("pool annotations = %#v, want retirement requested", pool.Annotations)
	}
	if pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDraining || !strings.Contains(pool.Status.Message, "name resolution settings changed") {
		t.Fatalf("status = %s %q, want Draining for changed name resolution", pool.Status.Lifecycle, pool.Status.Message)
	}
}

func TestRuntimePoolClusterDNSOptionRemovalRollsThroughDrainAndPrunesPolicy(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	r.ClusterDNS = true
	oldDeployment, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-removal-pod", "dns-removal-uid", "10.0.0.86", "dns-removal-boot")
	oldRevision := oldDeployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation]
	assertRuntimePoolUsesClusterDNS(t, oldDeployment.Spec.Template.Spec)
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	legacy := runtimePoolClusterDNSEgressPolicy(cfg)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&legacy), &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("cluster DNS egress policy with the option on: %v", err)
	}

	r.ClusterDNS = false
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-removal-boot", false)
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] != oldRevision {
		t.Fatal("live template changed before the authenticated drain")
	}
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want 1", supervisor.drainCalls)
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&legacy), &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("cluster DNS egress policy was removed while the draining Pod used it: %v", err)
	}

	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-removal-boot", true)
	runtimePoolReconcile(t, r, pool)
	runtimePoolReconcile(t, r, pool)
	if err := r.Delete(context.Background(), &oldPod); err != nil {
		t.Fatalf("delete old Pod: %v", err)
	}
	runtimePoolReconcile(t, r, pool)
	deployment = runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] == oldRevision {
		t.Fatal("cluster DNS option removal did not produce a new Pod template revision")
	}
	assertRuntimePoolDNSIsolated(t, deployment.Spec.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))
	runtimePoolReconcile(t, r, pool)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&legacy), &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("cluster DNS egress policy lookup after the roll = %v, want NotFound", err)
	}
}

func TestExternalRuntimePoolRetiresClusterResolvedWorkloadWhenClusterDNSIsDisabled(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.r.ClusterDNS = true
	workspace, _ := f.serve(t)
	assertRuntimePoolUsesClusterDNS(t, workspace.Spec.Workload.Runtime.Template.Spec)
	f.r.ClusterDNS = false
	runtimePoolReconcile(t, f.r, f.pool)
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Annotations["orka.ai/external-runtime-retirement-requested"] != "true" {
		t.Fatalf("pool annotations = %#v, want retirement requested", pool.Annotations)
	}
	if pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDraining {
		t.Fatalf("status = %s %q, want Draining", pool.Status.Lifecycle, pool.Status.Message)
	}
}

func runtimePoolTestHoldClusterDNSPolicyInDeletion(t *testing.T, r *RuntimePoolReconciler, pool *corev1alpha1.RuntimePool, cfg runtimePoolConfig, create bool) *networkingv1.NetworkPolicy {
	t.Helper()
	legacy := runtimePoolClusterDNSEgressPolicy(cfg)
	policy := &networkingv1.NetworkPolicy{}
	if create {
		policy = &legacy
		policy.Labels = cloneStringMap(cfg.labels)
		if err := r.setRuntimePoolControllerReference(pool, policy); err != nil {
			t.Fatal(err)
		}
		policy.Finalizers = []string{"example.com/hold"}
		if err := r.Create(context.Background(), policy); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := r.Get(context.Background(), client.ObjectKeyFromObject(&legacy), policy); err != nil {
			t.Fatal(err)
		}
		policy.Finalizers = []string{"example.com/hold"}
		if err := r.Update(context.Background(), policy); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Delete(context.Background(), policy); err != nil {
		t.Fatal(err)
	}
	return policy
}

func runtimePoolTestReleaseClusterDNSPolicy(t *testing.T, r *RuntimePoolReconciler, key client.ObjectKey) {
	t.Helper()
	policy := &networkingv1.NetworkPolicy{}
	if err := r.Get(context.Background(), key, policy); err != nil {
		t.Fatal(err)
	}
	policy.Finalizers = nil
	if err := r.Update(context.Background(), policy); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimePoolDoesNotStartReplacementWhileClusterDNSPolicyRemains(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	r.ClusterDNS = true
	oldDeployment, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-held-pod", "dns-held-uid", "10.0.0.87", "dns-held-boot")
	oldRevision := oldDeployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation]
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}

	r.ClusterDNS = false
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-held-boot", false)
	runtimePoolReconcile(t, r, pool)
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-held-boot", true)
	runtimePoolReconcile(t, r, pool)
	runtimePoolReconcile(t, r, pool)
	policy := runtimePoolTestHoldClusterDNSPolicyInDeletion(t, r, pool, cfg, false)
	if err := r.Delete(context.Background(), &oldPod); err != nil {
		t.Fatalf("delete old Pod: %v", err)
	}
	for range 3 {
		runtimePoolReconcile(t, r, pool)
	}
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] != oldRevision {
		t.Fatal("replacement template was applied while the DNS egress policy still existed")
	}
	if status := runtimePoolTestGetPool(t, r, pool).Status; status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed || status.Message != runtimePoolClusterDNSRemovalMessage {
		t.Fatalf("status = %s %q, want closed admission while the DNS egress policy is removed", status.AdmissionState, status.Message)
	}

	runtimePoolTestReleaseClusterDNSPolicy(t, r, client.ObjectKeyFromObject(policy))
	runtimePoolReconcile(t, r, pool)
	deployment = runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] == oldRevision {
		t.Fatal("replacement template was not applied after the DNS egress policy was removed")
	}
	assertRuntimePoolDNSIsolated(t, deployment.Spec.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))
}

func TestRuntimePoolDoesNotCreateRuntimeWhileClusterDNSPolicyRemains(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	policy := runtimePoolTestHoldClusterDNSPolicyInDeletion(t, r, pool, cfg, true)
	for range 3 {
		runtimePoolReconcile(t, r, pool)
	}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: cfg.namespace, Name: cfg.baseName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("runtime Deployment lookup while the DNS egress policy remains = %v, want NotFound", err)
	}
	runtimePoolTestReleaseClusterDNSPolicy(t, r, client.ObjectKeyFromObject(policy))
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, cfg.baseName)
	assertRuntimePoolDNSIsolated(t, deployment.Spec.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))
}

func TestExternalRuntimePoolDoesNotPublishWhileClusterDNSPolicyRemains(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	cfg, err := f.r.runtimePoolConfig(runtimePoolTestGetPoolPointer(t, f.r, f.pool))
	if err != nil {
		t.Fatal(err)
	}
	policy := runtimePoolTestHoldClusterDNSPolicyInDeletion(t, f.r, f.pool, cfg, true)
	for range 6 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if f.currentWorkspace(t).Spec.Workload != nil {
		t.Fatal("workload published while the DNS egress policy still existed")
	}
	if status := runtimePoolTestGetPool(t, f.r, f.pool).Status; !strings.Contains(status.Message, runtimePoolClusterDNSRemovalMessage) {
		t.Fatalf("status message = %q, want the DNS egress removal wait", status.Message)
	}
	runtimePoolTestReleaseClusterDNSPolicy(t, f.r, client.ObjectKeyFromObject(policy))
	assertRuntimePoolDNSIsolated(t, f.publish(t).Spec.Workload.Runtime.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))
}

func TestRuntimePoolEndpointServiceEventsEnqueueEveryPool(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	other := pool.DeepCopy()
	other.Name, other.UID, other.ResourceVersion = "other-pool", "other-pool-uid", ""
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool, other)
	want := []reconcile.Request{
		{NamespacedName: client.ObjectKeyFromObject(pool)},
		{NamespacedName: client.ObjectKeyFromObject(other)},
	}
	for _, key := range []types.NamespacedName{runtimePoolTestControllerServiceKey, runtimePoolTestProxyServiceKey} {
		got := r.runtimePoolRequestsForService(context.Background(), runtimePoolTestAddressService(key, "10.96.1.1"))
		slices.SortFunc(got, func(a, b reconcile.Request) int { return strings.Compare(a.Name, b.Name) })
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("requests for %s = %v, want %v", key, got, want)
		}
	}
	unrelated := runtimePoolTestAddressService(types.NamespacedName{Namespace: "orka-system", Name: "unrelated"}, "10.96.1.2")
	if got := r.runtimePoolRequestsForService(context.Background(), unrelated); len(got) != 0 {
		t.Fatalf("requests for an unrelated Service = %v, want none", got)
	}
	r.ClusterDNS = true
	if got := r.runtimePoolRequestsForService(context.Background(), runtimePoolTestAddressService(runtimePoolTestControllerServiceKey, "10.96.1.1")); len(got) != 0 {
		t.Fatalf("requests with cluster DNS = %v, want none", got)
	}
}

func runtimePoolTestReconcileServiceEvent(t *testing.T, r *RuntimePoolReconciler, service *corev1.Service, pool *corev1alpha1.RuntimePool) {
	t.Helper()
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(pool)}
	if !slices.Contains(r.runtimePoolRequestsForService(context.Background(), service), request) {
		t.Fatalf("Service %s event did not enqueue RuntimePool %s", client.ObjectKeyFromObject(service), request)
	}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func TestRuntimePoolEndpointServiceClusterIPChangeRollsThePool(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	oldDeployment, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-event-pod", "dns-event-uid", "10.0.0.88", "dns-event-boot")
	oldRevision := oldDeployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation]
	changed := runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, "10.96.0.22")
	runtimePoolTestReplaceService(t, r, changed)
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-event-boot", false)
	runtimePoolTestReconcileServiceEvent(t, r, changed, pool)
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls after the Service event = %d, want 1", supervisor.drainCalls)
	}
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-event-boot", true)
	runtimePoolTestReconcileServiceEvent(t, r, changed, pool)
	runtimePoolTestReconcileServiceEvent(t, r, changed, pool)
	if err := r.Delete(context.Background(), &oldPod); err != nil {
		t.Fatalf("delete old Pod: %v", err)
	}
	runtimePoolTestReconcileServiceEvent(t, r, changed, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] == oldRevision {
		t.Fatal("Service event did not roll the pool to a new template")
	}
	assertRuntimePoolDNSIsolated(t, deployment.Spec.Template.Spec, runtimePoolTestWantAliases("10.96.0.22"))
}

func TestExternalRuntimePoolEndpointServiceClusterIPChangeRetiresTheWorkload(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.serve(t)
	changed := runtimePoolTestAddressService(runtimePoolTestControllerServiceKey, "10.96.0.12")
	runtimePoolTestReplaceService(t, f.r, changed)
	runtimePoolTestReconcileServiceEvent(t, f.r, changed, f.pool)
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Annotations["orka.ai/external-runtime-retirement-requested"] != "true" || pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDraining {
		t.Fatalf("pool after the Service event = %#v %s %q, want retirement requested", pool.Annotations, pool.Status.Lifecycle, pool.Status.Message)
	}
}

func TestRuntimePoolScaleToZeroDrainsWhenServiceAddressIsUnavailable(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	deployment, pod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-stop-pod", "dns-stop-uid", "10.0.0.89", "dns-stop-boot")
	revision := deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation]
	runtimePoolTestDeleteService(t, r, runtimePoolTestProxyServiceKey)
	current := runtimePoolTestGetPool(t, r, pool)
	current.Spec.DesiredReplicas = 0
	if err := r.Update(context.Background(), &current); err != nil {
		t.Fatalf("set desired replicas to zero: %v", err)
	}
	supervisor.probe = runtimePoolValidProbe(pool, &pod, "dns-stop-boot", false)
	runtimePoolReconcile(t, r, pool)
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want 1", supervisor.drainCalls)
	}
	if status := runtimePoolTestGetPool(t, r, pool).Status; status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDraining {
		t.Fatalf("status = %s %q, want Draining", status.Lifecycle, status.Message)
	}
	deployment = runtimePoolTestDeployment(t, r, pool.Namespace, deployment.Name)
	if deployment.Spec.Template.Annotations[runtimePoolTemplateRevisionAnnotation] != revision {
		t.Fatal("stopping without Service addresses changed the runtime template")
	}
}

func TestRuntimePoolEndpointURLRefusesTrailingDot(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"http://orka.orka-system.svc.cluster.local.:8080", "http://provider-auth-proxy.orka-system.svc.:8080"} {
		if err := ValidateRuntimePoolEndpointURL(raw); err == nil {
			t.Fatalf("ValidateRuntimePoolEndpointURL(%q) accepted a trailing dot", raw)
		}
	}
	for _, raw := range []string{"", "http://orka.orka-system.svc:8080", "http://orka.orka-system.svc.cluster.local:8080", "http://10.96.0.10:8080"} {
		if err := ValidateRuntimePoolEndpointURL(raw); err != nil {
			t.Fatalf("ValidateRuntimePoolEndpointURL(%q) = %v", raw, err)
		}
	}
}

func runtimePoolTestClusterDNSPolicyExists(t *testing.T, r *RuntimePoolReconciler, pool *corev1alpha1.RuntimePool) bool {
	t.Helper()
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	policy := runtimePoolClusterDNSEgressPolicy(cfg)
	err = r.Get(context.Background(), client.ObjectKeyFromObject(&policy), &networkingv1.NetworkPolicy{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestRuntimePoolDisablingClusterDNSWithoutServiceAddressStopsTheClusterDNSRuntime(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	r.ClusterDNS = true
	oldDeployment, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-gone-pod", "dns-gone-uid", "10.0.0.90", "dns-gone-boot")
	runtimePoolTestDeleteService(t, r, runtimePoolTestProxyServiceKey)

	r.ClusterDNS = false
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-gone-boot", false)
	runtimePoolReconcile(t, r, pool)
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want 1", supervisor.drainCalls)
	}
	if !runtimePoolTestClusterDNSPolicyExists(t, r, pool) {
		t.Fatal("cluster DNS egress policy was removed while the cluster DNS Pod drained")
	}
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-gone-boot", true)
	runtimePoolReconcile(t, r, pool)
	runtimePoolReconcile(t, r, pool)
	if err := r.Delete(context.Background(), &oldPod); err != nil {
		t.Fatalf("delete old Pod: %v", err)
	}
	runtimePoolReconcile(t, r, pool)
	deployment := runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	if deployment.Spec.Template.Spec.DNSPolicy != corev1.DNSNone || ptr.Deref(deployment.Spec.Replicas, -1) != 0 {
		t.Fatalf("Deployment = %q with %d replicas, want the isolated template staged at zero", deployment.Spec.Template.Spec.DNSPolicy, ptr.Deref(deployment.Spec.Replicas, -1))
	}
	if runtimePoolTestClusterDNSPolicyExists(t, r, pool) {
		t.Fatal("cluster DNS egress policy remained after the cluster DNS runtime stopped")
	}
	if status := runtimePoolTestGetPool(t, r, pool).Status; status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDegraded ||
		!strings.Contains(status.Message, "runtime Service addresses are unavailable") {
		t.Fatalf("status = %s %q, want Degraded until the Service returns", status.Lifecycle, status.Message)
	}

	runtimePoolTestReplaceService(t, r, runtimePoolTestAddressService(runtimePoolTestProxyServiceKey, runtimePoolTestProxyServiceIP))
	runtimePoolReconcile(t, r, pool)
	deployment = runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name)
	assertRuntimePoolDNSIsolated(t, deployment.Spec.Template.Spec, runtimePoolTestWantAliases(runtimePoolTestProxyServiceIP))
	if got := ptr.Deref(deployment.Spec.Replicas, -1); got != 1 {
		t.Fatalf("replicas after the Service returned = %d, want 1", got)
	}
}

func TestRuntimePoolEnablingClusterDNSWaitsForOldPodsBeforeGrantingDNSEgress(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	oldDeployment, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-grant-pod", "dns-grant-uid", "10.0.0.91", "dns-grant-boot")

	r.ClusterDNS = true
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-grant-boot", false)
	runtimePoolReconcile(t, r, pool)
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-grant-boot", true)
	runtimePoolReconcile(t, r, pool)
	runtimePoolReconcile(t, r, pool)
	if runtimePoolTestClusterDNSPolicyExists(t, r, pool) {
		t.Fatal("cluster DNS egress policy was created while the isolated Pod still ran")
	}
	if err := r.Delete(context.Background(), &oldPod); err != nil {
		t.Fatalf("delete old Pod: %v", err)
	}
	runtimePoolReconcile(t, r, pool)
	if !runtimePoolTestClusterDNSPolicyExists(t, r, pool) {
		t.Fatal("cluster DNS egress policy was not created before the replacement template")
	}
	assertRuntimePoolUsesClusterDNS(t, runtimePoolTestDeployment(t, r, pool.Namespace, oldDeployment.Name).Spec.Template.Spec)
}

func TestExternalRuntimePoolDisablingClusterDNSWithoutServiceAddressRetiresTheWorkload(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	f.r.ClusterDNS = true
	workspace, pod := f.serve(t)
	if !runtimePoolTestClusterDNSPolicyExists(t, f.r, f.pool) {
		t.Fatal("fixture did not create the cluster DNS egress policy")
	}
	runtimePoolTestDeleteService(t, f.r, runtimePoolTestControllerServiceKey)
	f.r.ClusterDNS = false
	runtimePoolReconcile(t, f.r, f.pool)
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Annotations["orka.ai/external-runtime-retirement-requested"] != "true" || pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleDraining {
		t.Fatalf("pool = %#v %s %q, want the cluster DNS workload retired", pool.Annotations, pool.Status.Lifecycle, pool.Status.Message)
	}

	oldSequence := workspace.Spec.Workload.Sequence
	f.retireExternalPoolInstance(t, &pod)
	workspace = f.currentWorkspace(t)
	workspace.Status.Allocation.State = workspacev1alpha1.AllocationStopped
	workspace.Status.Allocation.Startup = nil
	workspace.Status.ObservedGeneration = workspace.Generation
	if err := f.r.Status().Update(context.Background(), workspace); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Delete(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if runtimePoolTestClusterDNSPolicyExists(t, f.r, f.pool) {
		t.Fatal("cluster DNS egress policy remained after the cluster DNS workload stopped")
	}
	if workspace = f.currentWorkspace(t); workspace.Spec.Workload.Sequence != oldSequence {
		t.Fatalf("workload sequence = %d, want no replacement without Service addresses", workspace.Spec.Workload.Sequence)
	}
	if status := runtimePoolTestGetPool(t, f.r, f.pool).Status; !strings.Contains(status.Message, "runtime Service addresses are unavailable") {
		t.Fatalf("status = %s %q, want the Service address failure", status.Lifecycle, status.Message)
	}
}

func TestRuntimePoolClusterDNSPolicyIsRestoredDuringAnUnrelatedRollout(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	r.ClusterDNS = true
	_, oldPod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-heal-pod", "dns-heal-uid", "10.0.0.92", "dns-heal-boot")
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	policy := runtimePoolClusterDNSEgressPolicy(cfg)
	if err := r.Delete(context.Background(), &policy); err != nil {
		t.Fatal(err)
	}
	current := runtimePoolTestGetPool(t, r, pool)
	current.Spec.Runtime.Profile.Model = runtimePoolTestNextModel
	current.Spec.Runtime.Profile.ProxyCredentialScope = "model:" + runtimePoolTestNextModel
	current.Generation++
	runtimePoolTestRefreshProfileDigest(t, &current)
	if err := r.Update(context.Background(), &current); err != nil {
		t.Fatalf("update RuntimePool profile: %v", err)
	}
	supervisor.probe = runtimePoolValidProbe(pool, &oldPod, "dns-heal-boot", false)
	runtimePoolReconcile(t, r, pool)
	if supervisor.drainCalls != 1 {
		t.Fatalf("drain calls = %d, want the profile rollout to be draining", supervisor.drainCalls)
	}
	if !runtimePoolTestClusterDNSPolicyExists(t, r, pool) {
		t.Fatal("cluster DNS egress policy was not restored while the cluster DNS Pod drained")
	}
}

func TestRuntimePoolEnablingClusterDNSDoesNotGrantEgressToAnIsolatedDeployment(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	supervisor := &fakeRuntimePoolSupervisorClient{}
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), supervisor, pool)
	deployment, pod := runtimePoolTestStartServing(t, r, pool, supervisor, "dns-noview-pod", "dns-noview-uid", "10.0.0.93", "dns-noview-boot")
	evicted := &corev1.Pod{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&pod), evicted); err != nil {
		t.Fatal(err)
	}
	evicted.Status.Phase = corev1.PodFailed
	if err := r.Status().Update(context.Background(), evicted); err != nil {
		t.Fatalf("mark Pod failed: %v", err)
	}
	r.ClusterDNS = true
	runtimePoolReconcile(t, r, pool)
	if runtimePoolTestClusterDNSPolicyExists(t, r, pool) {
		t.Fatal("cluster DNS egress policy was granted while the Deployment still used the isolated template")
	}
	if got := runtimePoolTestDeployment(t, r, pool.Namespace, deployment.Name).Spec.Template.Spec.DNSPolicy; got != corev1.DNSNone {
		t.Fatalf("Deployment DNS policy = %q, want the isolated template until the rollout stops it", got)
	}
}

func TestRuntimePoolEnablingClusterDNSDoesNotGrantEgressWhileAnIsolatedPodLives(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	r.ClusterDNS = true
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	isolated := runtimePoolPendingPod(pool, cfg.namespace, "dns-live-isolated-pod", "dns-live-isolated-uid")
	isolated.Spec.DNSPolicy = corev1.DNSNone
	runtimePoolTestCreatePod(t, r, &isolated)
	runtimePoolReconcile(t, r, pool)
	if runtimePoolTestClusterDNSPolicyExists(t, r, pool) {
		t.Fatal("cluster DNS egress policy was granted while a DNS-isolated Pod lived")
	}
}

func TestExternalRuntimePoolEnablingClusterDNSWaitsForTheIsolatedWorkloadToStop(t *testing.T) {
	t.Parallel()
	f := newExternalRuntimePoolFixture(t)
	workspace, pod := f.serve(t)
	f.r.ClusterDNS = true
	runtimePoolReconcile(t, f.r, f.pool)
	if runtimePoolTestGetPool(t, f.r, f.pool).Annotations["orka.ai/external-runtime-retirement-requested"] != "true" {
		t.Fatal("isolated workload was not retired after cluster DNS was enabled")
	}
	oldSequence := workspace.Spec.Workload.Sequence
	f.retireExternalPoolInstance(t, &pod)
	workspace = f.currentWorkspace(t)
	workspace.Spec.Retirement = nil
	if err := f.r.Update(context.Background(), workspace); err != nil {
		t.Fatal(err)
	}
	workspace = f.currentWorkspace(t)
	workspace.Status.Allocation.State = workspacev1alpha1.AllocationStopped
	workspace.Status.Allocation.Startup = nil
	workspace.Status.ObservedGeneration = workspace.Generation
	if err := f.r.Status().Update(context.Background(), workspace); err != nil {
		t.Fatal(err)
	}
	stopped := runtimePoolTestGetPool(t, f.r, f.pool)
	delete(stopped.Annotations, "orka.ai/external-runtime-retirement-requested")
	if err := f.r.Update(context.Background(), &stopped); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if runtimePoolTestClusterDNSPolicyExists(t, f.r, f.pool) {
		t.Fatal("cluster DNS egress policy was granted while the isolated Pod still existed")
	}
	if err := f.r.Delete(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		runtimePoolReconcile(t, f.r, f.pool)
		if workspace = f.currentWorkspace(t); workspace.Spec.Workload.Sequence > oldSequence {
			break
		}
	}
	if workspace.Spec.Workload.Sequence != oldSequence+1 {
		t.Fatalf("workload sequence = %d, want a republished successor of %d", workspace.Spec.Workload.Sequence, oldSequence)
	}
	assertRuntimePoolUsesClusterDNS(t, workspace.Spec.Workload.Runtime.Template.Spec)
	if !runtimePoolTestClusterDNSPolicyExists(t, f.r, f.pool) {
		t.Fatal("cluster DNS egress policy was not granted for the cluster DNS workload")
	}
}

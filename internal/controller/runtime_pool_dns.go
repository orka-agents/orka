package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	runtimePoolUnservedNameserver   = "127.0.0.1"
	runtimePoolClusterDNSPolicyName = "dns-egress"
)

type runtimePoolServiceAddressError struct{ err error }

func (e *runtimePoolServiceAddressError) Error() string { return e.err.Error() }

func (e *runtimePoolServiceAddressError) Unwrap() error { return e.err }

func runtimePoolServiceAddressErrorf(format string, args ...any) error {
	return &runtimePoolServiceAddressError{err: fmt.Errorf(format, args...)}
}

func runtimePoolServiceAddressUnavailable(err error) bool {
	var target *runtimePoolServiceAddressError
	return errors.As(err, &target)
}

func runtimePoolDNSConfig() *corev1.PodDNSConfig {
	return &corev1.PodDNSConfig{Nameservers: []string{runtimePoolUnservedNameserver}}
}

func applyRuntimePoolDNSIsolation(spec *corev1.PodSpec, aliases []corev1.HostAlias) {
	spec.DNSPolicy = corev1.DNSNone
	spec.DNSConfig = runtimePoolDNSConfig()
	spec.HostAliases = nil
	for _, alias := range aliases {
		spec.HostAliases = append(spec.HostAliases, *alias.DeepCopy())
	}
}

func runtimePoolDNSIsolated(spec corev1.PodSpec, aliases []corev1.HostAlias) bool {
	return spec.DNSPolicy == corev1.DNSNone &&
		apiequality.Semantic.DeepEqual(spec.DNSConfig, runtimePoolDNSConfig()) &&
		apiequality.Semantic.DeepEqual(spec.HostAliases, aliases)
}

func runtimePoolUsesClusterDNS(spec corev1.PodSpec) bool {
	return spec.DNSPolicy != corev1.DNSNone && spec.DNSConfig == nil && len(spec.HostAliases) == 0
}

func runtimePoolServiceForHost(host string) (types.NamespacedName, bool) {
	if len(validation.IsDNS1123Subdomain(host)) != 0 {
		return types.NamespacedName{}, false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 3 || labels[2] != "svc" ||
		len(validation.IsDNS1123Label(labels[0])) != 0 || len(validation.IsDNS1123Label(labels[1])) != 0 {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: labels[1], Name: labels[0]}, true
}

func (r *RuntimePoolReconciler) runtimePoolHostAliases(ctx context.Context, cfg runtimePoolConfig) ([]corev1.HostAlias, error) {
	hostnames := map[string][]string{}
	for _, endpoint := range []struct{ name, raw string }{
		{name: "provider proxy", raw: cfg.providerProxy.baseURL},
		{name: "controller API", raw: r.ControllerAPIURL},
	} {
		parsed, err := url.Parse(strings.TrimSpace(endpoint.raw))
		if err != nil || parsed.Hostname() == "" {
			return nil, runtimePoolServiceAddressErrorf("%s URL has no host", endpoint.name)
		}
		host := strings.ToLower(parsed.Hostname())
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		key, ok := runtimePoolServiceForHost(host)
		if !ok {
			return nil, runtimePoolServiceAddressErrorf("%s host %q must be a <service>.<namespace>.svc Service name or an IP address because runtime Pods have no DNS resolver", endpoint.name, host)
		}
		addresses, err := r.runtimePoolServiceClusterIPs(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("%s Service %s: %w", endpoint.name, key, err)
		}
		for _, address := range addresses {
			if !slices.Contains(hostnames[address], host) {
				hostnames[address] = append(hostnames[address], host)
			}
		}
	}
	var aliases []corev1.HostAlias
	for address, names := range hostnames {
		slices.Sort(names)
		aliases = append(aliases, corev1.HostAlias{IP: address, Hostnames: names})
	}
	slices.SortFunc(aliases, func(a, b corev1.HostAlias) int { return strings.Compare(a.IP, b.IP) })
	return aliases, nil
}

func (r *RuntimePoolReconciler) runtimePoolServiceClusterIPs(ctx context.Context, key types.NamespacedName) ([]string, error) {
	service := &corev1.Service{}
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, key, service); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return nil, &runtimePoolServiceAddressError{err: err}
		}
		return nil, err
	}
	if !service.DeletionTimestamp.IsZero() {
		return nil, runtimePoolServiceAddressErrorf("the Service is being deleted")
	}
	if service.Spec.Type == corev1.ServiceTypeExternalName {
		return nil, runtimePoolServiceAddressErrorf("ExternalName Services are not supported")
	}
	raw := service.Spec.ClusterIPs
	if len(raw) == 0 && service.Spec.ClusterIP != "" {
		raw = []string{service.Spec.ClusterIP}
	}
	if len(raw) == 0 {
		return nil, runtimePoolServiceAddressErrorf("the Service has no ClusterIP")
	}
	addresses := make([]string, 0, len(raw))
	for _, value := range raw {
		if value == corev1.ClusterIPNone {
			return nil, runtimePoolServiceAddressErrorf("headless Services are not supported")
		}
		address, err := netip.ParseAddr(value)
		if err != nil || address.Zone() != "" || address.IsUnspecified() {
			return nil, runtimePoolServiceAddressErrorf("the Service ClusterIP %q is invalid", value)
		}
		addresses = append(addresses, address.Unmap().String())
	}
	return addresses, nil
}

func runtimePoolClusterDNSEgressPolicy(cfg runtimePoolConfig) networkingv1.NetworkPolicy {
	return networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: runtimePoolChildName(cfg.baseName, runtimePoolClusterDNSPolicyName), Namespace: cfg.namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{runtimePoolKeyLabel: cfg.labels[runtimePoolKeyLabel]}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: metav1.NamespaceSystem}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
				}},
				Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: new(corev1.ProtocolUDP), Port: new(intstr.FromInt32(53))},
					{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(53))},
				},
			}},
		},
	}
}

const (
	runtimePoolClusterDNSRemovalMessage = "waiting for the earlier DNS egress policy to be removed before starting runtime Pods"
	runtimePoolClusterDNSGrantMessage   = "waiting for DNS-isolated runtime Pods to stop before granting DNS egress"
)

func (r *RuntimePoolReconciler) clearRuntimePoolClusterDNSEgressPolicy(ctx context.Context, pool *corev1alpha1.RuntimePool, cfg runtimePoolConfig, removable bool) (bool, error) {
	legacy := runtimePoolClusterDNSEgressPolicy(cfg)
	policy := &networkingv1.NetworkPolicy{}
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, client.ObjectKeyFromObject(&legacy), policy); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	if !externalCorePolicyOwned(pool, cfg, policy) {
		return true, nil
	}
	if !removable || !policy.DeletionTimestamp.IsZero() {
		return false, nil
	}
	pending, err := r.deleteExternalCorePolicy(ctx, policy)
	if err != nil {
		return false, err
	}
	return !pending, nil
}

func (r *RuntimePoolReconciler) finishRuntimePoolDNSWait(ctx context.Context, pool *corev1alpha1.RuntimePool, pods []corev1.Pod, message string) (ctrl.Result, error) {
	status := r.baseRuntimePoolStatus(pool, countRuntimePoolPods(pods))
	status.ActiveInstance = nil
	status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
	status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
	status.Message = message
	r.setRuntimePoolCondition(pool, &status, corev1alpha1.RuntimePoolConditionAdmissionReady, metav1.ConditionFalse, corev1alpha1.RuntimePoolReasonAdmissionClosed, status.Message)
	return r.finishRuntimePoolStatus(ctx, pool, status, time.Second)
}

func (r *RuntimePoolReconciler) deployedRuntimePoolHostAliases(ctx context.Context, pool *corev1alpha1.RuntimePool, cfg runtimePoolConfig) ([]corev1.HostAlias, bool, error) {
	if pool.Spec.DesiredReplicas != 0 {
		return nil, false, nil
	}
	deployment := &appsv1.Deployment{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: cfg.namespace, Name: cfg.baseName}, deployment); err != nil {
		return nil, false, client.IgnoreNotFound(err)
	}
	spec := deployment.Spec.Template.Spec
	if spec.DNSPolicy != corev1.DNSNone || !apiequality.Semantic.DeepEqual(spec.DNSConfig, runtimePoolDNSConfig()) {
		return nil, false, nil
	}
	aliases := make([]corev1.HostAlias, 0, len(spec.HostAliases))
	for _, alias := range spec.HostAliases {
		aliases = append(aliases, *alias.DeepCopy())
	}
	return aliases, true, nil
}

func (r *RuntimePoolReconciler) runtimePoolDeploymentUsesClusterDNS(ctx context.Context, cfg runtimePoolConfig) (bool, error) {
	deployment := &appsv1.Deployment{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: cfg.namespace, Name: cfg.baseName}, deployment); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return runtimePoolUsesClusterDNS(deployment.Spec.Template.Spec), nil
}

func (r *RuntimePoolReconciler) ensureRuntimePoolClusterDNSEgressPolicy(ctx context.Context, pool *corev1alpha1.RuntimePool, cfg runtimePoolConfig) error {
	return r.applyRuntimePoolNetworkPolicy(ctx, pool, cfg, runtimePoolClusterDNSEgressPolicy(cfg))
}

func ValidateRuntimePoolEndpointURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if strings.HasSuffix(parsed.Hostname(), ".") {
		return fmt.Errorf("host %q ends with a dot; runtime Pod host aliases need the name without it", parsed.Hostname())
	}
	return nil
}

func RuntimePoolEndpointServices(controllerURL, providerProxyBaseURL string) []types.NamespacedName {
	var keys []types.NamespacedName
	for _, raw := range []string{controllerURL, providerProxyBaseURL} {
		parsed, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		key, ok := runtimePoolServiceForHost(strings.ToLower(parsed.Hostname()))
		if ok && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

func (r *RuntimePoolReconciler) runtimePoolRequestsForService(ctx context.Context, object client.Object) []reconcile.Request {
	requests := runtimePoolRequestForChild(ctx, object)
	if r.ClusterDNS || !slices.Contains(RuntimePoolEndpointServices(r.ControllerAPIURL, r.ProviderProxy.BaseURL), client.ObjectKeyFromObject(object)) {
		return requests
	}
	pools := &corev1alpha1.RuntimePoolList{}
	if err := r.List(ctx, pools); err != nil {
		log.FromContext(ctx).Error(err, "list RuntimePools for a changed runtime endpoint Service", "service", client.ObjectKeyFromObject(object))
		return requests
	}
	for i := range pools.Items {
		request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pools.Items[i])}
		if !slices.Contains(requests, request) {
			requests = append(requests, request)
		}
	}
	return requests
}

func (r *RuntimePoolReconciler) runtimePoolHasLiveDNSIsolatedPods(ctx context.Context, cfg runtimePoolConfig) (bool, error) {
	list := &corev1.PodList{}
	if err := uncachedReader(r.APIReader, r.Client).List(ctx, list, client.InNamespace(cfg.namespace), client.MatchingLabels{runtimePoolKeyLabel: cfg.labels[runtimePoolKeyLabel]}); err != nil {
		return false, err
	}
	return runtimePoolHasDNSIsolatedPods(list.Items), nil
}

func runtimePoolHasDNSIsolatedPods(pods []corev1.Pod) bool {
	for i := range pods {
		if pods[i].Status.Phase == corev1.PodSucceeded || pods[i].Status.Phase == corev1.PodFailed {
			continue
		}
		if pods[i].Spec.DNSPolicy == corev1.DNSNone {
			return true
		}
	}
	return false
}

func runtimePoolPodsAtTemplateRevision(pods []corev1.Pod, template corev1.PodTemplateSpec) bool {
	revision := template.Annotations[runtimePoolTemplateRevisionAnnotation]
	for i := range pods {
		if pods[i].Status.Phase == corev1.PodSucceeded || pods[i].Status.Phase == corev1.PodFailed {
			continue
		}
		if pods[i].Annotations[runtimePoolTemplateRevisionAnnotation] != revision {
			return false
		}
	}
	return revision != ""
}

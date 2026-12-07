/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/orka-agents/orka/internal/ahphost"
	"github.com/orka-agents/orka/internal/k8scaps"
)

func ahpIsolationTestWorkspaces(t *testing.T, credentials *atomic.Int32) (*ahpTestEnv, *ahpWorkspaces) {
	t.Helper()
	env := newAHPTestEnv(t)
	env.backend.cfg.RepositoryCredential = func(context.Context, string, string, string) (string, error) {
		credentials.Add(1)
		return "not-a-real-token", nil
	}
	w := &ahpWorkspaces{
		b: env.backend, clientset: kubefake.NewClientset(), rest: &rest.Config{},
		namespace: "orka-ahp-workspaces", image: "example.com/git@sha256:" + ahpHash("x"),
		writeToken: func(context.Context, *corev1.Pod, string) error { return nil },
		readToken:  func(context.Context, *corev1.Pod) (string, error) { return "", nil },
	}
	env.backend.workspaces = w
	return env, w
}

func ahpRunningWorkspacePod(t *testing.T, env *ahpTestEnv, w *ahpWorkspaces, principal ahphost.Principal) *corev1.Pod {
	t.Helper()
	pod := w.podSpec(principal)
	pod.Annotations = map[string]string{ahpWorkspaceRestoredAnnotation: "true"}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
		Name: ahpWorkspaceContainer, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}}
	require.NoError(t, env.kube.Create(context.Background(), pod))
	return pod
}

func TestAHPWorkspaceIsolationPolicyMatch(t *testing.T) {
	t.Parallel()
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}
	for _, tc := range []struct {
		name string
		caps k8scaps.Capabilities
	}{
		{name: "user namespaces", caps: k8scaps.Capabilities{PodUserNamespaces: true}},
		{name: "strict supplemental groups", caps: k8scaps.Capabilities{SupplementalGroupsStrict: true}},
		{name: "both", caps: k8scaps.Capabilities{PodUserNamespaces: true, SupplementalGroupsStrict: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			legacy := &ahpWorkspaces{b: &ahpBackend{h: &Handlers{}}, namespace: "ns", image: "img"}
			current := &ahpWorkspaces{b: &ahpBackend{h: &Handlers{clusterCapabilities: tc.caps}}, namespace: "ns", image: "img"}
			require.True(t, current.meetsIsolationPolicy(current.podSpec(principal)))
			require.False(t, current.meetsIsolationPolicy(legacy.podSpec(principal)))
			require.True(t, legacy.meetsIsolationPolicy(legacy.podSpec(principal)))
		})
	}
	w := &ahpWorkspaces{b: &ahpBackend{h: &Handlers{clusterCapabilities: k8scaps.Capabilities{PodUserNamespaces: true}}}}
	pod := w.podSpec(principal)
	pod.Spec.HostUsers = new(true)
	require.False(t, w.meetsIsolationPolicy(pod), "an explicit host user namespace does not match")
}

func TestAHPWorkspaceRefusesAnOutOfPolicyPodHoldingWork(t *testing.T) {
	t.Parallel()
	var credentials atomic.Int32
	env, w := ahpIsolationTestWorkspaces(t, &credentials)
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}
	pod := ahpRunningWorkspacePod(t, env, w, principal)
	env.backend.h.clusterCapabilities = k8scaps.Capabilities{PodUserNamespaces: true, SupplementalGroupsStrict: true}
	w.inspectWork = func(context.Context, *corev1.Pod) (bool, error) { return true, nil }

	_, err := w.ensure(context.Background(), principal, time.Second)
	require.ErrorContains(t, err, "holds unsaved work")
	require.Zero(t, credentials.Load(), "no credential reaches an out-of-policy workspace")
	require.NoError(t, env.kube.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{}), "the workspace and its work stay")

	_, ok := w.running(context.Background(), principal)
	require.False(t, ok, "file and terminal operations do not use an out-of-policy workspace")
}

func TestAHPWorkspaceReplacesAnOutOfPolicyPodWithoutWork(t *testing.T) {
	t.Parallel()
	var credentials atomic.Int32
	env, w := ahpIsolationTestWorkspaces(t, &credentials)
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}
	pod := ahpRunningWorkspacePod(t, env, w, principal)
	env.backend.h.clusterCapabilities = k8scaps.Capabilities{PodUserNamespaces: true}
	w.inspectWork = func(context.Context, *corev1.Pod) (bool, error) { return false, nil }

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := w.ensure(ctx, principal, 1500*time.Millisecond)
	require.Error(t, err, "the replacement is still starting")
	require.Zero(t, credentials.Load())
	replacement := &corev1.Pod{}
	require.NoError(t, env.kube.Get(context.Background(), client.ObjectKeyFromObject(pod), replacement))
	require.True(t, w.meetsIsolationPolicy(replacement), "the out-of-policy Pod was replaced")
	require.NotNil(t, replacement.Spec.HostUsers)
	require.False(t, *replacement.Spec.HostUsers)
}

func TestAHPWorkspaceStillStopsSessionsInAnOutOfPolicyPod(t *testing.T) {
	t.Parallel()
	var credentials atomic.Int32
	env, w := ahpIsolationTestWorkspaces(t, &credentials)
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}
	ahpRunningWorkspacePod(t, env, w, principal)
	env.backend.h.clusterCapabilities = k8scaps.Capabilities{PodUserNamespaces: true}
	unreachable := &rest.Config{Host: "http://127.0.0.1:1"}
	clientset, err := kubernetes.NewForConfig(unreachable)
	require.NoError(t, err)
	w.clientset, w.rest = clientset, unreachable

	pod, err := w.runningForCleanup(context.Background(), principal)
	require.NoError(t, err)
	require.NotNil(t, pod, "cleanup still reaches processes in an out-of-policy workspace")
	require.Error(t, env.backend.stopSession(context.Background(), principal, ahpTerminalPIDFile(principal.UserKey, "ahp-terminal:/a")),
		"stopping a session execs into the out-of-policy workspace instead of skipping it")
}

func TestAHPWorkspaceFailsWhenTheAPIServerDropsIsolationSettings(t *testing.T) {
	t.Parallel()
	var credentials atomic.Int32
	env, w := ahpIsolationTestWorkspaces(t, &credentials)
	env.backend.h.clusterCapabilities = k8scaps.Capabilities{PodUserNamespaces: true}
	var creates atomic.Int32
	env.backend.h.client = interceptor.NewClient(env.kube.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				creates.Add(1)
				pod.Spec.HostUsers = nil
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}

	_, err := w.ensure(context.Background(), principal, 5*time.Second)
	require.ErrorContains(t, err, "did not keep the requested Pod isolation settings")
	require.Equal(t, int32(1), creates.Load(), "the workspace is not recreated in a loop")
	require.Zero(t, credentials.Load())
	err = env.kube.Get(context.Background(), client.ObjectKey{Namespace: w.namespace, Name: ahpWorkspacePodName(principal.UserKey)}, &corev1.Pod{})
	require.True(t, apierrors.IsNotFound(err), "the out-of-policy Pod is removed")
}

func TestAHPWorkspaceDoesNotReplaceAnOutOfPolicyPodDuringGitWork(t *testing.T) {
	t.Parallel()
	var credentials atomic.Int32
	env, w := ahpIsolationTestWorkspaces(t, &credentials)
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}
	pod := ahpRunningWorkspacePod(t, env, w, principal)
	env.backend.h.clusterCapabilities = k8scaps.Capabilities{PodUserNamespaces: true}
	var inspected atomic.Int32
	w.inspectWork = func(context.Context, *corev1.Pod) (bool, error) {
		inspected.Add(1)
		return false, nil
	}
	lock := make(chan struct{}, 1)
	lock <- struct{}{}
	w.mu.Lock()
	w.git = map[string]chan struct{}{principal.UserKey[:40] + "/project": lock}
	w.mu.Unlock()

	_, err := w.ensure(context.Background(), principal, time.Millisecond)
	require.ErrorContains(t, err, "starting")
	require.Zero(t, inspected.Load(), "git work in progress defers the replacement")
	require.Zero(t, credentials.Load())
	kept := &corev1.Pod{}
	require.NoError(t, env.kube.Get(context.Background(), client.ObjectKeyFromObject(pod), kept))
	require.Nil(t, kept.Spec.HostUsers, "the out-of-policy Pod is kept while git work runs")
}

func TestAHPWorkspaceReportsAnUncheckableOutOfPolicyPod(t *testing.T) {
	t.Parallel()
	var credentials atomic.Int32
	env, w := ahpIsolationTestWorkspaces(t, &credentials)
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}
	pod := ahpRunningWorkspacePod(t, env, w, principal)
	env.backend.h.clusterCapabilities = k8scaps.Capabilities{PodUserNamespaces: true}
	w.inspectWork = func(context.Context, *corev1.Pod) (bool, error) { return false, errors.New("exec unavailable") }

	_, err := w.ensure(context.Background(), principal, time.Second)
	require.ErrorContains(t, err, "could not be checked for unsaved work")
	require.ErrorContains(t, err, "exec unavailable")
	require.NotContains(t, err.Error(), "holds unsaved work")
	require.Zero(t, credentials.Load())
	require.NoError(t, env.kube.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{}), "the workspace is kept")
}

func TestAHPWorkspaceDisposalKeepsAWorkspaceWhoseWorkCheckFails(t *testing.T) {
	t.Parallel()
	var credentials atomic.Int32
	env, w := ahpIsolationTestWorkspaces(t, &credentials)
	principal := ahphost.Principal{UserKey: ahphost.UserKey("https://issuer.example", "alice")}
	pod := ahpRunningWorkspacePod(t, env, w, principal)
	w.inspectWork = func(context.Context, *corev1.Pod) (bool, error) { return false, errors.New("exec unavailable") }

	require.False(t, w.removeUnlessHoldsWork(context.Background(), principal))
	require.NoError(t, env.kube.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{}),
		"a workspace that could not be checked is kept")
}

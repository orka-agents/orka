package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateLiveKubeconfigEnv = "ORKA_TEAMMATE_E2E_KUBECONFIG"
	teammateLiveContextEnv    = "ORKA_TEAMMATE_E2E_CONTEXT"

	teammateLiveName       = "installation"
	teammateLiveReader     = "installation-reader"
	teammateLiveCharter    = "installation-charter"
	teammateLiveCharterKey = "charter.md"
	teammateLiveIssuer     = "https://login.example.org"
	teammateLiveSubject    = "4127"
)

type teammateLiveFixture struct {
	t              *testing.T
	kube           client.Client
	inbox          *sqlite.Store
	reconciler     *TeammateReconciler
	key            client.ObjectKey
	settled        bool
	recordsRemoved bool
}

func connectTeammateKindCluster(t *testing.T) client.Client {
	t.Helper()
	path, contextName := os.Getenv(teammateLiveKubeconfigEnv), os.Getenv(teammateLiveContextEnv)
	if path == "" && contextName == "" {
		t.Skipf("set %s and %s to run Teammates against an existing kind cluster", teammateLiveKubeconfigEnv, teammateLiveContextEnv)
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("%s must be an absolute path", teammateLiveKubeconfigEnv)
	}
	clusterName, named := strings.CutPrefix(contextName, "kind-")
	if !named || clusterName == "" {
		t.Fatalf("%s must name a kind context", teammateLiveContextEnv)
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path}, &clientcmd.ConfigOverrides{CurrentContext: contextName})
	raw, err := loader.RawConfig()
	if err != nil {
		t.Fatal("the supplied kubeconfig could not be loaded")
	}
	selected := raw.Contexts[contextName]
	if selected == nil || selected.Cluster != contextName {
		t.Fatal("the supplied kubeconfig does not hold that kind context")
	}
	cluster, user := raw.Clusters[selected.Cluster], raw.AuthInfos[selected.AuthInfo]
	if cluster == nil || user == nil {
		t.Fatal("the kind context has no cluster or user")
	}
	if cluster.ProxyURL != "" || user.Exec != nil || user.AuthProvider != nil || user.Impersonate != "" {
		t.Fatal("the kind context must connect directly with its own credentials")
	}
	endpoint, err := url.Parse(cluster.Server)
	if err != nil {
		t.Fatal("the kind context has an invalid server address")
	}
	if host := endpoint.Hostname(); host != "localhost" && !net.ParseIP(host).IsLoopback() {
		t.Fatal("the kind context must use a loopback server address")
	}
	config, err := loader.ClientConfig()
	if err != nil {
		t.Fatal("the kind context cannot be used by a client")
	}
	config.Timeout = 30 * time.Second
	kube, err := client.New(config, client.Options{Scheme: newGatewayBindingTestScheme(t)})
	require.NoError(t, err)

	nodes := &corev1.NodeList{}
	require.NoError(t, kube.List(t.Context(), nodes))
	require.NotZero(t, len(nodes.Items))
	for i := range nodes.Items {
		provider, isKind := strings.CutPrefix(nodes.Items[i].Spec.ProviderID, "kind://")
		segments := strings.Split(provider, "/")
		if !isKind || len(segments) != 3 || segments[1] != clusterName {
			t.Fatalf("node %s does not belong to kind cluster %s", nodes.Items[i].Name, clusterName)
		}
	}
	for _, kind := range []string{teammateKind, "Task", "Agent", "RepositoryMonitor", "RepositoryScan"} {
		_, err := kube.RESTMapper().RESTMapping(corev1alpha1.GroupVersion.WithKind(kind).GroupKind(), corev1alpha1.GroupVersion.Version)
		require.NoErrorf(t, err, "the cluster must already serve the %s CRD", kind)
	}
	return kube
}

func createTeammateLiveNamespace(t *testing.T, kube client.Client) string {
	t.Helper()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "orka-teammate-test-", Labels: map[string]string{"orka.ai/controller-mode": "harness-v2"}}}
	require.NoError(t, kube.Create(t.Context(), namespace))
	t.Cleanup(func() { removeTeammateLiveNamespace(t, kube, namespace) })
	requireNoTeammateLiveWatcher(t, kube, namespace.Name)

	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "no-pods", Namespace: namespace.Name},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")}},
	}
	require.NoError(t, kube.Create(t.Context(), quota))
	require.Eventually(t, func() bool {
		observed := &corev1.ResourceQuota{}
		if err := kube.Get(t.Context(), client.ObjectKeyFromObject(quota), observed); err != nil {
			return false
		}
		_, enforced := observed.Status.Hard[corev1.ResourcePods]
		return enforced
	}, 30*time.Second, 200*time.Millisecond, "the Pod quota was not enforced")
	return namespace.Name
}

func requireNoTeammateLiveWatcher(t *testing.T, kube client.Client, namespace string) {
	t.Helper()
	deployments := &appsv1.DeploymentList{}
	require.NoError(t, kube.List(t.Context(), deployments))
	for i := range deployments.Items {
		deployment := &deployments.Items[i]
		for j := range deployment.Spec.Template.Spec.Containers {
			watched, controller := "", false
			for _, argument := range deployment.Spec.Template.Spec.Containers[j].Args {
				if value, found := strings.CutPrefix(argument, "--watch-namespace="); found {
					watched, controller = value, true
				}
				controller = controller || strings.HasPrefix(argument, "--controller-mode=")
			}
			if controller && (watched == "" || watched == namespace) {
				t.Fatalf("Deployment %s/%s could reconcile the test namespace", deployment.Namespace, deployment.Name)
			}
		}
	}
}

func removeTeammateLiveNamespace(t *testing.T, kube client.Client, namespace *corev1.Namespace) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	uid := namespace.UID
	owned := func() (bool, error) {
		current := &corev1.Namespace{}
		if err := kube.Get(ctx, client.ObjectKey{Name: namespace.Name}, current); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return uid != "" && current.UID == uid, nil
	}
	mine, err := owned()
	if !assert.NoError(t, err) || !mine {
		return
	}
	if !assert.NoError(t, client.IgnoreNotFound(kube.Delete(ctx, namespace, client.Preconditions{UID: &uid}))) {
		return
	}
	assert.Eventually(t, func() bool {
		mine, err := owned()
		if err != nil {
			return false
		}
		if mine {
			releaseTeammateLiveFinalizers(ctx, kube, namespace.Name)
		}
		return !mine
	}, 90*time.Second, time.Second, "test namespace %s was not removed", namespace.Name)
}

func releaseTeammateLiveFinalizers(ctx context.Context, kube client.Client, namespace string) {
	teammates := &corev1alpha1.TeammateList{}
	if err := kube.List(ctx, teammates, client.InNamespace(namespace)); err != nil {
		return
	}
	for i := range teammates.Items {
		teammate := &teammates.Items[i]
		if teammate.DeletionTimestamp.IsZero() {
			continue
		}
		base := teammate.DeepCopy()
		if controllerutil.RemoveFinalizer(teammate, TeammateFinalizer) {
			_ = kube.Patch(ctx, teammate, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		}
	}
}

func openTeammateLiveInbox(t *testing.T) *sqlite.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "teammate.db")
	db, err := sqlite.NewDB(path)
	require.NoError(t, err)
	inbox := sqlite.NewStore(db, path)
	t.Cleanup(func() { assert.NoError(t, inbox.Close()) })
	fence, err := fakeTeammateEpochs{}.CurrentFence(t.Context())
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, inbox.SyncControllerEpochMirror(t.Context(), store.ControllerEpoch{
		Name: fence.Name, Epoch: fence.Epoch, HolderID: fence.HolderID, Version: 1,
		RequestDigest: store.CanonicalBytesDigest([]byte("teammate-kind-test")), AcquiredAt: now, UpdatedAt: now,
	}))
	return inbox
}

func newTeammateLiveFixture(t *testing.T) *teammateLiveFixture {
	t.Helper()
	kube := connectTeammateKindCluster(t)
	inbox := openTeammateLiveInbox(t)
	namespace := createTeammateLiveNamespace(t, kube)
	f := &teammateLiveFixture{t: t, kube: kube, inbox: inbox, key: client.ObjectKey{Namespace: namespace, Name: teammateLiveName}}

	const charter = "Report synthetic failures."
	dedicated := metav1.ObjectMeta{
		Name: teammateLiveReader, Namespace: namespace, Annotations: map[string]string{TeammateOnlyAnnotation: booleanTrueValue},
	}
	mountToken := false
	teammate := &corev1alpha1.Teammate{ObjectMeta: metav1.ObjectMeta{Name: teammateLiveName, Namespace: namespace}}
	teammate.Spec.Owner.Issuer = teammateLiveIssuer
	teammate.Spec.Owner.Subject = teammateLiveSubject
	teammate.Spec.AgentRef.Name = teammateLiveReader
	teammate.Spec.ServiceAccountName = teammateLiveReader
	teammate.Spec.Charter.ConfigMapRef.Name = teammateLiveCharter
	teammate.Spec.Charter.ConfigMapRef.Key = teammateLiveCharterKey
	teammate.Spec.Charter.Digest = store.CanonicalBytesDigest([]byte(charter))
	for _, object := range []client.Object{
		&corev1alpha1.Agent{
			ObjectMeta: *dedicated.DeepCopy(),
			Spec:       corev1alpha1.AgentSpec{Model: &corev1alpha1.ModelConfig{Name: "fixture-model"}, Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2)}},
		},
		&corev1.ServiceAccount{ObjectMeta: *dedicated.DeepCopy(), AutomountServiceAccountToken: &mountToken},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: teammateLiveCharter, Namespace: namespace},
			Data:       map[string]string{teammateLiveCharterKey: charter},
		},
		teammate,
	} {
		require.NoError(t, kube.Create(t.Context(), object))
	}

	f.reconciler = &TeammateReconciler{
		Client: kube, APIReader: kube, Scheme: kube.Scheme(), Inbox: inbox, Epochs: fakeTeammateEpochs{},
		Enabled: true, WatchNamespace: namespace,
		Hooks: TeammateHooks{
			Eligible: func(_ context.Context, teammate *corev1alpha1.Teammate) error {
				if teammate.Spec.Owner.Issuer != teammateLiveIssuer || teammate.Spec.Owner.Subject != teammateLiveSubject {
					return errors.New("the synthetic registry does not list this owner")
				}
				return nil
			},
			RuntimeReady: func(context.Context, *corev1alpha1.Teammate, *corev1alpha1.Agent) error { return nil },
			TurnSettled: func(context.Context, *corev1alpha1.Teammate, storagev1.TeammateTurn, *corev1alpha1.Task) (bool, error) {
				return f.settled, nil
			},
			RecordsRemoved: func(context.Context, *corev1alpha1.Teammate) (bool, error) { return f.recordsRemoved, nil },
		},
	}
	f.run()
	f.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	return f
}

func (f *teammateLiveFixture) run() {
	f.t.Helper()
	_, err := f.reconciler.Reconcile(f.t.Context(), ctrl.Request{NamespacedName: f.key})
	require.NoError(f.t, err)
}

func (f *teammateLiveFixture) teammate() *corev1alpha1.Teammate {
	f.t.Helper()
	teammate := &corev1alpha1.Teammate{}
	require.NoError(f.t, f.kube.Get(f.t.Context(), f.key, teammate))
	return teammate
}

func (f *teammateLiveFixture) requireCondition(conditionType string, status metav1.ConditionStatus, reason string) {
	f.t.Helper()
	teammate := f.teammate()
	condition := meta.FindStatusCondition(teammate.Status.Conditions, conditionType)
	require.NotNil(f.t, condition, conditionType)
	require.Equal(f.t, status, condition.Status, condition.Message)
	require.Equal(f.t, reason, condition.Reason, condition.Message)
	require.Equal(f.t, teammate.Generation, condition.ObservedGeneration)
}

func (f *teammateLiveFixture) scope() storagev1.TeammateScope {
	f.t.Helper()
	teammate := f.teammate()
	fence, err := f.reconciler.Epochs.CurrentFence(f.t.Context())
	require.NoError(f.t, err)
	return storagev1.TeammateScope{
		Namespace: f.key.Namespace, UID: string(teammate.UID), Issuer: teammateLiveIssuer, Subject: teammateLiveSubject,
		Generation: teammate.Status.ClaimGeneration, Fence: fence,
	}
}

func (f *teammateLiveFixture) claim() storagev1.TeammateClaim {
	f.t.Helper()
	claim, err := f.inbox.ReconcileTeammateClaim(f.t.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: f.scope(), Action: teammateActionInspect,
	})
	require.NoError(f.t, err)
	return claim
}

func (f *teammateLiveFixture) send(key, text string) storagev1.TeammateReceipt {
	f.t.Helper()
	receipt, err := f.inbox.AdmitTeammateInput(f.t.Context(), storagev1.TeammateInput{
		TeammateScope: f.scope(), Kind: "message", Key: key, Text: text,
	})
	require.NoError(f.t, err)
	return receipt
}

func (f *teammateLiveFixture) list(after string) []storagev1.TeammateMessage {
	f.t.Helper()
	page, err := f.inbox.ListTeammateMessages(f.t.Context(), storagev1.TeammatePageRequest{TeammateScope: f.scope(), After: after})
	require.NoError(f.t, err)
	require.Empty(f.t, page.Next)
	return page.Messages
}

func (f *teammateLiveFixture) inspectTurn(entryID string) storagev1.TeammateTurn {
	f.t.Helper()
	turn, err := f.inbox.AdvanceTeammateTurn(f.t.Context(), storagev1.TeammateTurnRequest{
		TeammateScope: f.scope(), Action: teammateTurnActionInspect, EntryID: entryID,
	})
	require.NoError(f.t, err)
	require.Empty(f.t, turn.Messages)
	return turn
}

func (f *teammateLiveFixture) advance(
	action string, turn storagev1.TeammateTurn, change func(*storagev1.TeammateTurnRequest),
) storagev1.TeammateTurn {
	f.t.Helper()
	request := storagev1.TeammateTurnRequest{
		TeammateScope: f.scope(), Action: action,
		EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
	if change != nil {
		change(&request)
	}
	advanced, err := f.inbox.AdvanceTeammateTurn(f.t.Context(), request)
	require.NoError(f.t, err, action)
	return advanced
}

func (f *teammateLiveFixture) begin(turn storagev1.TeammateTurn) storagev1.TeammateTurn {
	f.t.Helper()
	return f.advance("begin", turn, func(request *storagev1.TeammateTurnRequest) {
		request.AttemptID = "synthetic-attempt-" + turn.EntryID
		request.CharterDigest = f.teammate().Spec.Charter.Digest
	})
}

func (f *teammateLiveFixture) stage(turn storagev1.TeammateTurn, reply string) storagev1.TeammateTurn {
	f.t.Helper()
	staged := f.advance("stage", turn, func(request *storagev1.TeammateTurnRequest) { request.Reply = reply })
	require.Equal(f.t, teammateTurnStaged, staged.State)
	return staged
}

func (f *teammateLiveFixture) tasks() []corev1alpha1.Task {
	f.t.Helper()
	tasks := &corev1alpha1.TaskList{}
	require.NoError(f.t, f.kube.List(f.t.Context(), tasks, client.InNamespace(f.key.Namespace)))
	return tasks.Items
}

func (f *teammateLiveFixture) task(turn storagev1.TeammateTurn) *corev1alpha1.Task {
	f.t.Helper()
	task := &corev1alpha1.Task{}
	require.NoError(f.t, f.kube.Get(f.t.Context(), client.ObjectKey{Namespace: f.key.Namespace, Name: turn.TaskName}, task))
	require.Equal(f.t, turn.TaskUID, string(task.UID))
	require.Empty(f.t, task.Finalizers, "another controller has adopted the turn Task")
	return task
}

func (f *teammateLiveFixture) boundTurn(receipt storagev1.TeammateReceipt) storagev1.TeammateTurn {
	f.t.Helper()
	turn := f.inspectTurn(receipt.EntryID)
	require.Equal(f.t, "Bound", turn.State)
	require.Equal(f.t, receipt.EntryID, f.teammate().Status.ActiveEntryID)
	require.Empty(f.t, f.task(turn).Status.Phase, "another controller has started the turn Task")
	return turn
}

func (f *teammateLiveFixture) setTaskPhase(turn storagev1.TeammateTurn, phase corev1alpha1.TaskPhase) {
	f.t.Helper()
	task := f.task(turn)
	task.Status.Phase = phase
	require.NoError(f.t, f.kube.Status().Update(f.t.Context(), task))
}

func (f *teammateLiveFixture) setSuspend(suspend bool) {
	f.t.Helper()
	teammate := f.teammate()
	teammate.Spec.Suspend = suspend
	require.NoError(f.t, f.kube.Update(f.t.Context(), teammate))
}

func (f *teammateLiveFixture) requireNoPods() {
	f.t.Helper()
	pods := &corev1.PodList{}
	require.NoError(f.t, f.kube.List(f.t.Context(), pods, client.InNamespace(f.key.Namespace)))
	require.Zero(f.t, len(pods.Items))
}

func (f *teammateLiveFixture) requireAbsentFromCluster(private ...string) {
	f.t.Helper()
	encoded, err := json.Marshal(map[string]any{"teammate": f.teammate(), "tasks": f.tasks()})
	require.NoError(f.t, err)
	for _, text := range private {
		require.NotContains(f.t, string(encoded), text)
	}
}

func TestTeammateKindPrivateConversation(t *testing.T) {
	t.Parallel()
	const (
		question = "synthetic question: which check failed first?"
		answer   = "synthetic answer: the unit check failed first."
	)
	f := newTeammateLiveFixture(t)
	teammate := f.teammate()
	require.Contains(t, teammate.Finalizers, TeammateFinalizer)
	require.Equal(t, string(teammate.UID), teammate.Status.TeammateUID)
	require.Equal(t, teammate.Generation, teammate.Status.ObservedGeneration)
	require.Equal(t, teammateClaimHeld, f.claim().State)
	f.requireCondition(teammateConditionSuspended, metav1.ConditionFalse, teammateReasonNotSuspended)
	require.Empty(t, f.tasks())

	receipt := f.send("question", question)
	require.Equal(t, "Queued", receipt.State)
	require.Equal(t, receipt, f.send("question", question))
	f.run()
	turn := f.boundTurn(receipt)
	task := f.task(turn)
	require.Equal(t, teammateLiveName, task.Labels[TeammateTaskLabel])
	require.Equal(t, receipt.EntryID, task.Annotations[TeammateEntryAnnotation])
	require.True(t, metav1.IsControlledBy(task, teammate))
	owner := metav1.GetControllerOf(task)
	require.Equal(t, corev1alpha1.GroupVersion.String(), owner.APIVersion)
	require.Equal(t, teammateKind, owner.Kind)
	require.Equal(t, TeammateTurnPrompt, task.Spec.Prompt)
	require.Nil(t, task.Spec.SessionRef)

	turn = f.begin(turn)
	replayed := f.advance("replay", turn, nil)
	require.Len(t, replayed.Messages, 1)
	require.Equal(t, question, replayed.Messages[0].Text)
	f.setTaskPhase(turn, corev1alpha1.TaskPhaseRunning)
	f.run()
	require.Len(t, f.tasks(), 1)
	f.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)

	f.stage(turn, answer)
	f.setTaskPhase(turn, corev1alpha1.TaskPhaseSucceeded)
	f.run()
	f.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonTurnSettling)
	require.Len(t, f.list(""), 1)

	f.settled = true
	f.run()
	f.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	finished := f.inspectTurn(receipt.EntryID)
	require.Equal(t, teammateTurnCompleted, finished.State)
	require.Equal(t, teammateOutcomeSucceeded, finished.Outcome)
	messages := f.list("")
	require.Len(t, messages, 2)
	require.Equal(t, question, messages[0].Text)
	require.Equal(t, "user", messages[0].Role)
	require.Equal(t, answer, messages[1].Text)
	require.Equal(t, "assistant", messages[1].Role)
	require.Equal(t, receipt.EntryID, messages[0].EntryID)
	require.Equal(t, receipt.EntryID, messages[1].EntryID)
	require.Equal(t, messages[1:], f.list(messages[0].ID))

	stranger := f.scope()
	stranger.Subject = "9001"
	_, err := f.inbox.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{TeammateScope: stranger})
	require.ErrorIs(t, err, storagev1.ErrConflict)

	require.Equal(t, storagev1.TeammateReceipt{EntryID: receipt.EntryID, State: teammateOutcomeSucceeded}, f.send("question", question))
	f.run()
	require.Len(t, f.tasks(), 1)
	require.Zero(t, f.teammate().Status.Queued)
	require.Empty(t, f.teammate().Status.ActiveEntryID)
	f.requireAbsentFromCluster(question, answer)
	f.requireNoPods()
}

func TestTeammateKindSuspendsResumesAndRetires(t *testing.T) {
	t.Parallel()
	const late = "synthetic late answer"
	f := newTeammateLiveFixture(t)
	active := f.send("active", "synthetic active question")
	f.run()
	turn := f.stage(f.begin(f.boundTurn(active)), late)
	waiting := f.send("waiting", "synthetic waiting question")
	require.Equal(t, "Queued", waiting.State)
	stopped := f.claim().StopGeneration

	f.setSuspend(true)
	f.run()
	require.Equal(t, stopped+1, f.claim().StopGeneration)
	require.Contains(t, f.task(turn).Annotations, labels.AnnotationCancelRequested)
	f.requireCondition(teammateConditionSuspended, metav1.ConditionUnknown, teammateReasonDraining)
	require.Equal(t, "Suspended", f.inspectTurn(waiting.EntryID).Outcome)

	f.setTaskPhase(turn, corev1alpha1.TaskPhaseCancelled)
	f.run()
	f.requireCondition(teammateConditionSuspended, metav1.ConditionUnknown, teammateReasonDraining)
	f.settled = true
	f.run()
	f.requireCondition(teammateConditionSuspended, metav1.ConditionTrue, teammateReasonSuspended)
	f.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonSuspended)
	require.Equal(t, teammateOutcomeCancelled, f.inspectTurn(active.EntryID).Outcome)
	require.Equal(t, "Suspended", f.send("while-suspended", "synthetic question while suspended").State)
	for _, message := range f.list("") {
		require.NotEqual(t, late, message.Text)
	}

	f.setSuspend(false)
	f.run()
	f.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	f.requireCondition(teammateConditionSuspended, metav1.ConditionFalse, teammateReasonNotSuspended)
	require.Equal(t, teammateClaimHeld, f.claim().State)
	require.Len(t, f.tasks(), 1)

	final := f.send("final", "synthetic final question")
	f.run()
	turn = f.boundTurn(final)
	scope := f.scope()
	claim := f.claim()
	f.settled = false
	uid := f.teammate().UID
	require.NoError(t, f.kube.Delete(t.Context(), f.teammate(), client.Preconditions{UID: &uid}))
	f.run()
	require.Equal(t, teammateClaimRetiring, f.claim().State)
	require.Contains(t, f.task(turn).Annotations, labels.AnnotationCancelRequested)
	_, err := f.inbox.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{TeammateScope: scope})
	require.ErrorIs(t, err, storagev1.ErrNotFound)

	f.setTaskPhase(turn, corev1alpha1.TaskPhaseCancelled)
	f.settled = true
	f.run()
	require.Eventually(t, func() bool {
		tasks := &corev1alpha1.TaskList{}
		return f.kube.List(t.Context(), tasks, client.InNamespace(f.key.Namespace)) == nil && len(tasks.Items) == 0
	}, 30*time.Second, 200*time.Millisecond, "turn Tasks were not removed")
	f.run()
	require.Contains(t, f.teammate().Finalizers, TeammateFinalizer)
	f.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonRetiring)
	require.Equal(t, teammateClaimRetiring, f.claim().State)

	f.recordsRemoved = true
	f.run()
	require.True(t, apierrors.IsNotFound(f.kube.Get(t.Context(), f.key, &corev1alpha1.Teammate{})))
	_, err = f.inbox.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: scope, Action: teammateActionInspect,
	})
	require.ErrorIs(t, err, storagev1.ErrNotFound)
	reader := client.ObjectKey{Namespace: f.key.Namespace, Name: teammateLiveReader}
	agent, account := &corev1alpha1.Agent{}, &corev1.ServiceAccount{}
	require.NoError(t, f.kube.Get(t.Context(), reader, agent))
	require.NoError(t, f.kube.Get(t.Context(), reader, account))
	require.Equal(t, claim.AgentUID, string(agent.UID))
	require.Equal(t, claim.ServiceAccountUID, string(account.UID))
	f.requireNoPods()
}

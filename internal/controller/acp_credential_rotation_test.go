package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	kubestore "github.com/orka-agents/orka/internal/store/kube"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

const (
	rotationSecretName = "workspace-credential"
	rotationSecretUID  = types.UID("workspace-credential-uid")
	rotationTokenOne   = "rotation-token-one"
	rotationTokenTwo   = "rotation-token-two"
	rotationTokenThree = "rotation-token-three"
)

var (
	rotationAuthority      = "sha256:" + strings.Repeat("a", 64)
	rotationOtherAuthority = "sha256:" + strings.Repeat("b", 64)
	rotationFingerprintKey = []byte(strings.Repeat("k", 32))
)

func rotationSecretData(uid types.UID, dataKey, token, authority string) map[string][]byte {
	data := map[string][]byte{dataKey: []byte(token)}
	if authority != "" {
		data[workspacecredential.AuthorityBindingKey] = []byte(
			workspacecredential.AuthorityBinding(string(uid), dataKey, authority, []byte(token)),
		)
	}
	return data
}

func rotationSecret(uid types.UID, token, authority string) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: rotationSecretName, UID: uid},
		Data:       rotationSecretData(uid, defaultACPWorkspaceCredentialKey, token, authority),
	}
	if authority != "" {
		secret.Annotations = map[string]string{workspacecredential.AuthorityAnnotation: authority}
	}
	return secret
}

func rewriteRotationSecret(t *testing.T, ctx context.Context, kubeClient client.Client, mutate func(*corev1.Secret)) {
	t.Helper()
	current := &corev1.Secret{}
	if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: rotationSecretName}, current); err != nil {
		t.Fatal(err)
	}
	before := current.ResourceVersion
	mutate(current)
	if err := kubeClient.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if current.ResourceVersion == before {
		t.Fatalf("Secret rewrite did not advance resourceVersion %q", before)
	}
}

type frozenCredentialFixture struct {
	kubeClient   client.Client
	controlStore *kubestore.Store
	dispatcher   *ACPDispatcher
	task         *corev1alpha1.Task
	attemptID    string
	bindings     []store.PromptCredentialBinding
	fence        store.ControllerEpochFence
}

func newFrozenCredentialFixture(
	t *testing.T,
	ctx context.Context,
	name string,
	fingerprintKey []byte,
	workspace *corev1alpha1.WorkspaceConfig,
	secret *corev1.Secret,
	persisted ...func([]store.PromptCredentialBinding),
) *frozenCredentialFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1alpha1.AddToScheme, corev1.AddToScheme, coordinationv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	kubeClient := withControllerEpochLeaseUIDs(t, fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(
			&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{},
			&corev1alpha1.ControllerEpoch{}, &corev1alpha1.PromptAttempt{},
		).Build())
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), name+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqliteStore := sealedStore(t, sqlite.NewStore(db, name))
	controlStore, err := kubestore.NewComposite(kubeClient, "orka-system", sqliteStore)
	if err != nil {
		t.Fatal(err)
	}
	epochs, stopEpoch := startACPRecoveryEpochManager(t, ctx, controlStore, name+"-controller", sqliteStore)
	t.Cleanup(stopEpoch)
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}

	task := runtimePoolReservationTestTask(name, name+"-uid", "pool-uid")
	task.Spec.Workspace = workspace
	task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: name + "-session", Create: true, Append: true}
	bindings, versions, err := resolvePromptCredentialBindings(ctx, kubeClient, task, fingerprintKey)
	if err != nil {
		t.Fatalf("freeze credential bindings at queue: %v", err)
	}
	task.Status.Execution.ControllerEpoch = fence.Epoch
	task.Status.Execution.ReadCredentialResourceVersion = versions.SourceRead
	task.Status.Execution.PublicationReadCredentialResourceVersion = versions.TargetRead
	task.Status.Execution.PublicationCredentialResourceVersion = versions.TargetWrite
	task.Status.Execution.ForgeCredentialResourceVersion = versions.Forge
	task.Status.Execution.CommitSigningCredentialResourceVersion = versions.CommitSign
	task.Status.Delivery = &corev1alpha1.TaskDeliveryStatus{
		State: corev1alpha1.TaskDeliveryStateNotRequested, Outcome: corev1alpha1.TaskDeliveryOutcomeNotRequested,
	}
	taskForCreate := task.DeepCopy()
	taskForCreate.Status = corev1alpha1.TaskStatus{}
	if err := kubeClient.Create(ctx, taskForCreate); err != nil {
		t.Fatal(err)
	}
	taskForCreate.Status = task.Status
	if err := kubeClient.Status().Update(ctx, taskForCreate); err != nil {
		t.Fatal(err)
	}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: task.Namespace, Name: "pool", UID: types.UID("pool-uid"), Generation: 1},
	}
	if err := kubeClient.Create(ctx, pool); err != nil {
		t.Fatal(err)
	}
	pool.Status = corev1alpha1.RuntimePoolStatus{
		Lifecycle:      corev1alpha1.RuntimePoolLifecycleServing,
		AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
		ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
			RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: fence.Epoch,
		},
		Capacity: corev1alpha1.RuntimePoolCapacityStatus{MaxResidentSessions: 1, MaxRunningPrompts: 1},
	}
	if err := kubeClient.Status().Update(ctx, pool); err != nil {
		t.Fatal(err)
	}
	key := store.PromptAttemptKey{
		Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID,
	}
	for _, edit := range persisted {
		edit(bindings)
	}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key: key, RequestDigest: task.Status.Execution.RequestDigest, CredentialBindings: bindings,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	return &frozenCredentialFixture{
		kubeClient: kubeClient, controlStore: controlStore, task: task, attemptID: attempt.ID, bindings: attempt.CredentialBindings,
		fence: fence,
		dispatcher: &ACPDispatcher{
			Client: kubeClient, APIReader: kubeClient, Store: controlStore, ResultStore: sqliteStore, Epochs: epochs,
			WorkspaceCredentialFingerprintKey: fingerprintKey,
		},
	}
}

func TestResolvePromptCredentialBindingsFreezesAuthorityNotStorageVersion(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		key             []byte
		secret          *corev1.Secret
		wantFingerprint bool
		wantAuthority   string
	}{
		{name: "authority binding verifies", key: rotationFingerprintKey, secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority), wantFingerprint: true, wantAuthority: rotationAuthority},
		{name: "no authority annotation", key: rotationFingerprintKey, secret: rotationSecret(rotationSecretUID, rotationTokenOne, ""), wantFingerprint: true},
		{name: "no fingerprint key", secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority), wantAuthority: rotationAuthority},
		{
			name: "binding for other material is not frozen", key: rotationFingerprintKey,
			secret: func() *corev1.Secret {
				secret := rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority)
				secret.Data[defaultACPWorkspaceCredentialKey] = []byte(rotationTokenTwo)
				return secret
			}(),
			wantFingerprint: true,
		},
		{
			name: "malformed authority is not frozen", key: rotationFingerprintKey,
			secret: func() *corev1.Secret {
				secret := rotationSecret(rotationSecretUID, rotationTokenOne, "sha256:"+strings.Repeat("A", 64))
				return secret
			}(),
			wantFingerprint: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(test.secret).Build()
			task := runtimePoolReservationTestTask("freeze", "freeze-uid", "pool-uid")
			task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{
				ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName},
			}
			bindings, versions, err := resolvePromptCredentialBindings(ctx, kubeClient, task, test.key)
			if err != nil {
				t.Fatal(err)
			}
			if len(bindings) != 1 {
				t.Fatalf("bindings = %#v", bindings)
			}
			binding := bindings[0]
			if binding.Scheme != store.PromptCredentialBindingSchemeV1 || binding.SecretUID != string(rotationSecretUID) ||
				binding.ResourceVersion == "" || binding.ResourceVersion != versions.SourceRead {
				t.Fatalf("binding identity = %#v versions = %#v", binding, versions)
			}
			if (binding.MaterialFingerprint != "") != test.wantFingerprint || binding.Authority != test.wantAuthority {
				t.Fatalf("binding fingerprint/authority = %q %q, want fingerprint %v authority %q",
					binding.MaterialFingerprint, binding.Authority, test.wantFingerprint, test.wantAuthority)
			}
			if err := binding.Validate(); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(bindings)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), rotationTokenOne) || strings.Contains(string(encoded), rotationTokenTwo) {
				t.Fatalf("credential material leaked into the frozen binding: %s", encoded)
			}
		})
	}
}

func TestResolvePromptCredentialBindingsFreezesTheKeyThatHoldsTheToken(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"token", "password", "GITHUB_TOKEN"} {
		secret := rotationSecret(rotationSecretUID, rotationTokenOne, "")
		secret.Data = map[string][]byte{key: []byte(rotationTokenOne)}
		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
		task := runtimePoolReservationTestTask("freeze", "freeze-uid", "pool-uid")
		reference := &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName, Key: defaultACPWorkspaceCredentialKey}
		task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{ReadCredentialRef: reference}
		bindings, _, err := resolvePromptCredentialBindings(t.Context(), kubeClient, task, rotationFingerprintKey)
		if err != nil {
			t.Fatalf("Secret with %q: %v", key, err)
		}
		if len(bindings) != 1 || bindings[0].SecretKey != key {
			t.Fatalf("Secret with %q: bindings = %#v", key, bindings)
		}
		d := &ACPDispatcher{Client: kubeClient, APIReader: kubeClient, WorkspaceCredentialFingerprintKey: rotationFingerprintKey}
		material, err := d.verifiedWorkspaceCredential(t.Context(), task, reference, bindings[0], "read workspace credential")
		if err != nil || string(material) != rotationTokenOne {
			t.Fatalf("Secret with %q: verified credential error = %v", key, err)
		}
	}
}

//nolint:gocyclo // The table keeps every frozen-authority rule and its dispatch outcome together.
func TestReserveTaskVerifiesFrozenCredentialAuthority(t *testing.T) {
	t.Parallel()
	readWorkspace := func() *corev1alpha1.WorkspaceConfig {
		return &corev1alpha1.WorkspaceConfig{
			GitRepo:           "https://github.com/orka-agents/orka.git",
			ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName},
		}
	}
	rotate := func(token, authority string) func(*testing.T, context.Context, client.Client) {
		return func(t *testing.T, ctx context.Context, kubeClient client.Client) {
			rewriteRotationSecret(t, ctx, kubeClient, func(secret *corev1.Secret) {
				secret.Data = rotationSecretData(secret.UID, defaultACPWorkspaceCredentialKey, token, authority)
				if authority == "" {
					delete(secret.Annotations, workspacecredential.AuthorityAnnotation)
				} else {
					metav1.SetMetaDataAnnotation(&secret.ObjectMeta, workspacecredential.AuthorityAnnotation, authority)
				}
			})
		}
	}
	for _, test := range []struct {
		name      string
		key       []byte
		workspace func() *corev1alpha1.WorkspaceConfig
		secret    *corev1.Secret
		mutate    []func(*testing.T, context.Context, client.Client)
		wantCode  string
	}{
		{
			name: "same value re-applied", key: rotationFingerprintKey, workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, ""),
			mutate: []func(*testing.T, context.Context, client.Client){
				func(t *testing.T, ctx context.Context, kubeClient client.Client) {
					rewriteRotationSecret(t, ctx, kubeClient, func(secret *corev1.Secret) {
						metav1.SetMetaDataLabel(&secret.ObjectMeta, "reapplied", "true")
					})
				},
			},
		},
		{
			name: "same authority rotated", key: rotationFingerprintKey, workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate: []func(*testing.T, context.Context, client.Client){rotate(rotationTokenTwo, rotationAuthority)},
		},
		{
			name: "same authority rotated twice", key: rotationFingerprintKey, workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate: []func(*testing.T, context.Context, client.Client){
				rotate(rotationTokenTwo, rotationAuthority), rotate(rotationTokenThree, rotationAuthority),
			},
		},
		{
			name: "same authority rotated without a fingerprint key", workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate: []func(*testing.T, context.Context, client.Client){rotate(rotationTokenTwo, rotationAuthority)},
		},
		{
			name: "same value re-applied without a fingerprint key", workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, ""),
			mutate: []func(*testing.T, context.Context, client.Client){
				func(t *testing.T, ctx context.Context, kubeClient client.Client) {
					rewriteRotationSecret(t, ctx, kubeClient, func(secret *corev1.Secret) {
						metav1.SetMetaDataLabel(&secret.ObjectMeta, "reapplied", "true")
					})
				},
			},
			wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "rotated without an authority", key: rotationFingerprintKey, workspace: readWorkspace,
			secret:   rotationSecret(rotationSecretUID, rotationTokenOne, ""),
			mutate:   []func(*testing.T, context.Context, client.Client){rotate(rotationTokenTwo, "")},
			wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "rotated with a stale binding", key: rotationFingerprintKey, workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate: []func(*testing.T, context.Context, client.Client){
				func(t *testing.T, ctx context.Context, kubeClient client.Client) {
					rewriteRotationSecret(t, ctx, kubeClient, func(secret *corev1.Secret) {
						secret.Data[defaultACPWorkspaceCredentialKey] = []byte(rotationTokenTwo)
					})
				},
			},
			wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "authority changed", key: rotationFingerprintKey, workspace: readWorkspace,
			secret:   rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate:   []func(*testing.T, context.Context, client.Client){rotate(rotationTokenTwo, rotationOtherAuthority)},
			wantCode: workspacecredential.CodeAuthorityChanged,
		},
		{
			name: "authority removed", key: rotationFingerprintKey, workspace: readWorkspace,
			secret:   rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate:   []func(*testing.T, context.Context, client.Client){rotate(rotationTokenOne, "")},
			wantCode: workspacecredential.CodeAuthorityChanged,
		},
		{
			name: "deleted", key: rotationFingerprintKey, workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate: []func(*testing.T, context.Context, client.Client){
				func(t *testing.T, ctx context.Context, kubeClient client.Client) {
					if err := kubeClient.Delete(ctx, rotationSecret(rotationSecretUID, "", "")); err != nil {
						t.Fatal(err)
					}
				},
			},
			wantCode: workspacecredential.CodeSecretMissing,
		},
		{
			name: "deleted and recreated", key: rotationFingerprintKey, workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate: []func(*testing.T, context.Context, client.Client){
				func(t *testing.T, ctx context.Context, kubeClient client.Client) {
					if err := kubeClient.Delete(ctx, rotationSecret(rotationSecretUID, "", "")); err != nil {
						t.Fatal(err)
					}
					if err := kubeClient.Create(ctx, rotationSecret("recreated-uid", rotationTokenOne, rotationAuthority)); err != nil {
						t.Fatal(err)
					}
				},
			},
			wantCode: workspacecredential.CodeSecretReplaced,
		},
		{
			name: "credential key removed", key: rotationFingerprintKey, workspace: readWorkspace,
			secret: rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate: []func(*testing.T, context.Context, client.Client){
				func(t *testing.T, ctx context.Context, kubeClient client.Client) {
					rewriteRotationSecret(t, ctx, kubeClient, func(secret *corev1.Secret) {
						delete(secret.Data, defaultACPWorkspaceCredentialKey)
					})
				},
			},
			wantCode: workspacecredential.CodeSecretMissing,
		},
		{
			name: "commit signing key rotated under an authority", key: rotationFingerprintKey,
			workspace: func() *corev1alpha1.WorkspaceConfig {
				return &corev1alpha1.WorkspaceConfig{
					GitRepo:                    "https://github.com/orka-agents/orka.git",
					CommitSigningCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName},
				}
			},
			secret:   rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
			mutate:   []func(*testing.T, context.Context, client.Client){rotate(rotationTokenTwo, rotationAuthority)},
			wantCode: workspacecredential.CodeAuthorityUnverified,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			name := "rotation-" + strings.ReplaceAll(test.name, " ", "-")
			fixture := newFrozenCredentialFixture(t, ctx, name, test.key, test.workspace(), test.secret)
			for _, mutate := range test.mutate {
				mutate(t, ctx, fixture.kubeClient)
			}

			reserved, _, err := fixture.dispatcher.reserveTask(ctx, fixture.task.DeepCopy())
			if err != nil {
				t.Fatalf("reserveTask() error = %v", err)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			current := &corev1alpha1.Task{}
			if err := fixture.kubeClient.Get(ctx, client.ObjectKeyFromObject(fixture.task), current); err != nil {
				t.Fatal(err)
			}
			if test.wantCode == "" {
				if reserved == nil || attempt.ExecutionState != store.PromptExecutionReserved ||
					current.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved {
					t.Fatalf("reserveTask() = %v, attempt %s, Task %#v; want the Task reserved under its frozen authority",
						reserved != nil, attempt.ExecutionState, current.Status.Execution)
				}
				return
			}
			wantMessage := acpCredentialBlockedMessage + ": " + test.wantCode
			if reserved != nil || attempt.ExecutionState != store.PromptExecutionFailed ||
				attempt.TerminalReason != acpCredentialBlockedOperation ||
				current.Status.Execution.State != corev1alpha1.TaskExecutionStateFailed ||
				current.Status.Execution.Reason != acpCredentialBlockedExecutionReason ||
				current.Status.Execution.Message != wantMessage {
				t.Fatalf("reserveTask() = %v, attempt %s/%q, Task %#v; want CredentialBlocked %q",
					reserved != nil, attempt.ExecutionState, attempt.TerminalReason, current.Status.Execution, wantMessage)
			}
			recoveredReason, recoveredMessage, err := recoveredTerminalExecutionReasonMessage(attempt, nil)
			if err != nil || attempt.OutcomeMarker != wantMessage ||
				recoveredReason != acpCredentialBlockedExecutionReason || recoveredMessage != wantMessage {
				t.Fatalf("durable outcome %q recovers as %q/%q (%v), want CredentialBlocked/%q",
					attempt.OutcomeMarker, recoveredReason, recoveredMessage, err, wantMessage)
			}
			statusJSON, err := json.Marshal(current.Status)
			if err != nil {
				t.Fatal(err)
			}
			for _, binding := range fixture.bindings {
				for _, secretDerived := range []string{binding.MaterialFingerprint, strings.TrimPrefix(binding.MaterialFingerprint, "hmac-sha256:")} {
					if secretDerived != "" && strings.Contains(string(statusJSON), secretDerived) {
						t.Fatalf("credential fingerprint leaked into Task status: %s", statusJSON)
					}
				}
			}
			for _, token := range []string{rotationTokenOne, rotationTokenTwo, rotationTokenThree} {
				if strings.Contains(string(statusJSON), token) {
					t.Fatalf("credential value leaked into Task status: %s", statusJSON)
				}
			}
		})
	}
}

func TestQueueAdoptsCredentialBindingsOfAPersistedAttempt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	workspace := &corev1alpha1.WorkspaceConfig{
		GitRepo:           "https://github.com/orka-agents/orka.git",
		ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName},
	}
	fixture := newFrozenCredentialFixture(t, ctx, "adopt-persisted", rotationFingerprintKey, workspace,
		rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority),
		func(bindings []store.PromptCredentialBinding) {
			for i := range bindings {
				bindings[i].Scheme, bindings[i].MaterialFingerprint, bindings[i].Authority = "", "", ""
			}
		})
	if len(fixture.bindings) != 1 || fixture.bindings[0].Scheme != "" {
		t.Fatalf("persisted legacy bindings = %#v", fixture.bindings)
	}
	resolved, _, err := resolvePromptCredentialBindings(ctx, fixture.kubeClient, fixture.task, rotationFingerprintKey)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	retry := func(bindings []store.PromptCredentialBinding) error {
		_, err := fixture.controlStore.CreatePromptAttempt(ctx, &store.PromptAttempt{
			ID: attempt.ID, Key: attempt.Key, RequestDigest: attempt.RequestDigest,
			BindingDigest: attempt.BindingDigest, SnapshotDigest: attempt.SnapshotDigest,
			CredentialBindings: bindings, ExecutionState: store.PromptExecutionQueued,
			DeliveryState: store.PromptDeliveryNotRequested, CreatedAt: attempt.CreatedAt,
		}, fixture.fence)
		return err
	}
	if err := retry(resolved); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("recreating the attempt with freshly resolved bindings = %v, want the conflict adoption avoids", err)
	}
	adoptPersisted := func(name string, task *corev1alpha1.Task) {
		t.Helper()
		adopted, versions, ok, err := persistedPromptCredentialBindings(ctx, fixture.controlStore, fixture.attemptID, task)
		if err != nil || !ok || len(adopted) != 1 || adopted[0] != fixture.bindings[0] ||
			versions != (acpCredentialVersions{SourceRead: fixture.bindings[0].ResourceVersion}) {
			t.Fatalf("%s: adopted bindings = %#v versions %#v ok %v err %v, want the persisted binding %#v",
				name, adopted, versions, ok, err, fixture.bindings[0])
		}
		if err := retry(adopted); err != nil {
			t.Fatalf("%s: recreating the attempt with adopted bindings: %v", name, err)
		}
	}
	adoptPersisted("current Secret", fixture.task)
	rewriteRotationSecret(t, ctx, fixture.kubeClient, func(secret *corev1.Secret) {
		secret.Data = rotationSecretData(secret.UID, defaultACPWorkspaceCredentialKey, rotationTokenTwo, rotationAuthority)
	})
	adoptPersisted("rotated Secret", fixture.task)
	if err := fixture.kubeClient.Delete(ctx, rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority)); err != nil {
		t.Fatal(err)
	}
	adoptPersisted("deleted Secret", fixture.task)

	notAdopted := func(name string, task *corev1alpha1.Task, attemptID string) {
		t.Helper()
		bindings, versions, ok, err := persistedPromptCredentialBindings(ctx, fixture.controlStore, attemptID, task)
		if err != nil || ok || bindings != nil || versions != (acpCredentialVersions{}) {
			t.Fatalf("%s: bindings = %#v versions %#v ok %v err %v, want nothing adopted", name, bindings, versions, ok, err)
		}
	}
	otherSecret := fixture.task.DeepCopy()
	otherSecret.Spec.Workspace.ReadCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: "other-credential"}
	notAdopted("another Secret", otherSecret, fixture.attemptID)
	otherKey := fixture.task.DeepCopy()
	otherKey.Spec.Workspace.ReadCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName, Key: "other"}
	notAdopted("another key", otherKey, fixture.attemptID)
	moreRoles := fixture.task.DeepCopy()
	moreRoles.Spec.Workspace.ForgeCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName}
	notAdopted("another role", moreRoles, fixture.attemptID)
	noReferences := fixture.task.DeepCopy()
	noReferences.Spec.Workspace.ReadCredentialRef = nil
	notAdopted("no references", noReferences, fixture.attemptID)
	notAdopted("no persisted attempt", fixture.task, "missing-attempt")
}

func TestAdoptedCredentialBindingsFailClosedAtStart(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	workspace := &corev1alpha1.WorkspaceConfig{
		GitRepo:           "https://github.com/orka-agents/orka.git",
		ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName},
	}
	fixture := newFrozenCredentialFixture(t, ctx, "adopted-fail-closed", rotationFingerprintKey, workspace,
		rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority))
	if len(fixture.bindings) != 1 || fixture.bindings[0].Authority != rotationAuthority {
		t.Fatalf("frozen bindings = %#v", fixture.bindings)
	}
	adoptThenStart := func(name, wantCode string) {
		t.Helper()
		adopted, _, ok, err := persistedPromptCredentialBindings(ctx, fixture.controlStore, fixture.attemptID, fixture.task)
		if err != nil || !ok || len(adopted) != 1 || adopted[0] != fixture.bindings[0] {
			t.Fatalf("%s: adopted = %#v ok %v err %v, want the frozen binding", name, adopted, ok, err)
		}
		err = fixture.dispatcher.freezeWorkspaceCredentialVersions(ctx, fixture.task, fixture.attemptID)
		var blocked *acpWorkspaceCredentialBlockedError
		if !errors.As(err, &blocked) || blocked.code != wantCode {
			t.Fatalf("%s: start = %v, want a credential block with %s", name, err, wantCode)
		}
	}
	if err := fixture.kubeClient.Delete(ctx, rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority)); err != nil {
		t.Fatal(err)
	}
	adoptThenStart("deleted Secret", workspacecredential.CodeSecretMissing)
	recreatedUID := types.UID("workspace-credential-recreated-uid")
	if err := fixture.kubeClient.Create(ctx, rotationSecret(recreatedUID, rotationTokenOne, rotationAuthority)); err != nil {
		t.Fatal(err)
	}
	adoptThenStart("Secret re-created with the same token and authority", workspacecredential.CodeSecretReplaced)
}

func TestQueueKeepsThePersistedAttemptWhenItsSecretIsGone(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const name = "persisted-secret-gone"
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1alpha1.AddToScheme, corev1.AddToScheme, coordinationv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID("98989898-9898-9898-9898-989898989898"), Generation: 1},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "inspect",
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent: corev1alpha1.WorkspaceIntentRead, GitRepo: "https://github.com/orka-agents/orka.git",
				ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: rotationSecretName},
			},
		},
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent", UID: types.UID("abababab-abab-abab-abab-abababababab"), Generation: 1},
		Spec: corev1alpha1.AgentSpec{Model: &corev1alpha1.ModelConfig{Name: acpTestModel}, Runtime: &corev1alpha1.AgentCLIRuntime{
			Type:            corev1alpha1.AgentRuntimeCodex,
			ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
		}},
	}
	kubeClient := withControllerEpochLeaseUIDs(t, fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(
			&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{},
			&corev1alpha1.ControllerEpoch{}, &corev1alpha1.PromptAttempt{},
		).WithObjects(task, rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority)).Build())
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), name+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqliteStore := sealedStore(t, sqlite.NewStore(db, name))
	controlStore, err := kubestore.NewComposite(kubeClient, "orka-system", sqliteStore)
	if err != nil {
		t.Fatal(err)
	}
	epochs, stopEpoch := startACPRecoveryEpochManager(t, ctx, controlStore, name+"-controller", sqliteStore)
	t.Cleanup(stopEpoch)
	reconciler := &TaskReconciler{
		Client: kubeClient, Scheme: scheme, Recorder: record.NewFakeRecorder(10), DurableControlStore: controlStore,
		ControllerEpochManager: epochs, ACPRuntimeNamespace: acpTestRuntimeNamespace,
		ACPRuntimeImages:                  ACPRuntimeImages{Codex: "docker.io/example/codex@sha256:" + strings.Repeat("a", 64)},
		WorkspaceCredentialFingerprintKey: rotationFingerprintKey,
	}
	bound := bindACPQueueTaskForTest(t, ctx, reconciler, task, agent)
	if _, err := reconciler.queueACPRuntimeTask(ctx, bound.DeepCopy(), agent); err != nil {
		t.Fatalf("queue: %v", err)
	}
	queued := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), queued); err != nil {
		t.Fatal(err)
	}
	if queued.Status.Execution == nil || queued.Status.Execution.State != corev1alpha1.TaskExecutionStateQueued ||
		queued.Status.Execution.ReadCredentialResourceVersion == "" {
		t.Fatalf("queued status = %#v", queued.Status.Execution)
	}
	attemptID, err := promptAttemptIDFromTask(queued)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted.CredentialBindings) != 1 || persisted.CredentialBindings[0].Authority != rotationAuthority {
		t.Fatalf("persisted bindings = %#v", persisted.CredentialBindings)
	}
	frozenVersion, frozenAttempt := queued.Status.Execution.ReadCredentialResourceVersion, queued.Status.Execution.Attempt

	queued.Status = bound.Status
	if err := kubeClient.Status().Update(ctx, queued); err != nil {
		t.Fatalf("drop the queued status as a lost write would: %v", err)
	}
	if err := kubeClient.Delete(ctx, rotationSecret(rotationSecretUID, rotationTokenOne, rotationAuthority)); err != nil {
		t.Fatal(err)
	}
	retry := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), retry); err != nil {
		t.Fatal(err)
	}
	if retry.Status.Execution != nil && retry.Status.Execution.State == corev1alpha1.TaskExecutionStateQueued {
		t.Fatalf("status was not reset: %#v", retry.Status.Execution)
	}
	if _, err := reconciler.queueACPRuntimeTask(ctx, retry, agent); err != nil {
		t.Fatalf("queue again after the Secret was deleted: %v", err)
	}
	requeued := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), requeued); err != nil {
		t.Fatal(err)
	}
	if requeued.Status.Execution == nil || requeued.Status.Execution.State != corev1alpha1.TaskExecutionStateQueued ||
		requeued.Status.Execution.Attempt != frozenAttempt ||
		requeued.Status.Execution.ReadCredentialResourceVersion != frozenVersion {
		t.Fatalf("requeued status = %#v, want the persisted attempt queued with its frozen version %q", requeued.Status.Execution, frozenVersion)
	}
	kept, err := controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept.CredentialBindings) != 1 || kept.CredentialBindings[0] != persisted.CredentialBindings[0] {
		t.Fatalf("kept bindings = %#v, want %#v", kept.CredentialBindings, persisted.CredentialBindings)
	}
}

func TestPublisherDeliveryErrorsBlockOnlyOnTerminalCredentialCodes(t *testing.T) {
	t.Parallel()
	clientError := func(status int, code string, retryable bool) error {
		return fmt.Errorf("publisher: %w", &publisherservice.ClientError{
			StatusCode: status, Response: publisherservice.ErrorResponse{Code: code, Retryable: retryable},
		})
	}
	for _, reason := range []string{"PublicationPreflightFailed", "BranchClaimRefreshFailed"} {
		for _, test := range []struct {
			name    string
			err     error
			blocked bool
		}{
			{"broker unavailable", clientError(http.StatusServiceUnavailable, workspacecredential.CodeBrokerUnavailable, true), false},
			{"broker transport failure", clientError(http.StatusBadGateway, "credential_broker_transport_failed", true), false},
			{"retryable credential code", clientError(http.StatusConflict, "credential_unavailable", true), false},
			{"code that only mentions credentials", clientError(http.StatusConflict, "publication_credential_hint", false), false},
			{"secret missing", clientError(http.StatusGone, workspacecredential.CodeSecretMissing, false), true},
			{"authority changed", clientError(http.StatusGone, workspacecredential.CodeAuthorityChanged, false), true},
			{"credential provider not configured", clientError(http.StatusServiceUnavailable, "credential_unavailable", false), true},
			{"broker rejected", clientError(http.StatusForbidden, "credential_broker_rejected", false), true},
			{"forbidden", clientError(http.StatusForbidden, "forbidden", false), true},
		} {
			var deliveryErr *acpDeliveryError
			if !errors.As(classifyPublisherDeliveryError(reason, test.err), &deliveryErr) {
				t.Fatalf("%s %s: not a delivery error", reason, test.name)
			}
			blocked := deliveryErr.state == corev1alpha1.TaskDeliveryStateCredentialBlocked
			if blocked != test.blocked || string(deliveryErr.reason) != reason {
				t.Fatalf("%s %s: state %s reason %s, want credential blocked %v", reason, test.name, deliveryErr.state, deliveryErr.reason, test.blocked)
			}
			if test.blocked && retryableACPExternalEffectError(test.err) {
				t.Fatalf("%s %s: a credential refusal is retryable", reason, test.name)
			}
		}
	}
}

func TestBoundedExternalEffectRetryKeepsTheLastCallError(t *testing.T) {
	t.Parallel()
	unavailable := &publisherservice.ClientError{
		StatusCode: http.StatusServiceUnavailable,
		Response:   publisherservice.ErrorResponse{Code: workspacecredential.CodeBrokerUnavailable, Retryable: true},
	}
	err := fmt.Errorf("bounded external-effect reconciliation expired: %w", errors.Join(context.DeadlineExceeded, unavailable))
	var clientErr *publisherservice.ClientError
	classified := classifyPublisherDeliveryError("PublicationPreflightFailed", err)
	var deliveryErr *acpDeliveryError
	if !errors.As(err, &clientErr) || !errors.As(classified, &deliveryErr) ||
		deliveryErr.state == corev1alpha1.TaskDeliveryStateCredentialBlocked || !strings.Contains(deliveryErr.message, workspacecredential.CodeBrokerUnavailable) {
		t.Fatalf("expired retry = %v classified %#v, want the broker cause kept and not credential blocked", err, classified)
	}
}

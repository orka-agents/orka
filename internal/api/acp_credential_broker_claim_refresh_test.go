package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	types "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

//nolint:gocyclo // The table keeps every claim-refresh authorization rule and its broker response together.
func TestPublisherCredentialBrokerReleasesTargetReadForBranchClaimRefresh(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	publisherToken := strings.Repeat("p", 32)
	writeAPISecretFile(t, envWorkspacePublisherControllerTokenFile, "publisher-token", []byte(publisherToken))
	rotate := func(token, authority string) func(*testing.T, client.Client) {
		return func(t *testing.T, kubeClient client.Client) {
			current := &corev1.Secret{}
			if err := kubeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: brokerRotationSecretName}, current); err != nil {
				t.Fatal(err)
			}
			rotated := brokerRotationSecret(current.UID, token, authority)
			current.Data, current.Annotations = rotated.Data, rotated.Annotations
			if err := kubeClient.Update(context.Background(), current); err != nil {
				t.Fatal(err)
			}
		}
	}
	otherAttempt := func(task *corev1alpha1.Task) string {
		other := task.DeepCopy()
		other.Status.Execution.Attempt++
		return controller.ACPPublicationOperationID(controller.ACPClaimRefreshOperationKind, other)
	}
	claimRefresh := func(task *corev1alpha1.Task) string {
		return controller.ACPPublicationOperationID(controller.ACPClaimRefreshOperationKind, task)
	}
	preflight := func(task *corev1alpha1.Task) string {
		return controller.ACPPublicationOperationID("preflight", task)
	}
	publish := func(task *corev1alpha1.Task) string {
		return controller.ACPPublicationOperationID("publish", task)
	}
	for _, test := range []struct {
		name          string
		operationID   func(*corev1alpha1.Task) string
		effectKind    string
		referenceName string
		role          publisherservice.CredentialRole
		effectState   store.ExternalEffectState
		statusVersion string
		state         corev1alpha1.TaskExecutionState
		mutate        func(*testing.T, client.Client)
		wantStatus    int
		wantCode      string
		wantMaterial  string
	}{
		{
			name: "claim refresh with the frozen credential", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			wantStatus: http.StatusOK, wantMaterial: brokerRotationTokenOne,
		},
		{
			name: "claim refresh after a same-authority rotation", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			mutate:     rotate(brokerRotationTokenTwo, brokerRotationAuthority),
			wantStatus: http.StatusOK, wantMaterial: brokerRotationTokenTwo,
		},
		{
			name: "preflight after a same-authority rotation", operationID: preflight, effectKind: "publisher.preflight",
			mutate:     rotate(brokerRotationTokenTwo, brokerRotationAuthority),
			wantStatus: http.StatusOK, wantMaterial: brokerRotationTokenTwo,
		},
		{
			name: "claim refresh after the authority changed", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			mutate:     rotate(brokerRotationTokenTwo, brokerRotationOtherAuthority),
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeAuthorityChanged,
		},
		{
			name: "claim refresh after an unbound rotation", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			mutate: func(t *testing.T, kubeClient client.Client) {
				current := &corev1.Secret{}
				if err := kubeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: brokerRotationSecretName}, current); err != nil {
					t.Fatal(err)
				}
				current.Data[defaultWorkspaceCredentialKey] = []byte(brokerRotationTokenTwo)
				if err := kubeClient.Update(context.Background(), current); err != nil {
					t.Fatal(err)
				}
			},
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "claim refresh after the Secret was revoked", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			mutate: func(t *testing.T, kubeClient client.Client) {
				if err := kubeClient.Delete(context.Background(), brokerRotationSecret(brokerRotationSecretUID, "", "")); err != nil {
					t.Fatal(err)
				}
			},
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeSecretMissing,
		},
		{
			name: "claim refresh after the Secret was replaced", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			mutate: func(t *testing.T, kubeClient client.Client) {
				if err := kubeClient.Delete(context.Background(), brokerRotationSecret(brokerRotationSecretUID, "", "")); err != nil {
					t.Fatal(err)
				}
				if err := kubeClient.Create(context.Background(), brokerRotationSecret("replacement-uid", brokerRotationTokenTwo, brokerRotationAuthority)); err != nil {
					t.Fatal(err)
				}
			},
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeSecretReplaced,
		},
		{
			name: "claim refresh identity without its own in-flight effect", operationID: claimRefresh, effectKind: "publisher.preflight",
			wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
		{
			name: "preflight identity with only a claim refresh effect", operationID: preflight, effectKind: controller.ACPClaimRefreshEffectKind,
			wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
		{
			name: "claim refresh after its effect settled", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			effectState: store.ExternalEffectSucceeded, wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
		{
			name: "claim refresh with a status version that disagrees with the binding", operationID: claimRefresh,
			effectKind: controller.ACPClaimRefreshEffectKind, statusVersion: "other-version",
			wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
		{
			name: "claim refresh of another attempt", operationID: otherAttempt, effectKind: controller.ACPClaimRefreshEffectKind,
			wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
		{
			name: "publish identity under the preflight parent", operationID: publish, effectKind: "publisher.preflight",
			wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
		{
			name: "claim refresh naming the write credential", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			referenceName: "git-write", wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
		{
			name: "claim refresh asking for the write role", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			role: publisherservice.CredentialRoleTargetWrite, wantStatus: http.StatusBadRequest, wantCode: apiErrorInvalidRequest,
		},
		{
			name: "claim refresh before the run settled", operationID: claimRefresh, effectKind: controller.ACPClaimRefreshEffectKind,
			state: corev1alpha1.TaskExecutionStateRunning, wantStatus: http.StatusForbidden, wantCode: apiErrorAuthorizationFailed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			secret := brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority)
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
			queued := &corev1.Secret{}
			if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(secret), queued); err != nil {
				t.Fatal(err)
			}
			frozen := workspacecredential.Freeze(brokerRotationKey, queued, "default", defaultWorkspaceCredentialKey)
			state := corev1alpha1.TaskExecutionStateSucceeded
			if test.state != "" {
				state = test.state
			}
			statusVersion := queued.ResourceVersion
			if test.statusVersion != "" {
				statusVersion = test.statusVersion
			}
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "repair", UID: types.UID("repair-task-uid")},
				Spec: corev1alpha1.TaskSpec{Workspace: &corev1alpha1.WorkspaceConfig{
					Intent:                       corev1alpha1.WorkspaceIntentWrite,
					PublicationReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: brokerRotationSecretName},
					PublicationCredentialRef:     &corev1alpha1.WorkspaceCredentialReference{Name: "git-write"},
				}},
				Status: corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{
					State: state, Attempt: 1, PromptID: "prompt",
					PublicationReadCredentialResourceVersion: statusVersion,
					PublicationCredentialResourceVersion:     "write-version",
				}},
			}
			attempt := &corev1alpha1.PromptAttempt{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "attempt"},
				Spec: corev1alpha1.PromptAttemptSpec{
					TaskUID: string(task.UID), Attempt: 1, PromptID: "prompt",
					CredentialBindings: []corev1alpha1.PromptCredentialBinding{{
						Role: string(publisherservice.CredentialRoleTargetRead), Namespace: "default",
						SecretName: brokerRotationSecretName, SecretKey: defaultWorkspaceCredentialKey,
						SecretUID: string(queued.UID), ResourceVersion: queued.ResourceVersion,
						Scheme: frozen.Scheme, MaterialFingerprint: frozen.Fingerprint, Authority: frozen.Authority,
					}},
				},
			}
			for _, object := range []client.Object{task, attempt} {
				if err := kubeClient.Create(context.Background(), object); err != nil {
					t.Fatal(err)
				}
			}
			publicationID := controller.ACPPublicationIDForTask(task)
			operationID := test.operationID(task)
			effect := publisherEffectForTest("parent-effect", test.effectKind, publicationID, operationID)
			if test.effectState != "" {
				effect.Status.State = corev1alpha1.ExternalEffectControlState(test.effectState)
			}
			if test.mutate != nil {
				test.mutate(t, kubeClient)
			}
			server := &Server{
				app: fiber.New(), client: kubeClient,
				config: ServerConfig{
					APIReader: kubeClient, ControllerEpochs: publisherEpochSourceForTest(),
					ExternalEffects:                   publisherEffectReaderForTest(effect),
					WorkspaceCredentialFingerprintKey: brokerRotationKey,
				},
			}
			referenceName := brokerRotationSecretName
			if test.referenceName != "" {
				referenceName = test.referenceName
			}
			role := publisherservice.CredentialRoleTargetRead
			if test.role != "" {
				role = test.role
			}
			status, body := callPublisherCredentialBrokerRaw(t, server, publisherToken, publisherservice.CredentialMaterialRequest{
				ParentOperation: publisherservice.OperationPublicationPreflight,
				Metadata: publisherservice.OperationMetadata{
					Namespace: "default", PublicationID: publicationID, OperationID: operationID,
				},
				Reference: publisherservice.CredentialReference{
					Name: referenceName, Kind: publisherservice.CredentialHTTPExtraHeader, Role: role,
				},
			})
			if status != test.wantStatus {
				t.Fatalf("status = %d body %s, want %d", status, body, test.wantStatus)
			}
			if test.wantStatus != http.StatusOK {
				var decoded map[string]string
				if err := json.Unmarshal(body, &decoded); err != nil || len(decoded) != 1 || decoded[apiFieldError] != test.wantCode {
					t.Fatalf("body = %s, want only code %q", body, test.wantCode)
				}
				for _, secretDerived := range []string{
					brokerRotationTokenOne, brokerRotationTokenTwo,
					base64.StdEncoding.EncodeToString([]byte("x-access-token:" + brokerRotationTokenOne)),
					base64.StdEncoding.EncodeToString([]byte("x-access-token:" + brokerRotationTokenTwo)),
					strings.TrimPrefix(frozen.Fingerprint, "hmac-sha256:"),
				} {
					if strings.Contains(string(body), secretDerived) {
						t.Fatalf("broker rejection leaked credential-derived data: %s", body)
					}
				}
				return
			}
			var response publisherservice.CredentialMaterialResponse
			if err := json.Unmarshal(body, &response); err != nil {
				t.Fatal(err)
			}
			want := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+test.wantMaterial))
			if response.Material != want || response.ResourceVersion == "" {
				t.Fatalf("credential response = %#v", response)
			}
		})
	}
}

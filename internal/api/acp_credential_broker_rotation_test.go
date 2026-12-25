package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	"github.com/orka-agents/orka/internal/workspacecredential"
)

const (
	brokerRotationSecretName = "git-publish"
	brokerRotationSecretUID  = types.UID("git-publish-uid")
	brokerRotationTokenOne   = "publish-token-one"
	brokerRotationTokenTwo   = "publish-token-two"
)

var (
	brokerRotationAuthority      = "sha256:" + strings.Repeat("c", 64)
	brokerRotationOtherAuthority = "sha256:" + strings.Repeat("d", 64)
	brokerRotationKey            = []byte(strings.Repeat("f", 32))
)

type secretReadFailure struct {
	client.Reader
}

func (r secretReadFailure) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, ok := object.(*corev1.Secret); ok {
		return errors.New("transient API failure")
	}
	return r.Reader.Get(ctx, key, object, options...)
}

func brokerRotationSecret(uid types.UID, token, authority string) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: brokerRotationSecretName, UID: uid},
		Data:       map[string][]byte{defaultWorkspaceCredentialKey: []byte(token)},
	}
	if authority != "" {
		secret.Annotations = map[string]string{workspacecredential.AuthorityAnnotation: authority}
		secret.Data[workspacecredential.AuthorityBindingKey] = []byte(workspacecredential.AuthorityBinding(
			string(uid), defaultWorkspaceCredentialKey, authority, []byte(token),
		))
	}
	return secret
}

func callPublisherCredentialBrokerRaw(
	t *testing.T,
	server *Server,
	publisherToken string,
	request publisherservice.CredentialMaterialRequest,
) (int, []byte) {
	t.Helper()
	server.installACPArtifactAuthorizationBroker()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	httpRequest := httptest.NewRequest(http.MethodPost, publisherservice.CredentialBrokerPath, bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Authorization", "Bearer "+publisherToken)
	httpResponse, err := server.app.Test(httpRequest, testRequestConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer httpResponse.Body.Close() //nolint:errcheck
	var buffer bytes.Buffer
	if _, err := buffer.ReadFrom(httpResponse.Body); err != nil {
		t.Fatal(err)
	}
	return httpResponse.StatusCode, buffer.Bytes()
}

//nolint:gocyclo // The table keeps every publication-time authority rule and its broker response together.
func TestPublisherCredentialBrokerVerifiesFrozenAuthorityAtPublication(t *testing.T) {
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
	for _, test := range []struct {
		name         string
		secret       *corev1.Secret
		legacy       bool
		mutate       func(*testing.T, client.Client)
		failReads    bool
		noKey        bool
		dataKey      string
		referenceKey string
		wantStatus   int
		wantCode     string
		wantMaterial string
	}{
		{
			name: "unchanged", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority),
			wantStatus: http.StatusOK, wantMaterial: brokerRotationTokenOne,
		},
		{
			name: "same value re-applied", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, ""),
			mutate:     rotate(brokerRotationTokenOne, ""),
			wantStatus: http.StatusOK, wantMaterial: brokerRotationTokenOne,
		},
		{
			name: "same authority rotated after the run finished", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority),
			mutate:     rotate(brokerRotationTokenTwo, brokerRotationAuthority),
			wantStatus: http.StatusOK, wantMaterial: brokerRotationTokenTwo,
		},
		{
			name: "authority changed", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority),
			mutate:     rotate(brokerRotationTokenTwo, brokerRotationOtherAuthority),
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeAuthorityChanged,
		},
		{
			name: "rotated without an authority", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, ""),
			mutate:     rotate(brokerRotationTokenTwo, ""),
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "deleted", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority),
			mutate: func(t *testing.T, kubeClient client.Client) {
				if err := kubeClient.Delete(context.Background(), brokerRotationSecret(brokerRotationSecretUID, "", "")); err != nil {
					t.Fatal(err)
				}
			},
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeSecretMissing,
		},
		{
			name: "deleted and recreated", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority),
			mutate: func(t *testing.T, kubeClient client.Client) {
				if err := kubeClient.Delete(context.Background(), brokerRotationSecret(brokerRotationSecretUID, "", "")); err != nil {
					t.Fatal(err)
				}
				if err := kubeClient.Create(context.Background(), brokerRotationSecret("recreated-uid", brokerRotationTokenOne, brokerRotationAuthority)); err != nil {
					t.Fatal(err)
				}
			},
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeSecretReplaced,
		},
		{
			name: "legacy binding re-applied", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority), legacy: true,
			mutate:     rotate(brokerRotationTokenOne, brokerRotationAuthority),
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "fingerprint key unavailable", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, ""), noKey: true,
			wantStatus: http.StatusGone, wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "reserved binding key", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority),
			dataKey: workspacecredential.AuthorityBindingKey, wantStatus: http.StatusGone, wantCode: workspacecredential.CodeAuthorityUnverified,
		},
		{
			name: "token stored under password", secret: func() *corev1.Secret {
				secret := brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, "")
				secret.Data = map[string][]byte{"password": []byte(brokerRotationTokenOne)}
				return secret
			}(),
			dataKey: "password", referenceKey: defaultWorkspaceCredentialKey, wantStatus: http.StatusOK, wantMaterial: brokerRotationTokenOne,
		},
		{
			name: "read failure", secret: brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, brokerRotationAuthority), failReads: true,
			wantStatus: http.StatusServiceUnavailable, wantCode: workspacecredential.CodeBrokerUnavailable,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(test.secret).Build()
			queued := &corev1.Secret{}
			if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(test.secret), queued); err != nil {
				t.Fatal(err)
			}
			dataKey := defaultWorkspaceCredentialKey
			if test.dataKey != "" {
				dataKey = test.dataKey
			}
			frozen := workspacecredential.Freeze(brokerRotationKey, queued, "default", dataKey)
			binding := corev1alpha1.PromptCredentialBinding{
				Role: string(publisherservice.CredentialRoleTargetWrite), Namespace: "default",
				SecretName: brokerRotationSecretName, SecretKey: dataKey,
				SecretUID: string(queued.UID), ResourceVersion: queued.ResourceVersion,
			}
			if !test.legacy {
				binding.Scheme, binding.MaterialFingerprint, binding.Authority = frozen.Scheme, frozen.Fingerprint, frozen.Authority
			}
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "finished", UID: types.UID("finished-task-uid")},
				Spec: corev1alpha1.TaskSpec{Workspace: &corev1alpha1.WorkspaceConfig{
					Intent:                   corev1alpha1.WorkspaceIntentWrite,
					PublicationCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: brokerRotationSecretName, Key: cmp.Or(test.referenceKey, test.dataKey)},
				}},
				Status: corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{
					State: corev1alpha1.TaskExecutionStateSucceeded, Outcome: corev1alpha1.TaskExecutionOutcomeSucceeded,
					Attempt: 1, PromptID: "prompt", PublicationCredentialResourceVersion: queued.ResourceVersion,
				}},
			}
			publicationID := controller.ACPPublicationIDForTask(task)
			operationID := controller.ACPPublicationOperationID("publish", task)
			publication := &corev1alpha1.Publication{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "publication"},
				Spec:       corev1alpha1.PublicationSpec{ID: publicationID, TaskUID: string(task.UID)},
				Status:     corev1alpha1.PublicationStatus{State: corev1alpha1.PublicationControlState("Publishing")},
			}
			attempt := &corev1alpha1.PromptAttempt{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "attempt"},
				Spec: corev1alpha1.PromptAttemptSpec{
					TaskUID: string(task.UID), Attempt: 1, PromptID: "prompt",
					CredentialBindings: []corev1alpha1.PromptCredentialBinding{binding},
				},
			}
			effect := publisherEffectForTest("publish-credential-effect", "publisher.publish", publicationID, operationID)
			for _, object := range []client.Object{task, publication, attempt, effect} {
				if err := kubeClient.Create(context.Background(), object); err != nil {
					t.Fatal(err)
				}
			}
			if test.mutate != nil {
				test.mutate(t, kubeClient)
			}
			var reader client.Reader = kubeClient
			if test.failReads {
				reader = secretReadFailure{Reader: kubeClient}
			}
			key := brokerRotationKey
			if test.noKey {
				key = nil
			}
			server := &Server{
				app: fiber.New(), client: kubeClient,
				config: ServerConfig{
					APIReader: reader, ControllerEpochs: publisherEpochSourceForTest(),
					ExternalEffects:                   publisherEffectReaderForTest(effect),
					WorkspaceCredentialFingerprintKey: key,
				},
			}
			status, body := callPublisherCredentialBrokerRaw(t, server, publisherToken, publisherservice.CredentialMaterialRequest{
				ParentOperation: publisherservice.OperationPublicationPublish,
				Metadata: publisherservice.OperationMetadata{
					Namespace: "default", PublicationID: publicationID, OperationID: operationID,
				},
				Reference: publisherservice.CredentialReference{
					Name: brokerRotationSecretName, Kind: publisherservice.CredentialHTTPExtraHeader,
					Role: publisherservice.CredentialRoleTargetWrite,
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
				for _, secretDerived := range []string{brokerRotationTokenOne, brokerRotationTokenTwo, strings.TrimPrefix(frozen.Fingerprint, "hmac-sha256:")} {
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

func TestPublisherCredentialBrokerBranchRebaseReportsMissingAndUnavailable(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	publisherToken := strings.Repeat("p", 32)
	writeAPISecretFile(t, envWorkspacePublisherControllerTokenFile, "publisher-token", []byte(publisherToken))
	monitor := &corev1alpha1.RepositoryMonitor{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "monitor"},
		Spec: corev1alpha1.RepositoryMonitorSpec{
			PublicationCredentialRef: &corev1.LocalObjectReference{Name: brokerRotationSecretName},
		},
	}
	monitor.Spec.Repair.Enabled = true
	monitor.Spec.Repair.UpdateBranchStrategy = "rebase"
	effect := publisherEffectForTest("rebase-credential-effect", "publisher.branch-rebase", "rm-rebase-monitor", "rebase-operation")
	request := publisherservice.CredentialMaterialRequest{
		ParentOperation: publisherservice.OperationBranchRebase,
		Metadata:        publisherservice.OperationMetadata{Namespace: "default", PublicationID: "rm-rebase-monitor", OperationID: "rebase-operation"},
		Reference: publisherservice.CredentialReference{
			Name: brokerRotationSecretName, Kind: publisherservice.CredentialHTTPExtraHeader, Role: publisherservice.CredentialRoleTargetWrite,
		},
	}
	for _, test := range []struct {
		name       string
		objects    []client.Object
		failReads  bool
		wantStatus int
		wantCode   string
	}{
		{name: "missing", objects: []client.Object{monitor.DeepCopy(), effect.DeepCopy()}, wantStatus: http.StatusGone, wantCode: workspacecredential.CodeSecretMissing},
		{
			name:      "read failure",
			objects:   []client.Object{monitor.DeepCopy(), effect.DeepCopy(), brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, "")},
			failReads: true, wantStatus: http.StatusServiceUnavailable, wantCode: workspacecredential.CodeBrokerUnavailable,
		},
		{
			name:       "present",
			objects:    []client.Object{monitor.DeepCopy(), effect.DeepCopy(), brokerRotationSecret(brokerRotationSecretUID, brokerRotationTokenOne, "")},
			wantStatus: http.StatusOK,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(test.objects...).Build()
			var reader client.Reader = kubeClient
			if test.failReads {
				reader = secretReadFailure{Reader: kubeClient}
			}
			server := &Server{
				app: fiber.New(), client: kubeClient,
				config: ServerConfig{
					APIReader: reader, ControllerEpochs: publisherEpochSourceForTest(),
					ExternalEffects: publisherEffectReaderForTest(effect),
				},
			}
			status, body := callPublisherCredentialBrokerRaw(t, server, publisherToken, request)
			if status != test.wantStatus {
				t.Fatalf("status = %d body %s, want %d", status, body, test.wantStatus)
			}
			if test.wantCode == "" {
				return
			}
			var decoded map[string]string
			if err := json.Unmarshal(body, &decoded); err != nil || decoded[apiFieldError] != test.wantCode {
				t.Fatalf("body = %s, want code %q", body, test.wantCode)
			}
		})
	}
}

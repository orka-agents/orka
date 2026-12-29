package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/operatoraccess"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

const brokerAvailabilityToken = "publish-canary-token"

type brokerLookupFault struct {
	client.Reader
	call string
	err  error
}

func (r brokerLookupFault) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if r.call == fmt.Sprintf("Get %T", object) {
		return r.err
	}
	return r.Reader.Get(ctx, key, object, options...)
}

func (r brokerLookupFault) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	call := fmt.Sprintf("List %T", list)
	if metadata, ok := list.(*metav1.PartialObjectMetadataList); ok {
		call = "List *v1alpha1." + metadata.Kind
	}
	if r.call == call {
		return r.err
	}
	return r.Reader.List(ctx, list, options...)
}

type replacedTaskReader struct {
	client.Reader
}

func (r replacedTaskReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, object, options...)
	if task, ok := object.(*corev1alpha1.Task); ok {
		task.UID = "replacement-uid"
	}
	return err
}

func brokerAvailabilityScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1alpha1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func expectBrokerAnswer(t *testing.T, server *Server, bearer string, request publisherservice.CredentialMaterialRequest, wantStatus int, wantCode string) {
	t.Helper()
	status, body := callPublisherCredentialBrokerRaw(t, server, bearer, request)
	if status != wantStatus {
		t.Fatalf("status = %d body %s, want %d", status, body, wantStatus)
	}
	if wantStatus == http.StatusOK {
		return
	}
	var decoded map[string]string
	if err := json.Unmarshal(body, &decoded); err != nil || len(decoded) != 1 || decoded[apiFieldError] != wantCode {
		t.Fatalf("body = %s, want only code %q", body, wantCode)
	}
}

func TestPublisherCredentialBrokerSeparatesReadErrorsFromRefusals(t *testing.T) {
	scheme := brokerAvailabilityScheme(t)
	bearer := strings.Repeat("p", 32)
	writeAPISecretFile(t, envWorkspacePublisherControllerTokenFile, "publisher-token", []byte(bearer))
	outage := apierrors.NewServiceUnavailable("temporary API failure")
	missing := apierrors.NewNotFound(schema.GroupResource{Resource: "tasks"}, "finished")
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "finished", UID: "finished-task-uid"},
		Spec: corev1alpha1.TaskSpec{Workspace: &corev1alpha1.WorkspaceConfig{
			Intent:                   corev1alpha1.WorkspaceIntentWrite,
			PublicationCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "git-publish"},
		}},
		Status: corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateSucceeded, Outcome: corev1alpha1.TaskExecutionOutcomeSucceeded,
			Attempt: 1, PromptID: "prompt", PublicationCredentialResourceVersion: "11",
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
			CredentialBindings: []corev1alpha1.PromptCredentialBinding{{
				Role: "TargetWrite", Namespace: "default", SecretName: "git-publish", SecretKey: "token",
				SecretUID: "git-publish-uid", ResourceVersion: "11",
			}},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "git-publish", UID: "git-publish-uid", ResourceVersion: "11"},
		Data:       map[string][]byte{"token": []byte(brokerAvailabilityToken)},
	}
	effect := publisherEffectForTest("publish-effect", "publisher.publish", publicationID, operationID)
	request := publisherservice.CredentialMaterialRequest{
		ParentOperation: publisherservice.OperationPublicationPublish,
		Metadata:        publisherservice.OperationMetadata{Namespace: "default", PublicationID: publicationID, OperationID: operationID},
		Reference: publisherservice.CredentialReference{
			Name: "git-publish", Kind: publisherservice.CredentialHTTPExtraHeader, Role: publisherservice.CredentialRoleTargetWrite,
		},
	}
	failedEffects := externalEffectIdentityReaderFunc(func(context.Context, store.ExternalEffectIdentity) (*store.ExternalEffect, error) {
		return nil, outage
	})
	tainted := task.DeepCopy()
	tainted.Annotations = map[string]string{operatoraccess.TaintAnnotation: "true"}
	fault := func(call string, err error) func(client.Reader) client.Reader {
		return func(reader client.Reader) client.Reader {
			return brokerLookupFault{Reader: reader, call: call, err: err}
		}
	}
	const refused, unavailable = http.StatusForbidden, http.StatusServiceUnavailable
	for name, test := range map[string]struct {
		objects []client.Object
		reader  func(client.Reader) client.Reader
		epochs  ControllerEpochFenceSource
		effects store.ExternalEffectIdentityReader
		want    int
	}{
		"available":               {want: http.StatusOK},
		"Publication list fails":  {reader: fault("List *v1alpha1.PublicationList", outage), want: unavailable},
		"Task list fails":         {reader: fault("List *v1alpha1.TaskList", outage), want: unavailable},
		"taint read fails":        {reader: fault("Get *v1alpha1.Task", outage), want: unavailable},
		"attempt list fails":      {reader: fault("List *v1alpha1.PromptAttemptList", outage), want: unavailable},
		"epoch read fails":        {epochs: fixedControllerEpochFenceSource{err: outage}, want: unavailable},
		"effect read fails":       {effects: failedEffects, want: unavailable},
		"Publication missing":     {objects: []client.Object{task, attempt, secret}, want: refused},
		"Task missing":            {objects: []client.Object{publication, attempt, secret}, want: refused},
		"attempt missing":         {objects: []client.Object{task, publication, secret}, want: refused},
		"effect missing":          {effects: publisherEffectReaderForTest(), want: refused},
		"operator tainted":        {objects: []client.Object{tainted, publication, attempt, secret}, want: refused},
		"Task deleted meanwhile":  {reader: fault("Get *v1alpha1.Task", missing), want: refused},
		"Task replaced meanwhile": {reader: func(reader client.Reader) client.Reader { return replacedTaskReader{Reader: reader} }, want: refused},
	} {
		t.Run(name, func(t *testing.T) {
			objects := test.objects
			if objects == nil {
				objects = []client.Object{task, publication, attempt, secret}
			}
			copies := make([]client.Object, 0, len(objects))
			for _, object := range objects {
				copies = append(copies, object.DeepCopyObject().(client.Object))
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(copies...).Build()
			server := &Server{app: fiber.New(), client: kubeClient, config: ServerConfig{
				APIReader: kubeClient, ControllerEpochs: publisherEpochSourceForTest(), ExternalEffects: publisherEffectReaderForTest(effect),
			}}
			if test.reader != nil {
				server.config.APIReader = test.reader(kubeClient)
			}
			if test.epochs != nil {
				server.config.ControllerEpochs = test.epochs
			}
			if test.effects != nil {
				server.config.ExternalEffects = test.effects
			}
			code := apiErrorAuthorizationFailed
			if test.want == unavailable {
				code = workspacecredential.CodeBrokerUnavailable
			}
			expectBrokerAnswer(t, server, bearer, request, test.want, code)
		})
	}
}

func TestPublisherCredentialBrokerReportsTaskReadErrorsForEveryTaskOperation(t *testing.T) {
	scheme := brokerAvailabilityScheme(t)
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	outage := apierrors.NewServiceUnavailable("temporary API failure")
	for _, operation := range []publisherservice.Operation{
		publisherservice.OperationWorkspaceResolve, publisherservice.OperationWorkspacePrepare,
		publisherservice.OperationPublicationPreflight, publisherservice.OperationPullRequestComment,
	} {
		request := publisherservice.CredentialMaterialRequest{
			ParentOperation: operation,
			Metadata:        publisherservice.OperationMetadata{Namespace: "default", TaskID: "task-uid", PublicationID: "publication", OperationID: "operation"},
		}
		for _, failing := range []bool{true, false} {
			var reader client.Reader = kubeClient
			if failing {
				reader = brokerLookupFault{Reader: kubeClient, call: "List *v1alpha1.TaskList", err: outage}
			}
			server := &Server{client: kubeClient, config: ServerConfig{APIReader: reader}}
			_, _, _, _, err := server.authorizePublisherCredentialRequest(t.Context(), request)
			if err == nil {
				t.Fatalf("%s: authorized without a Task", operation)
			}
			if got := errors.Is(err, errPublisherArtifactAuthorizationUnavailable); got != failing {
				t.Errorf("%s: unavailable = %t with failing reads %t: %v", operation, got, failing, err)
			}
		}
	}
}

func TestPublisherCredentialBrokerBranchRebaseSeparatesReadErrorsFromRefusals(t *testing.T) {
	scheme := brokerAvailabilityScheme(t)
	bearer := strings.Repeat("p", 32)
	writeAPISecretFile(t, envWorkspacePublisherControllerTokenFile, "publisher-token", []byte(bearer))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	outage := apierrors.NewServiceUnavailable("temporary API failure")
	effect := publisherEffectForTest("rebase-effect", "publisher.branch-rebase", "rm-rebase-monitor", "rebase-operation")
	request := publisherservice.CredentialMaterialRequest{
		ParentOperation: publisherservice.OperationBranchRebase,
		Metadata:        publisherservice.OperationMetadata{Namespace: "default", PublicationID: "rm-rebase-monitor", OperationID: "rebase-operation"},
		Reference: publisherservice.CredentialReference{
			Name: "git-publish", Kind: publisherservice.CredentialHTTPExtraHeader, Role: publisherservice.CredentialRoleTargetWrite,
		},
	}
	for name, test := range map[string]struct {
		reader client.Reader
		epochs ControllerEpochFenceSource
		status int
		code   string
	}{
		"monitor read fails": {
			brokerLookupFault{Reader: kubeClient, call: "Get *v1alpha1.RepositoryMonitor", err: outage}, publisherEpochSourceForTest(),
			http.StatusServiceUnavailable, workspacecredential.CodeBrokerUnavailable,
		},
		"epoch read fails": {
			kubeClient, fixedControllerEpochFenceSource{err: outage},
			http.StatusServiceUnavailable, workspacecredential.CodeBrokerUnavailable,
		},
		"monitor missing": {kubeClient, publisherEpochSourceForTest(), http.StatusForbidden, apiErrorAuthorizationFailed},
	} {
		t.Run(name, func(t *testing.T) {
			server := &Server{app: fiber.New(), client: kubeClient, config: ServerConfig{
				APIReader: test.reader, ControllerEpochs: test.epochs, ExternalEffects: publisherEffectReaderForTest(effect),
			}}
			expectBrokerAnswer(t, server, bearer, request, test.status, test.code)
		})
	}
}

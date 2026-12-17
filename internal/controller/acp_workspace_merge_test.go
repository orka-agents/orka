package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
)

func TestBaseMergeRequiresBothCapabilities(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(r.URL.Query()["features"], publisherservice.BaseMergeFeature) {
			http.Error(w, "bad feature", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{Protocol: publisherservice.ProtocolVersion, BaseMerge: true})
	}))
	defer server.Close()
	pub, err := publisherservice.NewClient(publisherservice.ClientConfig{BaseURL: server.URL, BearerToken: bytes.Repeat([]byte("a"), 32), CapabilitySecret: bytes.Repeat([]byte("b"), publisherservice.MinSecretBytes)})
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: publicationCapabilityTestWorkspace()}}
	task.Spec.Workspace.MergeSHA = strings.Repeat("2", 40)
	queue := &TaskReconciler{Publisher: pub}
	if reason := queue.unavailableACPPublicationCapability(ctx, task, task); reason != "" {
		t.Fatal(reason)
	}
	modified := task.DeepCopy()
	modified.Spec.Workspace.MergeSHA = strings.Repeat("3", 40)
	if queue.unavailableACPPublicationCapability(ctx, task, modified) == "" {
		t.Fatal("changed merge parent accepted")
	}
	modified.Spec.Workspace.PublicationGitRepo = "https://github.com/example/fork.git"
	if validateACPWorkspacePreflight(modified) == nil {
		t.Fatal("fork merge accepted")
	}
	modified.Spec.Workspace.PublicationGitRepo = ""
	modified.Spec.Workspace.SubPath = "sub"
	if validateACPWorkspacePreflight(modified) == nil {
		t.Fatal("partial merge accepted")
	}
	d := &ACPDispatcher{Publisher: pub}
	caps := &harnessv2.CapabilitiesResponse{SupportsWorkspaceMerge: true}
	if d.workspaceMergeAvailable(ctx, nil) || d.workspaceMergeAvailable(ctx, &harnessv2.CapabilitiesResponse{}) || !d.workspaceMergeAvailable(ctx, caps) {
		t.Fatal("runtime or publisher merge capability ignored")
	}
	d.Publisher = nil
	if d.workspaceMergeAvailable(ctx, caps) {
		t.Fatal("publisher capability missing")
	}
	monitor := &RepositoryMonitorReconciler{}
	if _, err := monitor.createOrRecoverRepositoryMonitorRepairTask(ctx, nil, nil, &store.GitHubMutationRecord{}, task); err == nil {
		t.Fatal("monitor created a merge Task without confirming capabilities")
	}
}

type mergeMonitorRecords struct {
	store.RepositoryMonitorStore
	job      *store.RepairJob
	mutation *store.GitHubMutationRecord
}

func (m mergeMonitorRecords) GetRepairJob(context.Context, string, string) (*store.RepairJob, error) {
	return m.job, nil
}
func (m mergeMonitorRecords) GetGitHubMutationRecord(context.Context, string, string) (*store.GitHubMutationRecord, error) {
	return m.mutation, nil
}

func TestBaseMergeMonitorRequiresRecordedTask(t *testing.T) {
	w := publicationCapabilityTestWorkspace()
	w.MergeSHA = strings.Repeat("2", 40)
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "repair", UID: "original", OwnerReferences: []metav1.OwnerReference{{Controller: new(true), Kind: "RepositoryMonitor", Name: "monitor"}}, Annotations: map[string]string{repositoryMonitorIssueAnnotationCommandID: "command"}}, Spec: corev1alpha1.TaskSpec{Workspace: w}}
	records := mergeMonitorRecords{
		job:      &store.RepairJob{MonitorName: "monitor", TaskName: task.Name, HeadSHA: w.ExpectedRemoteSHA, BaseSHA: w.MergeSHA, BaseBranch: w.PRBaseBranch, Branch: w.PushBranch},
		mutation: &store.GitHubMutationRecord{RequestDigest: repositoryMonitorRepairTaskDigest(task)},
	}
	queue := &TaskReconciler{MonitorStore: records}
	if ok, err := queue.monitorMergeTaskRecorded(context.Background(), task); err != nil || !ok {
		t.Fatal("recorded task rejected")
	}
	task.UID = "replacement"
	if ok, err := queue.monitorMergeTaskRecorded(context.Background(), task); err != nil || ok {
		t.Fatal("replacement task accepted")
	}
}

type mergeReceiptStore struct {
	store.ResultStore
	store.PromptResultReceiptStore
	receipt *store.PromptResultReceipt
}

func (s mergeReceiptStore) GetPromptResultReceipt(context.Context, string) (*store.PromptResultReceipt, error) {
	return s.receipt, nil
}

func TestBaseMergeDeliberateEditsBoundToAttempt(t *testing.T) {
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "merge", Namespace: "default"}, Spec: corev1alpha1.TaskSpec{Workspace: publicationCapabilityTestWorkspace()}}
	task.Spec.Workspace.MergeSHA = strings.Repeat("2", 40)
	receipt := &store.PromptResultReceipt{AttemptID: "attempt", TaskName: task.Name, Namespace: task.Namespace, OperationID: acpSettlingOperationID(4), Data: []byte(`{"deliberateEdits":["new.txt"]}`)}
	digest, err := acpSettlingTransitionDigest(receipt.AttemptID, 4, receipt.Data)
	if err != nil {
		t.Fatal(err)
	}
	receipt.OperationDigest = digest
	d := &ACPDispatcher{ResultStore: mergeReceiptStore{receipt: receipt}}
	edits, err := d.mergeDeliberateEdits(context.Background(), task, receipt.AttemptID)
	if err != nil || !slices.Equal(edits, []string{"new.txt"}) {
		t.Fatalf("edits: %v, %v", edits, err)
	}
	receipt.Data = []byte(`{"deliberateEdits":["other"]}`)
	if _, err := d.mergeDeliberateEdits(context.Background(), task, receipt.AttemptID); err == nil {
		t.Fatal("tampered edit list accepted")
	}
}

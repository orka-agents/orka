package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
)

func mergeCapableTestPublisher(t *testing.T) *publisherservice.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(r.URL.Query()["features"], publisherservice.BaseMergeFeature) {
			http.Error(w, "bad feature", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{Protocol: publisherservice.ProtocolVersion, BaseMerge: true})
	}))
	t.Cleanup(server.Close)
	pub, err := publisherservice.NewClient(publisherservice.ClientConfig{BaseURL: server.URL, BearerToken: bytes.Repeat([]byte("a"), 32), CapabilitySecret: bytes.Repeat([]byte("b"), publisherservice.MinSecretBytes)})
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestMonitorBaseMergeActivatesPoolBeforeTask(t *testing.T) {
	ctx := context.Background()
	task := bindingTestTask()
	task.Spec.Workspace = publicationCapabilityTestWorkspace()
	task.Spec.Workspace.MergeSHA = strings.Repeat("2", 40)
	r, _ := newBindingTestReconciler(t, bindingTestAgent(), bindingTestNamespace())
	d := &ACPDispatcher{}
	probe := r.MonitorWorkspaceMergeProbe(d)
	pools := func(want int) []corev1alpha1.RuntimePool {
		t.Helper()
		list := &corev1alpha1.RuntimePoolList{}
		if err := r.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != want {
			t.Fatalf("got %d runtime pools, want %d", len(list.Items), want)
		}
		return list.Items
	}
	if probe(ctx, task) {
		t.Fatal("missing publisher accepted")
	}
	pools(0)
	d.Publisher = mergeCapableTestPublisher(t)
	r.ACPAdmissionGate = &ACPAdmissionGate{}
	r.ACPAdmissionGate.Close("draining", time.Now())
	if probe(ctx, task) {
		t.Fatal("merge accepted during drain")
	}
	pools(0)
	r.ACPAdmissionGate = nil
	if probe(ctx, task) {
		t.Fatal("cold pool accepted without a runtime capability")
	}
	pool := pools(1)[0]
	if pool.Spec.DesiredReplicas != 1 {
		t.Fatal("first repair did not request a runtime")
	}
	pool.Spec.DesiredReplicas = 0
	if err := r.Update(ctx, &pool); err != nil {
		t.Fatal(err)
	}
	r.ACPAdmissionGate = &ACPAdmissionGate{}
	r.ACPAdmissionGate.Close("draining", time.Now())
	if probe(ctx, task) || pools(1)[0].Spec.DesiredReplicas != 0 {
		t.Fatal("runtime pool woke up during drain")
	}
	r.ACPAdmissionGate = nil
	if probe(ctx, task) {
		t.Fatal("idle pool accepted without a runtime capability")
	}
	if got := pools(1)[0]; got.Name != pool.Name || got.Spec.DesiredReplicas != 1 {
		t.Fatal("idle pool was not reactivated")
	}
}

func TestBaseMergeRequiresBothCapabilities(t *testing.T) {
	ctx := context.Background()
	pub := mergeCapableTestPublisher(t)
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: publicationCapabilityTestWorkspace()}}
	task.Spec.Workspace.MergeSHA = strings.Repeat("2", 40)
	queue := &TaskReconciler{Publisher: pub}
	if reason, err := queue.unavailableACPPublicationCapability(ctx, task, task); reason != "" || err != nil {
		t.Fatal(reason)
	}
	modified := task.DeepCopy()
	modified.Spec.Workspace.MergeSHA = strings.Repeat("3", 40)
	if reason, err := queue.unavailableACPPublicationCapability(ctx, task, modified); reason == "" || err != nil {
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

func TestBaseMergeRefusesDisallowedConflictsBeforeSession(t *testing.T) {
	w := publicationCapabilityTestWorkspace()
	w.MergeSHA = strings.Repeat("2", 40)
	w.AllowedPaths = []string{"src/**/*.go"}
	merge := &harnessv2.WorkspaceMerge{
		Revision: w.MergeSHA, Conflicts: []string{"src/sub/valid.go", "docs/denied.md"},
		Artifact: harnessv2.ArtifactReference{Digest: testControlDigestForDispatcher("merge"), SizeBytes: 64, MediaType: artifactcap.MediaTypeWorkspaceTar},
	}
	server := newDispatcherPublisherServer(t, "", "", testControlDigestForDispatcher("bundle"), dispatcherPublisherServerOptions{workspaceMerge: merge})
	defer server.Close()
	pub, err := publisherservice.NewClient(publisherservice.ClientConfig{BaseURL: server.URL, BearerToken: bytes.Repeat([]byte("a"), 32), CapabilitySecret: bytes.Repeat([]byte("b"), publisherservice.MinSecretBytes)})
	if err != nil {
		t.Fatal(err)
	}
	control, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "merge.db"))
	defer closeStore()
	d := &ACPDispatcher{Store: control, Publisher: pub, ArtifactCapabilitySecret: bytes.Repeat([]byte("a"), artifactcap.MinSecretBytes)}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "merge", Namespace: "default", UID: "merge-task"},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: w},
		Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{PromptID: "merge-prompt"}},
	}
	now := time.Now().UTC()
	for _, reused := range []bool{false, true} {
		if _, err := d.prepareRuntimeWorkspace(context.Background(), task, fence, nil, now, reused); !errors.Is(err, errWorkspaceMergeConflictDenied) {
			t.Fatalf("reused=%v: expected rejection before artifact authorization, got %v", reused, err)
		}
	}
	w.AllowedPaths = append(w.AllowedPaths, "docs/*.md")
	if _, err := d.prepareRuntimeWorkspace(context.Background(), task, fence, nil, now, true); err != nil {
		t.Fatal(err)
	}
}

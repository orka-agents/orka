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
	"sync/atomic"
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
	return mergeTestPublisherStatus(t, http.StatusOK)
}

func mergeTestPublisherStatus(t *testing.T, status int) *publisherservice.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(r.URL.Query()["features"], publisherservice.BaseMergeFeature) {
			http.Error(w, "bad feature", http.StatusBadRequest)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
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

func TestBaseMergeCapabilityLookupFailures(t *testing.T) {
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: publicationCapabilityTestWorkspace()}}
	task.Spec.Workspace.MergeSHA = strings.Repeat("2", 40)
	caps := &harnessv2.CapabilitiesResponse{SupportsWorkspaceMerge: true}
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusForbidden} {
		pub := mergeTestPublisherStatus(t, status)
		queue := &TaskReconciler{Publisher: pub}
		d := &ACPDispatcher{Publisher: pub}
		message, queueErr := queue.unavailableACPPublicationCapability(t.Context(), task, task)
		available, dispatchErr := d.workspaceMergeAvailable(t.Context(), caps)
		retry := status != http.StatusForbidden
		if available || (queueErr != nil) != retry || (dispatchErr != nil) != retry || (message == "") != retry {
			t.Fatalf("wrong capability decision for HTTP %d", status)
		}
		regular := task.DeepCopy()
		regular.Spec.Workspace.MergeSHA = ""
		if reason, err := queue.unavailableACPPublicationCapability(t.Context(), regular, regular); err != nil || reason != "" {
			t.Fatal("ordinary task depended on merge capability discovery")
		}
	}
}

func TestBaseMergeRequiresBothCapabilities(t *testing.T) {
	ctx := context.Background()
	pub := mergeCapableTestPublisher(t)
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: publicationCapabilityTestWorkspace()}}
	task.Spec.Workspace.MergeSHA = strings.Repeat("2", 40)
	queue := &TaskReconciler{Publisher: pub}
	if reason, err := queue.unavailableACPPublicationCapability(ctx, task, task); err != nil || reason != "" {
		t.Fatal(reason)
	}
	modified := task.DeepCopy()
	modified.Spec.Workspace.MergeSHA = strings.Repeat("3", 40)
	if reason, err := queue.unavailableACPPublicationCapability(ctx, task, modified); err != nil || reason == "" {
		t.Fatal("changed merge parent accepted")
	}
	modified.Spec.Workspace.PushBranch = ""
	if validateACPWorkspacePreflight(modified) == nil {
		t.Fatal("implicit merge target accepted")
	}
	modified.Spec.Workspace.PushBranch = "feature"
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
	if ok, err := d.workspaceMergeAvailable(ctx, nil); err == nil || ok {
		t.Fatal("missing capabilities were not retried")
	}
	if ok, err := d.workspaceMergeAvailable(ctx, &harnessv2.CapabilitiesResponse{}); err != nil || ok {
		t.Fatal("runtime capability ignored")
	}
	if ok, err := d.workspaceMergeAvailable(ctx, caps); err != nil || !ok {
		t.Fatal("merge-capable runtime and publisher rejected")
	}
	d.Publisher = nil
	if ok, err := d.workspaceMergeAvailable(ctx, caps); err != nil || ok {
		t.Fatal("publisher capability missing")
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

func TestBaseMergeProbeOnlyAtAdmissionAndDispatch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{Protocol: publisherservice.ProtocolVersion, BaseMerge: true})
	}))
	t.Cleanup(server.Close)
	pub, err := publisherservice.NewClient(publisherservice.ClientConfig{BaseURL: server.URL, BearerToken: bytes.Repeat([]byte("a"), 32), CapabilitySecret: bytes.Repeat([]byte("b"), publisherservice.MinSecretBytes)})
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: publicationCapabilityTestWorkspace()}}
	task.Spec.Workspace.MergeSHA = strings.Repeat("2", 40)
	frozen := task.DeepCopy()
	queue := &TaskReconciler{Publisher: pub}
	check := func() {
		t.Helper()
		if reason, err := queue.unavailableACPPublicationCapability(t.Context(), frozen, task); err != nil || reason != "" {
			t.Fatalf("preflight: %s %v", reason, err)
		}
	}
	check()
	for _, state := range []corev1alpha1.TaskExecutionState{corev1alpha1.TaskExecutionStateQueued, corev1alpha1.TaskExecutionStateReserved} {
		task.Status.Execution = &corev1alpha1.TaskExecutionStatus{State: state}
		for range 12 {
			check()
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("queue made %d requests", calls.Load())
	}
	task.Spec.Workspace.MergeSHA = strings.Repeat("3", 40)
	if reason, err := queue.unavailableACPPublicationCapability(t.Context(), frozen, task); err != nil || reason == "" {
		t.Fatal("changed merge pin accepted")
	}
	d := &ACPDispatcher{Publisher: pub}
	if ok, err := d.workspaceMergeAvailable(t.Context(), &harnessv2.CapabilitiesResponse{SupportsWorkspaceMerge: true}); err != nil || !ok || calls.Load() != 2 {
		t.Fatal("missing dispatch recheck")
	}
}

func TestBaseMergeResolveOnlyMutableReferences(t *testing.T) {
	for _, tc := range []struct {
		name, ref       string
		merge, mismatch bool
		want            int32
	}{
		{"pinned", strings.Repeat("1", 40), true, false, 0},
		{"pinned-sha256", strings.Repeat("1", 64), true, false, 0},
		{"branch", "refs/heads/feature", true, false, 1},
		{"incorrect-pin", strings.Repeat("3", 40), true, true, 0},
		{"ordinary", strings.Repeat("1", 40), false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := publicationCapabilityTestWorkspace()
			w.Ref, w.Branch = tc.ref, ""
			if len(tc.ref) == 64 {
				w.ExpectedRemoteSHA = strings.Repeat("1", 64)
			}
			var calls atomic.Int32
			options := dispatcherPublisherServerOptions{resolvedBaselineOID: func() string { calls.Add(1); return w.ExpectedRemoteSHA }}
			if tc.merge {
				w.MergeSHA = strings.Repeat("2", len(w.ExpectedRemoteSHA))
				options.workspaceMerge = &harnessv2.WorkspaceMerge{Revision: w.MergeSHA, Artifact: harnessv2.ArtifactReference{Digest: testControlDigestForDispatcher("merge"), SizeBytes: 64, MediaType: artifactcap.MediaTypeWorkspaceTar}}
			}
			srv := newDispatcherPublisherServer(t, "", "", testControlDigestForDispatcher("bundle"), options)
			defer srv.Close()
			client, err := publisherservice.NewClient(publisherservice.ClientConfig{
				BaseURL: srv.URL, BearerToken: bytes.Repeat([]byte("a"), 32), CapabilitySecret: bytes.Repeat([]byte("b"), publisherservice.MinSecretBytes),
			})
			if err != nil {
				t.Fatal(err)
			}
			control, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "resolve.db"))
			defer closeStore()
			d := &ACPDispatcher{Store: control, Publisher: client, ArtifactCapabilitySecret: bytes.Repeat([]byte("a"), artifactcap.MinSecretBytes)}
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Name: "pin", Namespace: "default", UID: "pin-task"},
				Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: w},
				Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{PromptID: "pin-prompt"}},
			}
			for range 2 {
				prepared, err := d.prepareRuntimeWorkspace(t.Context(), task, fence, nil, time.Now().UTC(), true)
				if tc.mismatch {
					if _, ok := errors.AsType[*sessionBaselineMovedError](err); !ok {
						t.Errorf("wrong pin did not fail: %v", err)
					}
				} else if err != nil || prepared.baseline.Revision != w.ExpectedRemoteSHA || prepared.baseline.MergeRevision != w.MergeSHA {
					t.Fatalf("baseline after prepare: %v", err)
				}
			}
			effectID, err := (store.ExternalEffectIdentity{
				Kind: "workspace.prepare", Namespace: task.Namespace, AggregateID: string(task.UID), OperationID: "workspace-prepare-pin-prompt",
			}).CanonicalID()
			if err != nil {
				t.Fatal(err)
			}
			effect, err := control.GetExternalEffect(t.Context(), effectID)
			if tc.mismatch {
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatal("incorrect head reached workspace preparation")
				}
			} else if err != nil || effect == nil || effect.State != store.ExternalEffectSucceeded || effect.Attempts != 1 {
				t.Fatalf("expected one committed preparation on replay: %v", err)
			}
			if calls.Load() != tc.want {
				t.Errorf("resolve requests including replay = %d, want %d", calls.Load(), tc.want)
			}
		})
	}
}

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

type taskLookupAPI struct {
	tasks         int
	prompt        string
	getStatus     int
	listStatus    int
	liveUID       string
	fullTasks     atomic.Int64
	metadataPages atomic.Int64
}

func taskLookupUID(index int) string { return fmt.Sprintf("uid-%05d", index) }

func (a *taskLookupAPI) writeTask(w io.Writer, index int, uid string) {
	_, _ = fmt.Fprintf(w, `{"apiVersion":"core.orka.ai/v1alpha1","kind":"Task","metadata":{"namespace":"default","name":"task-%05d","uid":%q},"spec":{"type":"agent","prompt":"`, index, uid)
	_, _ = io.WriteString(w, a.prompt)
	_, _ = io.WriteString(w, `"}}`)
	a.fullTasks.Add(1)
}

func (a *taskLookupAPI) fail(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	reason := metav1.StatusReasonInternalError
	if status == http.StatusNotFound {
		reason = metav1.StatusReasonNotFound
	}
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusFailure, Reason: reason, Code: int32(status),
	})
}

func (a *taskLookupAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if name := path.Base(r.URL.Path); name != "tasks" {
		if a.getStatus != 0 {
			a.fail(w, a.getStatus)
			return
		}
		index, _ := strconv.Atoi(strings.TrimPrefix(name, "task-"))
		uid := taskLookupUID(index)
		if a.liveUID != "" {
			uid = a.liveUID
		}
		a.writeTask(w, index, uid)
		return
	}
	if a.listStatus != 0 {
		a.fail(w, a.listStatus)
		return
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("continue"))
	end := a.tasks
	if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 {
		end = min(start+limit, a.tasks)
	}
	next := ""
	if end < a.tasks {
		next = strconv.Itoa(end)
	}
	if strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") {
		a.metadataPages.Add(1)
		page := metav1.PartialObjectMetadataList{
			TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList"}, ListMeta: metav1.ListMeta{Continue: next},
		}
		for i := start; i < end; i++ {
			page.Items = append(page.Items, metav1.PartialObjectMetadata{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("task-%05d", i), UID: types.UID(taskLookupUID(i))},
			})
		}
		_ = json.NewEncoder(w).Encode(page)
		return
	}
	_, _ = fmt.Fprintf(w, `{"apiVersion":"core.orka.ai/v1alpha1","kind":"TaskList","metadata":{"continue":%q},"items":[`, next)
	for i := start; i < end; i++ {
		if i > start {
			_, _ = io.WriteString(w, ",")
		}
		a.writeTask(w, i, taskLookupUID(i))
	}
	_, _ = io.WriteString(w, "]}")
}

func newTaskLookupReader(t testing.TB, api *taskLookupAPI) client.Reader {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1alpha1.GroupVersion.WithKind("Task"), meta.RESTScopeNamespace)
	reader, err := client.New(&rest.Config{Host: server.URL, QPS: -1}, client.Options{Scheme: scheme, Mapper: mapper})
	require.NoError(t, err)
	return reader
}

func listTaskByUID(ctx context.Context, reader client.Reader, namespace, uid string) (*corev1alpha1.Task, error) {
	var tasks corev1alpha1.TaskList
	if err := reader.List(ctx, &tasks, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	for i := range tasks.Items {
		if string(tasks.Items[i].UID) == uid {
			return tasks.Items[i].DeepCopy(), nil
		}
	}
	return nil, fmt.Errorf("%w: Task", errPublisherAuthorizationObjectNotFound)
}

func TestFindTaskByUIDReadsOneFullTask(t *testing.T) {
	t.Parallel()
	api := &taskLookupAPI{tasks: 2*taskUIDLookupPageSize + 1, prompt: "review the change"}
	reader := newTaskLookupReader(t, api)
	for _, test := range []struct{ index, pages int }{{0, 1}, {taskUIDLookupPageSize, 2}, {api.tasks - 1, 3}} {
		want, err := listTaskByUID(t.Context(), reader, "default", taskLookupUID(test.index))
		require.NoError(t, err)
		api.fullTasks.Store(0)
		api.metadataPages.Store(0)
		got, err := findTaskByUIDWithReader(t.Context(), reader, "default", taskLookupUID(test.index))
		require.NoError(t, err)
		require.Equal(t, want.ObjectMeta, got.ObjectMeta)
		require.Equal(t, want.Spec, got.Spec)
		require.Equal(t, want.Status, got.Status)
		require.EqualValues(t, 1, api.fullTasks.Load())
		require.EqualValues(t, test.pages, api.metadataPages.Load())
	}
}

func TestFindTaskByUIDFailsClosed(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		api     *taskLookupAPI
		uid     string
		missing bool
	}{
		"unknown UID":                   {api: &taskLookupAPI{tasks: 3}, uid: "absent", missing: true},
		"no Tasks":                      {api: &taskLookupAPI{}, uid: taskLookupUID(0), missing: true},
		"deleted after the list":        {api: &taskLookupAPI{tasks: 3, getStatus: http.StatusNotFound}, uid: taskLookupUID(1), missing: true},
		"name reused by another Task":   {api: &taskLookupAPI{tasks: 3, liveUID: "replacement"}, uid: taskLookupUID(1), missing: true},
		"list failure is not a miss":    {api: &taskLookupAPI{tasks: 3, listStatus: http.StatusInternalServerError}, uid: taskLookupUID(1)},
		"live read failure is not miss": {api: &taskLookupAPI{tasks: 3, getStatus: http.StatusInternalServerError}, uid: taskLookupUID(1)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task, err := findTaskByUIDWithReader(t.Context(), newTaskLookupReader(t, test.api), "default", test.uid)
			require.Nil(t, task)
			if test.missing {
				require.ErrorIs(t, err, errPublisherAuthorizationObjectNotFound)
				return
			}
			require.NotErrorIs(t, err, errPublisherAuthorizationObjectNotFound)
			require.True(t, apierrors.IsInternalError(err), "error = %v", err)
		})
	}
}

func BenchmarkFindTaskByUID(b *testing.B) {
	for _, tasks := range []int{10, 1300, 5000} {
		api := &taskLookupAPI{tasks: tasks, prompt: strings.Repeat("x", 84<<10)}
		reader := newTaskLookupReader(b, api)
		uid := taskLookupUID(tasks - 1)
		for name, find := range map[string]func(context.Context, client.Reader, string, string) (*corev1alpha1.Task, error){
			"full-list": listTaskByUID, "metadata": findTaskByUIDWithReader,
		} {
			b.Run(fmt.Sprintf("tasks=%d/%s", tasks, name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := find(b.Context(), reader, "default", uid); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

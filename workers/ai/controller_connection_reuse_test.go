package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestControllerCallsReuseOneConnection(t *testing.T) {
	var connections atomic.Int32
	controller := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/tasks/default/parent/children/child/requester-stamp" {
			_, _ = w.Write([]byte(`{"sealed":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":"ok"}`))
	}))
	controller.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	controller.Start()
	t.Cleanup(controller.Close)
	t.Setenv(workerenv.ControllerURL, controller.URL)
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.TaskName, "parent")
	t.Setenv(workerenv.ServiceAccountTokenPath, "")
	t.Setenv(workerenv.ServiceAccountToken, "sa-token")

	tool := &corev1alpha1.Tool{ObjectMeta: metav1.ObjectMeta{Name: "lookup"}}
	child := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "child"},
		Spec:       corev1alpha1.TaskSpec{RequestedBy: &corev1alpha1.RequestedBy{}},
	}
	for range 3 {
		if _, err := executeConnectorToolViaController(t.Context(), nil, tool, nil, "", ""); err != nil {
			t.Fatal(err)
		}
		if err := sealChildTaskViaController(t.Context(), nil, child); err != nil {
			t.Fatal(err)
		}
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("six controller calls opened %d connections, want 1", got)
	}
}

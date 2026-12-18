package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	configapi "k8s.io/client-go/tools/clientcmd/api"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type binary struct {
	*trial
	path string
}

func (b binary) command(t *testing.T, cfg *rest.Config, args ...string) *exec.Cmd {
	t.Helper()
	config, err := clientcmd.Write(configapi.Config{
		CurrentContext: "trial",
		Contexts:       map[string]*configapi.Context{"trial": {Cluster: "trial", AuthInfo: "caller"}},
		Clusters:       map[string]*configapi.Cluster{"trial": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData}},
		AuthInfos:      map[string]*configapi.AuthInfo{"caller": {Token: cfg.BearerToken}},
	})
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), b.path, args...)
	cmd.Env = []string{"KUBECONFIG=/dev/stdin", "ORKA_SERVER=" + b.api.Server, "ORKA_NAMESPACE=" + testNamespace}
	if args[0] == serveCommand {
		cmd.Env = append(cmd.Env, "ORKA_TOKEN="+b.api.Token)
	}
	cmd.Stdin = bytes.NewReader(config)
	return cmd
}

func (b binary) start(t *testing.T, files ...string) func() {
	t.Helper()
	cmd := b.command(t, b.config, append([]string{serveCommand}, files...)...)
	var logs bytes.Buffer
	cmd.Stderr = &logs
	require.NoError(t, cmd.Start())
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Signal(os.Interrupt)
		err := cmd.Wait()
		require.NoError(t, err, logs.String())
	}
	t.Cleanup(stop)
	return stop
}

func TestStandaloneController(t *testing.T) {
	b := binary{trial: newTrial(t), path: filepath.Join(t.TempDir(), "workflow-controller")}
	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", b.path, ".").CombinedOutput()
	require.NoError(t, err, string(out))
	const file = "../examples/dependabot.yaml"
	gate := filepath.Join(t.TempDir(), "gate.yaml")
	require.NoError(t, os.WriteFile(gate, []byte(`steps:
  - name: plan
    approval: Ready?
  - name: followup
    needs: [plan]
    task: {type: container, image: fixture}`), 0600))
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: testNamespace, Name: "demo"}}
	stop := b.start(t, file)
	out, err = b.command(t, b.authorConfig, "submit", file, req.Name).CombinedOutput()
	require.NoError(t, err, string(out))
	p := b.step(t, req, "inspect-update", "Running")
	old := b.read(t, req)
	stop()
	b.finish(t, p, "ok")
	stop = b.start(t, file, gate)
	b.finish(t, b.step(t, req, "required-checks", "Running"), `{"subject":"demo-revision-2","verdict":"Complete"}`)
	b.step(t, req, "review", "AwaitingApproval")
	version := b.read(t, req).GetResourceVersion()
	out, err = b.command(t, b.config, "approve", file, req.Name, "review", old.GetResourceVersion()).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "workflow changed")
	out, err = b.command(t, b.authorConfig, "approve", file, req.Name, "review", version).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "forbidden")
	out, err = b.command(t, b.config, "approve", file, req.Name, "review", version).CombinedOutput()
	require.NoError(t, err, string(out))
	state := b.state(t, req)
	require.Equal(t, "Succeeded", state.Phase)
	require.Equal(t, b.operator, state.Steps["review"].DecidedBy)
	require.EqualValues(t, 2, b.creates.Load())

	changed := b.read(t, req)
	require.NoError(t, unstructured.SetNestedField(changed.Object, "other.yaml", "spec", "template"))
	require.True(t, apierrors.IsInvalid(b.tasks.Update(t.Context(), changed)))
	other := filepath.Join(t.TempDir(), filepath.Base(file))
	modified := strings.Replace(example(t, "dependabot"), "demo-revision-2", "other-revision", 1)
	require.NoError(t, os.WriteFile(other, []byte(modified), 0600))
	req.Name = "unregistered"
	out, err = b.command(t, b.authorConfig, "submit", other, req.Name).CombinedOutput()
	require.NoError(t, err, string(out))
	require.Eventually(t, func() bool {
		obj := workflowObject()
		if b.client.Get(t.Context(), req.NamespacedName, obj) != nil {
			return false
		}
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		return phase == "Rejected"
	}, 10*time.Second, 50*time.Millisecond)
	require.EqualValues(t, 2, b.creates.Load())
	for _, op := range []string{"decline", "approve"} {
		req.Name = "gate-" + op
		out, err = b.command(t, b.authorConfig, "submit", gate, req.Name).CombinedOutput()
		require.NoError(t, err, string(out))
		b.step(t, req, "plan", "AwaitingApproval")
		version = b.read(t, req).GetResourceVersion()
		out, err = b.command(t, b.config, op, gate, req.Name, "plan", version).CombinedOutput()
		require.NoError(t, err, string(out))
		if op == "decline" {
			require.Equal(t, "Declined", b.state(t, req).Phase)
		} else {
			b.step(t, req, "followup", "Running")
		}
	}
	stop()
	require.EqualValues(t, 3, b.creates.Load())
}

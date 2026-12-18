package runner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDefinition(t *testing.T) {
	for _, invalid := range []string{
		"[]",
		"[{name: a, approval: confirm, needs: [missing]}]",
		"[{name: a, approval: confirm, needs: [b]}, {name: b, approval: confirm, needs: [a]}]",
		"[{name: a, approval: confirm}, {name: a, approval: confirm}]",
		"[{name: a, task: {type: container, image: img}, approval: confirm}]",
		"[{name: a, task: {type: ai}}]",
		"[{name: a, task: {type: container, image: img, schedule: hourly}}]",
		"[{name: a, approval: confirm, need: [b]}]",
		"[{name: a, waitUntil: {interval: 0s, timeout: 1m, subject: app, probe: {type: container, image: img}}}]",
		"[{name: a, approval: confirm}]\n---\nsteps: []",
	} {
		_, err := (Client{}).Compile([]byte("steps: " + invalid))
		require.Error(t, err, invalid)
	}
	tpl, err := (Client{}).Compile([]byte(`steps:
  - name: second
    needs: [first]
    task: {type: agent, agentRef: {name: coder}, prompt: check}
  - name: first
    task: {type: ai, agentRef: {name: planner}, prompt: plan}`))
	require.NoError(t, err)
	require.Equal(t, "first", tpl.order[0].Name)
}

type fixture struct {
	sync.Mutex
	t            *testing.T
	path, file   string
	api          Client
	tasks        map[string]*remoteTask
	loseResponse bool
	result       string
}

func newFixture(t *testing.T, file string) *fixture {
	t.Helper()
	f := &fixture{t: t, path: filepath.Join(t.TempDir(), "run"), file: "../../examples/" + file + ".yaml", tasks: map[string]*remoteTask{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	f.api = Client{Server: server.URL, Namespace: "testing"}
	return f
}

func (f *fixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.Lock()
	defer f.Unlock()
	const path = "/api/v1/tasks"
	if req.Method == http.MethodPost && req.URL.Path == path {
		var submission struct {
			Name, Namespace string
			Annotations     map[string]string
			Spec            taskSpec
		}
		if json.NewDecoder(req.Body).Decode(&submission) != nil || submission.Namespace != "testing" ||
			submission.Annotations[SubmissionKey] == "" || submission.Spec.validate() != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if f.tasks[submission.Name] != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		r := &remoteTask{Spec: submission.Spec}
		r.Metadata.Name, r.Metadata.Namespace = submission.Name, submission.Namespace
		r.Metadata.Annotations = submission.Annotations
		r.Metadata.UID = fmt.Sprint(len(f.tasks) + 1)
		r.Status.Phase = running
		f.tasks[submission.Name] = r
		if f.loseResponse {
			f.loseResponse = false
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(r)
		return
	}
	suffix := strings.TrimPrefix(req.URL.Path, path+"/")
	task := f.tasks[strings.TrimSuffix(suffix, "/result")]
	if task == nil || req.Method != http.MethodGet || req.URL.Query().Get("namespace") != "testing" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if strings.HasSuffix(suffix, "/result") {
		if req.URL.Query().Get("uid") != task.Metadata.UID {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"result": f.result})
		return
	}
	_ = json.NewEncoder(w).Encode(task)
}

func (f *fixture) finish(name string) {
	f.t.Helper()
	f.Lock()
	defer f.Unlock()
	for id, task := range f.tasks {
		if strings.HasPrefix(id, "wf-"+name+"-") && task.Status.Phase == running {
			task.Status.Phase = succeeded
			return
		}
	}
	f.t.Fatalf("no running Task for %s", name)
}

func (f *fixture) count() int {
	f.Lock()
	defer f.Unlock()
	return len(f.tasks)
}

func (f *fixture) cmd(op string, steps ...string) error {
	return Execute(f.t.Context(), f.api, append([]string{op, f.file, f.path}, steps...), true)
}

func (f *fixture) state() Checkpoint {
	f.t.Helper()
	var state Checkpoint
	data, err := os.ReadFile(filepath.Join(f.path, stateFile))
	require.NoError(f.t, err)
	require.NoError(f.t, json.Unmarshal(data, &state))
	return state
}

func TestMSRCParallelJoinAndPartialRollout(t *testing.T) {
	f := newFixture(t, "msrc")
	f.result = `{"subject":"demo-v2","verdict":"Pending"}`
	require.NoError(t, f.cmd("start"))
	require.Error(t, f.cmd("start"))
	require.Error(t, f.cmd("approve", "accept-plan"))
	f.finish("triage")
	require.NoError(t, f.cmd("resume"))
	require.Equal(t, approval, f.state().Steps["accept-plan"].Phase)
	require.NoError(t, f.cmd("approve", "accept-plan"))
	require.Error(t, f.cmd("approve", "accept-plan"))
	require.Equal(t, 3, f.count())
	f.finish("upstream-release")
	require.NoError(t, f.cmd("resume"))
	require.Equal(t, 3, f.count())
	f.finish("downstream-handoff")
	require.NoError(t, f.cmd("resume"))
	f.finish("global-rollout")
	require.NoError(t, f.cmd("resume"))
	require.Error(t, f.cmd("approve", "closeout"))
	require.NoError(t, f.cmd("resume"))
	require.Equal(t, 4, f.count())
	state := f.state()
	require.Equal(t, waiting, state.Steps["global-rollout"].Phase)
	require.Equal(t, pending, state.Steps["closeout"].Phase)
}

func TestDependabotApproval(t *testing.T) {
	for _, decision := range []string{"approve", "decline"} {
		t.Run(decision, func(t *testing.T) {
			f := newFixture(t, "dependabot")
			f.result = `{"subject":"demo-revision-2","verdict":"Complete"}`
			require.NoError(t, f.cmd("start"))
			f.finish("inspect-update")
			require.NoError(t, f.cmd("resume"))
			f.finish("required-checks")
			require.NoError(t, f.cmd("resume"))
			err := f.cmd(decision, "review")
			if decision == "approve" {
				require.NoError(t, err)
				require.NoError(t, f.cmd("resume"))
			} else {
				require.ErrorContains(t, err, declined)
				require.ErrorContains(t, f.cmd("resume"), declined)
			}
			p := f.state().Steps["review"]
			require.NotEmpty(t, p.DecidedBy)
			require.False(t, p.DecidedAt.IsZero())
			require.Equal(t, 2, f.count())
		})
	}
}

func TestRecoverCreateAndVerifyIdentity(t *testing.T) {
	f := newFixture(t, "dependabot")
	f.loseResponse = true
	require.ErrorContains(t, f.cmd("start"), "502")
	require.NoError(t, f.cmd("resume"))
	require.Equal(t, 1, f.count())
	ref := f.state().Steps["inspect-update"].Task
	require.NotEmpty(t, ref.UID)
	f.Lock()
	f.tasks[ref.Name].Metadata.UID = "different"
	f.Unlock()
	require.ErrorContains(t, f.cmd("resume"), "different identity")
	f.api.Namespace = "elsewhere"
	require.ErrorContains(t, f.cmd("resume"), "changed")
}

func TestProbeCoalescesAndExpires(t *testing.T) {
	f := newFixture(t, "dependabot")
	tick := time.Now()
	dir, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = dir.Close() }()
	data := []byte(`steps:
  - {name: plan, approval: "Continue?"}
  - {name: followup, needs: [plan], task: {type: container, image: fixture}}
  - name: verify
    waitUntil:
      subject: current
      interval: 30m
      timeout: 24h
      probe: {type: container, image: fixture}`)
	tpl, err := f.api.Compile(data)
	require.NoError(t, err)
	advance := func(start bool) *Progress {
		r, err := tpl.Open(fileStore{dir: dir, start: start})
		require.NoError(t, err)
		r.now = func() time.Time { return tick }
		if !start && !tick.Before(r.Steps["verify"].Deadline) {
			require.NoError(t, r.Decide(t.Context(), "plan", true, "operator"))
		}
		require.NoError(t, r.Advance(t.Context()))
		require.Equal(t, pending, r.Steps["followup"].Phase)
		return r.Steps["verify"]
	}
	deadline := advance(true).Deadline
	for i, result := range []string{`{"subject":"old","verdict":"Complete"}`, "not evidence"} {
		f.Lock()
		f.result = result
		f.Unlock()
		f.finish("verify")
		require.Equal(t, waiting, advance(false).Phase)
		tick = tick.Add(6 * time.Hour)
		require.Equal(t, running, advance(false).Phase)
		require.Equal(t, i+2, f.count())
	}
	tick = deadline
	require.Equal(t, timedOut, advance(false).Phase)
	require.Equal(t, 3, f.count())
}

func TestUncertainTaskNeverAdvancesOrRetries(t *testing.T) {
	f := newFixture(t, "dependabot")
	require.NoError(t, f.cmd("start"))
	ref := f.state().Steps["inspect-update"].Task
	f.Lock()
	task := f.tasks[ref.Name]
	task.Status.Phase = failed
	task.Status.Execution.Outcome = unknown
	f.Unlock()
	require.ErrorContains(t, f.cmd("resume"), unknown)
	require.ErrorContains(t, f.cmd("resume"), unknown)
	require.Equal(t, pending, f.state().Steps["required-checks"].Phase)
	require.Equal(t, 1, f.count())
}

func TestRefuseForeignTaskOnConflict(t *testing.T) {
	f := newFixture(t, "msrc")
	f.loseResponse = true
	require.ErrorContains(t, f.cmd("start"), "502")
	ref := f.state().Steps["triage"].Task
	f.Lock()
	image := f.tasks[ref.Name].Spec.Image
	f.tasks[ref.Name].Spec.Image = "unexpected"
	f.Unlock()
	require.ErrorContains(t, f.cmd("resume"), "different identity")
	require.Empty(t, f.state().Steps["triage"].Task.UID)
	f.Lock()
	f.tasks[ref.Name].Spec.Image = image
	delete(f.tasks[ref.Name].Metadata.Annotations, SubmissionKey)
	f.Unlock()
	require.ErrorContains(t, f.cmd("resume"), "different identity")
}

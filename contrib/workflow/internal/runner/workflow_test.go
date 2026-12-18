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
		_, err := parse([]byte("steps: " + invalid))
		require.Error(t, err, invalid)
	}
	steps, err := parse([]byte(`steps:
  - name: second
    needs: [first]
    task: {type: agent, agentRef: {name: coder}, prompt: check}
  - name: first
    task: {type: ai, agentRef: {name: planner}, prompt: plan}`))
	require.NoError(t, err)
	require.Equal(t, "first", steps[0].Name)
}

type fixture struct {
	sync.Mutex
	api          Client
	tasks        map[string]*remoteTask
	loseResponse bool
	result       string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{tasks: map[string]*remoteTask{}}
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
			submission.Annotations[submissionKey] == "" || submission.Spec.validate() != nil {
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

func (f *fixture) finish(t *testing.T, name string) {
	t.Helper()
	f.Lock()
	defer f.Unlock()
	for id, task := range f.tasks {
		if strings.HasPrefix(id, "wf-"+name+"-") && task.Status.Phase == running {
			task.Status.Phase = succeeded
			return
		}
	}
	t.Fatalf("no running Task for %s", name)
}

func (f *fixture) count() int {
	f.Lock()
	defer f.Unlock()
	return len(f.tasks)
}

func readRun(t *testing.T, path string) Run {
	t.Helper()
	var r Run
	data, err := os.ReadFile(filepath.Join(path, stateFile))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &r))
	return r
}

func TestMSRCParallelJoinAndPartialRollout(t *testing.T) {
	f := newFixture(t)
	f.result = `{"subject":"demo-v2","verdict":"Pending"}`
	path := filepath.Join(t.TempDir(), "run")
	cmd := func(action string, step ...string) error {
		return Execute(t.Context(), f.api, append([]string{action, "../../examples/msrc.yaml", path}, step...), true)
	}
	require.NoError(t, cmd("start"))
	require.Error(t, cmd("start"))
	require.Error(t, cmd("approve", "accept-plan"))
	f.finish(t, "triage")
	require.NoError(t, cmd("resume"))
	require.Equal(t, approval, readRun(t, path).Steps["accept-plan"].Phase)
	require.NoError(t, cmd("approve", "accept-plan"))
	require.Error(t, cmd("approve", "accept-plan"))
	require.Equal(t, 3, f.count())
	f.finish(t, "upstream-release")
	require.NoError(t, cmd("resume"))
	require.Equal(t, 3, f.count())
	f.finish(t, "downstream-handoff")
	require.NoError(t, cmd("resume"))
	f.finish(t, "global-rollout")
	require.NoError(t, cmd("resume"))
	require.Error(t, cmd("approve", "closeout"))
	require.NoError(t, cmd("resume"))
	require.Equal(t, 4, f.count())
	state := readRun(t, path)
	require.Equal(t, waiting, state.Steps["global-rollout"].Phase)
	require.Equal(t, pending, state.Steps["closeout"].Phase)
}

func TestDependabotApproval(t *testing.T) {
	for _, decision := range []string{"approve", "decline"} {
		t.Run(decision, func(t *testing.T) {
			f := newFixture(t)
			f.result = `{"subject":"demo-revision-2","verdict":"Complete"}`
			path := filepath.Join(t.TempDir(), "run")
			cmd := func(op string, step ...string) error {
				return Execute(t.Context(), f.api, append([]string{op, "../../examples/dependabot.yaml", path}, step...), true)
			}
			require.NoError(t, cmd("start"))
			f.finish(t, "inspect-update")
			require.NoError(t, cmd("resume"))
			f.finish(t, "required-checks")
			require.NoError(t, cmd("resume"))
			err := cmd(decision, "review")
			if decision == "approve" {
				require.NoError(t, err)
				require.NoError(t, cmd("resume"))
			} else {
				require.ErrorContains(t, err, declined)
				require.ErrorContains(t, cmd("resume"), declined)
			}
			p := readRun(t, path).Steps["review"]
			require.NotEmpty(t, p.DecidedBy)
			require.False(t, p.DecidedAt.IsZero())
			require.Equal(t, 2, f.count())
		})
	}
}

func TestRecoverCreateAndVerifyIdentity(t *testing.T) {
	f := newFixture(t)
	f.loseResponse = true
	path := filepath.Join(t.TempDir(), "run")
	cmd := func(op string) error {
		return Execute(t.Context(), f.api, []string{op, "../../examples/dependabot.yaml", path}, true)
	}
	require.ErrorContains(t, cmd("start"), "502")
	require.NoError(t, cmd("resume"))
	require.Equal(t, 1, f.count())
	ref := readRun(t, path).Steps["inspect-update"].Task
	require.NotEmpty(t, ref.UID)
	f.Lock()
	f.tasks[ref.Name].Metadata.UID = "different"
	f.Unlock()
	require.ErrorContains(t, cmd("resume"), "different identity")
	f.api.Namespace = "elsewhere"
	require.ErrorContains(t, cmd("resume"), "changed")
}

func TestProbeCoalescesAndExpires(t *testing.T) {
	f := newFixture(t)
	tick := time.Now()
	dir, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = dir.Close() }()
	data := []byte(`steps:
  - name: verify
    waitUntil:
      subject: current
      interval: 30m
      timeout: 24h
      probe: {type: container, image: fixture}`)
	steps, err := parse(data)
	require.NoError(t, err)
	Advance := func(start bool) *Progress {
		r := Run{order: steps, api: f.api, store: fileStore{dir: dir, start: start}, now: func() time.Time { return tick }}
		require.NoError(t, r.load(t.Context(), data))
		require.NoError(t, r.Advance(t.Context()))
		return r.Steps["verify"]
	}
	deadline := Advance(true).Deadline
	for i, result := range []string{`{"subject":"old","verdict":"Complete"}`, "not evidence"} {
		f.Lock()
		f.result = result
		f.Unlock()
		f.finish(t, "verify")
		require.Equal(t, waiting, Advance(false).Phase)
		tick = tick.Add(6 * time.Hour)
		require.Equal(t, running, Advance(false).Phase)
		require.Equal(t, i+2, f.count())
	}
	tick = deadline
	require.Equal(t, timedOut, Advance(false).Phase)
	require.Equal(t, 3, f.count())
}

func TestUncertainTaskNeverAdvancesOrRetries(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(t.TempDir(), "run")
	cmd := func(op string) error {
		return Execute(t.Context(), f.api, []string{op, "../../examples/dependabot.yaml", path}, true)
	}
	require.NoError(t, cmd("start"))
	ref := readRun(t, path).Steps["inspect-update"].Task
	f.Lock()
	task := f.tasks[ref.Name]
	task.Status.Phase = failed
	task.Status.Execution.Outcome = unknown
	f.Unlock()
	require.ErrorContains(t, cmd("resume"), unknown)
	require.ErrorContains(t, cmd("resume"), unknown)
	require.Equal(t, pending, readRun(t, path).Steps["required-checks"].Phase)
	require.Equal(t, 1, f.count())
}

func TestRefuseForeignTaskOnConflict(t *testing.T) {
	f := newFixture(t)
	f.loseResponse = true
	path := filepath.Join(t.TempDir(), "run")
	args := []string{"start", "../../examples/msrc.yaml", path}
	require.ErrorContains(t, Execute(t.Context(), f.api, args, true), "502")
	ref := readRun(t, path).Steps["triage"].Task
	f.Lock()
	image := f.tasks[ref.Name].Spec.Image
	f.tasks[ref.Name].Spec.Image = "unexpected"
	f.Unlock()
	args[0] = "resume"
	require.ErrorContains(t, Execute(t.Context(), f.api, args, true), "different identity")
	require.Empty(t, readRun(t, path).Steps["triage"].Task.UID)
	f.Lock()
	f.tasks[ref.Name].Spec.Image = image
	delete(f.tasks[ref.Name].Metadata.Annotations, submissionKey)
	f.Unlock()
	require.ErrorContains(t, Execute(t.Context(), f.api, args, true), "different identity")
}

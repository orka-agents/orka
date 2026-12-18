package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"
)

const (
	RunLabel      = "workflow.orka.ai/run-id"
	SubmissionKey = "workflow.orka.ai/submission"
)

type Client struct {
	Server, Namespace, Token string
}

func (a Client) Validate() error {
	u, err := url.Parse(a.Server)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || a.Namespace == "" {
		return errors.New("set ORKA_SERVER to the controller URL and ORKA_NAMESPACE to the target namespace")
	}
	local := u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"
	if u.Scheme != "https" && (!local || u.Scheme != "http") {
		return errors.New("ORKA_SERVER requires HTTPS except on loopback")
	}
	return nil
}

type taskRef struct {
	Name       string `json:"name"`
	Submission string `json:"submission"`
	UID        string `json:"uid,omitempty"`
}

func (t taskSpec) matches(other taskSpec) bool {
	return t.Type == other.Type && t.Image == other.Image && slices.Equal(t.Command, other.Command) &&
		slices.Equal(t.Args, other.Args) && reflect.DeepEqual(t.AgentRef, other.AgentRef) && t.Prompt == other.Prompt
}

type remoteTask struct {
	Spec     taskSpec `json:"spec"`
	Metadata struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		UID         string            `json:"uid"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Status struct {
		Phase     string    `json:"phase"`
		Wait      *struct{} `json:"wait"`
		Execution struct {
			Outcome string `json:"outcome"`
		} `json:"execution"`
	} `json:"status"`
}

var httpClient = http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (a Client) request(ctx context.Context, method, suffix string, body []byte, out any) (int, error) {
	endpoint := strings.TrimRight(a.Server, "/") + "/api/v1/tasks" + suffix
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	if a.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d", method, req.URL.Path, resp.StatusCode)
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func (a Client) task(ctx context.Context, runID string, ref *taskRef, spec taskSpec) (string, error) {
	var task remoteTask
	if ref.UID == "" {
		body, err := json.Marshal(map[string]any{
			"name": ref.Name, "namespace": a.Namespace, "spec": spec,
			"annotations": map[string]string{SubmissionKey: ref.Submission},
			"metadata":    map[string]any{"labels": map[string]string{RunLabel: runID}},
		})
		if err != nil {
			return "", err
		}
		code, err := a.request(ctx, http.MethodPost, "", body, &task)
		if err != nil && code != http.StatusConflict {
			return "", err
		}
	}
	if task.Metadata.UID == "" {
		suffix := "/" + url.PathEscape(ref.Name) + "?namespace=" + url.QueryEscape(a.Namespace)
		if _, err := a.request(ctx, http.MethodGet, suffix, nil, &task); err != nil {
			return "", err
		}
	}
	m := task.Metadata
	if !spec.matches(task.Spec) || m.Name != ref.Name || m.Namespace != a.Namespace ||
		m.Annotations[SubmissionKey] != ref.Submission || m.UID == "" || (ref.UID != "" && m.UID != ref.UID) {
		return "", errors.New("refusing a Task with different identity")
	}
	ref.UID = m.UID
	if task.Status.Execution.Outcome == unknown {
		return unknown, nil
	}
	if task.Status.Wait != nil {
		return "", errors.New("parked Tasks are unsupported")
	}
	return task.Status.Phase, nil
}

func (a Client) verdict(ctx context.Context, ref *taskRef, subject string) (string, error) {
	var response struct {
		Result string `json:"result"`
	}
	q := url.Values{"namespace": {a.Namespace}, "uid": {ref.UID}}
	path := "/" + url.PathEscape(ref.Name) + "/result?" + q.Encode()
	code, err := a.request(ctx, http.MethodGet, path, nil, &response)
	if code == http.StatusNotFound {
		return pending, nil
	}
	if err != nil {
		return "", err
	}
	var evidence struct {
		Subject string `json:"subject"`
		Verdict string `json:"verdict"`
	}
	if json.Unmarshal([]byte(response.Result), &evidence) != nil || evidence.Subject != subject {
		return pending, nil
	}
	switch evidence.Verdict {
	case "Complete":
		return succeeded, nil
	case failed:
		return failed, nil
	default:
		return pending, nil
	}
}

package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type definition struct {
	Steps []step `yaml:"steps"`
}

type step struct {
	Name     string    `yaml:"name"`
	Needs    []string  `yaml:"needs"`
	Task     *taskSpec `yaml:"task"`
	Approval string    `yaml:"approval"`
	Wait     *waitSpec `yaml:"waitUntil"`
}

type waitSpec struct {
	Subject  string        `yaml:"subject"`
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
	Probe    taskSpec      `yaml:"probe"`
}

type taskSpec struct {
	Type     string    `yaml:"type" json:"type"`
	Image    string    `yaml:"image" json:"image,omitempty"`
	Command  []string  `yaml:"command" json:"command,omitempty"`
	Args     []string  `yaml:"args" json:"args,omitempty"`
	AgentRef *agentRef `yaml:"agentRef" json:"agentRef,omitempty"`
	Prompt   string    `yaml:"prompt" json:"prompt,omitempty"`
}

type agentRef struct {
	Name string `yaml:"name" json:"name"`
}

func (t taskSpec) validate() error {
	switch t.Type {
	case "container":
		if strings.TrimSpace(t.Image) == "" || t.AgentRef != nil || t.Prompt != "" {
			return errors.New("container requires an image and no agent fields")
		}
	case "ai", "agent":
		if t.AgentRef == nil || strings.TrimSpace(t.AgentRef.Name) == "" || strings.TrimSpace(t.Prompt) == "" {
			return errors.New("ai and agent require agentRef.name and prompt")
		}
		if t.Image != "" || len(t.Command)+len(t.Args) > 0 {
			return errors.New("unexpected container fields")
		}
	default:
		return errors.New("task type must be container, ai or agent")
	}
	return nil
}

func (s step) validate() error {
	switch {
	case s.Task != nil && s.Approval == "" && s.Wait == nil:
		return s.Task.validate()
	case s.Task == nil && strings.TrimSpace(s.Approval) != "" && s.Wait == nil:
		return nil
	case s.Task == nil && s.Approval == "" && s.Wait != nil:
		w := s.Wait
		if w.Interval <= 0 || w.Timeout <= 0 || strings.TrimSpace(w.Subject) == "" || w.Probe.Type != "container" {
			return errors.New("waitUntil requires a subject, positive interval and timeout, and a container probe")
		}
		return w.Probe.validate()
	default:
		return errors.New("specify exactly one of task, approval or waitUntil")
	}
}

var stepName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,22}$`)

func parse(data []byte) ([]step, error) {
	var d definition
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&d); err != nil {
		return nil, fmt.Errorf("decode workflow: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF || len(d.Steps) == 0 || len(d.Steps) > 32 {
		return nil, errors.New("expected one workflow with 1–32 steps")
	}
	steps := map[string]step{}
	for _, s := range d.Steps {
		if !stepName.MatchString(s.Name) || steps[s.Name].Name != "" {
			return nil, fmt.Errorf("invalid or duplicate step name %q", s.Name)
		}
		if err := s.validate(); err != nil {
			return nil, fmt.Errorf("step %s: %w", s.Name, err)
		}
		steps[s.Name] = s
	}
	var ordered []step
	visited := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if done, ok := visited[name]; ok {
			if !done {
				return fmt.Errorf("dependency cycle at %q", name)
			}
			return nil
		}
		s, ok := steps[name]
		if !ok {
			return fmt.Errorf("unknown dependency %q", name)
		}
		visited[name] = false
		for _, dep := range s.Needs {
			if err := visit(dep); err != nil {
				return err
			}
		}
		ordered = append(ordered, s)
		visited[name] = true
		return nil
	}
	for _, s := range d.Steps {
		if err := visit(s.Name); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	pending   = "Pending"
	running   = "Running"
	waiting   = "Waiting"
	approval  = "AwaitingApproval"
	approved  = "Approved"
	declined  = "Declined"
	succeeded = "Succeeded"
	failed    = "Failed"
	unknown   = "OutcomeUnknown"
	timedOut  = "TimedOut"
)

type progress struct {
	Phase     string    `json:"phase"`
	Task      taskRef   `json:"task,omitzero"`
	Deadline  time.Time `json:"deadline,omitzero"`
	Next      time.Time `json:"next,omitzero"`
	DecidedAt time.Time `json:"decidedAt,omitzero"`
	DecidedBy string    `json:"decidedBy,omitempty"`
}

func (p progress) valid(s step) bool {
	switch p.Phase {
	case pending:
		return p.Task.Name == ""
	case approval, approved, declined:
		return s.Approval != ""
	case waiting:
		return s.Wait != nil && !p.Next.IsZero() && !p.Deadline.IsZero()
	case running, succeeded:
		return s.Approval == "" && p.Task.Name != "" && p.Task.Submission != "" && (s.Wait == nil || !p.Deadline.IsZero())
	default:
		return stopped(p.Phase)
	}
}

type run struct {
	Digest string               `json:"digest"`
	Steps  map[string]*progress `json:"steps"`

	order []step
	api   api
	dir   *os.File
	now   func() time.Time
}

func (r *run) decide(name string, accept bool) error {
	p := r.Steps[name]
	phase, _ := r.status()
	if phase != approval || p == nil || p.Phase != approval {
		return fmt.Errorf("step %q is not awaiting a decision", name)
	}
	p.Phase = declined
	if accept {
		p.Phase = approved
	}
	p.DecidedAt = r.now().UTC()
	p.DecidedBy = fmt.Sprintf("uid:%d", os.Getuid())
	return r.save()
}

func (r *run) ready(s step) bool {
	for _, name := range s.Needs {
		switch r.Steps[name].Phase {
		case succeeded, approved:
		default:
			return false
		}
	}
	return true
}

func (r *run) check(ctx context.Context, s step, p *progress) error {
	now := r.now()
	if !p.Deadline.IsZero() && !now.Before(p.Deadline) {
		p.Phase = timedOut
		return nil
	}
	if s.Approval != "" {
		p.Phase = approval
		return nil
	}
	spec := s.Task
	if s.Wait != nil {
		spec = &s.Wait.Probe
		if p.Deadline.IsZero() {
			p.Deadline = now.Add(s.Wait.Timeout)
		}
	}
	if p.Phase == pending || p.Phase == waiting {
		p.Next = time.Time{}
		p.Phase = running
		p.Task = taskRef{Name: "wf-" + s.Name + "-" + strings.ToLower(rand.Text()), Submission: rand.Text()}
		if err := r.save(); err != nil {
			return err
		}
	}
	phase, err := r.api.task(ctx, &p.Task, *spec)
	if err != nil {
		return err
	}
	switch phase {
	case "", pending, running, "Finalizing":
		return nil
	case failed, "Cancelled", unknown:
		p.Phase = phase
	case succeeded:
		if s.Wait == nil {
			p.Phase = succeeded
			return nil
		}
		return r.probe(ctx, s.Wait, p)
	default:
		return errors.New("unexpected Task phase")
	}
	return nil
}

func (r *run) probe(ctx context.Context, w *waitSpec, p *progress) error {
	verdict, err := r.api.verdict(ctx, &p.Task, w.Subject)
	if err != nil {
		return err
	}
	now := r.now()
	switch {
	case !now.Before(p.Deadline):
		p.Phase = timedOut
	case verdict == pending:
		p.Phase = waiting
		p.Next = now.Add(w.Interval)
		if p.Next.After(p.Deadline) {
			p.Next = p.Deadline
		}
	default:
		p.Phase = verdict
	}
	return nil
}

func (r *run) advance(ctx context.Context) error {
	for _, s := range r.order {
		p := r.Steps[s.Name]
		if p.Phase != pending && p.Phase != running && p.Phase != waiting {
			continue
		}
		if !r.ready(s) || r.now().Before(p.Next) {
			continue
		}
		before := *p
		checkErr := r.check(ctx, s, p)
		if *p != before {
			if err := r.save(); err != nil {
				return err
			}
		}
		if checkErr != nil {
			return fmt.Errorf("%s: %w", s.Name, checkErr)
		}
		if stopped(p.Phase) {
			break
		}
	}
	return nil
}

func stopped(phase string) bool {
	switch phase {
	case failed, "Cancelled", declined, unknown, timedOut:
		return true
	}
	return false
}

func (r *run) status() (string, time.Time) {
	phase := succeeded
	var next time.Time
	for _, s := range r.order {
		p := r.Steps[s.Name]
		if stopped(p.Phase) {
			return p.Phase, time.Time{}
		}
		var due time.Time
		switch p.Phase {
		case approval:
			phase = approval
		case waiting:
			due = p.Next
		case running:
			due = r.now().Add(2 * time.Second)
			if !p.Deadline.IsZero() && due.After(p.Deadline) {
				due = p.Deadline
			}
		case pending:
			if r.ready(s) {
				due = r.now()
			}
		}
		if !due.IsZero() && (next.IsZero() || due.Before(next)) {
			next = due
		}
	}
	if phase != approval && !next.IsZero() {
		phase = running
	}
	return phase, next
}

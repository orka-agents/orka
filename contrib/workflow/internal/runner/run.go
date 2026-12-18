package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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

type Progress struct {
	Phase     string    `json:"phase"`
	Attempt   int64     `json:"attempt,omitempty"`
	Task      taskRef   `json:"task,omitzero"`
	Deadline  time.Time `json:"deadline,omitzero"`
	Next      time.Time `json:"next,omitzero"`
	DecidedAt time.Time `json:"decidedAt,omitzero"`
	DecidedBy string    `json:"decidedBy,omitempty"`
}

func (p Progress) valid(s step) bool {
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

type Checkpoint struct {
	ID     string               `json:"id"`
	Phase  string               `json:"phase"`
	Digest string               `json:"digest"`
	Steps  map[string]*Progress `json:"steps"`
}

type Store interface {
	Load() (Checkpoint, error)
	Save(context.Context, Checkpoint) error
}

type Run struct {
	Checkpoint
	order []step
	api   Client
	store Store
	now   func() time.Time
}

func Open(ctx context.Context, data []byte, api Client, store Store) (*Run, error) {
	if err := api.Validate(); err != nil {
		return nil, err
	}
	order, err := parse(data)
	if err != nil {
		return nil, err
	}
	r := &Run{order: order, api: api, store: store, now: time.Now}
	if err := r.load(ctx, data); err != nil {
		return nil, err
	}
	return r, nil
}

func Validate(data []byte) error {
	_, err := parse(data)
	return err
}

func (r *Run) load(ctx context.Context, data []byte) error {
	state, err := r.store.Load()
	if err != nil {
		return err
	}
	if state.ID == "" {
		return errors.New("missing workflow identity")
	}
	r.Checkpoint = state
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00", r.api.Server, r.api.Namespace)
	_, _ = h.Write(data)
	digest := fmt.Sprintf("%x", h.Sum(nil))
	if r.Digest == "" && r.Steps == nil {
		r.Digest = digest
		r.Steps = make(map[string]*Progress, len(r.order))
		for _, s := range r.order {
			r.Steps[s.Name] = &Progress{Phase: pending}
		}
		return r.save(ctx)
	}
	if r.Digest != digest {
		return errors.New("workflow, controller or namespace changed; refusing to resume")
	}
	for _, s := range r.order {
		p := r.Steps[s.Name]
		if p == nil || !p.valid(s) {
			return errors.New("invalid run state")
		}
	}
	return nil
}

func (r *Run) save(ctx context.Context) error {
	r.Phase, _ = r.Status()
	return r.store.Save(ctx, r.Checkpoint)
}

func (r *Run) Decide(ctx context.Context, name string, accept bool, actor string) error {
	p := r.Steps[name]
	phase, _ := r.Status()
	if phase != approval || p == nil || p.Phase != approval || actor == "" {
		return fmt.Errorf("step %q is not awaiting a decision from this actor", name)
	}
	p.Phase = declined
	if accept {
		p.Phase = approved
	}
	p.DecidedAt = r.now().UTC()
	p.DecidedBy = actor
	return r.save(ctx)
}

func (r *Run) reference(name string, attempt int64) taskRef {
	key := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d", r.ID, name, attempt))
	submission := sha256.Sum256(append(key[:], r.Digest...))
	return taskRef{Name: fmt.Sprintf("wf-%s-%x", name, key[:16]), Submission: fmt.Sprintf("%x", submission)}
}

func (r *Run) ready(s step) bool {
	for _, name := range s.Needs {
		switch r.Steps[name].Phase {
		case succeeded, approved:
		default:
			return false
		}
	}
	return true
}

func (r *Run) check(ctx context.Context, s step, p *Progress) error {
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
		p.Attempt++
		p.Task = r.reference(s.Name, p.Attempt)
	}
	if p.Task.UID == "" {
		if err := r.save(ctx); err != nil {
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

func (r *Run) probe(ctx context.Context, w *waitSpec, p *Progress) error {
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

func (r *Run) Advance(ctx context.Context) error {
	if phase, _ := r.Status(); stopped(phase) {
		return nil
	}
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
		if *p != before && (checkErr == nil || p.Task.UID != "") {
			if err := r.save(ctx); err != nil {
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

func (r *Run) Status() (string, time.Time) {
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

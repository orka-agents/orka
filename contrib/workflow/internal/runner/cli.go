package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const stateFile = "run.json"
const startCommand = "start"
const approveCommand = "approve"
const statusCommand = "status"

type fileStore struct {
	dir   *os.File
	start bool
}

func (f fileStore) Save(_ context.Context, state Checkpoint) error {
	file, err := os.CreateTemp(f.dir.Name(), ".save-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	err = enc.Encode(state)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), filepath.Join(f.dir.Name(), stateFile)); err != nil {
		return err
	}
	return f.dir.Sync()
}

func (f fileStore) Load() (Checkpoint, error) {
	if f.start {
		return Checkpoint{ID: rand.Text()}, nil
	}
	data, err := os.ReadFile(filepath.Join(f.dir.Name(), stateFile))
	if err != nil {
		return Checkpoint{}, err
	}
	var state Checkpoint
	if err = json.Unmarshal(data, &state); err != nil {
		return Checkpoint{}, err
	}
	if state.Digest == "" {
		return Checkpoint{}, errors.New("missing workflow digest")
	}
	if state.ID == "" {
		state.ID = rand.Text()
	}
	return state, nil
}

func (r *Run) summary() string {
	var out strings.Builder
	for _, s := range r.order {
		p := r.Steps[s.Name]
		detail := p.Task.Name
		switch p.Phase {
		case approval:
			detail = s.Approval
		case waiting:
			detail += " next: " + p.Next.Format(time.RFC3339)
		}
		fmt.Fprintf(&out, "%-23s %-17s%s\n", s.Name, p.Phase, detail)
	}
	fmt.Fprintln(&out, "Workflow:", r.Phase)
	return out.String()
}

func (r *Run) drive(ctx context.Context, once bool) error {
	previous := ""
	for {
		if err := r.Advance(ctx); err != nil {
			return err
		}
		if output := r.summary(); output != previous {
			fmt.Print(output)
			previous = output
		}
		phase, next := r.Status()
		if stopped(phase) {
			return fmt.Errorf("workflow stopped: %s", phase)
		}
		if once || phase != running {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(next.Sub(r.now())):
		}
	}
}

const Usage = "usage: workflow [-once] start|resume|status|approve|decline FILE RUN_DIR [STEP]"

func Execute(ctx context.Context, a Client, args []string, once bool) error {
	arity := map[string]int{startCommand: 3, "resume": 3, statusCommand: 3, approveCommand: 4, "decline": 4}
	if len(args) == 0 || arity[args[0]] != len(args) {
		return errors.New(Usage)
	}
	op, file, path := args[0], args[1], args[2]
	if err := a.Validate(); err != nil {
		return err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	template, err := a.Compile(data)
	if err != nil {
		return err
	}
	if op == startCommand {
		if err = os.Mkdir(path, 0700); err != nil {
			return err
		}
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if op != statusCommand {
		if err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return fmt.Errorf("lock run directory: %w", err)
		}
	}
	r, err := template.Open(fileStore{dir: dir, start: op == startCommand})
	if err != nil {
		return err
	}
	switch op {
	case statusCommand:
		fmt.Print(r.summary())
		return nil
	case startCommand:
		err = r.save(ctx)
	case approveCommand, "decline":
		err = r.Decide(ctx, args[3], op == approveCommand, fmt.Sprintf("uid:%d", os.Getuid()))
	}
	if err != nil {
		return err
	}
	return r.drive(ctx, once)
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const stateFile = "run.json"
const startCommand = "start"
const statusCommand = "status"

func (r *run) save() error {
	file, err := os.CreateTemp(r.dir.Name(), ".save-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	err = enc.Encode(r)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(file.Name(), filepath.Join(r.dir.Name(), stateFile)); err != nil {
		return err
	}
	return r.dir.Sync()
}

func (r *run) load(data []byte, start bool) error {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00", r.api.server, r.api.namespace)
	_, _ = h.Write(data)
	digest := fmt.Sprintf("%x", h.Sum(nil))
	if start {
		r.Digest = digest
		r.Steps = make(map[string]*progress, len(r.order))
		for _, s := range r.order {
			r.Steps[s.Name] = &progress{Phase: pending}
		}
		return r.save()
	}
	b, err := os.ReadFile(filepath.Join(r.dir.Name(), stateFile))
	if err != nil {
		return err
	}
	if err = json.Unmarshal(b, r); err != nil {
		return err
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

func (r *run) summary() string {
	var out strings.Builder
	for _, s := range r.order {
		p := r.Steps[s.Name]
		fmt.Fprintf(&out, "%-23s %-17s", s.Name, p.Phase)
		if p.Task.Name != "" {
			fmt.Fprint(&out, p.Task.Name)
		}
		if p.Phase == approval {
			fmt.Fprint(&out, s.Approval)
		}
		if p.Phase == waiting {
			fmt.Fprintf(&out, " next: %s", p.Next.Format(time.RFC3339))
		}
		out.WriteByte('\n')
	}
	phase, _ := r.status()
	fmt.Fprintln(&out, "Workflow:", phase)
	return out.String()
}

func (r *run) drive(ctx context.Context, once bool) error {
	previous := ""
	for {
		phase, _ := r.status()
		if !stopped(phase) {
			if err := r.advance(ctx); err != nil {
				return err
			}
		}
		if output := r.summary(); output != previous {
			fmt.Print(output)
			previous = output
		}
		phase, next := r.status()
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

const usage = "usage: workflow [-once] start|resume|status|approve|decline FILE RUN_DIR [STEP]"

func execute(ctx context.Context, a api, args []string, once bool) error {
	if len(args) < 3 {
		return errors.New(usage)
	}
	op, file, path := args[0], args[1], args[2]
	switch op {
	case "approve", "decline":
		if len(args) != 4 {
			return errors.New(usage)
		}
	case startCommand, "resume", statusCommand:
		if len(args) != 3 {
			return errors.New(usage)
		}
	default:
		return errors.New(usage)
	}
	if err := a.validate(); err != nil {
		return err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	order, err := parse(data)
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
	r := run{order: order, api: a, dir: dir, now: time.Now}
	if err = r.load(data, op == startCommand); err != nil {
		return err
	}
	if op == statusCommand {
		fmt.Print(r.summary())
		return nil
	}
	if len(args) == 4 {
		if err = r.decide(args[3], op == "approve"); err != nil {
			return err
		}
	}
	return r.drive(ctx, once)
}

func main() {
	once := flag.Bool("once", false, "advance once without waiting for tasks or timers")
	flag.Usage = func() { fmt.Fprintln(os.Stderr, usage); flag.PrintDefaults() }
	flag.Parse()
	a := api{server: os.Getenv("ORKA_SERVER"), namespace: os.Getenv("ORKA_NAMESPACE"), token: os.Getenv("ORKA_TOKEN")}
	if err := execute(context.Background(), a, flag.Args(), *once); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

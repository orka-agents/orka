//go:build linux

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	pv "github.com/orka-agents/orka/internal/patchverification"
	"golang.org/x/sys/unix"
)

var errValidationPreparation = errors.New("isolated public-source preparation is unavailable")

const fullCheckoutEnabledValue = "true"

func runValidationSourcePreparation(ctx context.Context, args []string) error {
	err := prepareValidationSource(ctx, args, os.Stdout)
	return finishValidationPreparation(err, os.Stderr, writePreparationTermination)
}

func prepareValidationSource(ctx context.Context, args []string, output io.Writer) error {
	if len(args) != 1 || args[0] != "/input/request.json" {
		return pv.PreparationFailure(pv.PreparationInputDecode, pv.ErrEvidence)
	}
	if err := validationPreparationPreflight(); err != nil {
		return pv.PreparationFailure(pv.PreparationIsolation, err)
	}
	file, err := os.Open(args[0])
	if err != nil {
		return pv.PreparationFailure(pv.PreparationInputOpen, err)
	}
	input, readErr := pv.DecodePreparationInput(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return pv.PreparationFailure(pv.PreparationInputDecode, errors.Join(readErr, closeErr))
	}
	if input.TaskUID == "" || os.Getenv("ORKA_VALIDATION_TASK_UID") != input.TaskUID {
		return pv.PreparationFailure(pv.PreparationIdentity, pv.ErrBinding)
	}
	podUID := os.Getenv("ORKA_VALIDATION_POD_UID")
	if podUID == "" || len(podUID) > 128 || strings.ContainsAny(podUID, "\r\n\x00 ") {
		return pv.PreparationFailure(pv.PreparationIdentity, pv.ErrBinding)
	}
	fullCheckout := pv.IsFullCheckoutManifest(input.Manifest)
	if (fullCheckout && os.Getenv("ORKA_VALIDATION_FULL_CHECKOUT") != fullCheckoutEnabledValue) ||
		(!fullCheckout && os.Getenv("ORKA_VALIDATION_FULL_CHECKOUT") != "") {
		return pv.PreparationFailure(pv.PreparationIdentity, pv.ErrBinding)
	}
	prepBudget := 90 * time.Second
	if fullCheckout {
		prepBudget = 4 * time.Minute
	}
	operation, cancel := context.WithTimeout(ctx, prepBudget)
	defer cancel()
	report, err := pv.PrepareWorkerSource(operation, input, "/workspace", "/worker")
	if err != nil {
		return err
	}
	report.PodUID = podUID
	if err := pv.ValidatePreparationReport(input, *report); err != nil {
		return pv.PreparationFailure(pv.PreparationReportValidate, err)
	}
	return writePreparationReport(output, report)
}

func writePreparationReport(output io.Writer, report *pv.PreparationReport) error {
	content, err := json.Marshal(report)
	if err != nil {
		return pv.PreparationFailure(pv.PreparationReportEncode, err)
	}
	if len(content)+1 > pv.MaxPreparationReportBytes {
		return pv.PreparationFailure(pv.PreparationReportEncode, pv.ErrLimit)
	}
	content = append(content, '\n')
	n, err := output.Write(content)
	if err != nil {
		return pv.PreparationFailure(pv.PreparationReportWrite, err)
	}
	if n != len(content) {
		return pv.PreparationFailure(pv.PreparationReportWrite, io.ErrShortWrite)
	}
	return nil
}

func validationPreparationPreflight() error {
	return validationPreparationPolicy(true)
}

func validationPreparationPolicy(leader bool) error {
	if (leader && os.Getpid() != 1) || os.Getuid() != 1000 || os.Geteuid() != 1000 ||
		os.Getgid() != 1000 || os.Getegid() != 1000 {
		return unavailablePreparationPolicy(preparationIsolationIdentity)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return unavailablePreparationPolicy(preparationIsolationStatus)
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(string(status), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok {
			fields[key] = strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"CapEff", "CapPrm", "CapBnd", "CapInh", "CapAmb"} {
		if value, err := strconv.ParseUint(fields[key], 16, 64); err != nil || value != 0 {
			return unavailablePreparationPolicy(preparationIsolationCapabilities)
		}
	}
	if fields["NoNewPrivs"] != "1" || fields["Seccomp"] != "2" {
		return unavailablePreparationPolicy(preparationIsolationProcessSecurity)
	}
	fullCheckoutEnv := os.Getenv("ORKA_VALIDATION_FULL_CHECKOUT")
	if fullCheckoutEnv != "" && fullCheckoutEnv != fullCheckoutEnabledValue {
		return unavailablePreparationPolicy(preparationIsolationIdentity)
	}
	maxWorkspaceBytes := uint64(256 << 20)
	cgroupCheck := pv.CheckWorkerCgroupBounds
	if fullCheckoutEnv == fullCheckoutEnabledValue {
		maxWorkspaceBytes = 2 << 30
		cgroupCheck = pv.CheckWorkerSideCgroupBounds
	}
	var root, work unix.Statfs_t
	if unix.Statfs("/", &root) != nil || root.Flags&unix.ST_RDONLY == 0 ||
		unix.Statfs("/workspace", &work) != nil || work.Type != unix.TMPFS_MAGIC ||
		work.Bsize <= 0 || work.Blocks > maxWorkspaceBytes/uint64(work.Bsize) {
		return unavailablePreparationPolicy(preparationIsolationFilesystem)
	}
	if _, err := os.Lstat("/var/run/secrets/kubernetes.io/serviceaccount/token"); !os.IsNotExist(err) {
		return unavailablePreparationPolicy(preparationIsolationCredentials)
	}
	if err := cgroupCheck(); err != nil {
		return fmt.Errorf("%w: %w", errValidationPreparation, err)
	}
	return nil
}

func unavailablePreparationPolicy(reason preparationIsolationFailure) error {
	return fmt.Errorf("%w: %w", errValidationPreparation, reason)
}

func runValidationSideCheckout(ctx context.Context, args []string) error {
	if len(args) != 1 || args[0] != "/bundle/checkout.json" {
		return errValidationPreparation
	}
	if err := validationSideCheckoutPolicy(true); err != nil {
		return err
	}
	raw, err := os.ReadFile(args[0])
	if err != nil || len(raw) > pv.MaxPreparationInputBytes {
		return errValidationPreparation
	}
	var input pv.SideCheckoutInput
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		return errValidationPreparation
	}
	if input.TaskUID == "" || os.Getenv("ORKA_VALIDATION_TASK_UID") != input.TaskUID {
		return errValidationPreparation
	}
	var delta []byte
	if input.Side == pv.Patched {
		delta, err = readSideCheckoutDelta()
		if err != nil {
			return errValidationPreparation
		}
	}
	operation, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return pv.PrepareSideCheckout(operation, input, delta, "/workspace", "/src", "/worker")
}

func readSideCheckoutDelta() ([]byte, error) {
	if compressed, err := os.ReadFile("/bundle/delta.tar.gz"); err == nil {
		reader, gzErr := gzip.NewReader(bytes.NewReader(compressed))
		if gzErr != nil {
			return nil, gzErr
		}
		raw, readErr := io.ReadAll(io.LimitReader(reader, int64(pv.MaxPreparationDeltaBytes)+1))
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil || len(raw) == 0 || len(raw) > pv.MaxPreparationDeltaBytes {
			return nil, errValidationPreparation
		}
		return raw, nil
	}
	raw, err := os.ReadFile("/bundle/delta.tar")
	if err != nil || len(raw) == 0 || len(raw) > pv.MaxPreparationDeltaBytes {
		return nil, errValidationPreparation
	}
	return raw, nil
}

func validationSideCheckoutPolicy(leader bool) error {
	if (leader && os.Getpid() != 1) || os.Getuid() != 1000 || os.Geteuid() != 1000 ||
		os.Getgid() != 1000 || os.Getegid() != 1000 {
		return unavailablePreparationPolicy(preparationIsolationIdentity)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return unavailablePreparationPolicy(preparationIsolationStatus)
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(string(status), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok {
			fields[key] = strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"CapEff", "CapPrm", "CapBnd", "CapInh", "CapAmb"} {
		if value, err := strconv.ParseUint(fields[key], 16, 64); err != nil || value != 0 {
			return unavailablePreparationPolicy(preparationIsolationCapabilities)
		}
	}
	if fields["NoNewPrivs"] != "1" || fields["Seccomp"] != "2" {
		return unavailablePreparationPolicy(preparationIsolationProcessSecurity)
	}
	var root unix.Statfs_t
	if unix.Statfs("/", &root) != nil || root.Flags&unix.ST_RDONLY == 0 {
		return unavailablePreparationPolicy(preparationIsolationFilesystem)
	}
	if _, err := os.Lstat("/var/run/secrets/kubernetes.io/serviceaccount/token"); !os.IsNotExist(err) {
		return unavailablePreparationPolicy(preparationIsolationCredentials)
	}
	if err := pv.CheckWorkerSideCgroupBounds(); err != nil {
		return fmt.Errorf("%w: %w", errValidationPreparation, err)
	}
	return nil
}

func runBoundedValidationGit(args []string) error {
	if len(args) < 2 || args[0] != "/usr/bin/git" ||
		(validationPreparationPolicy(false) != nil && validationSideCheckoutPolicy(false) != nil) {
		return errValidationPreparation
	}
	const launcher = "/usr/local/libexec/orka-validation-git"
	if unix.Exec(launcher, append([]string{launcher}, args...), os.Environ()) != nil {
		return errValidationPreparation
	}
	return nil
}

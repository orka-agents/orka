//go:build linux

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	pv "github.com/orka-agents/orka/internal/patchverification"
)

func main() {
	os.Exit(workerMain())
}

func workerMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if len(os.Args) != 3 || os.Args[1] != "--input" || os.Args[2] != "/input/bundle.gz" {
		return 125
	}
	input, err := readInput(os.Args[2])
	if err != nil {
		return 125
	}
	podUID := os.Getenv("ORKA_VALIDATION_POD_UID")
	if !uidPattern.MatchString(podUID) {
		podUID = ""
	}
	if input.FullCheckout {
		checks, _, _, err := pv.ValidatePodSideInput(input)
		if err != nil {
			return 125
		}
		report := newSideReport(input, checks, podUID)
		runBoundSideInput(ctx, input, checks, &report)
		if writeReport(os.Stdout, report) != nil {
			return 125
		}
		return 0
	}
	check, err := pv.ValidatePodInput(input)
	if err != nil {
		return 125
	}
	report := newReport(input, podUID)
	runBoundInput(ctx, input, check, &report)
	if writeReport(os.Stdout, report) != nil {
		return 125
	}
	return 0
}

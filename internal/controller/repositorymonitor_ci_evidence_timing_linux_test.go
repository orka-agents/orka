package controller

import (
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func measureRepositoryMonitorEvidenceSanitizer(t *testing.T, input string) time.Duration {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var start, end unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &start); err != nil {
		t.Fatalf("read thread CPU clock before sanitizing: %v", err)
	}
	_, _ = repositoryMonitorEvidenceSanitizedLines(input, len(input))
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &end); err != nil {
		t.Fatalf("read thread CPU clock after sanitizing: %v", err)
	}
	return time.Duration(end.Nano() - start.Nano())
}

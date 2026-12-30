package api

import (
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr/funcr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

var capturedLogs struct {
	sync.Mutex
	active int
	lines  []string
}

func init() {
	logf.SetLogger(funcr.New(func(prefix, args string) {
		capturedLogs.Lock()
		defer capturedLogs.Unlock()
		if capturedLogs.active > 0 {
			capturedLogs.lines = append(capturedLogs.lines, prefix+" "+args)
		}
	}, funcr.Options{}))
}

func captureLogs(t *testing.T) func() string {
	t.Helper()
	capturedLogs.Lock()
	start := len(capturedLogs.lines)
	capturedLogs.active++
	capturedLogs.Unlock()
	t.Cleanup(func() {
		capturedLogs.Lock()
		defer capturedLogs.Unlock()
		if capturedLogs.active--; capturedLogs.active == 0 {
			capturedLogs.lines = nil
		}
	})
	return func() string {
		capturedLogs.Lock()
		defer capturedLogs.Unlock()
		return strings.Join(capturedLogs.lines[start:], "\n")
	}
}

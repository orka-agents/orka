package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/gateway/conformance"
	"github.com/orka-agents/orka/internal/gateway/protocol"
)

func TestWriteResultRedactsConfiguredValueBeforeJSONOutput(t *testing.T) {
	const sentinel = "redaction-sentinel-value"
	result := conformance.CheckResult{
		Message: "Authorization: Bearer " + sentinel,
		Capabilities: &protocol.CapabilitiesResponse{
			ProtocolVersion: protocol.Version,
			AdapterName:     "adapter-" + sentinel,
			AdapterVersion:  sentinel,
		},
	}
	var output bytes.Buffer
	if err := writeResult(&output, result, sentinel); err != nil {
		t.Fatalf("writeResult() error = %v", err)
	}
	if strings.Contains(output.String(), sentinel) {
		t.Fatalf("writeResult() leaked credential: %s", output.String())
	}
	if !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("writeResult() output = %s, want redaction marker", output.String())
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestReportResultFailsWhenTheResultIsNotWritten(t *testing.T) {
	var stderr bytes.Buffer
	passed := conformance.CheckResult{Passed: true}
	if code := reportResult(io.Discard, &stderr, passed, "token"); code != 0 {
		t.Fatalf("passed result exit code = %d, want 0", code)
	}
	if code := reportResult(io.Discard, &stderr, conformance.CheckResult{}, "token"); code != 1 {
		t.Fatalf("failed result exit code = %d, want 1", code)
	}
	code := reportResult(fullDisk{}, &stderr, passed, "token")
	if code != 1 || !strings.Contains(stderr.String(), "no space left on device") {
		t.Fatalf("unwritten result exit code = %d stderr = %q, want 1 and the cause", code, stderr.String())
	}
}

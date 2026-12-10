package taskterminal

import (
	"crypto/sha256"
	"fmt"
	"strings"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

func RuntimeSessionCleanupDigest(taskUID string, attempt int64, runtimeInstanceID, runtimeSessionUID string, runtimeSessionGeneration int64) (string, error) {
	if taskUID == "" || attempt < 1 || strings.TrimSpace(runtimeInstanceID) == "" ||
		strings.TrimSpace(runtimeSessionUID) == "" || runtimeSessionGeneration < 1 {
		return "", fmt.Errorf("%w: task-scoped RuntimeSession cleanup identity is incomplete", store.ErrConflict)
	}
	canonical, err := harnessv2.CanonicalValue(map[string]any{
		"taskUID": taskUID, "attempt": attempt, "runtimeInstanceID": runtimeInstanceID,
		"runtimeSessionUID": runtimeSessionUID, "runtimeSessionGeneration": runtimeSessionGeneration,
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte("orka.acp.task-runtime-session-cleanup\x00"), canonical...))
	return fmt.Sprintf("sha256:%x", digest), nil
}

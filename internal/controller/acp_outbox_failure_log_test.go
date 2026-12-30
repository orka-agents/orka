package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

func TestACPOutboxLogsFailedDelivery(t *testing.T) {
	for name, tc := range map[string]struct {
		maxAttempts int64
		want        string
	}{
		"retried":     {maxAttempts: 2, want: "ACP outbox projection delivery failed; retrying"},
		"dead letter": {maxAttempts: 1, want: "ACP outbox projection moved to dead letter"},
	} {
		t.Run(name, func(t *testing.T) {
			db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			controlStore := newControlTestStore(t, sqlite.NewStore(db, "test"))
			epochs := NewControllerEpochManager(controlStore, "controller")
			epochCtx, stopEpoch := context.WithCancel(t.Context())
			epochDone := make(chan error, 1)
			go func() { epochDone <- epochs.Start(epochCtx) }()
			defer func() {
				stopEpoch()
				if err := <-epochDone; err != nil && !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}()
			logged := &approvalFailureLog{}
			ctx, cancel := context.WithTimeout(logged.context(t), 10*time.Second)
			defer cancel()
			fence, err := epochs.CurrentFence(ctx)
			if err != nil {
				t.Fatal(err)
			}
			payload := []byte(`{}`)
			projection := &store.OutboxProjection{
				ID: store.CanonicalControlID("outbox", "turn", "Unknown"), AggregateKind: "SessionTurn", AggregateID: "turn",
				ProjectionKind: "UnknownKind", Payload: payload, PayloadDigest: canonicalACPPayloadDigest(payload), AvailableAt: time.Now().UTC(),
			}
			if _, err := controlStore.EnqueueOutboxProjection(ctx, projection, fence); err != nil {
				t.Fatal(err)
			}
			projector := &ACPOutboxProjector{
				Client: fake.NewClientBuilder().Build(), Store: controlStore, Epochs: epochs, WorkerID: "worker", MaxAttempts: tc.maxAttempts,
			}
			if err := projector.projectOnce(ctx); err != nil {
				t.Fatal(err)
			}
			logged.mu.Lock()
			defer logged.mu.Unlock()
			lines := strings.Join(logged.lines, "\n")
			for _, want := range []string{tc.want, projection.ID, `unsupported projection kind`} {
				if !strings.Contains(lines, want) {
					t.Fatalf("log = %q, want it to contain %q", lines, want)
				}
			}
		})
	}
}

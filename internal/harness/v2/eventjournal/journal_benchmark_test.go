package eventjournal

import (
	"fmt"
	"strings"
	"testing"
	"time"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store/storetest"
)

func BenchmarkJournalAssistantTranscript(b *testing.B) {
	for _, n := range []int{128, 4096} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			ctx := b.Context()
			now := time.Now().UTC()
			chunk := testUpdateEvent(2, now, harnessv2.UpdateEvent{
				Kind:             harnessv2.UpdateAssistantMessageChunk,
				AssistantMessage: &harnessv2.AssistantMessageChunk{Text: "the "},
			})
			terminal := testTerminalEvent(uint64(n+2), now)
			b.ReportAllocs()
			for b.Loop() {
				state, err := (Journal{EventStore: storetest.NewFakeExecutionEventStore(), MapContext: testMapContext()}).Open(ctx)
				if err != nil {
					b.Fatal(err)
				}
				var transcript strings.Builder
				for i := range n {
					chunk.Identity.Sequence = uint64(i + 2)
					transcript.WriteString(chunk.Update.AssistantMessage.Text)
					if row, added, err := state.AppendUpdateWithPlanIfNew(ctx, chunk, 1); err != nil || added || row != nil {
						b.Fatalf("append chunk %d: added=%t err=%v", i, added, err)
					}
				}
				if !state.HasUpdate(chunk) {
					b.Fatal("last chunk was not processed")
				}
				row, added, err := state.AppendAssistantTranscriptIfNew(ctx, terminal, transcript.String(), false)
				if err != nil || !added || row == nil || row.ContentText != transcript.String() {
					b.Fatalf("append transcript: added=%t err=%v", added, err)
				}
			}
		})
	}
}

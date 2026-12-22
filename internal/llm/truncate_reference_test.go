package llm

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func referenceGroupMessageBlocks(messages []Message) []messageBlock {
	var blocks []messageBlock
	i := 0
	for i < len(messages) {
		m := messages[i]
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			block := messageBlock{messages: []Message{m}, tokens: estimateMessageTokens(m)}
			i++
			for i < len(messages) && messages[i].Role == "tool" {
				block.messages = append(block.messages, messages[i])
				block.tokens += estimateMessageTokens(messages[i])
				i++
			}
			blocks = append(blocks, block)
		} else {
			blocks = append(blocks, messageBlock{
				messages: []Message{m},
				tokens:   estimateMessageTokens(m),
			})
			i++
		}
	}
	return blocks
}

func referenceTruncateMessages(messages []Message, tokenBudget int) []Message {
	if len(messages) == 0 {
		return messages
	}

	totalTokens := 0
	for _, m := range messages {
		totalTokens += estimateMessageTokens(m)
	}
	if totalTokens <= tokenBudget {
		return messages
	}

	first := messages[0]
	firstTokens := estimateMessageTokens(first)
	remaining := tokenBudget - firstTokens
	if remaining <= 0 {
		return []Message{first}
	}

	blocks := referenceGroupMessageBlocks(messages[1:])

	if cut, ok := referenceStableCut(blocks, remaining, tokenBudget); ok {
		result := []Message{first, {Role: "system", Content: extractDroppedSummary(blocks[:cut])}}
		for _, b := range blocks[cut:] {
			result = append(result, b.messages...)
		}
		return result
	}

	var kept []messageBlock
	for _, block := range slices.Backward(blocks) {
		if remaining-block.tokens < 0 {
			break
		}
		remaining -= block.tokens
		kept = append([]messageBlock{block}, kept...)
	}

	droppedBlocks := len(blocks) - len(kept)
	if droppedBlocks > 0 {
		noteContent := extractDroppedSummary(blocks[:droppedBlocks])
		noteTokens := estimateTokens(noteContent)

		for noteTokens > remaining && len(kept) > 0 {
			remaining += kept[0].tokens
			droppedBlocks++
			kept = kept[1:]
			noteContent = extractDroppedSummary(blocks[:droppedBlocks])
			noteTokens = estimateTokens(noteContent)
		}

		if noteTokens > remaining {
			noteContent = "[Earlier messages truncated.]"
		}

		note := Message{
			Role:    "system",
			Content: noteContent,
		}
		result := []Message{first, note}
		for _, b := range kept {
			result = append(result, b.messages...)
		}
		return result
	}

	result := []Message{first}
	for _, b := range kept {
		result = append(result, b.messages...)
	}
	return result
}

func referenceStableCut(blocks []messageBlock, remaining, tokenBudget int) (int, bool) {
	quarter := max(tokenBudget/4, 1)
	total := 0
	for _, b := range blocks {
		total += b.tokens
	}
	before := 0
	for i := 1; i < len(blocks); i++ {
		prev := before
		before += blocks[i-1].tokens
		if before/quarter == prev/quarter || total-before > remaining {
			continue
		}
		if total-before+estimateTokens(extractDroppedSummary(blocks[:i])) <= remaining {
			return i, true
		}
	}
	return 0, false
}

func randomTruncationMessages(rng *rand.Rand, coarse bool) ([]Message, int) {
	count := 1 + rng.Intn(14)
	scale := 1
	if coarse {
		count = 3 + rng.Intn(4)
		scale = 1 + rng.Intn(4)
	}
	messages := make([]Message, 0, count)
	for i := 0; i < count; i++ {
		switch rng.Intn(4) {
		case 0:
			messages = append(messages, Message{Role: "user", Content: strings.Repeat("u", scale*rng.Intn(200))})
		case 1:
			messages = append(messages, Message{Role: "tool", Content: strings.Repeat("t", scale*rng.Intn(300))})
		case 2:
			args := []byte(fmt.Sprintf(`{"path":"f%d"}`, rng.Intn(1000)))
			messages = append(messages, Message{Role: "assistant", Content: strings.Repeat("a", scale*rng.Intn(100)), ToolCalls: []ToolCall{{ID: fmt.Sprint(i), Name: "read_file", Arguments: args}}})
		default:
			messages = append(messages, Message{Role: "assistant", Content: strings.Repeat("a", scale*rng.Intn(200))})
		}
	}
	total := 0
	for _, m := range messages {
		total += estimateMessageTokens(m)
	}
	budget := rng.Intn(600)
	if coarse {
		budget = total/4 + rng.Intn(total*3/4+1)
	} else if rng.Intn(3) == 0 {
		budget = rng.Intn(60)
	}
	return messages, budget
}

func TestTruncateMessagesMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	truncated := 0
	for iter := range 60000 {
		messages, budget := randomTruncationMessages(rng, iter%2 == 1)
		input := slices.Clone(messages)
		want := referenceTruncateMessages(slices.Clone(messages), budget)
		got := TruncateMessages(input, budget)
		if !reflect.DeepEqual(input, messages) {
			t.Fatalf("input modified at iteration %d", iter)
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("iteration %d budget %d\nwant=%#v\ngot=%#v\ninput=%#v", iter, budget, want, got, messages)
		}
		if len(got) != len(messages) {
			truncated++
		}
	}
	if truncated < 10000 {
		t.Fatalf("only %d cases truncated", truncated)
	}
}

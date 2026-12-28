/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package openai

import (
	"github.com/openai/openai-go/v3"

	"github.com/orka-agents/orka/internal/llm"
)

const stopReasonStopSequence = "stop_sequence"

func chatStopSequences(req *llm.CompletionRequest) openai.ChatCompletionNewParamsStopUnion {
	if len(req.StopSequences) == 0 {
		return openai.ChatCompletionNewParamsStopUnion{}
	}
	return openai.ChatCompletionNewParamsStopUnion{OfStringArray: req.StopSequences}
}

func stoppedBeforeText(req *llm.CompletionRequest, finishReason string, hasContent, hasToolCalls bool) bool {
	return len(req.StopSequences) > 0 && finishReason == stopReasonStop && !hasContent && !hasToolCalls
}

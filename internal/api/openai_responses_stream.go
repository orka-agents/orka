/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

//nolint:goconst // Keep SSE JSON field names and event names literal to match the wire contract.
package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/orka-agents/orka/internal/llm"
	"github.com/orka-agents/orka/internal/tools"
)

type responsesTextDelta struct {
	ContentIndex   int    `json:"content_index"`
	Delta          string `json:"delta"`
	ItemID         string `json:"item_id"`
	Logprobs       [0]any `json:"logprobs"`
	OutputIndex    int    `json:"output_index"`
	SequenceNumber int    `json:"sequence_number"`
	Type           string `json:"type"`
}

type responsesStreamWriter struct {
	writer     *bufio.Writer
	response   *ResponsesResponse
	sequence   int
	textIndex  int
	textBuffer strings.Builder
	delta      responsesTextDelta
	frame      bytes.Buffer
	encoder    *json.Encoder
	calls      map[string]bool
}

func (s *responsesStreamWriter) event(kind string, fields map[string]any) error {
	fields[apiFieldType] = kind
	fields["sequence_number"] = s.sequence
	return s.writeEvent("event: "+kind+"\ndata: ", fields)
}

func (s *responsesStreamWriter) writeEvent(header string, fields any) error {
	s.sequence++
	if s.encoder == nil {
		s.encoder = json.NewEncoder(&s.frame)
	}
	s.frame.Reset()
	s.frame.WriteString(header)
	if err := s.encoder.Encode(fields); err != nil {
		return err
	}
	s.frame.WriteByte('\n')
	if _, err := s.writer.Write(s.frame.Bytes()); err != nil {
		return err
	}
	return s.writer.Flush()
}

func (s *responsesStreamWriter) text(delta string) error {
	if delta == "" {
		return nil
	}
	if s.textIndex < 0 {
		s.textIndex = len(s.response.Output)
		item := newResponsesMessage()
		s.response.Output = append(s.response.Output, item)
		added := map[string]any{"id": item.ID, apiFieldType: item.Type, "status": item.Status, "role": item.Role, "content": []any{}}
		if err := s.event("response.output_item.added", map[string]any{"output_index": s.textIndex, "item": added}); err != nil {
			return err
		}
		if err := s.event("response.content_part.added", map[string]any{"item_id": item.ID, "output_index": s.textIndex, "content_index": 0, "part": item.Content[0]}); err != nil {
			return err
		}
	}
	item := &s.response.Output[s.textIndex]
	s.textBuffer.WriteString(delta)
	const kind = "response.output_text.delta"
	s.delta = responsesTextDelta{
		Type: kind, SequenceNumber: s.sequence, ItemID: item.ID, OutputIndex: s.textIndex, Delta: delta,
	}
	return s.writeEvent("event: "+kind+"\ndata: ", &s.delta)
}

func (s *responsesStreamWriter) finishText(status string) error {
	if s.textIndex < 0 {
		return nil
	}
	item := &s.response.Output[s.textIndex]
	item.Status = status
	item.Content[0].Text = s.textBuffer.String()
	fields := map[string]any{"item_id": item.ID, "output_index": s.textIndex, "content_index": 0, oaiContentTypeText: item.Content[0].Text, "logprobs": []any{}}
	if err := s.event("response.output_text.done", fields); err != nil {
		return err
	}
	if err := s.event("response.content_part.done", map[string]any{"item_id": item.ID, "output_index": s.textIndex, "content_index": 0, "part": item.Content[0]}); err != nil {
		return err
	}
	if err := s.event("response.output_item.done", map[string]any{"output_index": s.textIndex, "item": item}); err != nil {
		return err
	}
	s.textIndex = -1
	s.textBuffer.Reset()
	return nil
}

func (s *responsesStreamWriter) function(call llm.ToolCall) error {
	item, err := newResponsesFunction(call)
	if err != nil {
		return err
	}
	if s.calls[call.ID] {
		return fmt.Errorf("duplicate function call ID")
	}
	s.calls[call.ID] = true
	if err := s.finishText(completionStatusCompleted); err != nil {
		return err
	}
	index := len(s.response.Output)
	s.response.Output = append(s.response.Output, item)
	added := item
	empty := ""
	added.Arguments = &empty
	added.Status = responsesStatusInProgress
	if err := s.event("response.output_item.added", map[string]any{"output_index": index, "item": added}); err != nil {
		return err
	}
	if err := s.event("response.function_call_arguments.delta", map[string]any{"item_id": item.ID, "output_index": index, "delta": *item.Arguments}); err != nil {
		return err
	}
	if err := s.event("response.function_call_arguments.done", map[string]any{"item_id": item.ID, "output_index": index, "arguments": *item.Arguments, "name": item.Name}); err != nil {
		return err
	}
	return s.event("response.output_item.done", map[string]any{"output_index": index, "item": item})
}

func (s *responsesStreamWriter) fail(causes ...error) {
	_ = s.finishText(responsesStatusIncomplete)
	detail := &responsesError{Code: responsesServerError, Message: "provider failed to produce a valid Responses completion"}
	code := detail.Code
	if len(causes) > 0 && errors.Is(causes[0], errCompletionRefused) {
		code = responsesUnsupportedOutcome
		detail.Message = responsesUnsupportedRefusalMessage
	}
	s.response.Status = "failed"
	s.response.Error = detail
	_ = s.event("error", map[string]any{apiFieldCode: code, responsesMessage: detail.Message, "param": nil})
	_ = s.event("response.failed", map[string]any{responsesObject: s.response})
}

func (h *OpenAICompatHandler) streamResponses(c fiber.Ctx, ctx context.Context, provider llm.Provider, req *llm.CompletionRequest, response *ResponsesResponse, coordinator bool, toolCtx *tools.ToolContext) error {
	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")
	c.Set("X-Accel-Buffering", "no")
	deadline, hasDeadline := ctx.Deadline()
	base := context.WithoutCancel(ctx)
	return c.SendStreamWriter(func(w *bufio.Writer) {
		var streamCtx context.Context
		var cancel context.CancelFunc
		if hasDeadline {
			streamCtx, cancel = context.WithDeadline(base, deadline)
		} else {
			streamCtx, cancel = context.WithTimeout(base, h.config.MaxDuration)
		}
		defer cancel()
		writer := &responsesStreamWriter{writer: w, response: response, textIndex: -1, calls: map[string]bool{}}
		if err := writer.event("response.created", map[string]any{responsesObject: response}); err != nil {
			return
		}
		if err := writer.event("response.in_progress", map[string]any{responsesObject: response}); err != nil {
			return
		}
		chunks := make(chan llm.StreamChunk)
		go h.produceResponsesChunks(streamCtx, provider, req, coordinator, toolCtx, chunks)
		heartbeat := time.NewTicker(time.Second)
		defer heartbeat.Stop()
		completion := &llm.CompletionResponse{}
		for {
			select {
			case <-streamCtx.Done():
				writer.fail()
				return
			case <-heartbeat.C:
				if _, err := w.WriteString(": keep-alive\n\n"); err != nil {
					return
				}
				if err := w.Flush(); err != nil {
					return
				}
			case chunk, ok := <-chunks:
				if !ok || chunk.Error != nil || streamCtx.Err() != nil {
					writer.fail(chunk.Error)
					return
				}
				retainStreamUsage(completion, chunk)
				if err := writer.text(chunk.Content); err != nil {
					return
				}
				if chunk.ToolCall != nil {
					if err := writer.function(*chunk.ToolCall); err != nil {
						writer.fail()
						return
					}
				}
				if chunk.OutputItemDone {
					status := chunk.OutputItemStatus
					if status == "" {
						status = completionStatusCompleted
					}
					if status != completionStatusCompleted && status != responsesStatusIncomplete {
						writer.fail()
						return
					}
					if err := writer.finishText(status); err != nil {
						return
					}
				}
				if !chunk.Done {
					continue
				}
				if streamCtx.Err() != nil {
					writer.fail()
					return
				}
				completion.StopReason = chunk.StopReason
				for _, item := range response.Output {
					if item.Type == finishReasonFunctionCall {
						completion.ToolCalls = append(completion.ToolCalls, llm.ToolCall{ID: item.CallID})
					}
				}
				if err := response.setOutcome(completion); err != nil {
					writer.fail(err)
					return
				}
				if len(response.Output) == 0 && response.Status != responsesStatusIncomplete {
					writer.fail()
					return
				}
				if err := writer.finishText(response.Status); err != nil {
					return
				}
				if streamCtx.Err() != nil {
					writer.fail()
					return
				}
				_ = writer.event("response."+response.Status, map[string]any{responsesObject: response})
				return
			}
		}
	})
}

func (h *OpenAICompatHandler) produceResponsesChunks(ctx context.Context, provider llm.Provider, req *llm.CompletionRequest, coordinator bool, toolCtx *tools.ToolContext, chunks chan<- llm.StreamChunk) {
	defer close(chunks)
	send := func(chunk llm.StreamChunk) bool {
		select {
		case chunks <- chunk:
			return true
		case <-ctx.Done():
			return false
		}
	}
	if coordinator {
		structured := req.ResponseFormat != nil && req.ResponseFormat.Type != oaiContentTypeText
		observer := &toolLoopObserver{
			OnAssistantContent: func(content string) {
				if !structured {
					send(llm.StreamChunk{Content: stripGoalStateSentinel(content)})
				}
			},
			OnToolResult: func(call llm.ToolCall, result string) {
				if !structured {
					send(llm.StreamChunk{Content: formatToolProgress(call, result)})
				}
			},
		}
		completion, err := runToolLoopWithObserver(ctx, provider, req, req.Model, h.responsesLoopConfig(req), toolCtx, observer, toolLoopOptions{requireFinalCompletion: true, allowEmptyTokenBudget: true})
		if err != nil || ctx.Err() != nil {
			send(llm.StreamChunk{Error: responsesCompletionError(err)})
			return
		}
		if completion == nil {
			return
		}
		if !structured {
			completion = stripResponsesGoalStateSentinel(completion)
		}
		if !send(llm.StreamChunk{OutputItemDone: true}) {
			return
		}
		sendResponsesCompletion(completion, send)
		return
	}
	if provider.Name() == "anthropic" {
		produceResponsesBufferedStream(ctx, provider, req, send)
		return
	}
	upstream, err := provider.Stream(ctx, req)
	if err != nil {
		if ctx.Err() == nil && responsesStreamUnsupported(err, false) {
			produceResponsesFallback(ctx, provider, req, send)
		} else {
			send(llm.StreamChunk{Error: responsesCompletionError(err)})
		}
		return
	}
	receivedOutput := false
	for {
		select {
		case <-ctx.Done():
			return
		case chunk, ok := <-upstream:
			if !ok {
				return
			}
			if chunk.Error != nil && !receivedOutput && ctx.Err() == nil && responsesStreamUnsupported(chunk.Error, true) {
				produceResponsesFallback(ctx, provider, req, send)
				return
			}
			if chunk.Content != "" || chunk.ToolCall != nil || chunk.OutputItemDone {
				receivedOutput = true
			}
			logResponsesStreamError(chunk.Error)
			if !send(chunk) || chunk.Done || chunk.Error != nil {
				return
			}
		}
	}
}

func logResponsesStreamError(err error) {
	if err != nil {
		oaiLog.Error(err, "responses stream error")
	}
}

func (h *OpenAICompatHandler) responsesLoopConfig(req *llm.CompletionRequest) ChatConfig {
	config := h.config
	if req.ResponseFormat != nil && req.ResponseFormat.Type != oaiContentTypeText {
		config.MaxPrematureEndRetries = 0
	}
	return config
}

func produceResponsesBufferedStream(ctx context.Context, provider llm.Provider, req *llm.CompletionRequest, send func(llm.StreamChunk) bool) {
	completion, err := completeViaStream(ctx, provider, req, toolLoopOptions{allowEmptyTokenBudget: true})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		if errors.Is(err, errStreamUnavailable) && responsesStreamUnsupported(err, true) {
			produceResponsesFallback(ctx, provider, req, send)
		} else {
			send(llm.StreamChunk{Error: responsesCompletionError(err)})
		}
		return
	}
	sendResponsesCompletion(completion, send)
}

func produceResponsesFallback(ctx context.Context, provider llm.Provider, req *llm.CompletionRequest, send func(llm.StreamChunk) bool) {
	completion, completeErr := provider.Complete(ctx, req)
	if completeErr != nil || completion == nil {
		send(llm.StreamChunk{Error: responsesCompletionError(completeErr)})
		return
	}
	if llm.NormalizeCompletionOutcome(completion) == llm.CompletionOutcomeRefused {
		send(llm.StreamChunk{Error: errCompletionRefused})
		return
	}
	sendResponsesCompletion(completion, send)
}

func sendResponsesCompletion(completion *llm.CompletionResponse, send func(llm.StreamChunk) bool) {
	var final ResponsesResponse
	if err := final.setCompletion(completion); err != nil {
		send(llm.StreamChunk{Error: responsesCompletionError(err)})
		return
	}
	items := responsesCompletionItems(completion)
	for i, item := range items {
		if !send(llm.StreamChunk{Content: item.Content, ToolCall: item.ToolCall}) {
			return
		}
		if (i < len(items)-1 || item.Status != "") && !send(llm.StreamChunk{OutputItemDone: true, OutputItemStatus: item.Status}) {
			return
		}
	}
	send(llm.StreamChunk{
		Done: true, StopReason: completion.StopReason, InputTokens: completion.InputTokens, OutputTokens: completion.OutputTokens,
		CachedInputTokens: completion.CachedInputTokens, CacheWriteInputTokens: completion.CacheWriteInputTokens,
		InputExcludesCache: completion.InputExcludesCache, UsageReported: completion.UsageReported,
	})
}

func responsesStreamUnsupported(err error, requireHTTP bool) bool {
	if err == nil {
		return false
	}
	if providerErr, ok := errors.AsType[*llm.ProviderError](err); ok {
		switch providerErr.StatusCode {
		case fiber.StatusNotFound, fiber.StatusMethodNotAllowed, fiber.StatusNotImplemented:
			return true
		case fiber.StatusBadRequest:
		default:
			return false
		}
	} else if requireHTTP {
		return false
	}
	words := strings.FieldsFunc(strings.ToLower(err.Error()), func(r rune) bool { return r < 'a' || r > 'z' })
	mentionsStream := false
	for _, word := range words {
		if word == "stream" || word == "streaming" {
			mentionsStream = true
		}
	}
	message := strings.Join(words, " ")
	return mentionsStream && (strings.Contains(message, "unsupported") || strings.Contains(message, "not supported") || strings.Contains(message, "not implemented") || strings.Contains(message, "does not support"))
}

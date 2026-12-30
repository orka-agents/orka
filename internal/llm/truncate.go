/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package llm

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

func estimateTokens(text string) int {
	return (len(text) + 3) / 4
}

func estimateMessageTokens(m Message) int {
	tokens := estimateTokens(m.Content)
	for _, tc := range m.ToolCalls {
		tokens += estimateTokens(tc.Name) + estimateTokens(string(tc.Arguments))
	}
	return tokens
}

func EstimateMessagesTokens(messages []Message) int {
	tokens := 0
	for _, m := range messages {
		tokens += estimateMessageTokens(m)
	}
	return tokens
}

type messageBlock struct {
	messages []Message
	tokens   int
}

func groupMessageBlocks(messages []Message) []messageBlock {
	blocks := make([]messageBlock, 0, len(messages))
	for i := 0; i < len(messages); {
		start := i
		m := messages[i]
		tokens := estimateMessageTokens(m)
		i++
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			for i < len(messages) && messages[i].Role == "tool" {
				tokens += estimateMessageTokens(messages[i])
				i++
			}
		}
		blocks = append(blocks, messageBlock{messages: messages[start:i:i], tokens: tokens})
	}
	return blocks
}

const cutsPerBudget = 4

func TruncateMessages(messages []Message, tokenBudget int) []Message {
	if len(messages) == 0 {
		return messages
	}

	totalTokens := EstimateMessagesTokens(messages)
	if totalTokens <= tokenBudget {
		return messages
	}

	first := messages[0]
	firstTokens := estimateMessageTokens(first)
	remaining := tokenBudget - firstTokens
	if remaining <= 0 {
		return []Message{first}
	}

	blocks := groupMessageBlocks(messages[1:])
	cut, summary := truncationCut(blocks, totalTokens-firstTokens, remaining, tokenBudget)
	start := 1
	for _, block := range blocks[:cut] {
		start += len(block.messages)
	}
	result := make([]Message, 2, 2+len(messages)-start)
	result[0] = first
	result[1] = Message{Role: "system", Content: summary}
	return append(result, messages[start:]...)
}

func truncationCut(blocks []messageBlock, total, remaining, tokenBudget int) (int, string) {
	quarter := max(tokenBudget/cutsPerBudget, 1)
	before := 0
	for i := 1; i < len(blocks); i++ {
		prev := before
		before += blocks[i-1].tokens
		if before/quarter == prev/quarter || total-before > remaining {
			continue
		}
		summary := extractDroppedSummary(blocks[:i])
		if total-before+estimateTokens(summary) <= remaining {
			return i, summary
		}
	}

	cut := len(blocks)
	for cut > 0 && blocks[cut-1].tokens <= remaining {
		cut--
		remaining -= blocks[cut].tokens
	}
	for {
		summary := extractDroppedSummary(blocks[:cut])
		if estimateTokens(summary) <= remaining {
			return cut, summary
		}
		if cut == len(blocks) {
			return cut, "[Earlier messages truncated.]"
		}
		remaining += blocks[cut].tokens
		cut++
	}
}

const maxContextPerTool = 5

const maxValueLen = 80

func truncateValue(s string) string {
	if len(s) <= maxValueLen {
		return s
	}
	end := maxValueLen
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

func extractDroppedSummary(dropped []messageBlock) string {
	type toolInfo struct {
		count   int
		files   map[string]bool
		urls    map[string]bool
		queries map[string]bool
	}

	tools := make(map[string]*toolInfo)
	totalExchanges := len(dropped)

	for _, block := range dropped {
		for _, msg := range block.messages {
			if msg.Role != "assistant" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				info, ok := tools[tc.Name]
				if !ok {
					info = &toolInfo{
						files:   make(map[string]bool),
						urls:    make(map[string]bool),
						queries: make(map[string]bool),
					}
					tools[tc.Name] = info
				}
				info.count++

				var args map[string]any
				if err := json.Unmarshal(tc.Arguments, &args); err != nil {
					continue
				}
				for _, key := range []string{"path", "file", "filename", "file_path"} {
					if v, ok := args[key].(string); ok && v != "" {
						info.files[v] = true
					}
				}
				if v, ok := args["url"].(string); ok && v != "" {
					info.urls[v] = true
				}
				if v, ok := args["query"].(string); ok && v != "" {
					info.queries[v] = true
				}
			}
		}
	}

	if len(tools) == 0 {
		totalMsgs := 0
		for _, b := range dropped {
			totalMsgs += len(b.messages)
		}
		return fmt.Sprintf("[Earlier conversation truncated (%d messages dropped). Use list_tasks to check completed work.]", totalMsgs)
	}

	toolNames := make([]string, 0, len(tools))
	for name := range tools {
		toolNames = append(toolNames, name)
	}
	sort.Strings(toolNames)

	var parts []string
	for _, name := range toolNames {
		info := tools[name]
		var context []string
		for f := range info.files {
			context = append(context, truncateValue(f))
		}
		for u := range info.urls {
			context = append(context, truncateValue(u))
		}
		for q := range info.queries {
			context = append(context, truncateValue(q))
		}
		sort.Strings(context)

		if len(context) > 0 {
			if len(context) > maxContextPerTool {
				overflow := len(context) - maxContextPerTool
				context = append(context[:maxContextPerTool], fmt.Sprintf("…+%d more", overflow))
			}
			parts = append(parts, fmt.Sprintf("%s(%s)", name, strings.Join(context, ", ")))
		} else {
			parts = append(parts, fmt.Sprintf("%s(%dx)", name, info.count))
		}
	}

	return fmt.Sprintf("[Earlier conversation truncated (%d tool-call exchanges dropped).\nTools used: %s.\nUse list_tasks to check completed work.]",
		totalExchanges, strings.Join(parts, ", "))
}

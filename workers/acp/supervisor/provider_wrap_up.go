package supervisor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

const (
	providerAnthropicMessagesPath = "/v1/messages"
	providerWrapUpRole            = "user"
)

type providerWrapUpText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type providerWrapUpMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type providerWrapUpResponsesItem struct {
	Type    string               `json:"type"`
	Role    string               `json:"role"`
	Content []providerWrapUpText `json:"content"`
}

const providerWrapUpTemplate = "Orka runtime notice: this prompt has used %d of its %d model requests. " +
	"Wrap up now: finish the change you are making, run the repository's checks once, " +
	"summarise what you changed and anything left undone, and stop editing. " +
	"If the limit is reached, the prompt fails and its changes are not published."

func providerWrapUpNotice(used, limit int32) string {
	return fmt.Sprintf(providerWrapUpTemplate, used, limit)
}

func injectProviderWrapUp(providerKind, requestPath string, body []byte, used, limit int32) ([]byte, bool) {
	text := providerWrapUpNotice(used, limit)
	switch requestPath {
	case providerResponsesPath, providerOpenAIResponsesV1Path:
		if providerKind != providerKindCodex && providerKind != providerKindCopilot && providerKind != providerKindFoundry {
			return nil, false
		}
		item, err := json.Marshal(providerWrapUpResponsesItem{
			Type: "message", Role: providerWrapUpRole, Content: []providerWrapUpText{{Type: "input_text", Text: text}},
		})
		if err != nil {
			return nil, false
		}
		return spliceJSONObjectField(body, "input", func(raw []byte) ([]byte, bool) {
			return appendJSONArrayElement(raw, item)
		})
	case providerOpenAIChatCompletionsPath, providerOpenAIChatCompletionsV1Path:
		message, err := json.Marshal(providerWrapUpMessage{Role: providerWrapUpRole, Content: text})
		if err != nil {
			return nil, false
		}
		return spliceJSONObjectField(body, "messages", func(raw []byte) ([]byte, bool) {
			return appendJSONArrayElement(raw, message)
		})
	case providerAnthropicMessagesPath:
		if providerKind != providerKindClaude {
			return nil, false
		}
		block, err := json.Marshal(providerWrapUpText{Type: "text", Text: text})
		if err != nil {
			return nil, false
		}
		return spliceJSONObjectField(body, "messages", func(raw []byte) ([]byte, bool) {
			return spliceLastJSONArrayElement(raw, func(message []byte) ([]byte, bool) {
				var envelope struct {
					Role string `json:"role"`
				}
				if json.Unmarshal(message, &envelope) != nil || envelope.Role != providerWrapUpRole {
					return nil, false
				}
				return spliceJSONObjectField(message, "content", func(content []byte) ([]byte, bool) {
					return appendAnthropicContentBlock(content, block)
				})
			})
		})
	default:
		return nil, false
	}
}

func appendAnthropicContentBlock(content, block []byte) ([]byte, bool) {
	var text string
	if err := json.Unmarshal(content, &text); err == nil {
		original, err := json.Marshal(providerWrapUpText{Type: "text", Text: text})
		if err != nil {
			return nil, false
		}
		var out bytes.Buffer
		out.WriteByte('[')
		out.Write(original)
		out.WriteByte(',')
		out.Write(block)
		out.WriteByte(']')
		return out.Bytes(), true
	}
	return appendJSONArrayElement(content, block)
}

func appendJSONArrayElement(raw, element []byte) ([]byte, bool) {
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil || len(elements) == 0 {
		return nil, false
	}
	end := bytes.LastIndexByte(raw, ']')
	if end < 0 {
		return nil, false
	}
	out := make([]byte, 0, len(raw)+len(element)+1)
	out = append(out, raw[:end]...)
	out = append(out, ',')
	out = append(out, element...)
	out = append(out, raw[end:]...)
	return out, true
}

func spliceJSONObjectField(object []byte, key string, replace func([]byte) ([]byte, bool)) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(object))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	start, end := -1, -1
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		name, ok := token.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		if name == key {
			end = int(decoder.InputOffset())
			start = end - len(value)
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	if start < 0 || start > end || end > len(object) {
		return nil, false
	}
	replacement, ok := replace(object[start:end])
	if !ok {
		return nil, false
	}
	out := make([]byte, 0, len(object)-(end-start)+len(replacement))
	out = append(out, object[:start]...)
	out = append(out, replacement...)
	out = append(out, object[end:]...)
	return out, true
}

func spliceLastJSONArrayElement(array []byte, replace func([]byte) ([]byte, bool)) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(array))
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return nil, false
	}
	start, end := -1, -1
	for decoder.More() {
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		end = int(decoder.InputOffset())
		start = end - len(value)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return nil, false
	}
	if start < 0 || start > end || end > len(array) {
		return nil, false
	}
	replacement, ok := replace(array[start:end])
	if !ok {
		return nil, false
	}
	out := make([]byte, 0, len(array)-(end-start)+len(replacement))
	out = append(out, array[:start]...)
	out = append(out, replacement...)
	out = append(out, array[end:]...)
	return out, true
}

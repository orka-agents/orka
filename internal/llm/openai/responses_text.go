/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package openai

import (
	"errors"
	"strings"

	"github.com/openai/openai-go/v3/responses"
	"github.com/orka-agents/orka/internal/llm"
)

const responseTextContradiction = "response text contradicts streamed output"

type responseTextPart struct {
	text strings.Builder
	sent int
	done bool
}

type responseTextItem struct {
	parts    map[int64]*responseTextPart
	next     int64
	closed   bool
	implicit bool
}

func responseTextKey(index *int64) int64 {
	if index == nil {
		return -1
	}
	return *index
}

func (o *responseOutputOrder) textItem(index *int64) *responseTextItem {
	if o.text == nil {
		o.text = map[int64]*responseTextItem{}
	}
	key := responseTextKey(index)
	if o.text[key] == nil {
		o.text[key] = &responseTextItem{parts: map[int64]*responseTextPart{}}
	}
	return o.text[key]
}

func isResponseTextEvent(evt *responses.ResponseStreamEventUnion) bool {
	switch evt.Type {
	case eventTypeResponseOutputTextDelta, eventTypeResponseOutputTextDone:
		return true
	case eventTypeResponseContentPartAdded, eventTypeResponseContentPartDone:
		return evt.Part.Type == responseContentTypeOutputText
	}
	return false
}

func (o *responseOutputOrder) textEvent(evt *responses.ResponseStreamEventUnion, index *int64, send streamSender) bool {
	item := o.textItem(index)
	partIndex := evt.ContentIndex
	if !evt.JSON.ContentIndex.Valid() {
		if len(item.parts) > 1 || (len(item.parts) == 1 && item.parts[0] == nil) {
			return failResponsesStream(send, errors.New("ambiguous response content index"))
		}
		partIndex, item.implicit = 0, true
	}
	if partIndex < 0 || (item.implicit && partIndex != 0) {
		return failResponsesStream(send, errors.New("ambiguous response content index"))
	}
	part := item.parts[partIndex]
	if part == nil {
		if item.closed {
			return failResponsesStream(send, errors.New(responseTextContradiction))
		}
		part = &responseTextPart{}
		item.parts[partIndex] = part
	}
	switch evt.Type {
	case eventTypeResponseContentPartAdded:
		if !part.prefix(evt.Part.Text) {
			return failResponsesStream(send, errors.New(responseTextContradiction))
		}
	case eventTypeResponseOutputTextDelta:
		if evt.Delta != "" && (part.done || item.closed) {
			return failResponsesStream(send, errors.New(responseTextContradiction))
		}
		part.text.WriteString(evt.Delta)
	case eventTypeResponseOutputTextDone, eventTypeResponseContentPartDone:
		text := evt.Text
		if evt.Type == eventTypeResponseContentPartDone {
			text = evt.Part.Text
		}
		if !part.snapshot(text) {
			return failResponsesStream(send, errors.New(responseTextContradiction))
		}
	}
	return item.drain(index, send)
}

func (p *responseTextPart) prefix(text string) bool {
	if strings.HasPrefix(p.text.String(), text) {
		return true
	}
	if p.done || !strings.HasPrefix(text, p.text.String()) {
		return false
	}
	p.text.WriteString(text[p.text.Len():])
	return true
}

func (p *responseTextPart) snapshot(text string) bool {
	if !strings.HasPrefix(text, p.text.String()) || (p.done && len(text) != p.text.Len()) {
		return false
	}
	p.text.WriteString(text[p.text.Len():])
	p.done = true
	return true
}

func (item *responseTextItem) drain(index *int64, send streamSender) bool {
	for {
		part := item.parts[item.next]
		if part == nil {
			return true
		}
		if part.sent < part.text.Len() {
			if !send(llm.StreamChunk{Content: part.text.String()[part.sent:], OutputIndex: index}) {
				return false
			}
			part.sent = part.text.Len()
		}
		if !part.done {
			return true
		}
		item.next++
	}
}

func (o *responseOutputOrder) messageSnapshot(snapshot responses.ResponseOutputItemUnion, index *int64, done bool, send streamSender) bool {
	item := o.textItem(index)
	if index == nil && !o.unindexedText {
		return failResponsesStream(send, errors.New(responseTextContradiction))
	}
	if done {
		for i := range item.parts {
			if i >= int64(len(snapshot.Content)) {
				return failResponsesStream(send, errors.New(responseTextContradiction))
			}
		}
	}
	if item.implicit && len(snapshot.Content) > 1 {
		return failResponsesStream(send, errors.New("ambiguous response content index"))
	}
	for i, content := range snapshot.Content {
		if content.Type != responseContentTypeOutputText {
			continue
		}
		part := item.parts[int64(i)]
		if part == nil {
			if item.closed {
				return failResponsesStream(send, errors.New(responseTextContradiction))
			}
			part = &responseTextPart{}
			item.parts[int64(i)] = part
		}
		if (done && !part.snapshot(content.Text)) || (!done && !part.prefix(content.Text)) {
			return failResponsesStream(send, errors.New(responseTextContradiction))
		}
	}
	item.closed = item.closed || done
	return item.drain(index, send)
}

func (o *responseOutputOrder) validateTextCompletion(send streamSender) bool {
	for _, item := range o.text {
		for i, part := range item.parts {
			if i > item.next || part.sent != part.text.Len() {
				return failResponsesStream(send, errors.New("response content has a missing predecessor"))
			}
		}
	}
	return true
}

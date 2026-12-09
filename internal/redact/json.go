package redact

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

const (
	maxJSONDocumentDepth    = 64
	jsonContainerProbeBytes = 256
)

var errJSONDocumentTooDeep = errors.New("JSON document nests too deeply to redact by value")

func JSONDocument(document string, redactText func(string) string) (string, bool) {
	trimmed := strings.TrimSpace(document)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid([]byte(trimmed)) {
		return document, false
	}
	redacted, err := redactJSONValue([]byte(trimmed), redactText, 0)
	if err != nil {
		return document, false
	}
	start := strings.Index(document, trimmed)
	return document[:start] + string(redacted) + document[start+len(trimmed):], true
}

func redactJSONValue(raw []byte, redactText func(string) string, depth int) ([]byte, error) {
	switch raw[0] {
	case '"':
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		redacted := redactText(value)
		if redacted == value {
			return raw, nil
		}
		return encodeJSONString(redacted)
	case '{', '[':
		if depth >= maxJSONDocumentDepth {
			return nil, errJSONDocumentTooDeep
		}
		return redactJSONContainer(raw, redactText, depth+1)
	default:
		if isJSONNumberStart(raw[0]) {
			value := string(raw)
			if redacted := redactText(value); redacted != value {
				return encodeJSONString(redacted)
			}
		}
		return raw, nil
	}
}

func isJSONNumberStart(b byte) bool {
	return b == '-' || (b >= '0' && b <= '9')
}

func redactJSONContainer(raw []byte, redactText func(string) string, depth int) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	object := raw[0] == '{'
	redactSiblings := !object && jsonArrayRedactsAcrossElements(raw, redactText)
	var out bytes.Buffer
	out.Grow(len(raw))
	copied := 0
	for decoder.More() {
		var key []byte
		if object {
			previous := int(decoder.InputOffset())
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			end := int(decoder.InputOffset())
			offset := bytes.IndexByte(raw[previous:end], '"')
			if offset < 0 {
				return nil, errors.New("JSON object key has no opening quote")
			}
			key = raw[previous+offset : end]
			redactedKey, err := redactJSONValue(key, redactText, depth)
			if err != nil {
				return nil, err
			}
			out.Write(raw[copied : previous+offset])
			out.Write(redactedKey)
			copied = end
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		end := int(decoder.InputOffset())
		start := end - len(value)
		redacted, err := redactJSONValue(value, redactText, depth)
		if err != nil {
			return nil, err
		}
		if (object && jsonKeyRedactsValue(key, value, redactText)) || (redactSiblings && value[0] == '"') {
			redacted = []byte(`"` + redactedValue + `"`)
		}
		out.Write(raw[copied:start])
		out.Write(redacted)
		copied = end
	}
	out.Write(raw[copied:])
	return out.Bytes(), nil
}

func jsonKeyRedactsValue(key, value []byte, redactText func(string) string) bool {
	if len(value) > 0 && isJSONNumberStart(value[0]) && isJSONTokenCountKey(key) {
		return false
	}
	probe := string(value)
	if (value[0] == '{' || value[0] == '[') && len(probe) > jsonContainerProbeBytes {
		probe = probe[:jsonContainerProbeBytes]
	}
	prefix := string(key) + ":"
	return redactText(prefix+probe) != prefix+redactText(probe)
}

func isJSONTokenCountKey(rawKey []byte) bool {
	var key string
	if err := json.Unmarshal(rawKey, &key); err != nil {
		return false
	}
	normalized := strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(key))
	switch normalized {
	case "maxtokens", "maxoutputtokens", "maxinputtokens", "maxcompletiontokens", "contextwindowtokens",
		"prompttokens", "completiontokens", "inputtokens", "outputtokens", "cachedinputtokens",
		"cachewriteinputtokens", "totaltokens", "totaltokencount", "tokencount", "cachedtokens", "reasoningtokens":
		return true
	default:
		return false
	}
}

func jsonArrayRedactsAcrossElements(raw []byte, redactText func(string) string) bool {
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return false
	}
	lines := make([]string, 0, len(elements))
	redacted := make([]string, 0, len(elements))
	for _, element := range elements {
		var line string
		if len(element) == 0 || element[0] != '"' || json.Unmarshal(element, &line) != nil {
			continue
		}
		lines = append(lines, line)
		redacted = append(redacted, redactText(line))
	}
	if len(lines) < 2 {
		return false
	}
	return redactText(strings.Join(lines, "\n")) != strings.Join(redacted, "\n")
}

func encodeJSONString(value string) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

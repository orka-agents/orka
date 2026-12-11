package redact

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const (
	maxJSONDocumentDepth    = 64
	maxJSONEmbedDepth       = 8
	jsonContainerProbeBytes = 256
)

func JSONScalar(document string, redactText func(string) string) (string, bool) {
	return JSONScalarWithExactValues(document, redactText, nil)
}

func JSONScalarWithExactValues(document string, redactText func(string) string, exactValues []string) (string, bool) {
	if scalar, ok := jsonStringScalarWithBudget(document, redactText, exactValues, maxJSONEmbedDepth, nil); ok {
		return scalar, true
	}
	trimmed := strings.TrimSpace(document)
	if trimmed == "" || !isJSONNumberStart(trimmed[0]) || !json.Valid([]byte(trimmed)) {
		return document, false
	}
	redacted := redactText(trimmed)
	if redacted == trimmed {
		return document, true
	}
	encoded, err := encodeJSONString(redacted)
	if err != nil {
		return document, false
	}
	start := strings.Index(document, trimmed)
	return document[:start] + string(encoded) + document[start+len(trimmed):], true
}

func JSONStringScalar(document string, redactText func(string) string) (string, bool) {
	return JSONStringScalarWithExactValues(document, redactText, nil)
}

func JSONStringScalarWithExactValues(document string, redactText func(string) string, exactValues []string) (string, bool) {
	return jsonStringScalarWithBudget(document, redactText, exactValues, maxJSONEmbedDepth, nil)
}

func jsonStringScalarWithBudget(document string, redactText func(string) string, exactValues []string, maxEmbedDepth int, cache map[string]string) (string, bool) {
	trimmed := strings.TrimSpace(document)
	if len(trimmed) < 2 || trimmed[0] != '"' || !json.Valid([]byte(trimmed)) {
		return document, false
	}
	var decoded string
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return document, false
	}
	redacted := redactJSONLeafText(decoded, unwrapJSONLeafRedactor(redactText), exactValues, maxEmbedDepth-1, cache)
	if redacted == decoded {
		return document, true
	}
	encoded, err := encodeJSONString(redacted)
	if err != nil {
		return document, false
	}
	start := strings.Index(document, trimmed)
	return document[:start] + string(encoded) + document[start+len(trimmed):], true
}

func JSONDocument(document string, redactText func(string) string) (string, bool) {
	return JSONDocumentWithExactValues(document, redactText, nil)
}

func JSONDocumentWithExactValues(document string, redactText func(string) string, exactValues []string) (string, bool) {
	return jsonDocumentWithBudget(document, redactText, exactValues, maxJSONEmbedDepth, nil)
}

func unwrapJSONLeafRedactor(redactText func(string) string) func(string) string {
	if redactText != nil && reflect.ValueOf(redactText).Pointer() == reflect.ValueOf(SensitiveText).Pointer() {
		return sensitiveTextPlain
	}
	return redactText
}

func jsonDocumentWithBudget(document string, redactText func(string) string, exactValues []string, maxEmbedDepth int, cache map[string]string) (string, bool) {
	trimmed := strings.TrimSpace(document)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid([]byte(trimmed)) {
		return document, false
	}
	if cache == nil {
		cache = make(map[string]string)
	}
	rawBytes := []byte(trimmed)
	plainRedact := unwrapJSONLeafRedactor(redactText)
	leafRedact := func(s string) string {
		return redactJSONLeafText(s, plainRedact, exactValues, maxEmbedDepth-1, cache)
	}
	leaves, redactedLeaves, splitMask, splitKeyMask, splitNumMask, keyClean, dirtyNumbers, err := collectSplitStringRedactions(rawBytes, plainRedact, leafRedact, exactValues)
	if err != nil {
		return document, false
	}
	state := &jsonRedactionState{
		redactText:     plainRedact,
		leafRedact:     leafRedact,
		exactValues:    exactValues,
		leaves:         leaves,
		redactedLeaves: redactedLeaves,
		splitMask:      splitMask,
		splitKeyMask:   splitKeyMask,
		splitNumMask:   splitNumMask,
		keyClean:       keyClean,
		dirtyNumbers:   dirtyNumbers,
	}
	redacted, err := state.redactValue(rawBytes, 0)
	if err != nil {
		return document, false
	}
	if containsAnyExactValue(redacted, exactValues) {
		redacted = []byte(`"` + redactedValue + `"`)
	}
	start := strings.Index(document, trimmed)
	return document[:start] + string(redacted) + document[start+len(trimmed):], true
}

func redactJSONLeafText(value string, redactText func(string) string, exactValues []string, remainingDepth int, cache map[string]string) string {
	if value == "" {
		return value
	}
	if cache != nil {
		if cached, ok := cache[value]; ok {
			return cached
		}
	}
	var out string
	if startsWithJSONDelimiter(value) {
		if remainingDepth <= 0 {
			out = redactedValue
		} else if doc, ok := jsonDocumentWithBudget(value, redactText, exactValues, remainingDepth, cache); ok {
			out = doc
		} else if scalar, ok := jsonStringScalarWithBudget(value, redactText, exactValues, remainingDepth, cache); ok {
			if containsAnyExactValue([]byte(scalar), exactValues) {
				trimmed := strings.TrimSpace(scalar)
				start := strings.Index(scalar, trimmed)
				out = scalar[:start] + `"` + redactedValue + `"` + scalar[start+len(trimmed):]
			} else {
				out = scalar
			}
		} else {
			out = redactText(value)
		}
	} else {
		out = redactText(value)
	}
	if cache != nil {
		cache[value] = out
	}
	return out
}

type jsonRedactionState struct {
	redactText     func(string) string
	leafRedact     func(string) string
	exactValues    []string
	leaves         []string
	redactedLeaves []string
	splitMask      map[int]bool
	splitKeyMask   map[int]bool
	splitNumMask   map[int]bool
	keyClean       bool
	dirtyNumbers   map[int]string
	leafIndex      int
	keyIndex       int
	numIndex       int
}

func containsAnyExactValue(raw []byte, exactValues []string) bool {
	if len(exactValues) == 0 {
		return false
	}
	for _, secret := range exactValues {
		if secret != "" && bytes.Contains(raw, []byte(secret)) {
			return true
		}
	}
	return false
}

func (s *jsonRedactionState) redactValue(raw []byte, depth int) ([]byte, error) {
	switch raw[0] {
	case '"':
		idx := s.leafIndex
		s.leafIndex++
		if s.splitMask[idx] {
			return []byte(`"` + redactedValue + `"`), nil
		}
		var out []byte
		if idx < len(s.redactedLeaves) {
			if s.redactedLeaves[idx] == s.leaves[idx] {
				out = raw
			} else {
				var err error
				out, err = encodeJSONString(s.redactedLeaves[idx])
				if err != nil {
					return nil, err
				}
			}
		} else {
			var value string
			if idx < len(s.leaves) {
				value = s.leaves[idx]
			} else if err := json.Unmarshal(raw, &value); err != nil {
				return nil, err
			}
			redacted := s.leafRedact(value)
			if redacted == value {
				out = raw
			} else {
				var err error
				out, err = encodeJSONString(redacted)
				if err != nil {
					return nil, err
				}
			}
		}
		if containsAnyExactValue(out, s.exactValues) {
			return []byte(`"` + redactedValue + `"`), nil
		}
		return out, nil
	case '{', '[':
		if depth >= maxJSONDocumentDepth {
			return []byte(`"` + redactedValue + `"`), nil
		}
		return s.redactContainer(raw, depth+1)
	default:
		if isJSONNumberStart(raw[0]) {
			idx := s.numIndex
			s.numIndex++
			if s.splitNumMask[idx] || containsAnyExactValue(raw, s.exactValues) {
				return []byte(`"` + redactedValue + `"`), nil
			}
			if redacted, ok := s.dirtyNumbers[idx]; ok {
				return encodeJSONString(redacted)
			}
		}
		return raw, nil
	}
}

func isJSONNumberStart(b byte) bool {
	return b == '-' || (b >= '0' && b <= '9')
}

func (s *jsonRedactionState) redactContainer(raw []byte, depth int) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	object := raw[0] == '{'
	var seenKeys map[string]string
	var emittedByOriginal map[string]string
	var nextSuffix map[string]int
	if object {
		seenKeys = make(map[string]string)
		emittedByOriginal = make(map[string]string)
		nextSuffix = make(map[string]int)
		if !s.keyClean || len(s.exactValues) > 0 || len(s.splitKeyMask) > 0 {
			if err := reserveUnchangedObjectKeys(raw, depth, s.keyIndex, s.leafRedact, s.exactValues, s.splitKeyMask, s.keyClean, seenKeys); err != nil {
				return nil, err
			}
		}
	}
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
			keyIdx := s.keyIndex
			s.keyIndex++
			redactedKey, decodedKey, keyChanged, err := redactJSONObjectKey(key, s.leafRedact, s.exactValues, s.splitKeyMask[keyIdx], s.keyClean, seenKeys, emittedByOriginal, nextSuffix)
			if err != nil {
				return nil, err
			}
			out.Write(raw[copied : previous+offset])
			out.Write(redactedKey)
			copied = end
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return nil, err
			}
			valEnd := int(decoder.InputOffset())
			valStart := valEnd - len(value)
			redacted, err := s.redactValue(value, depth)
			if err != nil {
				return nil, err
			}
			if jsonKeyRedactsValue(decodedKey, keyChanged, value, s.redactText) {
				redacted = []byte(`"` + redactedValue + `"`)
			}
			out.Write(raw[copied:valStart])
			out.Write(redacted)
			copied = valEnd
			continue
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		end := int(decoder.InputOffset())
		start := end - len(value)
		redacted, err := s.redactValue(value, depth)
		if err != nil {
			return nil, err
		}
		out.Write(raw[copied:start])
		out.Write(redacted)
		copied = end
	}
	out.Write(raw[copied:])
	return out.Bytes(), nil
}

func redactJSONObjectKey(raw []byte, redactText func(string) string, exactValues []string, forceRedact, keyClean bool, seen, emittedByOriginal map[string]string, nextSuffix map[string]int) ([]byte, string, bool, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, "", false, err
	}
	if !forceRedact {
		if emitted, ok := emittedByOriginal[value]; ok {
			if emitted == value && !containsAnyExactValue(raw, exactValues) {
				return raw, value, false, nil
			}
			encoded, err := encodeJSONString(emitted)
			if err != nil {
				return nil, "", false, err
			}
			if !containsAnyExactValue(encoded, exactValues) {
				return encoded, value, emitted != value, nil
			}
		}
	}
	redacted := redactedValue
	if !forceRedact {
		if keyClean {
			redacted = value
		} else {
			redacted = redactText(value)
		}
		if len(exactValues) > 0 {
			encodedCheck := raw
			if redacted != value {
				if encoded, err := encodeJSONString(redacted); err == nil {
					encodedCheck = encoded
				}
			} else if encoded, err := encodeJSONString(value); err == nil && containsAnyExactValue(encoded, exactValues) {
				encodedCheck = encoded
			}
			if containsAnyExactValue(encodedCheck, exactValues) {
				redacted = redactedValue
			}
		}
	}
	keyChanged := forceRedact || redacted != value
	candidate := redacted
	if prevOriginal, taken := seen[candidate]; taken && (forceRedact || prevOriginal != value) {
		n := max(nextSuffix[redacted], 2)
		for ; ; n++ {
			candidate = fmt.Sprintf("%s (%d)", redacted, n)
			if existing, taken := seen[candidate]; !taken || (!forceRedact && existing == value) {
				nextSuffix[redacted] = n + 1
				break
			}
		}
	}
	seen[candidate] = value
	if !forceRedact {
		emittedByOriginal[value] = candidate
	}
	if candidate == value {
		return raw, value, false, nil
	}
	encoded, err := encodeJSONString(candidate)
	if err != nil {
		return nil, "", false, err
	}
	return encoded, value, keyChanged, nil
}

func reserveUnchangedObjectKeys(raw []byte, depth, startKeyIdx int, redactText func(string) string, exactValues []string, splitKeyMask map[int]bool, keyClean bool, seen map[string]string) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if _, err := decoder.Token(); err != nil {
		return err
	}
	keyIdx := startKeyIdx
	for decoder.More() {
		previous := int(decoder.InputOffset())
		tok, err := decoder.Token()
		if err != nil {
			return err
		}
		end := int(decoder.InputOffset())
		value, ok := tok.(string)
		if !ok {
			return errors.New("JSON object key is not a string")
		}
		offset := bytes.IndexByte(raw[previous:end], '"')
		if offset < 0 {
			return errors.New("JSON object key has no opening quote")
		}
		keyRaw := raw[previous+offset : end]
		forceRedact := splitKeyMask[keyIdx]
		keyIdx++
		if !forceRedact && isUnchangedObjectKey(keyRaw, value, redactText, exactValues, keyClean) {
			seen[value] = value
		}
		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return err
		}
		if len(splitKeyMask) > 0 {
			nestedKeys, err := countObjectKeysInRaw(skipped, depth)
			if err != nil {
				return err
			}
			keyIdx += nestedKeys
		}
	}
	return nil
}

func countObjectKeysInRaw(raw []byte, depth int) (int, error) {
	if len(raw) == 0 || (raw[0] != '{' && raw[0] != '[') || depth >= maxJSONDocumentDepth {
		return 0, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if _, err := decoder.Token(); err != nil {
		return 0, err
	}
	object := raw[0] == '{'
	count := 0
	for decoder.More() {
		if object {
			if _, err := decoder.Token(); err != nil {
				return 0, err
			}
			count++
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return 0, err
		}
		nested, err := countObjectKeysInRaw(value, depth+1)
		if err != nil {
			return 0, err
		}
		count += nested
	}
	return count, nil
}

func isUnchangedObjectKey(raw []byte, value string, redactText func(string) string, exactValues []string, keyClean bool) bool {
	if !keyClean && redactText(value) != value {
		return false
	}
	if len(exactValues) == 0 {
		return true
	}
	if containsAnyExactValue(raw, exactValues) {
		return false
	}
	if encoded, err := encodeJSONString(value); err == nil && containsAnyExactValue(encoded, exactValues) {
		return false
	}
	return true
}

func jsonKeyRedactsValue(decodedKey string, keyChanged bool, value []byte, redactText func(string) string) bool {
	if isJSONEmptyOrNull(value) {
		return false
	}
	if isJSONNonSecretKey(decodedKey, value) {
		return false
	}
	if isJSONSensitiveHeaderKey(decodedKey) {
		return true
	}
	if isJSONIncompleteHeaderPrefixKey(decodedKey, value) {
		return isJSONScalarValue(value)
	}
	if isJSONURLOrHeaderKey(decodedKey) {
		return false
	}
	if !isJSONContextualKeyCandidate(decodedKey) {
		return false
	}
	if keyChanged && !isJSONSensitiveFieldName(decodedKey) {
		return false
	}
	if strings.Contains(decodedKey, redactedValue) && !isJSONSensitiveFieldName(decodedKey) {
		return false
	}
	probeKey := strings.TrimSpace(decodedKey)
	if probeKey == "" {
		probeKey = decodedKey
	}
	canonicalKey, err := encodeJSONString(probeKey)
	if err != nil {
		return false
	}
	probe := string(value)
	if (value[0] == '{' || value[0] == '[') && len(probe) > jsonContainerProbeBytes {
		probe = probe[:jsonContainerProbeBytes]
	}
	prefix := string(canonicalKey) + ":"
	if value[0] == '[' || value[0] == '{' {
		return sensitiveTextPlain(prefix+probe) != sensitiveTextPlain(prefix)+sensitiveTextPlain(probe)
	}
	return redactText(prefix+probe) != redactText(prefix)+redactText(probe)
}

func isJSONURLOrHeaderKey(key string) bool {
	return strings.Contains(key, "://") || openHeaderLineRe.MatchString(key)
}

func isJSONSensitiveHeaderKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ":"))
	switch strings.ToLower(trimmed) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "txn-token", "transaction-token", "accountkey", "sharedaccesskey", "sharedaccesssignature":
		return true
	}
	if isJSONURLOrHeaderKey(key) {
		return false
	}
	return jsonDecoratedSensitiveKeyRe.MatchString(trimmed)
}

func isJSONEmptyOrNull(value []byte) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`))
}

func isJSONScalarValue(value []byte) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) > 0 && trimmed[0] != '{' && trimmed[0] != '['
}

func isJSONIncompleteHeaderPrefixKey(key string, value []byte) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || strings.Contains(trimmed, "://") {
		return false
	}
	if jsonIncompleteHeaderPrefixRe.MatchString(trimmed) {
		return true
	}
	return isJSONPartialAuthSchemeSplit(key, value)
}

func isJSONPartialAuthSchemeSplit(key string, value []byte) bool {
	if !jsonAuthHeaderColonPrefixRe.MatchString(key) || len(value) == 0 || value[0] != '"' {
		return false
	}
	var decoded string
	if err := json.Unmarshal(value, &decoded); err != nil || decoded == "" {
		return false
	}
	return authorizationHeaderRe.MatchString(key + decoded)
}

var (
	jsonSensitiveFieldNameRe     = regexp.MustCompile(`(?i)^` + sensitiveName + `$`)
	jsonAuthHeaderColonPrefixRe  = regexp.MustCompile(`(?i)^\s*(?:proxy-)?authorization\s*:\s*[a-z-]*$`)
	jsonIncompleteHeaderPrefixRe = regexp.MustCompile(`(?i)^(?:(?:proxy-)?authorization\s*:\s*(?:bearer|basic|token|digest|negotiate|ntlm|apikey|api-key|key|bot|sso-key)|(?:set-)?cookie\s*:\s*[a-z0-9._~+-]+\s*=)$`)
	jsonDecoratedSensitiveKeyRe  = regexp.MustCompile(`(?i)^(?:[a-z0-9]+[-_.\s]+)*(?:(?:proxy[-_]?)?authorization(?:[-_]?(?:header|headers|value|values|token|tokens|key|keys|secret|secrets|credential|credentials|data|payload))?|(?:set[-_]?)?cookies?(?:[-_]?(?:jar|jars|header|headers|value|values|store|string|data|payload|list|map))?|(?:txn|transaction)[-_]?tokens?(?:[-_]?(?:header|headers|value|values|string|data|payload))?|account[-_]?key|shared[-_]?access[-_]?(?:key|signature))$`)
	jsonContextualKeyHintRe      = regexp.MustCompile(`(?i)(?:api[-_]?key|token|secret|password|passphrase|passwd|pwd|credential|private[-_]?key|authorization|cookie|accountkey|sharedaccesskey|sharedaccesssignature)`)
)

func isJSONSensitiveFieldName(key string) bool {
	if isJSONURLOrHeaderKey(key) {
		return false
	}
	fields := strings.Fields(key)
	if len(fields) == 0 {
		return false
	}
	return jsonSensitiveFieldNameRe.MatchString(fields[len(fields)-1])
}

func isJSONContextualKeyCandidate(key string) bool {
	return jsonContextualKeyHintRe.MatchString(key)
}

func isJSONNonSecretKey(key string, value []byte) bool {
	normalized := strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(key))
	switch normalized {
	case "tokenizer", "tokenizername", "tokenizermodel", "tokenizerencoding", "tokenizerid":
		return true
	}
	if len(value) == 0 {
		return false
	}
	isNull := bytes.Equal(bytes.TrimSpace(value), []byte("null"))
	if value[0] == '{' || value[0] == '[' || isNull {
		switch normalized {
		case "tokenusage", "tokenstats", "tokencounts", "tokenmetrics":
			return true
		}
		if !isNull {
			return false
		}
	}
	if !isJSONNumberStart(value[0]) && !isNull {
		return false
	}
	switch normalized {
	case "maxtokens",
		"maxoutputtokens",
		"maxinputtokens",
		"maxcompletiontokens",
		"contextwindowtokens",
		"prompttokens",
		"completiontokens",
		"inputtokens",
		"outputtokens",
		"cachedinputtokens",
		"cachedreadtokens",
		"cachedwritetokens",
		"cachereadinputtokens",
		"cachecreationinputtokens",
		"cachewriteinputtokens",
		"totaltokens",
		"totaltokencount",
		"tokencount",
		"cachedtokens",
		"reasoningtokens",
		"budgettokens",
		"approximatetokens",
		"tokenbudget",
		"tokenlimit",
		"tokenusage",
		"tooloutputtokenlimit":
		return true
	}
	return false
}

func collectSplitStringRedactions(raw []byte, redactText, leafRedact func(string) string, exactValues []string) ([]string, []string, map[int]bool, map[int]bool, map[int]bool, bool, map[int]string, error) {
	var leaves []string
	var arrayGroups [][2]int
	var tokens []jsonStringToken
	var numbers []string
	if err := collectJSONStringLeaves(raw, 0, &leaves, &arrayGroups, &tokens, &numbers); err != nil {
		return nil, nil, nil, nil, nil, false, nil, err
	}
	dirtyNumbers := collectDirtyNumbers(numbers, redactText)
	if len(leaves) == 0 && len(tokens) == 0 {
		return leaves, nil, nil, nil, nil, true, dirtyNumbers, nil
	}
	var mask map[int]bool
	var pemMask map[int]bool
	var nonExactMask map[int]bool
	keyPEMLeaves, splitKeyMask, splitNumMask := markGlobalPEMSpansFromTokens(tokens)
	if len(keyPEMLeaves) > 0 {
		mask = make(map[int]bool, len(keyPEMLeaves))
		pemMask = make(map[int]bool, len(keyPEMLeaves))
		nonExactMask = make(map[int]bool, len(keyPEMLeaves))
		for idx := range keyPEMLeaves {
			mask[idx] = true
			pemMask[idx] = true
			nonExactMask[idx] = true
		}
	}
	exactLeafMask, exactKeyMask, exactNumMask := markExactSplitTokens(tokens, exactValues)
	if len(exactLeafMask) > 0 {
		if mask == nil {
			mask = make(map[int]bool, len(exactLeafMask))
		}
		for idx := range exactLeafMask {
			mask[idx] = true
		}
	}
	if len(exactKeyMask) > 0 {
		if splitKeyMask == nil {
			splitKeyMask = make(map[int]bool, len(exactKeyMask))
		}
		for idx := range exactKeyMask {
			splitKeyMask[idx] = true
		}
	}
	if len(exactNumMask) > 0 {
		if splitNumMask == nil {
			splitNumMask = make(map[int]bool, len(exactNumMask))
		}
		for idx := range exactNumMask {
			splitNumMask[idx] = true
		}
	}
	keyClean := areObjectKeysClean(tokens, redactText)
	if len(leaves) < 2 {
		return leaves, nil, mask, splitKeyMask, splitNumMask, keyClean, dirtyNumbers, nil
	}
	exactMask := markExactSplitLeaves(leaves, exactValues)
	if len(exactMask) > 0 {
		if mask == nil {
			mask = make(map[int]bool, len(exactMask))
		}
		for idx := range exactMask {
			mask[idx] = true
		}
	}
	if len(leaves) >= 2 && hasOnlySingleNonEmptyLeaf(leaves) {
		redactedLeaves := make([]string, len(leaves))
		for i, leaf := range leaves {
			if leaf != "" {
				redactedLeaves[i] = leafRedact(leaf)
			}
		}
		return leaves, redactedLeaves, mask, splitKeyMask, splitNumMask, keyClean, dirtyNumbers, nil
	}
	redactedLeaves, mask := collectSplitLeafRedactions(leaves, arrayGroups, redactText, leafRedact, mask, pemMask, nonExactMask)
	return leaves, redactedLeaves, mask, splitKeyMask, splitNumMask, keyClean, dirtyNumbers, nil
}

func collectSplitLeafRedactions(leaves []string, arrayGroups [][2]int, redactText, leafRedact func(string) string, mask, pemMask, nonExactMask map[int]bool) ([]string, map[int]bool) {
	joined := strings.Join(leaves, "\n")
	joinedRedacted := redactText(joined)
	if joinedRedacted == joined {
		redactedLeaves := redactEmbeddedJSONLeaves(leaves, leafRedact)
		for _, group := range arrayGroups {
			mask = markConcatSplitMatches(leaves, leaves, group[0], group[1], redactText, mask, pemMask, nonExactMask)
		}
		if len(mask) == 0 {
			mask = nil
		}
		return redactedLeaves, mask
	}
	redactedLeaves, plainRedactedLeaves := redactLeavesWithPlainSplit(leaves, redactText, leafRedact)
	if joinedRedacted != strings.Join(plainRedactedLeaves, "\n") {
		if mask == nil {
			mask = make(map[int]bool)
		}
		if pemMask == nil {
			pemMask = make(map[int]bool)
		}
		if nonExactMask == nil {
			nonExactMask = make(map[int]bool)
		}
		markGlobalPEMSpans(leaves, joined, pemMask)
		for idx := range pemMask {
			mask[idx] = true
			nonExactMask[idx] = true
		}
		for _, group := range arrayGroups {
			newlineGroupMask := markArrayGroupSplitMatches(leaves, plainRedactedLeaves, group[0], group[1], "\n", redactText, nil, joined, joinedRedacted)
			for idx := range newlineGroupMask {
				mask[idx] = true
				nonExactMask[idx] = true
			}
		}
	}
	for _, group := range arrayGroups {
		mask = markConcatSplitMatches(leaves, plainRedactedLeaves, group[0], group[1], redactText, mask, pemMask, nonExactMask)
	}
	if len(mask) == 0 {
		mask = nil
	}
	return redactedLeaves, mask
}

func redactLeavesWithPlainSplit(leaves []string, redactText, leafRedact func(string) string) ([]string, []string) {
	redactedLeaves := make([]string, len(leaves))
	hasEmbedded := anyEmbeddedJSONLeaf(leaves)
	plainRedactedLeaves := redactedLeaves
	if hasEmbedded {
		plainRedactedLeaves = make([]string, len(leaves))
	}
	for i, leaf := range leaves {
		if hasEmbedded && startsWithJSONDelimiter(leaf) {
			redactedLeaves[i] = leafRedact(leaf)
			plainRedactedLeaves[i] = redactText(leaf)
		} else {
			r := leafRedact(leaf)
			redactedLeaves[i] = r
			if hasEmbedded {
				plainRedactedLeaves[i] = r
			}
		}
	}
	return redactedLeaves, plainRedactedLeaves
}

func anyEmbeddedJSONLeaf(leaves []string) bool {
	return slices.ContainsFunc(leaves, startsWithJSONDelimiter)
}

func hasOnlySingleNonEmptyLeaf(leaves []string) bool {
	nonEmpty := 0
	for _, leaf := range leaves {
		if leaf != "" {
			nonEmpty++
			if nonEmpty > 1 {
				return false
			}
		}
	}
	return nonEmpty <= 1
}

func collectDirtyNumbers(numbers []string, redactText func(string) string) map[int]string {
	if len(numbers) == 0 {
		return nil
	}
	joined := strings.Join(numbers, "\n")
	joinedRedacted := redactText(joined)
	if joinedRedacted == joined {
		return nil
	}
	lines := strings.Split(joinedRedacted, "\n")
	if len(lines) == len(numbers) {
		var dirty map[int]string
		for i, num := range numbers {
			if lines[i] != num {
				if dirty == nil {
					dirty = make(map[int]string)
				}
				dirty[i] = lines[i]
			}
		}
		return dirty
	}
	var dirty map[int]string
	for i, num := range numbers {
		if redacted := redactText(num); redacted != num {
			if dirty == nil {
				dirty = make(map[int]string)
			}
			dirty[i] = redacted
		}
	}
	return dirty
}

func redactEmbeddedJSONLeaves(leaves []string, redactText func(string) string) []string {
	var redactedLeaves []string
	for i, leaf := range leaves {
		if !startsWithJSONDelimiter(leaf) {
			continue
		}
		redacted := redactText(leaf)
		if redacted == leaf {
			continue
		}
		if redactedLeaves == nil {
			redactedLeaves = make([]string, len(leaves))
			copy(redactedLeaves, leaves)
		}
		redactedLeaves[i] = redacted
	}
	if redactedLeaves == nil {
		return leaves
	}
	return redactedLeaves
}

func startsWithJSONDelimiter(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 {
		return false
	}
	return trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"'
}

func areObjectKeysClean(tokens []jsonStringToken, redactText func(string) string) bool {
	var keys strings.Builder
	for _, tok := range tokens {
		if tok.keyIdx < 0 {
			continue
		}
		if startsWithJSONDelimiter(tok.text) {
			return false
		}
		if keys.Len() > 0 {
			keys.WriteByte('\n')
		}
		keys.WriteString(tok.text)
	}
	if keys.Len() == 0 {
		return true
	}
	joined := keys.String()
	return redactText(joined) == joined
}

func markConcatSplitMatches(leaves, redactedLeaves []string, start, end int, redactText func(string) string, mask, pemMask, nonExactMask map[int]bool) map[int]bool {
	flushRun := func(runStart, runEnd int) {
		if runEnd-runStart < 2 {
			return
		}
		mask = markArrayGroupSplitMatches(leaves, redactedLeaves, runStart, runEnd, "", redactText, mask, "", "")
	}
	runStart := start
	for i := start; i < end; i++ {
		if leaves[i] == redactedValue {
			flushRun(runStart, i)
			runStart = i + 1
			continue
		}
		if isCompletedRedactedLeaf(leaves[i]) {
			if spanStart, spanEnd := extendAdjacentShellContinuationAfterRedacted(leaves, runStart, i, end, pemMask); spanEnd-spanStart >= 2 {
				flushRun(runStart, spanStart)
				mask = markArrayGroupSplitMatches(leaves, redactedLeaves, spanStart, spanEnd, "", redactText, mask, "", "")
				i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
				continue
			}
			if spanStart, spanEnd := extendConcatenatedQuotedSpanAfterLeaf(leaves, runStart, i, end, pemMask); spanEnd-spanStart >= 2 {
				flushRun(runStart, spanStart)
				mask = markArrayGroupSplitMatches(leaves, redactedLeaves, spanStart, spanEnd, "", redactText, mask, "", "")
				i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
				continue
			}
			flushRun(runStart, i)
			runStart = i + 1
			continue
		}
		if mask[i] {
			if spanStart, spanEnd := extendBoundaryContinuationSpan(leaves, redactedLeaves, runStart, i, end, redactText, pemMask, nonExactMask); spanEnd-spanStart >= 2 {
				flushRun(runStart, spanStart)
				mask = markArrayGroupSplitMatches(leaves, redactedLeaves, spanStart, spanEnd, "", redactText, mask, "", "")
				i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
				continue
			}
			if spanStart, spanEnd := extendConcatenatedQuotedSpanAfterLeaf(leaves, runStart, i, end, pemMask); spanEnd-spanStart >= 2 {
				flushRun(runStart, spanStart)
				mask = markArrayGroupSplitMatches(leaves, redactedLeaves, spanStart, spanEnd, "", redactText, mask, "", "")
				i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
				continue
			}
			flushRun(runStart, i)
			if !pemMask[i] && i+1 < end && (hasTrailingFragmentAfterDelimiter(leaves[i]) || hasPendingAssignmentPrefix(leaves[i])) {
				runStart = i
			} else {
				runStart = i + 1
			}
			continue
		}
		if redactedLeaves[i] == leaves[i] && hasSensitiveAssignmentHeadAtEnd(leaves[i]) {
			if runStart < i {
				if spanStart, spanEnd := extendPrefixContinuationSpan(leaves, redactedLeaves, runStart, i, end, redactText, pemMask, nonExactMask); spanEnd-spanStart >= 2 {
					flushRun(runStart, spanStart)
					mask = markArrayGroupSplitMatches(leaves, redactedLeaves, spanStart, spanEnd, "", redactText, mask, "", "")
					i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
					continue
				}
			}
			if spanEnd := extendPrefixHeadValueSpan(leaves, i, end, leaves[i], pemMask); spanEnd-i >= 2 {
				flushRun(runStart, i)
				mask = markArrayGroupSplitMatches(leaves, redactedLeaves, i, spanEnd, "", redactText, mask, "", "")
				i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
				continue
			}
		}
		if redactedLeaves[i] == leaves[i] && hasSplitTailAssignmentBackslash(leaves[i]) {
			if runStart < i {
				if spanStart, spanEnd := extendPrefixContinuationSpan(leaves, redactedLeaves, runStart, i, end, redactText, pemMask, nonExactMask); spanEnd-spanStart >= 2 {
					flushRun(runStart, spanStart)
					mask = markArrayGroupSplitMatches(leaves, redactedLeaves, spanStart, spanEnd, "", redactText, mask, "", "")
					i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
					continue
				}
			}
			spanEnd := extendEscapedQuoteAssignmentSpan(leaves, i, end, pemMask)
			if spanEnd-i >= 2 {
				flushRun(runStart, i)
				mask = markArrayGroupSplitMatches(leaves, redactedLeaves, i, spanEnd, "", redactText, mask, "", "")
				i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
				continue
			}
		}
		if redactedLeaves[i] != leaves[i] {
			if spanStart, spanEnd := extendRedactedBoundarySpan(leaves, redactedLeaves, runStart, i, end, redactText, pemMask, nonExactMask); spanEnd-spanStart >= 2 {
				flushRun(runStart, spanStart)
				mask = markArrayGroupSplitMatches(leaves, redactedLeaves, spanStart, spanEnd, "", redactText, mask, "", "")
				i, runStart = advanceConcatAfterSpan(leaves, redactedLeaves, spanEnd, end, pemMask)
				continue
			}
			flushRun(runStart, i)
			if i+1 < end && hasTrailingFragmentAfterDelimiter(leaves[i]) {
				runStart = i
			} else {
				runStart = i + 1
			}
		}
	}
	flushRun(runStart, end)
	mask = markSplitTokensInGroup(leaves, start, end, mask)
	return mask
}

func isCompletedRedactedLeaf(leaf string) bool {
	if !strings.HasSuffix(leaf, `"`+redactedValue+`"`) && !strings.HasSuffix(leaf, `'`+redactedValue+`'`) && !strings.HasSuffix(leaf, "`"+redactedValue+"`") && !strings.HasSuffix(leaf, `\"`+redactedValue+`\"`) && !strings.HasSuffix(leaf, `\'`+redactedValue+`\'`) {
		return false
	}
	return redactSensitiveAssignments(leaf) == leaf
}

func extendAdjacentShellContinuationAfterRedacted(leaves []string, runStart, idx, end int, stopMask map[int]bool) (int, int) {
	if quote, escape, ok := openAdjacentShellStateAtEnd(leaves[idx]); ok {
		if quote != 0 || hasAdjacentQuotedShellFollowLeaf(leaves, idx, end, stopMask) {
			return idx, extendContinuationTail(leaves, idx, end, false, false, true, openWordScanState{quote: quote, escape: escape, shellSingleQuote: true}, stopMask, nil)
		}
		return idx, idx + 1
	}
	if runStart < idx {
		prefix := strings.Join(leaves[runStart:idx+1], "")
		if quote, escape, ok := openAdjacentShellStateAtEnd(prefix); ok {
			if quote != 0 || hasAdjacentQuotedShellFollowLeaf(leaves, idx, end, stopMask) {
				return runStart, extendContinuationTail(leaves, idx, end, false, false, true, openWordScanState{quote: quote, escape: escape, shellSingleQuote: true}, stopMask, nil)
			}
		}
	}
	return idx, idx + 1
}

func advanceConcatAfterSpan(leaves, redactedLeaves []string, spanEnd, end int, pemMask map[int]bool) (int, int) {
	lastIdx := spanEnd - 1
	if spanEnd < end && hasTrailingOpenTail(leaves[lastIdx], redactedLeaves[lastIdx]) {
		return lastIdx - 1, spanEnd
	}
	if spanEnd < end && !pemMask[lastIdx] && (hasTrailingFragmentAfterDelimiter(leaves[lastIdx]) || hasPendingAssignmentPrefix(leaves[lastIdx])) {
		return lastIdx, lastIdx
	}
	return lastIdx, spanEnd
}

func hasTrailingFragmentAfterDelimiter(leaf string) bool {
	if idx := strings.LastIndexAny(leaf, "\r\n"); idx >= 0 && idx+1 < len(leaf) {
		if strings.TrimSpace(leaf[idx+1:]) != "" {
			return true
		}
	}
	if idx := strings.LastIndexAny(leaf, ";,"); idx >= 0 && idx+1 < len(leaf) {
		tail := strings.TrimSpace(leaf[idx+1:])
		if tail != "" && isIdentifierTailFragment(tail) {
			return true
		}
	}
	return false
}

func isIdentifierTailFragment(tail string) bool {
	for i := range len(tail) {
		c := tail[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '-', '.', '"', '\'', ':':
			continue
		default:
			return false
		}
	}
	return true
}

func hasPendingAssignmentPrefix(leaf string) bool {
	trimmed := strings.TrimSpace(leaf)
	if trimmed == "" {
		return false
	}
	return hasSensitiveAssignmentHeadAtEnd(leaf) || hasSplitTailAssignmentBackslash(leaf) || strings.HasSuffix(trimmed, ":")
}

func extendBoundaryContinuationSpan(leaves, redactedLeaves []string, runStart, idx, end int, redactText func(string) string, pemMask, nonExactMask map[int]bool) (int, int) {
	if !pemMask[idx] && runStart < idx {
		if spanStart, spanEnd := extendPrefixContinuationSpan(leaves, redactedLeaves, runStart, idx, end, redactText, pemMask, nonExactMask); spanEnd-spanStart >= 2 {
			return spanStart, spanEnd
		}
	}
	if idx+1 < end {
		if spanEnd := extendContinuationSpan(leaves, redactedLeaves, idx, end, pemMask, nonExactMask); spanEnd-idx >= 2 {
			return idx, spanEnd
		}
	}
	return idx, idx + 1
}

func extendRedactedBoundarySpan(leaves, redactedLeaves []string, runStart, idx, end int, redactText func(string) string, pemMask, nonExactMask map[int]bool) (int, int) {
	if runStart < idx {
		if spanStart, spanEnd := extendPrefixContinuationSpan(leaves, redactedLeaves, runStart, idx, end, redactText, pemMask, nonExactMask); spanEnd-spanStart >= 2 {
			return spanStart, spanEnd
		}
	}
	if spanEnd := extendOpenTailSpan(leaves, redactedLeaves, idx, end, pemMask, nonExactMask); spanEnd-idx >= 2 {
		return idx, spanEnd
	}
	if spanStart, spanEnd := extendConcatenatedQuotedSpanAfterLeaf(leaves, runStart, idx, end, pemMask); spanEnd-spanStart >= 2 {
		return spanStart, spanEnd
	}
	return idx, idx + 1
}

func extendConcatenatedQuotedSpanAfterLeaf(leaves []string, runStart, idx, end int, stopMask map[int]bool) (int, int) {
	if idx+1 >= end {
		return idx, idx + 1
	}
	prefix := strings.Join(leaves[runStart:idx+1], "")
	head, valEnd, ok := closedNonShellQuotedAssignmentAtEnd(prefix)
	if !ok {
		head, valEnd, ok = closedNonShellQuotedAssignmentAtEnd(leaves[idx])
		if !ok {
			return idx, idx + 1
		}
		runStart = idx
		prefix = leaves[idx]
	}
	tailStart := max(len(leaves[idx])-(len(prefix)-valEnd), 0)
	spanEnd := extendConcatenatedQuotedTailFromOffset(leaves, idx, tailStart, end, isGoRawBacktickHead(head), stopMask)
	if spanEnd <= idx+1 {
		return idx, idx + 1
	}
	return runStart, spanEnd
}

func closedNonShellQuotedAssignmentAtEnd(text string) (string, int, bool) {
	var parity lineQuoteParity
	pos := 0
	for pos < len(text) {
		loc := sensitiveAssignmentHeadRe.FindStringIndex(text[pos:])
		if loc == nil {
			return "", 0, false
		}
		matchStart := pos + loc[0]
		valStart, skip := normalizeArrowAssignment(text, matchStart, pos+loc[1])
		if skip {
			pos = valStart
			continue
		}
		head := text[matchStart:valStart]
		valLen := scanSensitiveAssignmentValue(text, matchStart, valStart, head, &parity)
		if valLen == 0 {
			pos = valStart
			continue
		}
		valEnd := valStart + valLen
		if !isShellAssignmentContext(text, matchStart, head) {
			first := text[valStart]
			if first == '"' || first == '\'' || first == '`' || strings.HasPrefix(text[valStart:], `\"`) || strings.HasPrefix(text[valStart:], `\'`) {
				if isValidConcatTailRemainder(text[valEnd:]) {
					return head, valEnd, true
				}
			}
		}
		pos = valEnd
	}
	return "", 0, false
}

func isValidConcatTailRemainder(rem string) bool {
	if rem == "" {
		return true
	}
	i, closed := skipConcatTriviaOrOpenComment(rem, 0)
	if !closed {
		return true
	}
	if i == len(rem) {
		return true
	}
	if rem[i] != '+' || (i+1 < len(rem) && (rem[i+1] == '+' || rem[i+1] == '=')) {
		return false
	}
	i, closed = skipConcatTriviaOrOpenComment(rem, i+1)
	if !closed || i == len(rem) {
		return true
	}
	return rem[i:] == `\`
}

func skipConcatTriviaOrOpenComment(s string, i int) (int, bool) {
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' {
			if i+1 == len(s) {
				return i, false
			}
			if s[i+1] == '/' {
				i += 2
				for i < len(s) && s[i] != '\n' && s[i] != '\r' {
					i++
				}
				if i == len(s) {
					return i, false
				}
				continue
			}
			if s[i+1] == '*' {
				endIdx := strings.Index(s[i+2:], "*/")
				if endIdx < 0 {
					return i, false
				}
				i += 2 + endIdx + 2
				continue
			}
		}
		break
	}
	return i, true
}

func extendConcatenatedQuotedTailLeaves(leaves []string, idx, end int, goRaw, havePlus bool, stopMask map[int]bool) int {
	return extendConcatenatedQuotedLeavesFrom(leaves, idx+1, 0, idx+1, end, goRaw, !havePlus, stopMask)
}

func extendConcatenatedQuotedTailFromOffset(leaves []string, idx, offset, end int, goRaw bool, stopMask map[int]bool) int {
	return extendConcatenatedQuotedLeavesFrom(leaves, idx, offset, idx+1, end, goRaw, true, stopMask)
}

func extendConcatenatedQuotedLeavesFrom(leaves []string, cur, i, spanEnd, end int, goRaw, wantPlus bool, stopMask map[int]bool) int {
	for cur < end && !stopMask[cur] {
		var ok bool
		cur, i, ok = skipConcatTriviaAcrossLeaves(leaves, cur, i, end, stopMask)
		if !ok || cur >= end || stopMask[cur] {
			return spanEnd
		}
		leaf := leaves[cur]
		if wantPlus {
			if leaf[i] != '+' || isDoublePlusOrAssignAcrossLeaves(leaves, cur, i, end, stopMask) {
				return spanEnd
			}
			i++
			if i >= len(leaf) {
				cur++
				i = 0
			}
			wantPlus = false
			continue
		}
		nextCur, nextOffset, consumed := consumeConcatenatedQuotedLeaf(leaves, cur, i, end, goRaw, stopMask)
		if !consumed {
			return spanEnd
		}
		spanEnd = nextCur + 1
		if nextOffset >= len(leaves[nextCur]) {
			cur = nextCur + 1
			i = 0
		} else {
			cur = nextCur
			i = nextOffset
		}
		wantPlus = true
	}
	return spanEnd
}

func isDoublePlusOrAssignAcrossLeaves(leaves []string, cur, i, end int, stopMask map[int]bool) bool {
	nextCur, nextI := cur, i+1
	for nextCur < end && !stopMask[nextCur] && nextI >= len(leaves[nextCur]) {
		nextCur++
		nextI = 0
	}
	if nextCur >= end || stopMask[nextCur] {
		return false
	}
	c := leaves[nextCur][nextI]
	return c == '+' || c == '='
}

func skipConcatTriviaAcrossLeaves(leaves []string, cur, i, end int, stopMask map[int]bool) (int, int, bool) {
	const (
		triviaNone = iota
		triviaPendingSlash
		triviaLineComment
		triviaBlockComment
		triviaBlockStar
	)
	mode := triviaNone
	for cur < end && !stopMask[cur] {
		leaf := leaves[cur]
		for i < len(leaf) {
			c := leaf[i]
			switch mode {
			case triviaNone:
				if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
					i++
					continue
				}
				if c == '/' {
					mode = triviaPendingSlash
					i++
					continue
				}
				return cur, i, true
			case triviaPendingSlash:
				if c == '/' {
					mode = triviaLineComment
					i++
					continue
				}
				if c == '*' {
					mode = triviaBlockComment
					i++
					continue
				}
				return cur, i, false
			case triviaLineComment:
				if c == '\n' || c == '\r' {
					mode = triviaNone
				}
				i++
			case triviaBlockComment:
				if c == '*' {
					mode = triviaBlockStar
				}
				i++
			case triviaBlockStar:
				if c == '/' {
					mode = triviaNone
				} else if c != '*' {
					mode = triviaBlockComment
				}
				i++
			}
		}
		cur++
		i = 0
	}
	return cur, i, mode == triviaNone
}

func consumeConcatenatedQuotedLeaf(leaves []string, startIdx, offset, end int, goRaw bool, stopMask map[int]bool) (int, int, bool) {
	first := leaves[startIdx][offset]
	if first == '\\' {
		if quoteLeaf, quoteOffset, ok := resolveEscapedConcatQuoteStart(leaves, startIdx, offset, end, stopMask); ok {
			return consumeConcatenatedEscapedQuotedLeaf(leaves, quoteLeaf, quoteOffset, end, stopMask)
		}
		return startIdx, offset, false
	}
	switch first {
	case '"', '\'':
		quote := first
		escaped := false
		for cur := startIdx; cur < end && !stopMask[cur]; cur++ {
			leaf := leaves[cur]
			i := 0
			if cur == startIdx {
				i = offset + 1
			}
			for ; i < len(leaf); i++ {
				if escaped {
					escaped = false
					continue
				}
				if leaf[i] == '\\' {
					escaped = true
					continue
				}
				if leaf[i] == quote {
					return cur, i + 1, true
				}
			}
		}
		last := end - 1
		for last > startIdx && stopMask[last] {
			last--
		}
		return last, len(leaves[last]), true
	case '`':
		var scanner backtickTemplateScanner
		scanner.init(goRaw)
		for cur := startIdx; cur < end && !stopMask[cur]; cur++ {
			leaf := leaves[cur]
			feed := leaf
			lead := 0
			if cur == startIdx && offset > 0 {
				feed = leaf[offset:]
				lead = offset
			}
			endInLeaf, closed := scanner.feed(feed)
			if closed {
				return cur, lead + endInLeaf, true
			}
		}
		last := end - 1
		for last > startIdx && stopMask[last] {
			last--
		}
		return last, len(leaves[last]), true
	default:
		return startIdx, offset, false
	}
}

func resolveEscapedConcatQuoteStart(leaves []string, startIdx, offset, end int, stopMask map[int]bool) (int, int, bool) {
	if offset+1 < len(leaves[startIdx]) {
		next := leaves[startIdx][offset+1]
		if next == '"' || next == '\'' {
			return startIdx, offset + 1, true
		}
		return startIdx, offset, false
	}
	cur := startIdx + 1
	for cur < end && !stopMask[cur] && leaves[cur] == "" {
		cur++
	}
	if cur < end && !stopMask[cur] && (leaves[cur][0] == '"' || leaves[cur][0] == '\'') {
		return cur, 0, true
	}
	return startIdx, offset, false
}

func consumeConcatenatedEscapedQuotedLeaf(leaves []string, quoteLeaf, quoteOffset, end int, stopMask map[int]bool) (int, int, bool) {
	quote := leaves[quoteLeaf][quoteOffset]
	trailingBackslashes := 0
	for cur := quoteLeaf; cur < end && !stopMask[cur]; cur++ {
		leaf := leaves[cur]
		i := 0
		if cur == quoteLeaf {
			i = quoteOffset + 1
		}
		for ; i < len(leaf); i++ {
			if leaf[i] == '\\' {
				trailingBackslashes++
				continue
			}
			bs := trailingBackslashes
			trailingBackslashes = 0
			if leaf[i] == quote && (bs%2 == 0 || (bs/2)%2 == 0) {
				if bs%2 == 0 {
					return cur, i, true
				}
				return cur, i + 1, true
			}
		}
	}
	last := end - 1
	for last > quoteLeaf && stopMask[last] {
		last--
	}
	return last, len(leaves[last]), true
}

func extendPrefixContinuationSpan(leaves, redactedLeaves []string, runStart, idx, end int, redactText func(string) string, pemMask, nonExactMask map[int]bool) (int, int) {
	prefix := strings.Join(leaves[runStart:idx+1], "")
	if !hasOpenEnclosingValueInPrefix(prefix) {
		if hasSensitiveAssignmentHeadAtEnd(prefix) {
			if spanEnd := extendPrefixHeadValueSpan(leaves, idx, end, prefix, pemMask); spanEnd > idx+1 {
				return runStart, spanEnd
			}
		}
		if hasSplitTailAssignmentBackslash(prefix) {
			if spanEnd := extendEscapedQuoteAssignmentSpan(leaves, idx, end, pemMask); spanEnd > idx+1 {
				return runStart, spanEnd
			}
		}
	}
	redactedPrefix := redactText(prefix)
	if redactedPrefix == prefix {
		return idx, idx + 1
	}
	if redactedPrefix == strings.Join(redactedLeaves[runStart:idx+1], "") {
		if spanEnd, ok := extendOpenNonShellQuoteSpan(leaves, runStart, idx, end, pemMask); ok && spanEnd > idx+1 {
			return runStart, spanEnd
		}
		if spanStart, spanEnd := extendConcatenatedQuotedSpanAfterLeaf(leaves, runStart, idx, end, pemMask); spanEnd > idx+1 {
			return spanStart, spanEnd
		}
		return idx, idx + 1
	}
	openHeader := hasSplitTailHeader(prefix, redactedPrefix)
	openURL := hasSplitTailURL(prefix, redactedPrefix)
	openWord := !openHeader && !openURL && (strings.HasSuffix(redactedPrefix, redactedValue) || hasSplitTailWordSecret(prefix))
	if !openHeader && !openURL && !openWord {
		if quote, escape, ok := openAdjacentShellStateAtEnd(prefix); ok {
			state := openWordScanState{quote: quote, escape: escape, shellSingleQuote: true}
			if quote != 0 || hasAdjacentQuotedShellFollowLeaf(leaves, idx, end, pemMask) {
				return runStart, extendContinuationTail(leaves, idx, end, false, false, true, state, pemMask, nil)
			}
		}
		if spanStart, spanEnd := extendConcatenatedQuotedSpanAfterLeaf(leaves, runStart, idx, end, pemMask); spanEnd > idx+1 {
			return spanStart, spanEnd
		}
		return runStart, idx + 1
	}
	if openWord && hasOpenMultiwordNaturalLanguageTail(prefix) {
		return runStart, extendContinuationTail(leaves, idx, end, true, false, false, openWordScanState{}, pemMask, nonExactMask)
	}
	if openWord && isCompleteNewlineWordMask(leaves, runStart, idx, nonExactMask) {
		return idx, idx + 1
	}
	stopMask := pemMask
	if openWord {
		if spanEnd, ok := extendOpenBacktickTemplateSpan(leaves, runStart, idx, end, stopMask); ok {
			return runStart, spanEnd
		}
		if spanEnd, ok := extendOpenEscapedQuoteSpan(leaves, runStart, idx, end, stopMask); ok {
			return runStart, spanEnd
		}
		if spanEnd, ok := extendOpenNonShellQuoteSpan(leaves, runStart, idx, end, stopMask); ok {
			return runStart, spanEnd
		}
	}
	state := openWordScanState{}
	if openWord {
		state = openWordStateForTail(prefix, leaves[idx])
	}
	return runStart, extendContinuationTail(leaves, idx, end, openHeader, openURL, openWord, state, stopMask, nonExactMask)
}

func extendPrefixHeadValueSpan(leaves []string, idx, end int, prefix string, stopMask map[int]bool) int {
	spanEnd := idx + 1
	for spanEnd < end && !stopMask[spanEnd] && strings.Trim(leaves[spanEnd], " \t") == "" {
		spanEnd++
	}
	if spanEnd >= end || stopMask[spanEnd] {
		return idx + 1
	}
	leaf := leaves[spanEnd]
	trimmedLeaf := strings.TrimLeft(leaf, " \t")
	if trimmedLeaf != leaf {
		if !hasSensitiveAssignmentHeadAtEnd(prefix + leaf[:len(leaf)-len(trimmedLeaf)]) {
			return idx + 1
		}
	}
	if strings.HasSuffix(prefix, ":") && strings.HasPrefix(leaf, "=") {
		afterEq := leaf[1:]
		afterEqTrim := strings.TrimLeft(afterEq, " \t")
		switch afterEqTrim {
		case "":
			nextPrefix := prefix + leaf
			if nextEnd := extendPrefixHeadValueSpan(leaves, spanEnd, end, nextPrefix, stopMask); nextEnd > spanEnd+1 {
				return nextEnd
			}
		case `\`:
			return extendEscapedQuoteAssignmentSpan(leaves, spanEnd, end, stopMask)
		default:
			headPrefix := prefix + leaf[:len(leaf)-len(afterEqTrim)]
			valOffset := len(leaf) - len(afterEqTrim)
			return extendValueSpanFromLeaf(leaves, spanEnd, valOffset, headPrefix, end, stopMask)
		}
	}
	if strings.HasSuffix(prefix, "=") && strings.HasPrefix(leaf, ">") {
		afterArrow := leaf[1:]
		afterArrowTrim := strings.TrimLeft(afterArrow, " \t")
		headPrefix := prefix + leaf[:len(leaf)-len(afterArrowTrim)]
		if hasSensitiveAssignmentHeadAtEnd(headPrefix) {
			switch afterArrowTrim {
			case "":
				if nextEnd := extendPrefixHeadValueSpan(leaves, spanEnd, end, headPrefix, stopMask); nextEnd > spanEnd+1 {
					return nextEnd
				}
			case `\`:
				return extendEscapedQuoteAssignmentSpan(leaves, spanEnd, end, stopMask)
			default:
				valOffset := len(leaf) - len(afterArrowTrim)
				return extendValueSpanFromLeaf(leaves, spanEnd, valOffset, headPrefix, end, stopMask)
			}
		}
	}
	return extendValueSpanFromLeaf(leaves, spanEnd, len(leaf)-len(trimmedLeaf), prefix, end, stopMask)
}

func extendValueSpanFromLeaf(leaves []string, valIdx, valOffset int, prefix string, end int, stopMask map[int]bool) int {
	leaf := leaves[valIdx]
	trimmedLeaf := leaf[valOffset:]
	if trimmedLeaf == "" {
		return valIdx + 1
	}
	first := trimmedLeaf[0]
	if first == '"' || first == '\'' || first == '`' {
		if first == '`' {
			if backtickEnd, ok := extendOpenBacktickTemplateSpanFromLeaf(leaves, prefix, valIdx, valOffset, end, stopMask); ok {
				return backtickEnd
			}
		}
		return extendQuotedHeadValueSpan(leaves, valIdx, valOffset, end, prefix, stopMask)
	}
	if trimmedLeaf == `\` {
		return extendEscapedQuoteAssignmentSpan(leaves, valIdx, end, stopMask)
	}
	if first == '\\' && len(trimmedLeaf) > 1 && (trimmedLeaf[1] == '"' || trimmedLeaf[1] == '\'') {
		return extendEscapedQuoteAssignmentSpanFromLeaf(leaves, valIdx, valOffset, end, stopMask)
	}
	return extendUnquotedAssignmentSpanFromLeaf(leaves, valIdx, valOffset, isShellAssignmentHeadAtEnd(prefix), end, stopMask)
}

func extendQuotedHeadValueSpan(leaves []string, firstValIdx, valOffset, end int, prefix string, stopMask map[int]bool) int {
	shellCtx := isShellAssignmentHeadAtEnd(prefix)
	spanEnd := firstValIdx
	state := openWordScanState{shellSingleQuote: shellCtx}
	started := false
	closeOffset := -1
	for spanEnd < end && !stopMask[spanEnd] {
		leaf := leaves[spanEnd]
		if leaf == "" {
			spanEnd++
			continue
		}
		leadTrim := 0
		if !started {
			started = true
			if valOffset > 0 {
				leadTrim = valOffset
				leaf = leaf[valOffset:]
			} else {
				trimmed := strings.TrimLeft(leaf, " \t")
				leadTrim = len(leaf) - len(trimmed)
				leaf = trimmed
			}
			if !shellCtx && len(leaf) > 0 && (leaf[0] == '"' || leaf[0] == '\'') {
				closeOffset = findQuoteCloseInLeaf(leaf[1:], leaf[0], false)
				if closeOffset >= 0 {
					closeOffset += leadTrim + 2
				}
			}
			include, nextState, done := advanceOpenWordLeaf(leaf, state)
			if include {
				spanEnd++
			}
			state = nextState
			if done || (!shellCtx && state.quote == 0) {
				break
			}
			continue
		}
		if !shellCtx && state.quote == 0 {
			break
		}
		if !shellCtx && (state.quote == '"' || state.quote == '\'') {
			closeOffset = findQuoteCloseInLeaf(leaf, state.quote, state.escape == openWordEscapeBackslash)
			if closeOffset >= 0 {
				closeOffset++
			}
		}
		include, nextState, done := advanceOpenWordLeaf(leaf, state)
		if include {
			spanEnd++
		}
		state = nextState
		if done || (!shellCtx && state.quote == 0) {
			break
		}
	}
	if !shellCtx && spanEnd > firstValIdx && closeOffset >= 0 {
		return extendNonShellQuoteConcatAfterClose(leaves, spanEnd, closeOffset, end, isGoRawBacktickHead(prefix), stopMask)
	}
	return spanEnd
}

func extendNonShellQuoteConcatAfterClose(leaves []string, spanEnd, closeOffset, end int, goRaw bool, stopMask map[int]bool) int {
	if closeOffset < len(leaves[spanEnd-1]) {
		if concatEnd := extendConcatenatedQuotedTailFromOffset(leaves, spanEnd-1, closeOffset, end, goRaw, stopMask); concatEnd > spanEnd {
			return concatEnd
		}
		return spanEnd
	}
	if spanEnd < end && !stopMask[spanEnd] {
		if concatEnd := extendConcatenatedQuotedTailLeaves(leaves, spanEnd-1, end, goRaw, false, stopMask); concatEnd > spanEnd {
			return concatEnd
		}
	}
	return spanEnd
}

func findQuoteCloseInLeaf(leaf string, quote byte, escaped bool) int {
	for i := range len(leaf) {
		if escaped {
			escaped = false
			continue
		}
		if leaf[i] == '\\' {
			escaped = true
			continue
		}
		if leaf[i] == quote {
			return i
		}
	}
	return -1
}

func extendContinuationTail(leaves []string, idx, end int, openHeader, openURL, openWord bool, state openWordScanState, stopMask, nonExactMask map[int]bool) int {
	spanEnd := idx + 1
	for spanEnd < end && !stopMask[spanEnd] {
		if openWord {
			leaf := leaves[spanEnd]
			if leaf == "" {
				spanEnd++
				continue
			}
			include, nextState, done := advanceOpenWordLeaf(leaf, state)
			if include {
				spanEnd++
			}
			state = nextState
			if done {
				break
			}
			continue
		}
		if openHeader {
			if nonExactMask[spanEnd] && isIndependentNewlineHeaderStop(leaves, spanEnd) {
				break
			}
			if hasHeaderDelimiter(leaves[spanEnd]) {
				spanEnd++
				break
			}
			spanEnd++
			continue
		}
		if openURL && hasURLDelimiter(leaves[spanEnd]) {
			spanEnd++
			break
		}
		spanEnd++
	}
	return spanEnd
}

func isIndependentNewlineHeaderStop(leaves []string, idx int) bool {
	if idx >= len(leaves) {
		return false
	}
	if hasNaturalLanguageLeadAtEnd(leaves[idx]) || hasSensitiveAssignmentHeadAtEnd(leaves[idx]) {
		return true
	}
	if idx > 0 && (hasNaturalLanguageLeadAtEnd(leaves[idx-1]) || hasSensitiveAssignmentHeadAtEnd(leaves[idx-1])) {
		return true
	}
	return false
}

func isCompleteNewlineWordMask(leaves []string, runStart, idx int, nonExactMask map[int]bool) bool {
	if !nonExactMask[idx] {
		return false
	}
	prev := leaves[idx-1]
	cur := leaves[idx]
	if prev == "" || cur == "" {
		return false
	}
	if !isOpenWordWhitespace(prev[len(prev)-1]) {
		return false
	}
	if strings.ContainsAny(cur, "=:`'\"") {
		return false
	}
	if !hasNaturalLanguageLeadAtEnd(prev) {
		return false
	}
	if strings.ContainsAny(cur, " \t\r\n\f") {
		return false
	}
	if idx+1 < len(leaves) && (leaves[idx+1] == "" || strings.ContainsAny(leaves[idx+1], " \t\r\n\f")) {
		return false
	}
	prefix := strings.Join(leaves[runStart:idx+1], "")
	openQ, _ := openQuoteInSensitiveAssignmentTail(prefix)
	return openQ == 0 && !hasTrailingOddBackslashes(cur)
}

var naturalLanguageLeadAtEndRe = regexp.MustCompile(`(?i)\b(?:api\s+key|token|secret|password|passphrase|credential)\s+is\s+$`)

func hasNaturalLanguageLeadAtEnd(s string) bool {
	return naturalLanguageLeadAtEndRe.MatchString(s)
}

func openWordStateForTail(prefix, lastLeaf string) openWordScanState {
	state := openWordScanState{}
	if quote, shellCtx := openQuoteInSensitiveAssignmentTail(prefix); quote != 0 {
		state.quote = quote
		state.shellSingleQuote = shellCtx
		if (quote != '\'' || !shellCtx) && hasTrailingOddBackslashes(lastLeaf) {
			state.escape = openWordEscapeBackslash
		}
		return state
	}
	if hasTrailingOddBackslashes(lastLeaf) {
		state.escape = openWordEscapeBackslash
	}
	return state
}

func openSensitiveAssignmentTail(prefix string) (string, string, bool) {
	_, head, rest, ok := openSensitiveAssignmentTailPos(prefix)
	return head, rest, ok
}

func openSensitiveAssignmentTailPos(prefix string) (int, string, string, bool) {
	pos := 0
	var parity lineQuoteParity
	for pos < len(prefix) {
		loc := sensitiveAssignmentHeadRe.FindStringIndex(prefix[pos:])
		if loc == nil {
			return 0, "", "", false
		}
		matchStart := pos + loc[0]
		valStart, skip := normalizeArrowAssignment(prefix, matchStart, pos+loc[1])
		if skip {
			pos = valStart
			continue
		}
		head := prefix[matchStart:valStart]
		valLen := scanSensitiveAssignmentValue(prefix, matchStart, valStart, head, &parity)
		if valLen == 0 {
			pos = valStart
			continue
		}
		valEnd := valStart + valLen
		if valEnd == len(prefix) {
			return matchStart, head, prefix[valStart:], true
		}
		pos = valEnd
	}
	return 0, "", "", false
}

func hasOpenEnclosingValueInPrefix(prefix string) bool {
	if quote, _ := openQuoteInSensitiveAssignmentTail(prefix); quote != 0 {
		return true
	}
	_, rest, ok := openSensitiveAssignmentTail(prefix)
	if !ok || (!strings.HasPrefix(rest, `\"`) && !strings.HasPrefix(rest, `\'`)) {
		return false
	}
	endPos, closed := scanEscapedQuotedValue(rest)
	return !closed && endPos == len(rest)
}

func openQuoteInSensitiveAssignmentTail(prefix string) (byte, bool) {
	headStart, head, rest, ok := openSensitiveAssignmentTailPos(prefix)
	if !ok || rest == "" {
		return 0, false
	}
	quote := rest[0]
	if quote != '"' && quote != '\'' && quote != '`' {
		return 0, false
	}
	shellCtx := isShellAssignmentContext(prefix, headStart, head)
	if quote == '`' {
		if _, closed := scanBacktickTemplate(rest, isGoRawBacktickHead(head)); closed {
			return 0, shellCtx
		}
		return quote, shellCtx
	}
	end := scanQuotedAssignmentValue(rest, 0, shellCtx, allowWindowsPathLiteralClose(prefix, headStart, head), nil)
	if end < len(rest) {
		return 0, shellCtx
	}
	if end > 1 && rest[end-1] == quote {
		if quote == '\'' && shellCtx {
			return 0, shellCtx
		}
		if !hasTrailingOddBackslashes(rest[:end-1]) {
			return 0, shellCtx
		}
	}
	return quote, shellCtx
}

func extendOpenBacktickTemplateSpan(leaves []string, runStart, idx, end int, stopMask map[int]bool) (int, bool) {
	prefix := strings.Join(leaves[runStart:idx+1], "")
	return extendOpenBacktickTemplateSpanFromPrefix(leaves, prefix, idx, end, stopMask)
}

func extendOpenBacktickTemplateSpanFromLeaf(leaves []string, prefix string, valIdx, valOffset, end int, stopMask map[int]bool) (int, bool) {
	if !hasSensitiveAssignmentHeadAtEnd(prefix) {
		return 0, false
	}
	locs := sensitiveAssignmentHeadRe.FindAllStringIndex(prefix, -1)
	last := locs[len(locs)-1]
	head := prefix[last[0]:last[1]]
	goRaw := isGoRawBacktickHead(head)
	shellCtx := isShellAssignmentContext(prefix, last[0], head)
	var scanner backtickTemplateScanner
	scanner.init(goRaw)
	spanEnd := valIdx
	for spanEnd < end && !stopMask[spanEnd] {
		leaf := leaves[spanEnd]
		if leaf == "" {
			spanEnd++
			continue
		}
		feedLeaf := leaf
		leadTrim := 0
		if spanEnd == valIdx && valOffset > 0 {
			leadTrim = valOffset
			feedLeaf = leaf[valOffset:]
		} else if !scanner.started {
			trimmed := strings.TrimLeft(leaf, " \t")
			if trimmed == "" {
				spanEnd++
				continue
			}
			leadTrim = len(leaf) - len(trimmed)
			feedLeaf = trimmed
		}
		endInLeaf, closed := scanner.feed(feedLeaf)
		endInLeaf += leadTrim
		spanEnd++
		if !closed {
			continue
		}
		return extendAfterClosedBacktickLeaf(leaves, spanEnd, endInLeaf, end, shellCtx, goRaw, stopMask), true
	}
	return spanEnd, true
}

func extendOpenBacktickTemplateSpanFromPrefix(leaves []string, prefix string, idx, end int, stopMask map[int]bool) (int, bool) {
	var headStart int
	var head, rest string
	if hs, h, r, ok := openSensitiveAssignmentTailPos(prefix); ok && r != "" && r[0] == '`' {
		headStart, head, rest = hs, h, r
	} else if hasSensitiveAssignmentHeadAtEnd(prefix) {
		locs := sensitiveAssignmentHeadRe.FindAllStringIndex(prefix, -1)
		last := locs[len(locs)-1]
		headStart, head = last[0], prefix[last[0]:last[1]]
	} else {
		return 0, false
	}
	goRaw := isGoRawBacktickHead(head)
	if rest != "" {
		if _, closed := scanBacktickTemplate(rest, goRaw); closed {
			return 0, false
		}
	}
	shellCtx := isShellAssignmentContext(prefix, headStart, head)
	var scanner backtickTemplateScanner
	scanner.init(goRaw)
	if rest != "" {
		if _, closed := scanner.feed(rest); closed {
			return 0, false
		}
	}
	spanEnd := idx + 1
	for spanEnd < end && !stopMask[spanEnd] {
		leaf := leaves[spanEnd]
		if leaf == "" {
			spanEnd++
			continue
		}
		feedLeaf := leaf
		leadTrim := 0
		if !scanner.started {
			trimmed := strings.TrimLeft(leaf, " \t")
			if trimmed == "" {
				spanEnd++
				continue
			}
			leadTrim = len(leaf) - len(trimmed)
			feedLeaf = trimmed
		}
		endInLeaf, closed := scanner.feed(feedLeaf)
		endInLeaf += leadTrim
		spanEnd++
		if !closed {
			continue
		}
		return extendAfterClosedBacktickLeaf(leaves, spanEnd, endInLeaf, end, shellCtx, goRaw, stopMask), true
	}
	return spanEnd, true
}

func extendAfterClosedBacktickLeaf(leaves []string, spanEnd, endInLeaf, end int, shellCtx, goRaw bool, stopMask map[int]bool) int {
	leaf := leaves[spanEnd-1]
	if endInLeaf < len(leaf) {
		tail := leaf[endInLeaf:]
		if (shellCtx && hasAdjacentShellWordSuffix(leaf, 0, endInLeaf, nil)) || (!shellCtx && isUnquotedBacktickSuffixStart(tail[0])) {
			if include, nextState, done := advanceOpenWordLeaf(tail, openWordScanState{shellSingleQuote: shellCtx}); !done && include {
				return extendContinuationTail(leaves, spanEnd-1, end, false, false, true, nextState, stopMask, nil)
			}
		}
		if !shellCtx {
			if concatEnd := extendConcatenatedQuotedTailFromOffset(leaves, spanEnd-1, endInLeaf, end, goRaw, stopMask); concatEnd > spanEnd {
				return concatEnd
			}
		}
		return spanEnd
	}
	if spanEnd < end && !stopMask[spanEnd] && len(leaves[spanEnd]) > 0 {
		next := leaves[spanEnd]
		if (shellCtx && (isAdjacentShellWordChar(next[0]) || next[0] == '"' || next[0] == '\'' || next[0] == '`')) || (!shellCtx && isUnquotedBacktickSuffixStart(next[0])) {
			return extendContinuationTail(leaves, spanEnd-1, end, false, false, true, openWordScanState{shellSingleQuote: shellCtx}, stopMask, nil)
		}
	}
	if !shellCtx && spanEnd < end && !stopMask[spanEnd] {
		if concatEnd := extendConcatenatedQuotedTailLeaves(leaves, spanEnd-1, end, goRaw, false, stopMask); concatEnd > spanEnd {
			return concatEnd
		}
	}
	return spanEnd
}

func extendContinuationSpan(leaves, redactedLeaves []string, idx, end int, pemMask, nonExactMask map[int]bool) int {
	if redactedLeaves[idx] == leaves[idx] && hasSensitiveAssignmentHeadAtEnd(leaves[idx]) {
		return extendUnquotedAssignmentSpan(leaves, idx, end, pemMask)
	}
	if redactedLeaves[idx] != leaves[idx] {
		return extendOpenTailSpan(leaves, redactedLeaves, idx, end, pemMask, nonExactMask)
	}
	if hasSplitTailAssignmentBackslash(leaves[idx]) {
		return extendEscapedQuoteAssignmentSpan(leaves, idx, end, pemMask)
	}
	return idx + 1
}

func hasSplitTailAssignmentBackslash(leaf string) bool {
	if !strings.HasSuffix(leaf, `\`) {
		return false
	}
	return hasSensitiveAssignmentHeadAtEnd(strings.TrimSuffix(leaf, `\`))
}

func extendEscapedQuoteAssignmentSpan(leaves []string, headIdx, end int, stopMask map[int]bool) int {
	spanEnd := headIdx + 1
	for spanEnd < end && !stopMask[spanEnd] && leaves[spanEnd] == "" {
		spanEnd++
	}
	if spanEnd >= end || stopMask[spanEnd] {
		return headIdx + 1
	}
	first := leaves[spanEnd][0]
	if first != '"' && first != '\'' {
		return extendUnquotedAssignmentSpan(leaves, headIdx, end, stopMask)
	}
	return extendEscapedQuoteAssignmentSpanFromLeaf(leaves, spanEnd, 0, end, stopMask)
}

func extendEscapedQuoteAssignmentSpanFromLeaf(leaves []string, quoteLeaf, startOffset, end int, stopMask map[int]bool) int {
	first := leaves[quoteLeaf][startOffset]
	if first == '\\' && startOffset+1 < len(leaves[quoteLeaf]) {
		startOffset++
		first = leaves[quoteLeaf][startOffset]
	}
	quote := first
	spanEnd := quoteLeaf
	trailingBackslashes := 0
	closed := false
	properlyClosed := false
	endInLeaf := 0
	for spanEnd < end && !stopMask[spanEnd] {
		leaf := leaves[spanEnd]
		startIdx := 0
		if spanEnd == quoteLeaf {
			startIdx = startOffset + 1
		}
		for i := startIdx; i < len(leaf); i++ {
			if leaf[i] == '\\' {
				trailingBackslashes++
				continue
			}
			bs := trailingBackslashes
			trailingBackslashes = 0
			if leaf[i] == quote && (bs%2 == 0 || (bs/2)%2 == 0) {
				closed = true
				if bs%2 == 1 {
					properlyClosed = true
					endInLeaf = i + 1
				}
				break
			}
		}
		spanEnd++
		if closed {
			break
		}
	}
	return extendAfterClosedEscapedQuote(leaves, spanEnd, endInLeaf, end, properlyClosed, stopMask)
}

func extendAfterClosedEscapedQuote(leaves []string, spanEnd, endInLeaf, end int, closed bool, stopMask map[int]bool) int {
	if !closed || spanEnd == 0 {
		return spanEnd
	}
	if endInLeaf < len(leaves[spanEnd-1]) {
		if concatEnd := extendConcatenatedQuotedTailFromOffset(leaves, spanEnd-1, endInLeaf, end, false, stopMask); concatEnd > spanEnd {
			return concatEnd
		}
	}
	if spanEnd < end && !stopMask[spanEnd] {
		if concatEnd := extendConcatenatedQuotedTailLeaves(leaves, spanEnd-1, end, false, false, stopMask); concatEnd > spanEnd {
			return concatEnd
		}
	}
	return spanEnd
}

func extendOpenTailSpan(leaves, redactedLeaves []string, idx, end int, pemMask, nonExactMask map[int]bool) int {
	if hasSensitiveAssignmentHeadAtEnd(leaves[idx]) {
		if spanEnd := extendPrefixHeadValueSpan(leaves, idx, end, leaves[idx], pemMask); spanEnd > idx+1 {
			return spanEnd
		}
	}
	if hasSplitTailAssignmentBackslash(leaves[idx]) {
		if spanEnd := extendEscapedQuoteAssignmentSpan(leaves, idx, end, pemMask); spanEnd > idx+1 {
			return spanEnd
		}
	}
	openHeader := hasSplitTailHeader(leaves[idx], redactedLeaves[idx])
	openURL := hasSplitTailURL(leaves[idx], redactedLeaves[idx])
	openWord := !openHeader && !openURL && hasSplitTailWordSecret(leaves[idx])
	if !openHeader && !openURL && !openWord {
		if quote, escape, ok := openAdjacentShellStateAtEnd(leaves[idx]); ok {
			state := openWordScanState{quote: quote, escape: escape, shellSingleQuote: true}
			if quote == 0 {
				if !hasAdjacentQuotedShellFollowLeaf(leaves, idx, end, pemMask) {
					return idx + 1
				}
			}
			return extendContinuationTail(leaves, idx, end, false, false, true, state, pemMask, nil)
		}
		return idx + 1
	}
	stopMask := pemMask
	if openWord && hasOpenMultiwordNaturalLanguageTail(leaves[idx]) {
		return extendContinuationTail(leaves, idx, end, true, false, false, openWordScanState{}, stopMask, nonExactMask)
	}
	if openWord {
		if spanEnd, ok := extendOpenBacktickTemplateSpan(leaves, idx, idx, end, stopMask); ok {
			return spanEnd
		}
		if spanEnd, ok := extendOpenEscapedQuoteSpan(leaves, idx, idx, end, stopMask); ok {
			return spanEnd
		}
		if spanEnd, ok := extendOpenNonShellQuoteSpan(leaves, idx, idx, end, stopMask); ok {
			return spanEnd
		}
	}
	state := openWordScanState{}
	if openWord {
		state = openWordStateForTail(leaves[idx], leaves[idx])
	}
	return extendContinuationTail(leaves, idx, end, openHeader, openURL, openWord, state, stopMask, nonExactMask)
}

func extendOpenNonShellQuoteSpan(leaves []string, runStart, idx, end int, stopMask map[int]bool) (int, bool) {
	prefix := strings.Join(leaves[runStart:idx+1], "")
	headStart, head, rest, ok := openSensitiveAssignmentTailPos(prefix)
	if !ok || rest == "" || (rest[0] != '"' && rest[0] != '\'') {
		return 0, false
	}
	if isShellAssignmentContext(prefix, headStart, head) {
		return 0, false
	}
	quote, _ := openQuoteInSensitiveAssignmentTail(prefix)
	if quote != '"' && quote != '\'' {
		return 0, false
	}
	escaped := hasTrailingOddBackslashes(leaves[idx])
	goRaw := isGoRawBacktickHead(head)
	spanEnd := idx + 1
	closed := false
	endInLeaf := 0
	for spanEnd < end && !stopMask[spanEnd] {
		leaf := leaves[spanEnd]
		for i := range len(leaf) {
			if escaped {
				escaped = false
				continue
			}
			if leaf[i] == '\\' {
				escaped = true
				continue
			}
			if leaf[i] == quote {
				closed = true
				endInLeaf = i + 1
				break
			}
		}
		spanEnd++
		if closed {
			break
		}
	}
	if closed && spanEnd > idx+1 {
		return extendNonShellQuoteConcatAfterClose(leaves, spanEnd, endInLeaf, end, goRaw, stopMask), true
	}
	return spanEnd, true
}

func extendOpenEscapedQuoteSpan(leaves []string, runStart, idx, end int, stopMask map[int]bool) (int, bool) {
	prefix := strings.Join(leaves[runStart:idx+1], "")
	headStart, head, rest, ok := openSensitiveAssignmentTailPos(prefix)
	if !ok || (!strings.HasPrefix(rest, `\"`) && !strings.HasPrefix(rest, `\'`)) {
		return 0, false
	}
	if endPos, closed := scanEscapedQuotedValue(rest); closed || endPos < len(rest) {
		return 0, false
	}
	shellCtx := isShellAssignmentContext(prefix, headStart, head)
	quote := rest[1]
	trailingBackslashes := 0
	for i := len(rest) - 1; i >= 2 && rest[i] == '\\'; i-- {
		trailingBackslashes++
	}
	spanEnd := idx + 1
	closed := false
	properlyClosed := false
	endInLeaf := 0
	for spanEnd < end && !stopMask[spanEnd] {
		leaf := leaves[spanEnd]
		for i := range len(leaf) {
			if leaf[i] == '\\' {
				trailingBackslashes++
				continue
			}
			bs := trailingBackslashes
			trailingBackslashes = 0
			if leaf[i] == quote && (bs%2 == 0 || (bs/2)%2 == 0) {
				closed = true
				if bs%2 == 1 {
					properlyClosed = true
					endInLeaf = i + 1
				}
				break
			}
		}
		spanEnd++
		if closed {
			break
		}
	}
	if !shellCtx {
		spanEnd = extendAfterClosedEscapedQuote(leaves, spanEnd, endInLeaf, end, properlyClosed, stopMask)
	}
	return spanEnd, true
}

func openAdjacentShellStateAtEnd(leaf string) (byte, int, bool) {
	headStart, head, rest, ok := openSensitiveAssignmentTailPos(leaf)
	if ok && rest != "" && isShellAssignmentContext(leaf, headStart, head) {
		first := rest[0]
		if first == '"' || first == '\'' || first == '`' {
			return 0, openWordEscapeNone, true
		}
		return 0, openWordEscapeNone, false
	}
	locs := sensitiveAssignmentHeadRe.FindAllStringIndex(leaf, -1)
	if len(locs) == 0 {
		return 0, openWordEscapeNone, false
	}
	last := locs[len(locs)-1]
	headStart, valStart := last[0], last[1]
	head = leaf[headStart:valStart]
	if !isShellAssignmentContext(leaf, headStart, head) || valStart >= len(leaf) {
		return 0, openWordEscapeNone, false
	}
	rest = leaf[valStart:]
	include, state, done := advanceOpenWordLeaf(rest, openWordScanState{shellSingleQuote: true})
	if done || !include || state.quote == 0 {
		return 0, openWordEscapeNone, false
	}
	return state.quote, state.escape, true
}

func hasAdjacentQuotedShellFollowLeaf(leaves []string, idx, end int, stopMask map[int]bool) bool {
	nextIdx := idx + 1
	for nextIdx < end && !stopMask[nextIdx] && leaves[nextIdx] == "" {
		nextIdx++
	}
	if nextIdx >= end || stopMask[nextIdx] {
		return false
	}
	next := leaves[nextIdx]
	c := next[0]
	if c == '"' || c == '\'' || c == '`' {
		return true
	}
	if !isAdjacentShellWordChar(c) {
		return false
	}
	return !isIndependentCommandStep(leaves[idx], next)
}

func isIndependentCommandStep(prevLeaf, nextLeaf string) bool {
	trimmedPrev := strings.TrimSpace(prevLeaf)
	if !strings.HasPrefix(trimmedPrev, "export ") {
		return false
	}
	firstWord, rest, hasSpace := strings.Cut(nextLeaf, " ")
	if !hasSpace || strings.TrimSpace(rest) == "" {
		return false
	}
	switch firstWord {
	case "go", "npm", "bun", "yarn", "pnpm", "pip", "python", "python3", "node", "cargo", "make", "kubectl", "helm", "docker", "git", "curl", "wget", "sh", "bash", "zsh", "echo", "printf", "test", "pytest", "jest", "vitest", "golangci-lint", "terraform", "az", "aws", "gcloud":
		return true
	default:
		return false
	}
}

func hasTrailingOddBackslashes(s string) bool {
	bs := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		bs++
	}
	return bs%2 == 1
}

const (
	openWordEscapeNone = iota
	openWordEscapeBackslash
	openWordEscapeBackslashCR
)

type openWordScanState struct {
	escape           int
	quote            byte
	shellSingleQuote bool
}

func advanceOpenWordLeaf(leaf string, state openWordScanState) (bool, openWordScanState, bool) {
	i, state, include, done := advanceOpenWordLeafStart(leaf, state)
	if done {
		return include, state, true
	}
	if i == len(leaf) && state.escape == openWordEscapeBackslashCR {
		return true, state, false
	}
	for i < len(leaf) {
		c := leaf[i]
		if state.quote != 0 {
			if c == '\\' && (state.quote != '\'' || !state.shellSingleQuote) {
				if i+1 == len(leaf) {
					state.escape = openWordEscapeBackslash
					return true, state, false
				}
				i += 2
				continue
			}
			if c == state.quote {
				state.quote = 0
			}
			i++
			continue
		}
		if c == '\\' {
			nextI, nextState, stop := advanceOpenWordBackslash(leaf, i)
			nextState.shellSingleQuote = state.shellSingleQuote
			if stop {
				return true, nextState, nextState.escape == openWordEscapeNone
			}
			i = nextI
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			state.quote = c
			i++
			continue
		}
		if isOpenWordWhitespace(c) {
			return true, openWordScanState{shellSingleQuote: state.shellSingleQuote}, true
		}
		i++
	}
	return true, state, false
}

func advanceOpenWordLeafStart(leaf string, state openWordScanState) (int, openWordScanState, bool, bool) {
	shellSingleQuote := state.shellSingleQuote
	if state.quote != 0 {
		if state.escape == openWordEscapeBackslash {
			state.escape = openWordEscapeNone
			return 1, state, true, false
		}
		return 0, state, true, false
	}
	switch state.escape {
	case openWordEscapeBackslashCR:
		if leaf[0] != '\n' {
			return 0, openWordScanState{shellSingleQuote: shellSingleQuote}, false, true
		}
		return 1, openWordScanState{shellSingleQuote: shellSingleQuote}, true, false
	case openWordEscapeBackslash:
		if leaf[0] == '\f' {
			return 0, openWordScanState{shellSingleQuote: shellSingleQuote}, false, true
		}
		if leaf[0] == '\r' {
			if len(leaf) == 1 {
				return 1, openWordScanState{escape: openWordEscapeBackslashCR, shellSingleQuote: shellSingleQuote}, true, false
			}
			if leaf[1] == '\n' {
				return 2, openWordScanState{shellSingleQuote: shellSingleQuote}, true, false
			}
			return 0, openWordScanState{shellSingleQuote: shellSingleQuote}, false, true
		}
		return 1, openWordScanState{shellSingleQuote: shellSingleQuote}, true, false
	default:
		if isOpenWordWhitespace(leaf[0]) {
			return 0, openWordScanState{shellSingleQuote: shellSingleQuote}, false, true
		}
		return 0, state, true, false
	}
}

func advanceOpenWordBackslash(leaf string, i int) (int, openWordScanState, bool) {
	if i+1 == len(leaf) {
		return i, openWordScanState{escape: openWordEscapeBackslash}, true
	}
	next := leaf[i+1]
	if next == '\r' {
		if i+2 == len(leaf) {
			return i, openWordScanState{escape: openWordEscapeBackslashCR}, true
		}
		if leaf[i+2] == '\n' {
			return i + 3, openWordScanState{}, false
		}
		return i, openWordScanState{}, true
	}
	if next == '\f' {
		return i, openWordScanState{}, true
	}
	return i + 2, openWordScanState{}, false
}

func isOpenWordWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f'
}

func hasTrailingOpenTail(leaf, redactedLeaf string) bool {
	if redactedLeaf == leaf {
		return hasSensitiveAssignmentHeadAtEnd(leaf) || hasSplitTailAssignmentBackslash(leaf)
	}
	return hasSplitTailHeader(leaf, redactedLeaf) || hasSplitTailURL(leaf, redactedLeaf) || hasSplitTailWordSecret(leaf)
}

func hasSensitiveAssignmentHeadAtEnd(text string) bool {
	locs := sensitiveAssignmentHeadRe.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return false
	}
	last := locs[len(locs)-1]
	return last[1] == len(text) && !isArrowFunctionHead(text, last[0], last[1])
}

func extendUnquotedAssignmentSpan(leaves []string, headIdx, end int, stopMask map[int]bool) int {
	return extendUnquotedAssignmentSpanFromLeaf(leaves, headIdx+1, 0, isShellAssignmentHeadAtEnd(leaves[headIdx]), end, stopMask)
}

func extendUnquotedAssignmentSpanFromLeaf(leaves []string, firstIdx, startOffset int, shellCtx bool, end int, stopMask map[int]bool) int {
	spanEnd := firstIdx
	state := openWordScanState{shellSingleQuote: shellCtx}
	for spanEnd < end && !stopMask[spanEnd] {
		leaf := leaves[spanEnd]
		if spanEnd == firstIdx && startOffset > 0 {
			leaf = leaf[startOffset:]
		}
		if leaf == "" {
			spanEnd++
			continue
		}
		if spanEnd == firstIdx && state.quote == 0 && state.escape == openWordEscapeNone && (leaf[0] == '"' || leaf[0] == '\'' || leaf[0] == '`') {
			if !shellCtx || leaf[0] == '`' {
				return firstIdx
			}
		}
		include, nextState, done := advanceOpenWordLeaf(leaf, state)
		if include {
			spanEnd++
		}
		state = nextState
		if done {
			break
		}
	}
	return spanEnd
}

func isShellAssignmentHeadAtEnd(text string) bool {
	locs := sensitiveAssignmentHeadRe.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return false
	}
	last := locs[len(locs)-1]
	if last[1] != len(text) || isArrowFunctionHead(text, last[0], last[1]) {
		return false
	}
	return isShellAssignmentContext(text, last[0], text[last[0]:last[1]])
}

func hasHeaderDelimiter(leaf string) bool {
	return strings.ContainsAny(leaf, "\r\n")
}

func hasURLDelimiter(leaf string) bool {
	return strings.ContainsAny(leaf, " \t\r\n<>\"'`")
}

func hasSplitTailHeader(leaf, redactedLeaf string) bool {
	lastLine := leaf
	if idx := strings.LastIndexAny(leaf, "\r\n"); idx >= 0 {
		lastLine = leaf[idx+1:]
	}
	if lastLine == "" || !openHeaderLineRe.MatchString(lastLine) {
		return false
	}
	redactedLastLine := redactedLeaf
	if idx := strings.LastIndexAny(redactedLeaf, "\r\n"); idx >= 0 {
		redactedLastLine = redactedLeaf[idx+1:]
	}
	return strings.HasSuffix(redactedLastLine, redactedValue)
}

func hasSplitTailURL(leaf, redactedLeaf string) bool {
	if leaf == "" {
		return false
	}
	lastLine := leaf
	if idx := strings.LastIndexAny(leaf, "\r\n"); idx >= 0 {
		lastLine = leaf[idx+1:]
	}
	if hasURLContextOnLine(lastLine) {
		switch leaf[len(leaf)-1] {
		case '?', '&', '=', '#':
			return true
		}
	}
	if matchesToEnd(lastLine, signedURLQueryRe) {
		return true
	}
	qIdx := strings.LastIndexAny(lastLine, "?#")
	if qIdx < 0 || redactedLeaf == leaf || hasURLDelimiter(lastLine[qIdx+1:]) {
		return false
	}
	redactedLastLine := redactedLeaf
	if idx := strings.LastIndexAny(redactedLeaf, "\r\n"); idx >= 0 {
		redactedLastLine = redactedLeaf[idx+1:]
	}
	if strings.HasSuffix(redactedLastLine, "?"+redactedValue) || strings.HasSuffix(redactedLastLine, "#"+redactedValue) {
		return true
	}
	return len(redactedLastLine) < len(lastLine) && strings.HasPrefix(lastLine, redactedLastLine)
}

func hasURLContextOnLine(line string) bool {
	if strings.Contains(line, "://") {
		return true
	}
	if qIdx := strings.LastIndexAny(line, "?#"); qIdx >= 0 && !hasURLDelimiter(line[qIdx+1:]) {
		return true
	}
	return false
}

func hasSplitTailWordSecret(leaf string) bool {
	lastLine := lastLogicalLine(leaf)
	if lastLine == "" {
		return false
	}
	if matchesToEnd(lastLine, naturalLanguageSecretRe) || hasOpenMultiwordNaturalLanguageTail(lastLine) {
		return true
	}
	if HasOpenSensitiveAssignment(lastLine) {
		return true
	}
	redacted := redactSensitiveAssignments(lastLine)
	if redacted != lastLine && strings.HasSuffix(redacted, redactedValue) {
		return true
	}
	if hasTrailingOddBackslashes(lastLine) {
		trimmed := strings.TrimSuffix(lastLine, `\`)
		trimmedRedacted := redactSensitiveAssignments(trimmed)
		return trimmedRedacted != trimmed && strings.HasSuffix(trimmedRedacted, redactedValue)
	}
	return false
}

func hasOpenMultiwordNaturalLanguageTail(text string) bool {
	lastLine := lastLogicalLine(text)
	if lastLine == "" {
		return false
	}
	var parity lineQuoteParity
	pos := 0
	for pos < len(lastLine) {
		loc := naturalLanguageSecretRe.FindStringSubmatchIndex(lastLine[pos:])
		if loc == nil {
			return false
		}
		matchStart := pos + loc[0]
		label := strings.ToLower(strings.TrimSpace(lastLine[matchStart : pos+loc[3]]))
		valStart := pos + loc[4]
		firstTokenEnd := pos + loc[5]
		valEnd := scanNaturalLanguageSecretValue(lastLine, matchStart, valStart, firstTokenEnd, label, &parity)
		if valEnd <= valStart {
			pos = valStart
			continue
		}
		if strings.TrimRight(lastLine[valEnd:], " \t") == "" && !strings.HasPrefix(label, "token") {
			val := lastLine[valStart:valEnd]
			if len(val) > 0 && val[0] != '"' && val[0] != '\'' && val[0] != '`' && !strings.HasPrefix(val, `\"`) && !strings.HasPrefix(val, `\'`) {
				return true
			}
		}
		pos = valEnd
	}
	return false
}

func lastLogicalLine(text string) string {
	end := len(text)
	for end > 0 {
		idx := strings.LastIndexAny(text[:end], "\r\n")
		if idx < 0 {
			return text
		}
		if text[idx] == '\n' {
			before := idx
			if before > 0 && text[before-1] == '\r' {
				before--
			}
			if hasTrailingOddBackslashes(text[:before]) {
				end = before
				continue
			}
		}
		return text[idx+1:]
	}
	return text
}

func matchesToEnd(text string, patterns ...*regexp.Regexp) bool {
	for _, re := range patterns {
		locs := re.FindAllStringIndex(text, -1)
		if len(locs) > 0 && locs[len(locs)-1][1] == len(text) {
			return true
		}
	}
	return false
}

func markSplitTokensInGroup(leaves []string, start, end int, mask map[int]bool) map[int]bool {
	groupLeaves := leaves[start:end]
	concat := strings.Join(groupLeaves, "")
	spans := splitTokenRe.FindAllStringIndex(concat, -1)
	if len(spans) == 0 {
		return mask
	}
	offsets := make([][2]int, len(groupLeaves))
	cursor := 0
	for i, leaf := range groupLeaves {
		offsets[i] = [2]int{cursor, cursor + len(leaf)}
		cursor += len(leaf)
	}
	for _, span := range spans {
		first := sort.Search(len(offsets), func(i int) bool {
			return offsets[i][1] > span[0]
		})
		if first >= len(offsets) {
			continue
		}
		matchStart := span[0]
		matchEnd := span[1]
		if matchStart > offsets[first][0] && isTokenWordByte(concat[matchStart-1]) {
			continue
		}
		if matchEnd <= offsets[first][1] {
			continue
		}
		if mask == nil {
			mask = make(map[int]bool)
		}
		for i := first; i < len(offsets) && offsets[i][0] < matchEnd; i++ {
			mask[start+i] = true
		}
	}
	return mask
}

func isTokenWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func markArrayGroupSplitMatches(leaves, redactedLeaves []string, start, end int, sep string, redactText func(string) string, mask map[int]bool, cachedJoined, cachedRedacted string) map[int]bool {
	groupLeaves := leaves[start:end]
	groupRedactedLeaves := redactedLeaves[start:end]
	groupJoined := cachedJoined
	groupJoinedRedacted := cachedRedacted
	if groupJoined == "" || start != 0 || end != len(leaves) {
		groupJoined = strings.Join(groupLeaves, sep)
		groupJoinedRedacted = redactText(groupJoined)
	}
	if groupJoinedRedacted == groupJoined {
		return mask
	}
	if groupJoinedRedacted == strings.Join(groupRedactedLeaves, sep) {
		return mask
	}
	if mask == nil {
		mask = make(map[int]bool)
	}
	groupMask := make(map[int]bool)
	markSplitMatches(groupLeaves, groupRedactedLeaves, sep, groupMask, redactText, groupJoined, groupJoinedRedacted)
	if len(groupMask) == 0 {
		for i := range groupLeaves {
			groupMask[i] = true
		}
	}
	for i := range groupMask {
		mask[start+i] = true
	}
	return mask
}

func markExactSplitTokens(tokens []jsonStringToken, exactValues []string) (map[int]bool, map[int]bool, map[int]bool) {
	if len(exactValues) == 0 || len(tokens) < 2 {
		return nil, nil, nil
	}
	var b strings.Builder
	for _, tok := range tokens {
		b.WriteString(tok.text)
	}
	concat := b.String()
	var offsets [][2]int
	var leafMask, keyMask, numMask map[int]bool
	for _, secret := range exactValues {
		if secret == "" {
			continue
		}
		searchFrom := 0
		for searchFrom < len(concat) {
			idx := strings.Index(concat[searchFrom:], secret)
			if idx < 0 {
				break
			}
			if offsets == nil {
				offsets = make([][2]int, len(tokens))
				cursor := 0
				for i, tok := range tokens {
					offsets[i] = [2]int{cursor, cursor + len(tok.text)}
					cursor += len(tok.text)
				}
			}
			start := searchFrom + idx
			end := start + len(secret)
			firstTok := sort.Search(len(offsets), func(i int) bool {
				return offsets[i][1] > start
			})
			if firstTok+1 < len(offsets) && offsets[firstTok+1][0] < end {
				for i := firstTok; i < len(offsets) && offsets[i][0] < end; i++ {
					if tokens[i].text == "" {
						continue
					}
					if tokens[i].leafIdx >= 0 {
						if leafMask == nil {
							leafMask = make(map[int]bool)
						}
						leafMask[tokens[i].leafIdx] = true
					} else if tokens[i].keyIdx >= 0 {
						if keyMask == nil {
							keyMask = make(map[int]bool)
						}
						keyMask[tokens[i].keyIdx] = true
					} else if tokens[i].numIdx >= 0 {
						if numMask == nil {
							numMask = make(map[int]bool)
						}
						numMask[tokens[i].numIdx] = true
					}
				}
			}
			searchFrom = start + 1
		}
	}
	return leafMask, keyMask, numMask
}

func markExactSplitLeaves(leaves, exactValues []string) map[int]bool {
	if len(exactValues) == 0 {
		return nil
	}
	concat := strings.Join(leaves, "")
	var offsets [][2]int
	var mask map[int]bool
	for _, secret := range exactValues {
		if secret == "" {
			continue
		}
		searchFrom := 0
		for searchFrom < len(concat) {
			idx := strings.Index(concat[searchFrom:], secret)
			if idx < 0 {
				break
			}
			if offsets == nil {
				offsets = make([][2]int, len(leaves))
				cursor := 0
				for i, leaf := range leaves {
					offsets[i] = [2]int{cursor, cursor + len(leaf)}
					cursor += len(leaf)
				}
			}
			start := searchFrom + idx
			end := start + len(secret)
			firstLeaf := sort.Search(len(offsets), func(i int) bool {
				return offsets[i][1] > start
			})
			if firstLeaf+1 < len(offsets) && offsets[firstLeaf+1][0] < end {
				if mask == nil {
					mask = make(map[int]bool)
				}
				for i := firstLeaf; i < len(offsets) && offsets[i][0] < end; i++ {
					mask[i] = true
				}
			}
			searchFrom = start + 1
		}
	}
	return mask
}

type jsonStringToken struct {
	text    string
	leafIdx int
	keyIdx  int
	numIdx  int
}

func collectJSONStringLeaves(raw []byte, depth int, leaves *[]string, arrayGroups *[][2]int, tokens *[]jsonStringToken, numbers *[]string) error {
	keyIdx := 0
	return collectJSONStringLeavesWithKeys(raw, depth, leaves, arrayGroups, tokens, numbers, &keyIdx)
}

func collectJSONStringLeavesWithKeys(raw []byte, depth int, leaves *[]string, arrayGroups *[][2]int, tokens *[]jsonStringToken, numbers *[]string, keyIdx *int) error {
	if len(raw) == 0 {
		return nil
	}
	switch raw[0] {
	case '"':
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		leafIdx := len(*leaves)
		*leaves = append(*leaves, value)
		*tokens = append(*tokens, jsonStringToken{text: value, leafIdx: leafIdx, keyIdx: -1, numIdx: -1})
		return nil
	case '{', '[':
		if depth >= maxJSONDocumentDepth {
			return nil
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if _, err := decoder.Token(); err != nil {
			return err
		}
		object := raw[0] == '{'
		runStart := -1
		flushRun := func() {
			if runStart >= 0 && len(*leaves)-runStart >= 2 {
				*arrayGroups = append(*arrayGroups, [2]int{runStart, len(*leaves)})
			}
			runStart = -1
		}
		for decoder.More() {
			if object {
				tok, err := decoder.Token()
				if err != nil {
					return err
				}
				if key, ok := tok.(string); ok {
					idx := *keyIdx
					*keyIdx++
					*tokens = append(*tokens, jsonStringToken{text: key, leafIdx: -1, keyIdx: idx, numIdx: -1})
				}
			}
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return err
			}
			if !object {
				if len(value) > 0 && value[0] == '"' {
					if runStart < 0 {
						runStart = len(*leaves)
					}
				} else {
					flushRun()
				}
			}
			if err := collectJSONStringLeavesWithKeys(value, depth+1, leaves, arrayGroups, tokens, numbers, keyIdx); err != nil {
				return err
			}
		}
		if !object {
			flushRun()
		}
		return nil
	default:
		if isJSONNumberStart(raw[0]) {
			numIdx := len(*numbers)
			numText := string(raw)
			*numbers = append(*numbers, numText)
			*tokens = append(*tokens, jsonStringToken{text: numText, leafIdx: -1, keyIdx: -1, numIdx: numIdx})
		}
		return nil
	}
}

func markGlobalPEMSpansFromTokens(tokens []jsonStringToken) (map[int]bool, map[int]bool, map[int]bool) {
	hasPEM := false
	for _, tok := range tokens {
		if strings.Contains(tok.text, "PRIVATE KEY") {
			hasPEM = true
			break
		}
	}
	if !hasPEM {
		return nil, nil, nil
	}
	var joined strings.Builder
	offsets := make([][2]int, len(tokens))
	for i, tok := range tokens {
		if i > 0 {
			joined.WriteByte('\n')
		}
		start := joined.Len()
		joined.WriteString(tok.text)
		offsets[i] = [2]int{start, joined.Len()}
	}
	pemSpans := findPEMSpans(joined.String())
	if len(pemSpans) == 0 {
		return nil, nil, nil
	}
	var leafMask map[int]bool
	var keyMask map[int]bool
	var numMask map[int]bool
	tokenCursor := 0
	for _, span := range pemSpans {
		for tokenCursor < len(offsets) && offsets[tokenCursor][1] <= span[0] {
			tokenCursor++
		}
		if tokenCursor < len(offsets) && offsets[tokenCursor][0] <= span[0] && offsets[tokenCursor][1] >= span[1] && tokens[tokenCursor].leafIdx >= 0 {
			continue
		}
		for i := tokenCursor; i < len(offsets); i++ {
			if offsets[i][0] >= span[1] {
				break
			}
			if offsets[i][1] > span[0] {
				if tokens[i].leafIdx >= 0 {
					if tokens[i].text != "" {
						if leafMask == nil {
							leafMask = make(map[int]bool)
						}
						leafMask[tokens[i].leafIdx] = true
					}
				} else if tokens[i].keyIdx >= 0 {
					if keyMask == nil {
						keyMask = make(map[int]bool)
					}
					keyMask[tokens[i].keyIdx] = true
				} else if tokens[i].numIdx >= 0 {
					if numMask == nil {
						numMask = make(map[int]bool)
					}
					numMask[tokens[i].numIdx] = true
				}
			}
		}
	}
	return leafMask, keyMask, numMask
}

func findPEMSpans(text string) [][2]int {
	completed := pemPrivateKeyRe.FindAllStringIndex(text, -1)
	tailStart := 0
	if len(completed) > 0 {
		tailStart = completed[len(completed)-1][1]
	}
	incomplete := pemPrivateHeadRe.FindAllStringIndex(text[tailStart:], -1)
	spans := make([][2]int, 0, len(completed)+len(incomplete))
	for _, span := range completed {
		spans = append(spans, [2]int{span[0], span[1]})
	}
	for _, span := range incomplete {
		spans = append(spans, [2]int{tailStart + span[0], tailStart + span[1]})
	}
	return spans
}

func markGlobalPEMSpans(leaves []string, joined string, mask map[int]bool) {
	pemSpans := findPEMSpans(joined)
	if len(pemSpans) == 0 {
		return
	}
	offsets := make([][2]int, len(leaves))
	cursor := 0
	for i, leaf := range leaves {
		offsets[i] = [2]int{cursor, cursor + len(leaf)}
		cursor += len(leaf) + 1
	}
	pemCursor := 0
	for _, span := range pemSpans {
		pemCursor = markLeavesOverlappingSplitSpan(offsets, pemCursor, span[0], span[1], mask)
	}
}

func markSplitMatches(leaves, redactedLeaves []string, sep string, mask map[int]bool, redactText func(string) string, joined, joinedRedacted string) {
	offsets := make([][2]int, len(leaves))
	cursor := 0
	for i, leaf := range leaves {
		offsets[i] = [2]int{cursor, cursor + len(leaf)}
		cursor += len(leaf) + len(sep)
	}
	pemSpans := findPEMSpans(joined)
	pemCursor := 0
	for _, span := range pemSpans {
		pemCursor = markLeavesOverlappingSplitSpan(offsets, pemCursor, span[0], span[1], mask)
	}
	afterPEM := joined
	afterPEMRedacted := joinedRedacted
	if len(pemSpans) > 0 {
		var afterPEMBuf strings.Builder
		pos := 0
		for _, span := range pemSpans {
			afterPEMBuf.WriteString(joined[pos:span[0]])
			afterPEMBuf.WriteString(redactedValue)
			pos = span[1]
		}
		afterPEMBuf.WriteString(joined[pos:])
		afterPEM = afterPEMBuf.String()
		afterPEMRedacted = redactText(afterPEM)
	}
	afterOffsets := make([][2]int, len(leaves))
	spanIdx := 0
	delta := 0
	for i, bounds := range offsets {
		if mask[i] {
			continue
		}
		for spanIdx < len(pemSpans) && pemSpans[spanIdx][1] <= bounds[0] {
			delta += len(redactedValue) - (pemSpans[spanIdx][1] - pemSpans[spanIdx][0])
			spanIdx++
		}
		afterOffsets[i] = [2]int{bounds[0] + delta, bounds[1] + delta}
	}
	if afterPEMRedacted == afterPEM {
		return
	}
	markDisjointDiffSpans(leaves, redactedLeaves, afterOffsets, mask, afterPEM, afterPEMRedacted)
}

type leafDiff struct {
	start       int
	end         int
	replacement string
}

func markDisjointDiffSpans(leaves, redactedLeaves []string, offsets [][2]int, mask map[int]bool, expected, actual string) {
	leafDiffs := make(map[int][]leafDiff)
	expPos := 0
	actPos := 0
	leafCursor := 0
	for expPos < len(expected) || actPos < len(actual) {
		for expPos < len(expected) && actPos < len(actual) && expected[expPos] == actual[actPos] {
			expPos++
			actPos++
		}
		if expPos >= len(expected) && actPos >= len(actual) {
			break
		}
		diffStart := expPos
		actStart := actPos
		if strings.HasPrefix(actual[actPos:], redactedValue) {
			actAfter := actPos + len(redactedValue)
			if nextExp, ok := resyncAfterRedaction(expected, expPos, actual, actAfter); ok {
				maskAdjacentOpeningQuoteLeaf(offsets, leafCursor, mask, expected, diffStart, nextExp)
				leafCursor = recordDiffSpan(offsets, leafCursor, mask, leafDiffs, expected, diffStart, nextExp, actual[actStart:actAfter])
				expPos = nextExp
				actPos = actAfter
				continue
			}
		}
		if actPos > 0 && strings.HasPrefix(actual[actPos-1:], redactedValue) {
			if diffStart > 0 {
				diffStart--
				actStart--
			}
			actAfter := actStart + len(redactedValue)
			if nextExp, ok := resyncAfterRedaction(expected, diffStart, actual, actAfter); ok {
				leafCursor = recordDiffSpan(offsets, leafCursor, mask, leafDiffs, expected, diffStart, nextExp, actual[actStart:actAfter])
				expPos = nextExp
				actPos = actAfter
				continue
			}
		}
		if nextExp, nextAct, nextCursor, ok := resyncSingleLeafRewrite(leaves, redactedLeaves, offsets, leafCursor, mask, expected, expPos, actual, actPos); ok {
			expPos = nextExp
			actPos = nextAct
			leafCursor = nextCursor
			continue
		}
		suffix := 0
		for suffix < len(expected)-expPos && suffix < len(actual)-actPos &&
			expected[len(expected)-1-suffix] == actual[len(actual)-1-suffix] {
			suffix++
		}
		recordDiffSpan(offsets, leafCursor, mask, leafDiffs, expected, expPos, len(expected)-suffix, actual[actPos:len(actual)-suffix])
		break
	}
	for i, diffs := range leafDiffs {
		if mask[i] {
			continue
		}
		if applyLeafDiffs(leaves[i], diffs) != redactedLeaves[i] {
			mask[i] = true
		}
	}
}

func maskAdjacentOpeningQuoteLeaf(offsets [][2]int, cursor int, mask map[int]bool, expected string, diffStart, nextExp int) {
	if diffStart <= 0 || nextExp >= len(expected) {
		return
	}
	q := expected[diffStart-1]
	if (q != '\'' && q != '"' && q != '`') || expected[nextExp] != q {
		return
	}
	for i := cursor; i < len(offsets); i++ {
		if offsets[i][1] == diffStart && offsets[i][1]-offsets[i][0] == 1 {
			mask[i] = true
			return
		}
		if offsets[i][0] >= diffStart {
			return
		}
	}
}

func resyncSingleLeafRewrite(leaves, redactedLeaves []string, offsets [][2]int, cursor int, mask map[int]bool, expected string, expPos int, actual string, actPos int) (int, int, int, bool) {
	for cursor < len(offsets) && (mask[cursor] || offsets[cursor][1] <= expPos) {
		cursor++
	}
	if cursor >= len(offsets) {
		return 0, 0, cursor, false
	}
	bounds := offsets[cursor]
	if expPos < bounds[0] || expPos > bounds[1] {
		return 0, 0, cursor, false
	}
	leaf := leaves[cursor]
	redacted := redactedLeaves[cursor]
	if redacted == leaf {
		return 0, 0, cursor, false
	}
	matchedInLeaf := expPos - bounds[0]
	if matchedInLeaf > len(redacted) || !strings.HasPrefix(redacted, leaf[:matchedInLeaf]) {
		return 0, 0, cursor, false
	}
	remRedacted := redacted[matchedInLeaf:]
	if !strings.HasPrefix(actual[actPos:], remRedacted) {
		return 0, 0, cursor, false
	}
	nextExp := bounds[1]
	nextAct := actPos + len(remRedacted)
	if nextExp < len(expected) && nextAct < len(actual) && expected[nextExp] != actual[nextAct] {
		return 0, 0, cursor, false
	}
	return nextExp, nextAct, cursor + 1, true
}

func recordDiffSpan(offsets [][2]int, cursor int, mask map[int]bool, leafDiffs map[int][]leafDiff, expected string, start, end int, replacement string) int {
	spanStart, spanEnd := start, end
	if spanEnd <= spanStart {
		if spanStart > 0 {
			spanStart--
		}
		spanEnd = min(spanStart+2, len(expected))
	}
	for cursor < len(offsets) && (mask[cursor] || offsets[cursor][1] <= spanStart) {
		cursor++
	}
	matched := -1
	for i := cursor; i < len(offsets); i++ {
		if mask[i] {
			continue
		}
		bounds := offsets[i]
		if bounds[0] >= spanEnd {
			break
		}
		if bounds[1] > spanStart {
			if matched >= 0 {
				mask[matched] = true
				mask[i] = true
				continue
			}
			matched = i
		}
	}
	if matched < 0 || mask[matched] {
		return cursor
	}
	bounds := offsets[matched]
	if start < bounds[0] || end > bounds[1] {
		mask[matched] = true
		return cursor
	}
	leafDiffs[matched] = append(leafDiffs[matched], leafDiff{
		start:       start - bounds[0],
		end:         end - bounds[0],
		replacement: replacement,
	})
	return cursor
}

func applyLeafDiffs(leaf string, diffs []leafDiff) string {
	var out strings.Builder
	pos := 0
	for _, d := range diffs {
		if d.start < pos || d.end < d.start || d.end > len(leaf) {
			return ""
		}
		out.WriteString(leaf[pos:d.start])
		out.WriteString(d.replacement)
		pos = d.end
	}
	out.WriteString(leaf[pos:])
	return out.String()
}

const maxResyncSearchWindow = 4096

func resyncAfterRedaction(expected string, expPos int, actual string, actAfter int) (int, bool) {
	if actAfter >= len(actual) {
		return len(expected), true
	}
	anchor, _, hasNext := strings.Cut(actual[actAfter:], redactedValue)
	if !hasNext {
		if strings.HasSuffix(expected[expPos:], anchor) {
			return len(expected) - len(anchor), true
		}
		return 0, false
	}
	if anchor == "" {
		return 0, false
	}
	windowEnd := min(len(expected), expPos+maxResyncSearchWindow+len(anchor))
	window := expected[expPos:windowEnd]
	idx := strings.Index(window, anchor)
	if idx < 0 {
		return 0, false
	}
	if strings.Contains(window[idx+1:], anchor) {
		return 0, false
	}
	return expPos + idx, true
}

func markLeavesOverlappingSplitSpan(offsets [][2]int, cursor, start, end int, mask map[int]bool) int {
	for cursor < len(offsets) && offsets[cursor][1] <= start {
		cursor++
	}
	if cursor < len(offsets) && offsets[cursor][0] <= start && offsets[cursor][1] >= end {
		return cursor
	}
	for i := cursor; i < len(offsets); i++ {
		if offsets[i][0] >= end {
			break
		}
		if offsets[i][1] > start {
			mask[i] = true
		}
	}
	return cursor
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

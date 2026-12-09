package eventjournal

import (
	"fmt"
	"testing"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func pathTitledToolHistory(t *testing.T, events int) []logicalFieldBoundaries {
	t.Helper()
	var history []logicalFieldBoundaries
	for i := range events {
		title := fmt.Sprintf("sessions/session-9804666f1e65747734eb6768f620794763fc140d1ce9b3b7cc4cf43de74fb9b6/workspace/src/host/mem/file_%d.rs", i)
		content := fmt.Sprintf("package p%d\n\nfunc Run%d() error { return nil }\n", i, i)
		_, published := projectToolUpdate(harnessv2.ToolCallUpdate{Title: title, Kind: "read"}, history, false, &content, false)
		if len(published) == 0 {
			t.Fatalf("tool update %d published no fields", i)
		}
		history = append(history, published...)
	}
	return history
}

func TestPermutedLogicalFieldSearchReusesEvaluatedJoins(t *testing.T) {
	previous := logicalFieldJoins
	logicalFieldJoins = &logicalFieldJoinCache{limit: maxLogicalFieldJoinCacheBytes}
	t.Cleanup(func() { logicalFieldJoins = previous })

	history := pathTitledToolHistory(t, 24)
	cold := logicalFieldJoins.misses
	if cold == 0 {
		t.Fatal("path-titled tool updates never reached the exact join search")
	}
	if permutedLogicalFieldSubsetsSensitive(history) {
		t.Fatal("benign path-titled tool history was reported sensitive")
	}
	if repeated := logicalFieldJoins.misses - cold; repeated != 0 {
		t.Fatalf("repeating the search evaluated %d joins again", repeated)
	}
	before := logicalFieldJoins.misses
	title := "sessions/session-9804666f1e65747734eb6768f620794763fc140d1ce9b3b7cc4cf43de74fb9b6/workspace/src/host/mem/next.rs"
	if _, published := projectToolUpdate(harnessv2.ToolCallUpdate{Title: title, Kind: "read"}, history, false, nil, false); len(published) == 0 {
		t.Fatal("the next tool update published no fields")
	}
	if added := logicalFieldJoins.misses - before; added == 0 || added > cold/4 {
		t.Fatalf("one more tool update evaluated %d joins after %d for the first 24", added, cold)
	}
}

func TestLogicalFieldJoinCacheMatchesDirectEvaluationAcrossGenerations(t *testing.T) {
	cache := &logicalFieldJoinCache{limit: 4 * (logicalFieldJoinEntryOverhead + 64)}
	joins := []string{
		"plain text", "docs/readme.md", "a/b?token=abc", "password=", "token: \"abc", "API_KEY",
		"export SECRET", "Authorization: Bearer abcdef0123456789", "src/main.go and more", "",
	}
	for round := range 3 {
		for _, joined := range joins {
			if got, want := cache.lookup(joined), evaluateLogicalFieldJoin(joined); got != want {
				t.Fatalf("round %d lookup(%q) = %+v, want %+v", round, joined, got, want)
			}
		}
	}
	if cache.bytes > cache.limit {
		t.Fatalf("cache holds %d bytes over its %d byte limit", cache.bytes, cache.limit)
	}
	if len(cache.current)+len(cache.previous) >= len(joins) {
		t.Fatalf("cache kept %d entries under a limit sized for four", len(cache.current)+len(cache.previous))
	}
}

func TestSensitiveJoinStillRedactsWithWarmCache(t *testing.T) {
	previous := logicalFieldJoins
	logicalFieldJoins = &logicalFieldJoinCache{limit: maxLogicalFieldJoinCacheBytes}
	t.Cleanup(func() { logicalFieldJoins = previous })

	history := pathTitledToolHistory(t, 8)
	prevMisses := 0
	for round := range 2 {
		values, published := redactLogicalFieldsWithHistory(history, false, "password=", "abcdef0123456789")
		if values[0] == "password=" && values[1] == "abcdef0123456789" {
			t.Fatalf("round %d: split sensitive fields were published unredacted: %q", round, values)
		}
		if len(published) != 0 {
			t.Fatalf("round %d: expected no published fragments for redacted split fields, got %#v", round, published)
		}
		if round == 0 {
			if logicalFieldJoins.misses == 0 {
				t.Fatal("expected cache misses on first split sensitive evaluation")
			}
			prevMisses = logicalFieldJoins.misses
		} else if logicalFieldJoins.misses != prevMisses {
			t.Fatalf("round %d: expected warm cache hits on repeated split sensitive search, misses grew %d -> %d", round, prevMisses, logicalFieldJoins.misses)
		}
	}
}

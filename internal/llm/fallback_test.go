package llm

import (
	"context"
	"strings"
	"testing"
)

const testFallbackContent = "from fb"

func TestFallbackProvider_PrimarySucceeds(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "from primary"}, nil},
		},
	}
	fb := &retryMockProvider{name: "fallback1"}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb, Model: "fb-model"},
	}, NewCooldownTracker())

	resp, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if resp.Content != "from primary" {
		t.Errorf("expected 'from primary', got %q", resp.Content)
	}
	if fb.callCount != 0 {
		t.Error("fallback should not have been called")
	}
}

func TestFallbackProvider_PrimaryFails401_FallbackSucceeds(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 401, Message: "unauthorized"}},
		},
	}
	fb := &retryMockProvider{
		name: "fallback1",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "from fallback"}, nil},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb, Model: "fb-model"},
	}, NewCooldownTracker())

	resp, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if resp.Content != "from fallback" {
		t.Errorf("expected 'from fallback', got %q", resp.Content)
	}
}

func TestFallbackProvider_PrimaryFails503_FallbackSucceeds(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 503, Message: "unavailable"}},
		},
	}
	fb := &retryMockProvider{
		name: "fallback1",
		completeResults: []completeResult{
			{&CompletionResponse{Content: testFallbackContent}, nil},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, NewCooldownTracker())

	resp, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if resp.Content != testFallbackContent {
		t.Errorf("expected 'from fb', got %q", resp.Content)
	}
}

func TestFallbackProvider_AllFail(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 401, Message: "auth error"}},
		},
	}
	fb1 := &retryMockProvider{
		name: "fb1",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 403, Message: "forbidden"}},
		},
	}
	fb2 := &retryMockProvider{
		name: "fb2",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 500, Message: "server error"}},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb1", Provider: fb1},
		{CooldownKey: "fb2", Provider: fb2},
	}, NewCooldownTracker())

	_, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err == nil {
		t.Fatal("expected error when all providers fail")
	}
}

func TestFallbackProvider_ModelOverride(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 401, Message: "unauthorized"}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "ok"}, nil},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb, Model: "override-model"},
	}, NewCooldownTracker())

	_, err := fp.Complete(context.Background(), &CompletionRequest{Model: "original"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if fb.callCount != 1 {
		t.Error("fallback should have been called")
	}
}

func TestFallbackProvider_ContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, context.Canceled},
		},
	}
	fb := &retryMockProvider{name: "fb"}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, NewCooldownTracker())

	_, err := fp.Complete(ctx, &CompletionRequest{})
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if fb.callCount != 0 {
		t.Error("fallback should not be called on context cancellation")
	}
}

func TestFallbackProvider_Stream_PrimarySucceeds(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		streamResults: [][]StreamChunk{
			{{Content: "chunk1"}, {Content: "chunk2"}, {Done: true}},
		},
	}
	fb := &retryMockProvider{name: "fb"}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, NewCooldownTracker())

	ch, err := fp.Stream(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	var content strings.Builder
	for chunk := range ch {
		content.WriteString(chunk.Content)
	}
	if got := content.String(); got != "chunk1chunk2" {
		t.Errorf("expected 'chunk1chunk2', got %q", got)
	}
	if fb.streamCallCount != 0 {
		t.Error("fallback should not have been called")
	}
}

func TestFallbackProvider_Stream_PrimaryEmpty_ClosedChannel(t *testing.T) {
	primary := &retryMockProvider{
		name:          "primary",
		streamResults: [][]StreamChunk{{}},
	}
	fb := &retryMockProvider{name: "fb"}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, NewCooldownTracker())

	ch, err := fp.Stream(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	chunks := 0
	for range ch {
		chunks++
	}
	if chunks != 0 {
		t.Errorf("expected 0 chunks from empty stream, got %d", chunks)
	}
}

func TestFallbackProvider_Stream_AllFail(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		streamResults: [][]StreamChunk{
			{{Error: &ProviderError{StatusCode: 401, Message: "unauthorized"}, Done: true}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		streamResults: [][]StreamChunk{
			{{Error: &ProviderError{StatusCode: 403, Message: "forbidden"}, Done: true}},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, NewCooldownTracker())

	ch, err := fp.Stream(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected no error from Stream(), got %v", err)
	}

	var gotError bool
	for chunk := range ch {
		if chunk.Error != nil {
			gotError = true
		}
	}
	if !gotError {
		t.Error("expected error chunk when all providers fail")
	}
}

func TestFallbackProvider_Stream_WithCooldown(t *testing.T) {
	primary := &retryMockProvider{name: "primary"}
	fb := &retryMockProvider{
		name: "fb",
		streamResults: [][]StreamChunk{
			{{Content: testFallbackContent}, {Done: true}},
		},
	}

	tracker := NewCooldownTracker()
	tracker.MarkCooldown("primary")

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	ch, err := fp.Stream(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	var content strings.Builder
	for chunk := range ch {
		content.WriteString(chunk.Content)
	}
	if got := content.String(); got != testFallbackContent {
		t.Errorf("expected 'from fb', got %q", got)
	}
	if primary.streamCallCount != 0 {
		t.Error("primary should have been skipped due to cooldown")
	}
}

func TestFallbackProvider_Stream_429MarksCooldown(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		streamResults: [][]StreamChunk{
			{{Error: &ProviderError{StatusCode: 429, Message: "rate limited"}, Done: true}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		streamResults: [][]StreamChunk{
			{{Content: "ok"}, {Done: true}},
		},
	}

	tracker := NewCooldownTracker()
	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	ch, err := fp.Stream(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	for range ch {
	}

	if !tracker.IsCoolingDown("primary") {
		t.Error("primary should be in cooldown after 429")
	}
}

func TestFallbackProvider_Stream_ModelOverride(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		streamResults: [][]StreamChunk{
			{{Error: &ProviderError{StatusCode: 401, Message: "unauthorized"}, Done: true}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		streamResults: [][]StreamChunk{
			{{Content: "ok"}, {Done: true}},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb, Model: "override-model"},
	}, NewCooldownTracker())

	ch, err := fp.Stream(context.Background(), &CompletionRequest{Model: "original"})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	for range ch {
	}
	if fb.streamCallCount != 1 {
		t.Error("fallback should have been called")
	}
}

func TestFallbackProvider_Stream_AllCooledDown_UsesShortestCooldown(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		streamResults: [][]StreamChunk{
			{{Content: "from primary"}, {Done: true}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		streamResults: [][]StreamChunk{
			{{Content: testFallbackContent}, {Done: true}},
		},
	}

	tracker := NewCooldownTracker()
	tracker.MarkCooldown("primary")
	tracker.MarkCooldown("primary")
	tracker.MarkCooldown("fb")

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	ch, err := fp.Stream(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	for range ch {
	}
	if fb.streamCallCount != 1 {
		t.Errorf("expected fb to be called (shortest cooldown), fb calls: %d", fb.streamCallCount)
	}
}

func TestFallbackProvider_Stream_FallbackOnFirstChunkError(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		streamResults: [][]StreamChunk{
			{{Error: &ProviderError{StatusCode: 401, Message: "unauthorized"}, Done: true}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		streamResults: [][]StreamChunk{
			{{Content: "hello"}, {Done: true}},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, NewCooldownTracker())

	ch, err := fp.Stream(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	var content strings.Builder
	for chunk := range ch {
		content.WriteString(chunk.Content)
	}
	if got := content.String(); got != "hello" {
		t.Errorf("expected 'hello', got %q", got)
	}
}

func TestFallbackProvider_Name(t *testing.T) {
	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: &retryMockProvider{name: "openai"}}, nil, NewCooldownTracker())
	want := "fallback(openai)"
	if fp.Name() != want {
		t.Errorf("expected %q, got %q", want, fp.Name())
	}
}

func TestFallbackProvider_WithCooldown_SkipsCooledProvider(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
	}
	fb := &retryMockProvider{
		name: "fb",
		completeResults: []completeResult{
			{&CompletionResponse{Content: testFallbackContent}, nil},
		},
	}

	tracker := NewCooldownTracker()
	tracker.MarkCooldown("primary")

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	resp, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if resp.Content != testFallbackContent {
		t.Errorf("expected 'from fb', got %q", resp.Content)
	}
	if primary.callCount != 0 {
		t.Error("primary should have been skipped")
	}
}

func TestFallbackProvider_429MarksAndResets(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 429, Message: "rate limited"}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "ok"}, nil},
		},
	}

	tracker := NewCooldownTracker()
	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	_, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	if !tracker.IsCoolingDown("primary") {
		t.Error("primary should be in cooldown after 429")
	}
	if tracker.IsCoolingDown("fb") {
		t.Error("fb should not be in cooldown after success")
	}
}

func TestFallbackProvider_NoFallbacks(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "ok"}, nil},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, nil, NewCooldownTracker())
	resp, err := fp.Complete(context.Background(), &CompletionRequest{})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if resp.Content != "ok" {
		t.Errorf("expected 'ok', got %q", resp.Content)
	}
}

func TestFallbackProvider_AllCooledDown_UsesShortestCooldown(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "from primary"}, nil},
		},
	}
	fb := &retryMockProvider{
		name:            "fb",
		completeResults: []completeResult{},
	}

	tracker := NewCooldownTracker()
	tracker.MarkCooldown("primary")
	tracker.MarkCooldown("primary")
	tracker.MarkCooldown("fb")

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	resp, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if fb.callCount != 1 {
		t.Errorf("expected fb to be called (shortest cooldown), fb calls: %d, primary calls: %d", fb.callCount, primary.callCount)
	}
	_ = resp
}

func TestFallbackProvider_CooldownExpires_PrimaryTriedAgain(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "primary works"}, nil},
		},
	}
	fb := &retryMockProvider{name: "fb"}

	tracker := NewCooldownTracker()
	tracker.MarkCooldown("primary")
	tracker.Reset("primary")

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	resp, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if resp.Content != "primary works" {
		t.Errorf("expected primary to be tried after reset, got %q", resp.Content)
	}
	if primary.callCount != 1 {
		t.Error("primary should have been called after cooldown reset")
	}
	if fb.callCount != 0 {
		t.Error("fb should not have been called")
	}
}

func TestFallbackProvider_SuccessfulCallResetsCooldown(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 429, Message: "rate limited"}},
		},
	}
	fb := &retryMockProvider{
		name: "fb",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "ok"}, nil},
		},
	}

	tracker := NewCooldownTracker()
	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{
		{CooldownKey: "fb", Provider: fb},
	}, tracker)

	_, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	if tracker.IsCoolingDown("fb") {
		t.Error("successful provider should have cooldown reset")
	}
	if !tracker.IsCoolingDown("primary") {
		t.Error("429'd provider should be in cooldown")
	}
}

func TestFallbackProvider_NilTrackerGetsDefault(t *testing.T) {
	primary := &retryMockProvider{
		name: "primary",
		completeResults: []completeResult{
			{nil, &ProviderError{StatusCode: 503, Message: "unavailable"}},
		},
	}
	fb := &retryMockProvider{
		name: "fallback1",
		completeResults: []completeResult{
			{&CompletionResponse{Content: "from fallback"}, nil},
		},
	}

	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: primary}, []FallbackEntry{{CooldownKey: "fb", Provider: fb, Model: "fb-model"}}, nil)

	resp, err := fp.Complete(context.Background(), &CompletionRequest{Model: "test"})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if resp.Content != "from fallback" {
		t.Errorf("expected 'from fallback', got %q", resp.Content)
	}
}

func TestFallbackProvidersWithTheSameVendorCoolDownSeparately(t *testing.T) {
	tracker := NewCooldownTracker()
	limited := &retryMockProvider{name: "openai", completeResults: []completeResult{{err: &ProviderError{StatusCode: 429, Message: "rate limited"}}}}
	limitedFallback := &retryMockProvider{name: "openai", completeResults: []completeResult{{resp: &CompletionResponse{Content: "tenant a fallback"}}}}
	tenantA := NewFallbackProvider(FallbackEntry{CooldownKey: "team-a/openai", Provider: limited},
		[]FallbackEntry{{CooldownKey: "team-a/backup", Provider: limitedFallback, Model: "backup"}}, tracker)
	if _, err := tenantA.Complete(context.Background(), &CompletionRequest{Model: "main"}); err != nil {
		t.Fatalf("tenant A Complete() error = %v", err)
	}
	if !tracker.IsCoolingDown("team-a/openai") || tracker.IsCoolingDown("team-a/backup") {
		t.Fatal("only the rate-limited provider must cool down")
	}

	healthy := &retryMockProvider{name: "openai", completeResults: []completeResult{{resp: &CompletionResponse{Content: "tenant b primary"}}}}
	tenantB := NewFallbackProvider(FallbackEntry{CooldownKey: "team-b/openai", Provider: healthy},
		[]FallbackEntry{{CooldownKey: "team-b/backup", Provider: &retryMockProvider{name: "openai"}}}, tracker)
	response, err := tenantB.Complete(context.Background(), &CompletionRequest{Model: "main"})
	if err != nil || response.Content != "tenant b primary" {
		t.Fatalf("tenant B response = %+v, error = %v; want its healthy primary", response, err)
	}
	if !tracker.IsCoolingDown("team-a/openai") {
		t.Fatal("tenant B's success must not clear tenant A's cooldown")
	}
}

func TestFallbackProviderKeepsTheFallbackModelWhenEverythingIsCoolingDown(t *testing.T) {
	tracker := NewCooldownTracker()
	tracker.MarkCooldown("primary")
	tracker.MarkCooldown("primary")
	tracker.MarkCooldown("fb")
	fp := NewFallbackProvider(FallbackEntry{CooldownKey: "primary", Provider: &retryMockProvider{name: "primary"}},
		[]FallbackEntry{{CooldownKey: "fb", Provider: &retryMockProvider{name: "fb"}, Model: "fb-model"}}, tracker)
	candidates := fp.candidates()
	if len(candidates) != 1 || candidates[0].CooldownKey != "fb" || candidates[0].Model != "fb-model" {
		t.Fatalf("candidates = %+v, want the fallback with its own model", candidates)
	}
}

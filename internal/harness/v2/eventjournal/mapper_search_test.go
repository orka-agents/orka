package eventjournal

import (
	"fmt"
	"strings"
	"testing"

	executionevents "github.com/orka-agents/orka/internal/events"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func TestProjectPlanUpdateRedactsSplitMalformedRelativeURL(t *testing.T) {
	t.Parallel()
	for _, parts := range [][]string{
		{"/reports", "%zz"},
		{"/", "reports%zz"},
		{"See (/", "reports%zz)"},
	} {
		joined := strings.Join(parts, "")
		if executionevents.RedactExecutionEventText(joined) == joined {
			t.Fatal("fixture does not reconstruct a protected URL")
		}
		entries := make([]harnessv2.PlanEntry, len(parts))
		for index, part := range parts {
			if executionevents.RedactExecutionEventText(part) != part {
				t.Fatal("fixture parts must be harmless in isolation")
			}
			entries[index] = harnessv2.PlanEntry{Content: part, Status: harnessv2.PlanEntryPending}
		}
		projection := ProjectPlanUpdate(harnessv2.PlanUpdate{Entries: entries})
		if strings.Contains(projection.Document, "%zz") ||
			!strings.Contains(projection.Document, executionevents.ExecutionEventRedactedValue) {
			t.Fatal("plan exposed a malformed URL split across public fields")
		}
	}
}

func TestLogicalFieldsRedactsClippedAssignmentPrefixes(t *testing.T) {
	t.Parallel()
	for _, marker := range []string{"token", "pwd", "secret", "password", "api_key"} {
		t.Run(marker, func(t *testing.T) {
			key := marker + strings.Repeat("a", maxLogicalFieldBoundaryRunes+44)
			values, _ := redactLogicalFieldsWithHistory(nil, false, key+"=head", "tail")
			for _, value := range values {
				if value != executionevents.ExecutionEventRedactedValue {
					t.Fatal("clipped assignment prefix left a public continuation unredacted")
				}
			}
		})
	}
}

func BenchmarkBenignLogicalFieldHistory(b *testing.B) {
	var fields []logicalFieldBoundaries
	for index := 1; index <= 128; index++ {
		fields = appendLogicalFieldBoundary(fields, fmt.Sprintf("Completed step %03d.", index))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if permutedLogicalFieldSubsetsSensitive(fields) {
			b.Fatal("benign history was classified as sensitive")
		}
	}
}

func TestSimplePathSearchMatchesRedactorAcrossSplits(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{
		"xapp-", "ya29.", "AIza", "sk_live_", "rk_test_", "glpat-", "glptt-", "gldt-", "glrt-",
		"npm_", "hvs.", "hvb.", "hvr.", "dckr_pat_", "github_pat_", "sk-",
		"xoxa-", "xoxb-", "xoxp-", "xoxo-", "xoxs-", "xoxr-",
		"/services/T123456/", "/workflows/T123456/", "/triggers/T123456/", "/api/webhooks/123456/", "/webhookb2/",
		"api key is ", "token is ", "-----BEGIN PRIVATE KEY-----",
	} {
		text := "Read src/example.go " + prefix + strings.Repeat("a", 32)
		if executionevents.RedactExecutionEventText(text) == text {
			t.Fatalf("fixture for %q must require redaction", prefix)
		}
		for split := 1; split < len(prefix); split++ {
			at := len("Read src/example.go ") + split
			fields := appendLogicalFieldCopies(nil, text[at:])
			fields = appendLogicalFieldCopies(fields, text[:at])
			if !permutedLogicalFieldSubsetsSensitive(fields) {
				t.Fatalf("missed %q split at %d", prefix, split)
			}
		}
	}
}

func TestSimplePathSearchPreservesClippedAssignments(t *testing.T) {
	t.Parallel()
	for _, marker := range []string{"pwd", "token"} {
		fields := appendLogicalFieldCopies(nil, "src/"+marker[:1])
		fields = appendLogicalFieldCopies(fields, marker[1:]+strings.Repeat("a", maxLogicalFieldBoundaryRunes-len(marker)+1))
		if !permutedLogicalFieldSubsetsSensitive(fields) {
			t.Fatalf("missed joined %q crossing the suffix limit", marker)
		}
	}
}

func TestSimplePathSearchSkipsOnlyBenignHistories(t *testing.T) {
	t.Parallel()
	fields := appendLogicalFieldCopies(nil, "Read internal/api/chat_test.go", "read")
	if logicalFieldsNeedExactSearch(fields[0]) {
		t.Fatal("ordinary file paths should skip the permutation search")
	}
	for _, extra := range []string{"%zz", "a?b", "α", strings.Repeat("x", maxLogicalFieldBoundaryRunes+1)} {
		if !logicalFieldsNeedExactSearch(append(fields[0], boundLogicalFieldText(extra))) {
			t.Fatal("ambiguous history skipped the permutation search")
		}
	}
}

func BenchmarkProjectPlanFilePaths(b *testing.B) {
	var plan harnessv2.PlanUpdate
	for _, step := range []string{
		"Read internal/api/chat.go", "Check internal/llm/openai/provider.go",
		"Update internal/api/chat_test.go", "Run go test ./internal/api", "Review changes",
	} {
		plan.Entries = append(plan.Entries, harnessv2.PlanEntry{Content: step, Status: harnessv2.PlanEntryPending})
	}
	b.ReportAllocs()
	for b.Loop() {
		projection := ProjectPlanUpdate(plan)
		for _, entry := range plan.Entries {
			if !strings.Contains(projection.Document, entry.Content) {
				b.Fatal("lost benign plan entry")
			}
		}
	}
}

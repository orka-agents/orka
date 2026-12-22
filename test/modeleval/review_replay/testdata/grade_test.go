package modeleval

import (
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/orka-agents/orka/internal/controller"
)

func TestReviewReplayGrade(t *testing.T) {
	cases := map[string]prReviewEvalCase{}
	for _, tc := range loadPRReviewCases(t) {
		cases[tc.ID] = tc
	}
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var request struct{ ID, Result string }
		if err := dec.Decode(&request); err == io.EOF {
			return
		} else if err != nil {
			t.Fatal("invalid replay record")
		}
		tc, ok := cases[request.ID]
		if !ok {
			t.Fatal("unexpected case")
		}
		result, err := controller.ParseAndValidatePullRequestReviewEvalResult([]byte(request.Result), tc.Input)
		out := map[string]any{"valid": err == nil, "pass": false}
		if err == nil {
			out["pass"], _ = gradePRReviewResult(tc, result)
			out["verdict"] = result.Verdict
			out["findings"] = len(result.Findings)
		}
		if err := enc.Encode(out); err != nil {
			t.Fatal("cannot grade replay")
		}
	}
}

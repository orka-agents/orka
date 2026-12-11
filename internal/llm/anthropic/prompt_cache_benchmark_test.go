/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package anthropic

import (
	"bytes"
	"testing"

	"github.com/orka-agents/orka/internal/llm"
)

func BenchmarkBuildRequestParamsWireStability(b *testing.B) {
	tools := cacheTestTools()
	req := cacheTestRequest(tools)
	permuted := cacheTestRequest([]llm.Tool{tools[2], tools[0], tools[1]})
	first := marshalParams(b, buildRequestParams(req))

	var differing, prefixPct float64
	b.ReportAllocs()
	for b.Loop() {
		if !bytes.Equal(marshalParams(b, buildRequestParams(req)), first) {
			differing++
		}
		other := marshalParams(b, buildRequestParams(permuted))
		shared := 0
		for shared < min(len(first), len(other)) && first[shared] == other[shared] {
			shared++
		}
		prefixPct += float64(shared) * 100 / float64(len(first))
	}
	b.ReportMetric(differing*100/float64(b.N), "differing_pct")
	b.ReportMetric(prefixPct/float64(b.N), "permuted_prefix_pct")
}

package supervisor

import (
	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/providerproxy"
)

func (s *providerProxySession) recordInferenceUsage(promptID string, seq uint64, usage providerproxy.ResponsesUsage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turnPromptID != promptID || seq == 0 || seq > s.issuedInference || len(s.inferenceUsage) >= int(min(s.inferenceRequests, harnessv2.MaxAgentMaxTurns)) {
		return
	}
	if s.inferenceUsage == nil {
		s.inferenceUsage = make(map[uint64]providerproxy.ResponsesUsage)
	}
	if _, seen := s.inferenceUsage[seq]; !seen {
		s.inferenceUsage[seq] = usage
	}
}

func (s *providerProxySession) promptUsage(promptID string, agent *acp.PromptUsage) *acp.PromptUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turnPromptID != promptID || s.proxy == nil || s.proxy.providerKind != providerKindCodex {
		return agent
	}
	if len(s.inferenceUsage) == 0 {
		if agent == nil || s.inferenceRequests <= 1 {
			return agent
		}
		partial := *agent
		partial.Incomplete = true
		return &partial
	}
	var input, output, cached int64
	usage := &acp.PromptUsage{
		InputTokens: &input, OutputTokens: &output, CachedReadTokens: &cached,
		ProviderReported: true, Incomplete: len(s.inferenceUsage) != int(s.inferenceRequests) || s.inflightInference != 0,
	}
	for _, call := range s.inferenceUsage {
		input += call.InputTokens
		output += call.OutputTokens
		usage.Incomplete = usage.Incomplete || call.Incomplete
		if call.CachedInputTokens == nil {
			usage.CachedReadTokens = nil
		} else {
			cached += *call.CachedInputTokens
		}
	}
	return usage
}

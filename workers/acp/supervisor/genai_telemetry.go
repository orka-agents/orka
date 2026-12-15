package supervisor

import (
	"context"
	"regexp"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/tracing/genai"
)

const (
	maxPromptGenAITools = harnessv2.MaxRuntimeSessionTombstoneOperations

	maxGenAIMetricToolNames = 64

	genAIErrorTypeTool       = "tool_error"
	genAIErrorTypeIncomplete = "incomplete"
	genAIErrorTypeCancelled  = "cancelled"
	genAIErrorTypeAbandoned  = "abandoned"
	genAIToolNameFallback    = "other"

	acpToolKindRead    = "read"
	acpToolKindExecute = "execute"
)

var genAIToolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,128}$`)

var acpToolKinds = map[string]bool{
	acpToolKindRead: true, "edit": true, "delete": true, "move": true, "search": true,
	acpToolKindExecute: true, "think": true, "fetch": true, "switch_mode": true, genAIToolNameFallback: true,
}

type supervisorGenAI struct {
	tracer              trace.Tracer
	operationDuration   metric.Float64Histogram
	tokenUsage          metric.Int64Histogram
	toolDuration        metric.Float64Histogram
	invokeAgentDuration metric.Float64Histogram
	agentName           string
	providerName        string
	requestModel        string

	metricToolNamesMu sync.Mutex
	metricToolNames   map[string]struct{}
}

func newSupervisorGenAI(tracer trace.Tracer, meter metric.Meter, providerKind, model string) *supervisorGenAI {
	if tracer == nil && meter == nil {
		return nil
	}
	provider, requestModel := genai.AgentRuntimeProvider(providerKind, model)
	g := &supervisorGenAI{tracer: tracer, agentName: providerKind, providerName: provider, requestModel: requestModel}
	if meter != nil {
		g.operationDuration, _ = meter.Float64Histogram(genai.MetricClientOperationDuration,
			metric.WithUnit(genai.UnitSeconds), metric.WithExplicitBucketBoundaries(genai.OperationDurationBuckets...))
		g.tokenUsage, _ = meter.Int64Histogram(genai.MetricClientTokenUsage,
			metric.WithUnit(genai.UnitTokens), metric.WithExplicitBucketBoundaries(genai.TokenUsageBuckets...))
		g.toolDuration, _ = meter.Float64Histogram(genai.MetricExecuteToolDuration,
			metric.WithUnit(genai.UnitSeconds), metric.WithExplicitBucketBoundaries(genai.ToolDurationBuckets...))
		g.invokeAgentDuration, _ = meter.Float64Histogram(genai.MetricInvokeAgentDuration,
			metric.WithUnit(genai.UnitSeconds), metric.WithExplicitBucketBoundaries(genai.InvokeAgentDurationBuckets...))
	}
	return g
}

func (g *supervisorGenAI) modelAttributes() []attribute.KeyValue {
	var attributes []attribute.KeyValue
	if g.providerName != "" {
		attributes = append(attributes, attribute.String(genai.AttrProviderName, g.providerName))
	}
	if g.requestModel != "" {
		attributes = append(attributes, attribute.String(genai.AttrRequestModel, g.requestModel))
	}
	return attributes
}

type promptGenAI struct {
	g       *supervisorGenAI
	start   time.Time
	session string

	mu     sync.Mutex
	span   trace.Span
	ended  bool
	usage  *acp.PromptUsage
	tools  map[string]*promptGenAITool
	parent context.Context
}

type promptGenAITool struct {
	name     string
	kind     string
	start    time.Time
	recorded bool
}

func (s *Server) startInvokeAgent(ctx context.Context, state *sessionState, request harnessv2.StartPromptRequest, now time.Time) *promptGenAI {
	g := s.genai
	if g == nil {
		return nil
	}
	p := &promptGenAI{g: g, start: now, session: string(state.id), parent: context.Background()}
	if g.tracer != nil {
		attributes := append([]attribute.KeyValue{
			attribute.String(genai.AttrOperationName, genai.OperationInvokeAgent),
			attribute.String(genai.AttrAgentName, g.agentName),
			attribute.String(genai.AttrConversationID, p.session),
			attribute.String("orka.task.uid", string(request.Metadata.TaskUID)),
			attribute.Int64("orka.acp.task.attempt", int64(request.Metadata.TaskAttempt)),
			attribute.String("orka.acp.prompt.id", string(request.Metadata.PromptID)),
		}, g.modelAttributes()...)
		var span trace.Span
		p.parent, span = g.tracer.Start(trace.ContextWithSpanContext(context.Background(), trace.SpanContextFromContext(ctx)),
			genai.OperationInvokeAgent+" "+g.agentName,
			trace.WithSpanKind(trace.SpanKindClient), trace.WithTimestamp(now), trace.WithAttributes(attributes...))
		p.span = span
	}
	return p
}

func (p *promptGenAI) setUsage(usage *acp.PromptUsage) {
	if p == nil || usage == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.usage = usage
}

func (p *promptGenAI) observeTool(update *harnessv2.ToolCallUpdate, name string, at time.Time) {
	if p == nil || update == nil || update.ToolCallID == "" {
		return
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}
	tool := p.tools[update.ToolCallID]
	if tool != nil && tool.recorded {
		return
	}
	if tool == nil {
		if len(p.tools) >= maxPromptGenAITools {
			return
		}
		if p.tools == nil {
			p.tools = make(map[string]*promptGenAITool)
		}
		tool = &promptGenAITool{start: at}
		p.tools[update.ToolCallID] = tool
	}
	if name != "" {
		tool.name = name
	}
	if update.Kind != "" {
		tool.kind = update.Kind
	}
	switch update.Status {
	case harnessv2.ToolCallStatusCompleted:
		p.recordToolLocked(update.ToolCallID, tool, at, "")
	case harnessv2.ToolCallStatusFailed:
		p.recordToolLocked(update.ToolCallID, tool, at, genAIErrorTypeTool)
	case harnessv2.ToolCallStatusPending, harnessv2.ToolCallStatusInProgress:
	}
}

func (p *promptGenAI) recordToolLocked(id string, tool *promptGenAITool, end time.Time, errorType string) {
	tool.recorded = true
	name := genAIToolName(tool.name, tool.kind)
	toolType := genai.ToolTypeFunction
	if end.Before(tool.start) {
		end = tool.start
	}
	if p.g.tracer != nil {
		attributes := []attribute.KeyValue{
			attribute.String(genai.AttrOperationName, genai.OperationExecuteTool),
			attribute.String(genai.AttrToolName, name),
			attribute.String(genai.AttrToolType, toolType),
			attribute.String(genai.AttrToolCallID, boundedGenAIIdentifier(id)),
			attribute.String(genai.AttrConversationID, p.session),
			attribute.String("orka.tool.name", name),
		}
		if acpToolKinds[tool.kind] {
			attributes = append(attributes, attribute.String("orka.acp.tool.kind", tool.kind))
		}
		if errorType != "" {
			attributes = append(attributes, attribute.String(genai.AttrErrorType, errorType))
		}
		_, span := p.g.tracer.Start(p.parent, genai.OperationExecuteTool+" "+name,
			trace.WithSpanKind(trace.SpanKindInternal), trace.WithTimestamp(tool.start), trace.WithAttributes(attributes...))
		if errorType != "" {
			span.SetStatus(codes.Error, errorType)
		}
		span.End(trace.WithTimestamp(end))
	}
	if p.g.toolDuration != nil {
		attributes := []attribute.KeyValue{
			attribute.String(genai.AttrOperationName, genai.OperationExecuteTool),
			attribute.String(genai.AttrToolName, p.g.metricToolName(name, tool.kind)),
			attribute.String(genai.AttrToolType, toolType),
		}
		if errorType != "" {
			attributes = append(attributes, attribute.String(genai.AttrErrorType, errorType))
		}
		p.g.toolDuration.Record(context.Background(), end.Sub(tool.start).Seconds(), metric.WithAttributes(attributes...))
	}
}

func genAIToolName(name, kind string) string {
	if genAIToolNamePattern.MatchString(name) {
		return name
	}
	if acpToolKinds[kind] {
		return kind
	}
	return genAIToolNameFallback
}

func (g *supervisorGenAI) metricToolName(name, kind string) string {
	if acpToolKinds[name] {
		return name
	}
	g.metricToolNamesMu.Lock()
	defer g.metricToolNamesMu.Unlock()
	if _, ok := g.metricToolNames[name]; ok {
		return name
	}
	if len(g.metricToolNames) < maxGenAIMetricToolNames {
		if g.metricToolNames == nil {
			g.metricToolNames = make(map[string]struct{})
		}
		g.metricToolNames[name] = struct{}{}
		return name
	}
	if acpToolKinds[kind] {
		return kind
	}
	return genAIToolNameFallback
}

func boundedGenAIIdentifier(id string) string {
	if genAIToolNamePattern.MatchString(id) {
		return id
	}
	return ""
}

func (p *promptGenAI) finish(result acp.PromptResult, settledAt time.Time) {
	if p == nil {
		return
	}
	errorType := ""
	finishReason := string(result.StopReason)
	switch result.Outcome {
	case acp.PromptOutcomeCompleted:
	case acp.PromptOutcomeCancelled:
		finishReason = string(acp.StopReasonCancelled)
	case acp.PromptOutcomeFailed:
		errorType = string(acp.PromptOutcomeFailed)
		if result.StopReason != "" && result.StopReason != acp.StopReasonEndTurn && result.StopReason.Validate() == nil {
			errorType = string(result.StopReason)
		}
	case acp.PromptOutcomeOutcomeUnknown:
		errorType = string(acp.PromptOutcomeOutcomeUnknown)
	default:
		errorType = genai.ErrorTypeOther
	}
	if result.StopReason.Validate() != nil {
		finishReason = ""
	}
	p.end(settledAt, errorType, finishReason, result.Outcome == acp.PromptOutcomeCancelled)
}

func (p *promptGenAI) finishSettlement(settlement harnessv2.PromptSettlement) {
	result := acp.PromptResult{StopReason: acp.StopReason(settlement.StopReason)}
	switch settlement.TerminalEvent {
	case harnessv2.EventCompleted:
		result.Outcome = acp.PromptOutcomeCompleted
	case harnessv2.EventCancelled:
		result.Outcome = acp.PromptOutcomeCancelled
	case harnessv2.EventOutcomeUnknown:
		result.Outcome = acp.PromptOutcomeOutcomeUnknown
	case harnessv2.EventAccepted, harnessv2.EventUpdate, harnessv2.EventPermissionRequested,
		harnessv2.EventFailed:
		fallthrough
	default:
		result.Outcome = acp.PromptOutcomeFailed
	}
	p.finish(result, settlement.SettledAt)
}

func (p *promptGenAI) abandon() {
	if p == nil {
		return
	}
	p.end(time.Now().UTC(), genAIErrorTypeAbandoned, "", false)
}

func (p *promptGenAI) end(at time.Time, errorType, finishReason string, cancelled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}
	if at.IsZero() || at.Before(p.start) {
		at = time.Now().UTC()
	}
	open := genAIErrorTypeIncomplete
	if cancelled {
		open = genAIErrorTypeCancelled
	}
	for id, tool := range p.tools {
		if !tool.recorded {
			p.recordToolLocked(id, tool, at, open)
		}
	}
	p.tools = nil
	p.ended = true
	modelAttributes := p.g.modelAttributes()
	if p.span != nil {
		var attributes []attribute.KeyValue
		if finishReason != "" {
			attributes = append(attributes, attribute.StringSlice(genai.AttrResponseFinishReasons, []string{finishReason}))
		}
		if usage := p.usage; usage != nil {
			for _, count := range []struct {
				key   string
				value *int64
			}{
				{genai.AttrUsageInputTokens, usage.InputTokens},
				{genai.AttrUsageOutputTokens, usage.OutputTokens},
				{genai.AttrUsageCacheReadInputTokens, usage.CachedReadTokens},
				{genai.AttrUsageCacheCreateInputTokens, usage.CachedWriteTokens},
			} {
				if count.value != nil {
					attributes = append(attributes, attribute.Int64(count.key, *count.value))
				}
			}
		}
		if errorType != "" {
			attributes = append(attributes, attribute.String(genai.AttrErrorType, errorType))
			p.span.SetStatus(codes.Error, errorType)
		}
		p.span.SetAttributes(attributes...)
		p.span.End(trace.WithTimestamp(at))
	}
	base := append([]attribute.KeyValue{
		attribute.String(genai.AttrOperationName, genai.OperationInvokeAgent),
		attribute.String(genai.AttrAgentName, p.g.agentName),
	}, modelAttributes...)
	if p.g.invokeAgentDuration != nil {
		attributes := base
		if errorType != "" {
			attributes = append(append([]attribute.KeyValue(nil), base...), attribute.String(genai.AttrErrorType, errorType))
		}
		p.g.invokeAgentDuration.Record(context.Background(), at.Sub(p.start).Seconds(), metric.WithAttributes(attributes...))
	}
	if p.g.tokenUsage != nil && p.usage != nil {
		for _, count := range []struct {
			tokenType string
			value     *int64
		}{
			{genai.TokenTypeInput, p.usage.InputTokens},
			{genai.TokenTypeOutput, p.usage.OutputTokens},
		} {
			if count.value == nil {
				continue
			}
			attributes := append(append([]attribute.KeyValue(nil), base...), attribute.String(genai.AttrTokenType, count.tokenType))
			p.g.tokenUsage.Record(context.Background(), *count.value, metric.WithAttributes(attributes...))
		}
	}
}

type promptGenAIChat struct {
	prompt *promptGenAI
	start  time.Time
	status int
}

func (p *promptGenAI) startChat(now time.Time) *promptGenAIChat {
	if p == nil {
		return nil
	}
	return &promptGenAIChat{prompt: p, start: now}
}

func (c *promptGenAIChat) end(at time.Time, status int, cancelled bool) {
	if c == nil {
		return
	}
	p := c.prompt
	errorType := ""
	switch {
	case status >= 400:
		errorType = strconv.Itoa(status)
	case status > 0:
	case cancelled:
		errorType = genAIErrorTypeCancelled
	default:
		errorType = genai.ErrorTypeOther
	}
	if at.Before(c.start) {
		at = c.start
	}
	attributes := append([]attribute.KeyValue{attribute.String(genai.AttrOperationName, genai.OperationChat)}, p.g.modelAttributes()...)
	if p.g.tracer != nil {
		spanAttributes := append(append([]attribute.KeyValue(nil), attributes...), attribute.String(genai.AttrConversationID, p.session))
		if errorType != "" {
			spanAttributes = append(spanAttributes, attribute.String(genai.AttrErrorType, errorType))
		}
		_, span := p.g.tracer.Start(p.parent, genai.OperationChat+" "+p.g.requestModel,
			trace.WithSpanKind(trace.SpanKindClient), trace.WithTimestamp(c.start), trace.WithAttributes(spanAttributes...))
		if errorType != "" {
			span.SetStatus(codes.Error, errorType)
		}
		span.End(trace.WithTimestamp(at))
	}
	if p.g.operationDuration != nil {
		if errorType != "" {
			attributes = append(attributes, attribute.String(genai.AttrErrorType, errorType))
		}
		p.g.operationDuration.Record(context.Background(), at.Sub(c.start).Seconds(), metric.WithAttributes(attributes...))
	}
}

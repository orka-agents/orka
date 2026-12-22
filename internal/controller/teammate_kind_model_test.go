package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateModelURLEnv  = "ORKA_TEAMMATE_LOCAL_TEST_URL"
	teammateModelNameEnv = "ORKA_TEAMMATE_LOCAL_TEST_MODEL"

	teammateModelCharter        = "Report synthetic failures."
	teammateModelFirstQuestion  = "Choose one word from this list and reply with only that word: amber, cobalt, maple, silver."
	teammateModelSecondQuestion = "Reply with only the word you chose in your previous reply."

	teammateModelReplyBytes    = 32
	teammateModelResponseBytes = 256 << 10
	teammateModelMaxTokens     = 1024
	teammateModelCallTimeout   = 3 * time.Minute
)

var (
	teammateModelWords       = []string{"amber", "cobalt", "maple", "silver"}
	teammateModelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}(/[A-Za-z0-9][A-Za-z0-9._:-]{0,63})?$`)
	teammateModelBoundary    = regexp.MustCompile(`\n\[/orka-record ([0-9a-f]{24})\]\n$`)

	errTeammateModelTarget = errors.New("the local model address is not a loopback address")
)

type teammateModel struct {
	client   *http.Client
	endpoint string
	name     string
}

type teammateModelMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type teammateModelRequest struct {
	Model       string                 `json:"model"`
	Messages    []teammateModelMessage `json:"messages"`
	MaxTokens   int                    `json:"max_tokens"`
	Temperature float64                `json:"temperature"`
	Stream      bool                   `json:"stream"`
}

type teammateModelResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string            `json:"role"`
			Content   string            `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
}

func connectTeammateModel(t *testing.T) *teammateModel {
	t.Helper()
	address, name := os.Getenv(teammateModelURLEnv), os.Getenv(teammateModelNameEnv)
	if address == "" && name == "" {
		t.Skipf("set %s and %s to run a Teammate conversation against a local model", teammateModelURLEnv, teammateModelNameEnv)
	}
	if !teammateModelNamePattern.MatchString(name) {
		t.Fatalf("%s must be a model identifier and not a path", teammateModelNameEnv)
	}
	base, err := url.Parse(address)
	if err != nil || base.Scheme != "http" || base.Opaque != "" || base.User != nil || base.Port() == "" ||
		base.RawPath != "" || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		t.Fatalf("%s must be an HTTP address with a port and without credentials, a query or a fragment", teammateModelURLEnv)
	}
	if host := base.Hostname(); host != "localhost" && !net.ParseIP(host).IsLoopback() {
		t.Fatalf("%s must use a loopback address", teammateModelURLEnv)
	}
	if path := strings.TrimSuffix(base.Path, "/"); path != "" && path != "/v1" {
		t.Fatalf("%s must end at the server root or /v1", teammateModelURLEnv)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: requireTeammateModelLoopback}
	return &teammateModel{
		client: &http.Client{
			Timeout: teammateModelCallTimeout,
			Transport: &http.Transport{
				DialContext: dialer.DialContext, DisableKeepAlives: true, DisableCompression: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		endpoint: "http://" + base.Host + "/v1/chat/completions",
		name:     name,
	}
}

func requireTeammateModelLoopback(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errTeammateModelTarget
	}
	return nil
}

func (m *teammateModel) complete(ctx context.Context, prompt string) (string, error) {
	encoded, err := json.Marshal(teammateModelRequest{
		Model: m.name, Messages: []teammateModelMessage{{Role: "user", Content: prompt}}, MaxTokens: teammateModelMaxTokens,
	})
	if err != nil {
		return "", errors.New("the local model request could not be encoded")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint, bytes.NewReader(encoded))
	if err != nil {
		return "", errors.New("the local model request could not be created")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "orka-teammate-test")
	response, err := m.client.Do(request)
	if errors.Is(err, errTeammateModelTarget) {
		return "", errTeammateModelTarget
	}
	if err != nil {
		return "", errors.New("the local model request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the local model returned status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, teammateModelResponseBytes+1))
	if err != nil || len(body) > teammateModelResponseBytes {
		return "", errors.New("the local model response was incomplete or oversized")
	}
	var completion teammateModelResponse
	if json.Unmarshal(body, &completion) != nil || len(completion.Choices) != 1 {
		return "", errors.New("the local model did not return exactly one completion")
	}
	choice := completion.Choices[0]
	if choice.FinishReason != "stop" || choice.Message.Role != "assistant" || len(choice.Message.ToolCalls) != 0 {
		return "", errors.New("the local model did not finish with a plain assistant message")
	}
	return choice.Message.Content, nil
}

func teammateModelWord(reply string) (string, bool) {
	word := strings.ToLower(strings.Trim(reply, " \t\r\n.\"'*`"))
	return word, len(reply) <= teammateModelReplyBytes && slices.Contains(teammateModelWords, word)
}

type teammateModelConversation struct {
	*teammateLiveFixture
	model      *teammateModel
	agent      *corev1alpha1.Agent
	dispatcher *ACPDispatcher
	transcript []string
}

func newTeammateModelConversation(t *testing.T) *teammateModelConversation {
	t.Helper()
	model := connectTeammateModel(t)
	c := &teammateModelConversation{teammateLiveFixture: newTeammateLiveFixture(t), model: model, agent: &corev1alpha1.Agent{}}
	reader := client.ObjectKey{Namespace: c.key.Namespace, Name: teammateLiveReader}
	account := &corev1.ServiceAccount{}
	require.NoError(t, c.kube.Get(t.Context(), reader, c.agent))
	require.NoError(t, c.kube.Get(t.Context(), reader, account))
	c.dispatcher = &ACPDispatcher{Client: c.kube, APIReader: c.kube, TeammateTurns: &ACPTeammateTurns{
		Store: c.inbox,
		Scope: func(_ context.Context, ref ACPTeammateTurnRef) (ACPTeammateTurnScope, error) {
			teammate := c.teammate()
			if ref.Namespace != teammate.Namespace || ref.TeammateName != teammate.Name || ref.TeammateUID != teammate.UID {
				return ACPTeammateTurnScope{}, ErrACPTeammateTurnRefused
			}
			return ACPTeammateTurnScope{
				TeammateScope: c.scope(), AgentUID: string(c.agent.UID), ServiceAccountUID: string(account.UID),
			}, nil
		},
		Ready: func(_ context.Context, readiness ACPTeammateReadiness) error {
			if readiness.AgentUID != string(c.agent.UID) || readiness.ServiceAccountUID != string(account.UID) ||
				len(readiness.MCPConfiguration.ToolPolicy.AllowedToolNames) != 0 {
				return ErrACPTeammateTurnRefused
			}
			return nil
		},
		Charter: func(ctx context.Context, _ ACPTeammateTurnRef) (ACPTeammateCharter, error) {
			source := &corev1.ConfigMap{}
			if err := c.kube.Get(ctx, client.ObjectKey{Namespace: c.key.Namespace, Name: teammateLiveCharter}, source); err != nil {
				return ACPTeammateCharter{}, err
			}
			return ACPTeammateCharter{Text: source.Data[teammateLiveCharterKey], Digest: c.teammate().Spec.Charter.Digest}, nil
		},
	}}
	return c
}

func (c *teammateModelConversation) messages() []storagev1.TeammateMessage {
	c.t.Helper()
	messages := c.list("")
	if len(messages) != len(c.transcript) {
		c.t.Fatalf("the inbox holds %d messages instead of %d", len(messages), len(c.transcript))
	}
	for i, message := range messages {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
			require.Equal(c.t, messages[i-1].EntryID, message.EntryID)
		}
		require.Equal(c.t, role, message.Role)
		require.NoError(c.t, uuid.Validate(message.EntryID))
		if message.Text != c.transcript[i] {
			c.t.Fatalf("message %d does not hold the expected synthetic text", i)
		}
	}
	return messages
}

func (c *teammateModelConversation) verifiedPrompt(turn *acpTeammateTurn, messages []storagev1.TeammateMessage) string {
	c.t.Helper()
	boundary := teammateModelBoundary.FindStringSubmatch(turn.userPrompt)
	if boundary == nil {
		c.t.Fatal("the turn input has no record boundary")
	}
	records := make([]string, len(messages))
	for i, message := range messages {
		source := "owner_input"
		if message.Role == "assistant" {
			source = "agent_reply"
		}
		records[i] = fmt.Sprintf("[orka-record %s source=%s entry=%q time=%s bytes=%d]\n%s\n[/orka-record %s]\n",
			boundary[1], source, message.EntryID, message.CreatedAt.UTC().Format(time.RFC3339), len(message.Text), message.Text, boundary[1])
	}
	current := len(records) - 1
	bootstrap := "## Teammate charter\n\n" + teammateModelCharter
	if current > 0 {
		bootstrap += "\n\n" + acpTeammateHistoryNotice + strings.Join(records[:current], "")
	}
	userPrompt := acpTeammatePromptNotice + records[current]
	if turn.bootstrap != bootstrap || turn.userPrompt != userPrompt {
		c.t.Fatal("the turn holds something other than the expected synthetic conversation")
	}
	return bootstrap + "\n\n" + userPrompt
}

func (c *teammateModelConversation) requirePrivate(value any, private ...string) {
	c.t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		c.t.Fatal("a public record could not be encoded")
	}
	for _, text := range private {
		if strings.Contains(string(encoded), text) {
			c.t.Fatalf("a public %T holds private conversation text", value)
		}
	}
}

func (c *teammateModelConversation) requireClusterPrivate() {
	c.t.Helper()
	private := make([]string, 0, len(c.transcript))
	for _, text := range c.transcript {
		private = append(private, strings.Trim(text, " \t\r\n.\"'*`"))
	}
	for _, list := range []client.ObjectList{
		&corev1alpha1.TeammateList{}, &corev1alpha1.TaskList{}, &corev1alpha1.AgentList{},
		&corev1.ConfigMapList{}, &corev1.EventList{},
	} {
		require.NoError(c.t, c.kube.List(c.t.Context(), list, client.InNamespace(c.key.Namespace)))
		c.requirePrivate(list, private...)
	}
}

func (c *teammateModelConversation) prepare(ctx context.Context, bound storagev1.TeammateTurn) *acpTeammateTurn {
	c.t.Helper()
	fence, err := c.reconciler.Epochs.CurrentFence(ctx)
	require.NoError(c.t, err)
	turn := c.dispatcher.newACPTeammateTurn(c.task(bound), &verifiedAgentExecution{
		binding: &corev1alpha1.AgentExecutionBinding{Agent: &corev1alpha1.AgentExecutionAgentRef{
			Namespace: c.agent.Namespace, Name: c.agent.Name, UID: c.agent.UID, Generation: c.agent.Generation,
		}},
		configuration: harnessv2.AgentSessionConfiguration{SystemPrompt: agentcontext.Compose("", nil)},
		mcpConfiguration: harnessv2.MCPPolicyConfiguration{
			ToolPolicy: harnessv2.MCPToolPolicy{AllowedToolNames: []string{}},
		},
	}, "synthetic-attempt-"+bound.EntryID, fence)
	require.NotNil(c.t, turn)
	require.NoError(c.t, turn.prepare(ctx, ctx, nil, harnessv2.RuntimeProfile{}, func(bootstrap, userPrompt string) (bool, error) {
		return acpTeammateRequestFits(harnessv2.StartPromptRequest{
			Input: harnessv2.PromptInput{Content: acpPromptInputContentWithToolboxes(bootstrap, "", userPrompt)},
		}, harnessv2.DefaultProtocolLimits())
	}))
	return turn
}

func (c *teammateModelConversation) ask(key, question string) (storagev1.TeammateReceipt, string) {
	c.t.Helper()
	receipt := c.send(key, question)
	c.transcript = append(c.transcript, question)
	c.run()
	bound := c.boundTurn(receipt)

	ctx, cancel := context.WithTimeout(c.t.Context(), teammateModelCallTimeout+time.Minute)
	defer cancel()
	turn := c.prepare(ctx, bound)
	messages := c.messages()
	require.Equal(c.t, receipt.EntryID, messages[len(messages)-1].EntryID)
	prompt := c.verifiedPrompt(turn, messages)
	c.setTaskPhase(bound, corev1alpha1.TaskPhaseRunning)
	require.NoError(c.t, turn.recheck(ctx, nil, harnessv2.RuntimeProfile{}))

	answer, err := c.model.complete(ctx, prompt)
	if err != nil {
		c.t.Fatal(err)
	}
	answer = strings.TrimSpace(answer)
	word, expected := teammateModelWord(answer)
	if !expected {
		c.t.Fatal("the local model replied with something other than one listed word")
	}
	terminal, publish := turn.observe(harnessv2.Event{Type: harnessv2.EventCompleted, Completed: &harnessv2.CompletedEvent{
		StopReason: harnessv2.ACPStopReasonEndTurn,
		Result:     harnessv2.PromptResult{Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: answer}}},
	}})
	require.True(c.t, publish)
	c.requirePrivate(terminal, question, word, answer)
	settled := turn.settleReply(ctx, &terminal)
	require.Equal(c.t, turn.stageReference(), acpTeammateEventText(c.t, settled))
	c.requirePrivate(settled, question, word, answer)
	require.Equal(c.t, teammateTurnStaged, c.inspectTurn(receipt.EntryID).State)
	c.messages()

	c.setTaskPhase(bound, corev1alpha1.TaskPhaseSucceeded)
	c.settled = true
	c.run()
	c.settled = false
	finished := c.inspectTurn(receipt.EntryID)
	require.Equal(c.t, teammateTurnCompleted, finished.State)
	require.Equal(c.t, teammateOutcomeSucceeded, finished.Outcome)
	c.transcript = append(c.transcript, answer)
	c.messages()
	c.requireClusterPrivate()
	return receipt, word
}

func TestTeammateKindLocalModelConversation(t *testing.T) {
	t.Parallel()
	c := newTeammateModelConversation(t)
	first, chosen := c.ask("first", teammateModelFirstQuestion)
	second, recalled := c.ask("second", teammateModelSecondQuestion)
	require.NotEqual(t, first.EntryID, second.EntryID)
	if recalled != chosen {
		t.Fatal("the second reply does not repeat the first reply")
	}

	require.Equal(t, storagev1.TeammateReceipt{EntryID: first.EntryID, State: teammateOutcomeSucceeded},
		c.send("first", teammateModelFirstQuestion))
	require.Equal(t, storagev1.TeammateReceipt{EntryID: second.EntryID, State: teammateOutcomeSucceeded},
		c.send("second", teammateModelSecondQuestion))
	c.run()
	c.messages()
	require.Len(t, c.tasks(), 2)
	require.Zero(t, c.teammate().Status.Queued)
	require.Empty(t, c.teammate().Status.ActiveEntryID)
	c.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	c.requireClusterPrivate()
	c.requireNoPods()
}

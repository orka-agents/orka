package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const acpTeammateLocalRunTimeout = 2*teammateModelCallTimeout + 2*time.Minute

type acpTeammateLocalRuntime struct {
	t         *testing.T
	model     *teammateModel
	transport *http.Transport
	respond   func(context.Context, []harnessv2.ContentBlock) (string, error)
	upstream  *url.URL
	expected  atomic.Pointer[[]storagev1.TeammateMessage]
	answer    atomic.Pointer[string]
}

func (l *acpTeammateLocalRuntime) interpose(r *acpTeammateSQLiteRun) {
	l.t.Helper()
	pool := r.runtimePool()
	require.NotNil(l.t, pool.Status.ActiveInstance)
	l.upstream = &url.URL{Scheme: urlSchemeHTTP, Host: pool.Status.ActiveInstance.PodAddress}
	forward := httputil.NewSingleHostReverseProxy(l.upstream)
	forward.Transport = l.transport
	mux := http.NewServeMux()
	mux.Handle("/", forward)
	mux.HandleFunc("PUT "+harnessv2.PromptPathTemplate, l.servePrompt)
	mux.HandleFunc("PUT "+harnessv2.PromptLeasePathTemplate, l.serveLease)
	server := httptest.NewServer(mux)
	l.t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	require.NoError(l.t, err)
	pool.Status.ActiveInstance.PodAddress = address.Host
	require.NoError(l.t, r.kube.Status().Update(r.ctx, pool))
}

func (l *acpTeammateLocalRuntime) serveLease(w http.ResponseWriter, request *http.Request) {
	var renewal harnessv2.RenewPromptLeaseRequest
	if json.NewDecoder(request.Body).Decode(&renewal) != nil {
		l.t.Error("the runtime received an unreadable lease renewal")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	writeDispatcherJSON(w, harnessv2.PromptLeaseResponse{
		Protocol:       harnessv2.ProtocolVersion,
		Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
		Lease:          renewal.Lease,
	})
}

func (l *acpTeammateLocalRuntime) servePrompt(w http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(request.Body)
	var prompt harnessv2.StartPromptRequest
	if err != nil || json.Unmarshal(body, &prompt) != nil {
		l.t.Error("the runtime received an unreadable prompt request")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	forwarded := request.Clone(request.Context())
	forwarded.RequestURI = ""
	forwarded.URL.Scheme, forwarded.URL.Host, forwarded.Host = l.upstream.Scheme, l.upstream.Host, l.upstream.Host
	forwarded.Body = io.NopCloser(bytes.NewReader(body))
	response, err := l.transport.RoundTrip(forwarded)
	if err != nil {
		l.t.Error("the synthetic runtime could not be reached")
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		l.t.Errorf("the synthetic runtime returned status %d", response.StatusCode)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", harnessv2.NDJSONMediaType)
	if err := l.relay(request.Context(), w, response.Body, prompt); err != nil {
		l.t.Errorf("relay the synthetic event stream: %v", err)
	}
}

func (l *acpTeammateLocalRuntime) relay(
	ctx context.Context, w http.ResponseWriter, source io.Reader, prompt harnessv2.StartPromptRequest,
) error {
	limits, expectation := harnessv2.DefaultEventStreamLimits(), harnessv2.EventExpectationFromMetadata(prompt.Metadata)
	decoder, err := harnessv2.NewEventDecoder(source, limits, expectation)
	if err != nil {
		return err
	}
	encoder, err := harnessv2.NewEventEncoder(w, limits, expectation)
	if err != nil {
		return err
	}
	answer := ""
	for {
		event, err := decoder.Decode()
		if errors.Is(err, io.EOF) {
			return encoder.Close()
		}
		if err != nil {
			return err
		}
		event, publish := rewriteACPTeammateLocalEvent(event, answer)
		if !publish {
			continue
		}
		if err := encoder.Encode(event); err != nil {
			return err
		}
		if event.Type != harnessv2.EventAccepted {
			continue
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return err
		}
		answer, err = l.respond(ctx, prompt.Input.Content)
		if err != nil {
			l.t.Error(err)
		}
	}
}

func rewriteACPTeammateLocalEvent(event harnessv2.Event, answer string) (harnessv2.Event, bool) {
	if event.Type == harnessv2.EventUpdate {
		if answer == "" {
			return event, false
		}
		if message := event.Update.AssistantMessage; message != nil {
			if message.Text != acpTeammateTestReply {
				return event, false
			}
			message.Text = answer
		}
	}
	if event.Type == harnessv2.EventCompleted {
		if answer == "" {
			return acpTeammateFailedEvent(event, nil), true
		}
		event.Completed.Result.Content = []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: answer}}
	}
	return event, true
}

func (l *acpTeammateLocalRuntime) complete(ctx context.Context, content []harnessv2.ContentBlock) (string, error) {
	messages := l.expected.Swap(nil)
	if messages == nil || len(content) == 0 {
		return "", errors.New("the runtime received an unexpected prompt")
	}
	boundary := teammateModelBoundary.FindStringSubmatch(content[len(content)-1].Text)
	if boundary == nil {
		return "", errors.New("the dispatched prompt has no record boundary")
	}
	expected := acpTeammateLocalContent(*messages, boundary[1])
	if !slices.EqualFunc(content, expected, func(block harnessv2.ContentBlock, text string) bool {
		return block.Type == harnessv2.ContentBlockText && block.Text == text
	}) {
		return "", errors.New("the dispatched prompt holds something other than the expected synthetic conversation")
	}
	answer, err := l.model.complete(ctx, strings.Join(expected, "\n\n"))
	if err != nil {
		return "", err
	}
	answer = strings.TrimSpace(answer)
	if _, listed := teammateModelWord(answer); !listed {
		return "", errors.New("the local model replied with something other than one listed word")
	}
	l.answer.Store(&answer)
	return answer, nil
}

func acpTeammateLocalContent(messages []storagev1.TeammateMessage, boundary string) []string {
	records := make([]string, len(messages))
	for i, message := range messages {
		records[i] = frameACPTeammateMessage(message, boundary)
	}
	current := len(records) - 1
	bootstrap := "## Teammate charter\n\n" + teammateLifecycleCharter
	if current > 0 {
		bootstrap += "\n\n" + acpTeammateHistoryNotice + strings.Join(records[:current], "")
	}
	return []string{bootstrap, acpTeammatePromptNotice + records[current]}
}

type acpTeammateLocalConversation struct {
	*acpTeammateSQLiteRun
	runtime    *acpTeammateLocalRuntime
	transcript []string
}

func newACPTeammateLocalConversation(t *testing.T) *acpTeammateLocalConversation {
	t.Helper()
	model := connectTeammateModel(t)
	transport := harnessv2.NewProxylessTransport()
	t.Cleanup(transport.CloseIdleConnections)
	run := newACPTeammateSQLiteRun(t, func(r *acpTeammateSQLiteRun) {
		ctx, cancel := context.WithTimeout(t.Context(), acpTeammateLocalRunTimeout)
		t.Cleanup(cancel)
		r.ctx = ctx
	})
	run.reconcile()
	require.Equal(t, teammateClaimHeld, run.claim().State)
	runtime := &acpTeammateLocalRuntime{t: t, model: model, transport: transport}
	runtime.respond = runtime.complete
	return &acpTeammateLocalConversation{acpTeammateSQLiteRun: run, runtime: runtime}
}

func (c *acpTeammateLocalConversation) messages() []storagev1.TeammateMessage {
	c.t.Helper()
	page, err := c.inbox.ListTeammateMessages(c.ctx, storagev1.TeammatePageRequest{TeammateScope: c.scope(), Limit: 200})
	require.NoError(c.t, err)
	if page.Next != "" || len(page.Messages) != len(c.transcript) {
		c.t.Fatalf("the inbox holds %d messages instead of %d", len(page.Messages), len(c.transcript))
	}
	for i, message := range page.Messages {
		role := "user"
		if i%2 == 1 {
			role = acpTeammateSQLiteRole
			require.Equal(c.t, page.Messages[i-1].EntryID, message.EntryID)
		}
		require.Equal(c.t, role, message.Role)
		if message.Text != c.transcript[i] {
			c.t.Fatalf("message %d does not hold the expected synthetic text", i)
		}
	}
	return page.Messages
}

func (c *acpTeammateLocalConversation) ask(key, question string) (storagev1.TeammateReceipt, string) {
	c.t.Helper()
	receipt := c.send(key, question)
	c.transcript = append(c.transcript, question)
	_, task := c.bindNext(receipt)
	queued, attemptID := c.queue(task)
	if c.runtime.upstream == nil {
		c.runtime.interpose(c.acpTeammateSQLiteRun)
	}
	messages := c.messages()
	require.Equal(c.t, receipt.EntryID, messages[len(messages)-1].EntryID)
	c.runtime.expected.Store(&messages)

	dispatchQueuedTask(c.ctx, c.t, c.dispatcher, queued)
	if c.t.Failed() {
		c.t.FailNow()
	}
	answer := c.runtime.answer.Swap(nil)
	if answer == nil {
		c.t.Fatal("the dispatcher finished without a local model reply")
	}
	finished := c.turn(receipt.EntryID)
	require.Equal(c.t, attemptID, finished.AttemptID)
	require.Equal(c.t, acpTeammateTurnCompleted, finished.State)
	require.Equal(c.t, acpTeammateOutcomeSucceeded, finished.Outcome)
	require.Equal(c.t, corev1alpha1.TaskPhaseSucceeded, c.task(task.Name).Status.Phase)
	result, err := c.dispatcher.ResultStore.GetResult(c.ctx, task.Namespace, task.Name)
	require.NoError(c.t, err)
	if !strings.HasPrefix(string(result), acpTeammateStageReferencePrefix) {
		c.t.Fatal("the ordinary result is not a stage reference")
	}
	c.transcript = append(c.transcript, *answer)
	c.messages()
	word, _ := teammateModelWord(*answer)
	return receipt, word
}

func TestACPDispatcherLocalModelRecallsTeammateReplyWithSQLite(t *testing.T) {
	t.Parallel()
	c := newACPTeammateLocalConversation(t)
	first, chosen := c.ask("first", teammateModelFirstQuestion)

	c.restart()
	c.moveRuntimeToCurrentEpoch()
	c.messages()
	second, recalled := c.ask("second", teammateModelSecondQuestion)
	require.NotEqual(t, first.EntryID, second.EntryID)
	if recalled != chosen {
		t.Fatal("the second reply does not repeat the first reply")
	}

	c.restart()
	c.messages()
	require.Equal(t, storagev1.TeammateReceipt{EntryID: first.EntryID, State: acpTeammateOutcomeSucceeded},
		c.send("first", teammateModelFirstQuestion))
	require.Equal(t, storagev1.TeammateReceipt{EntryID: second.EntryID, State: acpTeammateOutcomeSucceeded},
		c.send("second", teammateModelSecondQuestion))
	c.reconcile()
	require.Len(t, c.tasks(), 2)
	require.Len(t, c.sentPrompts(), 2)
	require.EqualValues(t, 2, c.sessions.Load())
	require.Zero(t, c.claim().Queued)
	require.Empty(t, c.claim().ActiveEntryID)
	c.requirePrivateTextOnlyInInbox(c.transcript...)
}

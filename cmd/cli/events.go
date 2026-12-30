package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/orka-agents/orka/internal/cli/client"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
)

const (
	cliNameKey = "name"
	queryAfter = "after"
	queryLimit = "limit"

	approvalStatusPending = "pending"
)

func newTaskEventsCmd() *cobra.Command {
	return newExecutionEventsCmd("events <task>", "List task execution events", "/api/v1/tasks", true)
}

func newTaskFollowCmd() *cobra.Command {
	return newExecutionFollowCmd("follow <task>", "Follow task execution events", "/api/v1/tasks")
}

func newTaskTraceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trace <task>",
		Short: "Show a task trace summary",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := newClientFromCmd(cmd)
			path := "/api/v1/tasks/" + url.PathEscape(args[0]) + "/trace"
			result, err := c.DoJSON(context.Background(), http.MethodGet, path, nil, nil)
			if err != nil {
				return err
			}
			format, err := outputFormat(cmd)
			if err != nil {
				return err
			}
			if format != outputTable {
				return printStructured(cmd, result)
			}
			return printTraceSummary(cmd, result)
		},
	}
	addOutputFlag(cmd, outputTable)
	return cmd
}

func newTaskApprovalsCmd() *cobra.Command {
	var (
		wide     bool
		watch    bool
		interval time.Duration
		timeout  string
	)
	cmd := &cobra.Command{
		Use:   "approvals <task> [id]",
		Short: "List task approvals, or wait for one",
		Long: `List the approval requests recorded for a task: the tool each one wants to
run, its arguments, and how long a pending request has left. Pass an ID (or
a unique prefix of it) to print one request with every argument on its own
line. --wide adds the severity, risk summary, and who decided and why.

With --watch the command polls until the task has a pending request, prints
the list, and exits 0. It exits non-zero if the task finishes first
(Succeeded, Failed, Cancelled), because then no request is coming, or when
--timeout elapses. Ctrl-C stops the wait.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if watch && len(args) == 2 {
				return fmt.Errorf("--watch waits for a pending request; it cannot be combined with an approval ID")
			}
			c := newClientFromCmd(cmd)
			path := "/api/v1/tasks/" + url.PathEscape(args[0]) + "/approvals"
			if watch {
				format, err := outputFormat(cmd)
				if err != nil {
					return err
				}
				ctx := cmd.Context()
				if ctx == nil {
					ctx = context.Background()
				}
				if timeout != "" {
					d, err := time.ParseDuration(timeout)
					if err != nil {
						return fmt.Errorf("invalid timeout: %w", err)
					}
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, d)
					defer cancel()
				}
				return watchForApproval(ctx, cmd, c, args[0], path, format, wide, interval)
			}
			result, err := c.DoJSON(context.Background(), http.MethodGet, path, nil, nil)
			if err != nil {
				return err
			}
			if len(args) == 2 {
				approval, err := resolveApproval(result, args[1])
				if err != nil {
					return err
				}
				return printDescribed(cmd, approval, approvalDescribeRows)
			}
			format, err := outputFormat(cmd)
			if err != nil {
				return err
			}
			if format != outputTable {
				return printStructured(cmd, result)
			}
			return printApprovalsTable(cmd, result, wide, time.Now())
		},
	}
	cmd.Flags().BoolVar(&wide, "wide", false, "Show severity, risk summary, and decision details")
	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "Wait until the task has a pending approval request, then print it")
	cmd.Flags().DurationVar(&interval, "interval", 5*time.Second, "Poll interval for --watch")
	cmd.Flags().StringVar(&timeout, "timeout", "", "Maximum time to wait with --watch (e.g. 5m)")
	addOutputFlag(cmd, outputTable)
	return cmd
}

func watchForApproval(ctx context.Context, cmd *cobra.Command, c *client.Client, task, path, format string, wide bool, interval time.Duration) error {
	osc := newTerminalOSC(cmd.ErrOrStderr())
	if format != outputTable {
		osc = &terminalOSC{}
	}
	osc.ReportStatus(oscStatusReport{
		State: oscStateWorking,
		Title: task,
		Msg:   "Waiting for approval request",
	})
	waiting := false
	pendingSummary := ""
	done, err := watchLoop(ctx, cmd.OutOrStdout(), interval, format, func(ctx context.Context) (watchFrame, error) {
		result, err := c.DoJSON(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return watchFrame{}, err
		}
		state, err := approvalsTaskState(ctx, c, task, result)
		if err != nil {
			return watchFrame{}, err
		}
		if taskPhaseIsTerminal(state.phase) {
			return watchFrame{}, fmt.Errorf("task %s finished with phase %s; no approval request can be decided", task, state.phase)
		}
		if state.deleting {
			return watchFrame{}, fmt.Errorf("task %s is being deleted; no approval request can be decided", task)
		}
		if !hasPendingApproval(result) {
			if !waiting {
				waiting = true
				fmt.Fprintln(cmd.ErrOrStderr(), "Waiting for an approval request...") //nolint:errcheck
			}
			return watchFrame{}, nil
		}
		pendingSummary = firstPendingApprovalSummary(result)
		var buf bytes.Buffer
		if format != outputTable {
			if err := printStructuredTo(&buf, format, result); err != nil {
				return watchFrame{}, err
			}
		} else if err := renderApprovalsTable(&buf, result, wide, time.Now()); err != nil {
			return watchFrame{}, err
		}
		return watchFrame{Key: approvalStatusPending, Text: buf.String(), Done: true}, nil
	})
	if err != nil {
		osc.ReportStatus(oscStatusReport{State: oscStateError, Title: task, Msg: err.Error()})
		return err
	}
	if !done && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err := fmt.Errorf("timed out waiting for task %s to request approval", task)
		osc.ReportStatus(oscStatusReport{State: oscStateError, Title: task, Msg: err.Error()})
		return err
	}
	if done {
		msg := pendingSummary
		if msg == "" {
			msg = "Approval request pending"
		}
		osc.ReportStatus(oscStatusReport{State: oscStateDone, Title: task, Msg: msg})
	} else {
		osc.ReportStatus(oscStatusReport{State: oscStateIdle, Title: task})
	}
	return nil
}

func firstPendingApprovalSummary(value any) string {
	m, _ := value.(map[string]any)
	for _, item := range anySliceToMaps(m["approvals"]) {
		if strings.EqualFold(firstString(item, "status"), approvalStatusPending) {
			tool := firstString(item, "targetTool", "action", "toolName", "tool")
			summary := firstString(item, "summary", "riskSummary")
			if tool != "" && summary != "" {
				return "Approval required: " + tool + " - " + summary
			}
			if tool != "" {
				return "Approval required: " + tool
			}
			if summary != "" {
				return "Approval required: " + summary
			}
		}
	}
	return ""
}

type taskApprovalState struct {
	phase    string
	deleting bool
}

func approvalsTaskState(ctx context.Context, c *client.Client, task string, result any) (taskApprovalState, error) {
	m, _ := result.(map[string]any)
	if phase := firstString(m, "taskPhase"); phase != "" {
		deleting, _ := m["taskDeleting"].(bool)
		return taskApprovalState{phase: phase, deleting: deleting}, nil
	}
	detail, err := c.GetTask(ctx, task)
	if err != nil {
		return taskApprovalState{}, err
	}
	return taskApprovalState{
		phase:    client.StringField(*detail, "status", "phase"),
		deleting: client.StringField(*detail, "metadata", "deletionTimestamp") != "",
	}, nil
}

func hasPendingApproval(value any) bool {
	m, _ := value.(map[string]any)
	for _, item := range anySliceToMaps(m["approvals"]) {
		if strings.EqualFold(firstString(item, "status"), approvalStatusPending) {
			return true
		}
	}
	return false
}

func newTaskApprovalDecisionCmd(use, short, decision string) *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   use + " <task> <approvalID>",
		Short: short,
		Long: short + `. The approval ID may be the full ID, the short ID shown by
"orka task approvals", or any prefix of either that matches exactly one
request. The full ID is sent to the server.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := newClientFromCmd(cmd)
			body, _ := json.Marshal(map[string]string{"decision": decision, "reason": reason})
			decide := func(approvalID string) (any, error) {
				path := "/api/v1/tasks/" + url.PathEscape(args[0]) +
					"/approvals/" + url.PathEscape(approvalID) + "/decision"
				return c.DoJSON(context.Background(), http.MethodPost, path, nil, body)
			}
			result, err := decide(args[1])
			if err != nil && strings.Contains(err.Error(), "HTTP 404") {
				approvalID, resolveErr := resolveApprovalID(context.Background(), c, args[0], args[1])
				if resolveErr != nil {
					return resolveErr
				}
				if approvalID != args[1] {
					result, err = decide(approvalID)
				}
			}
			if err != nil {
				return err
			}
			return printDescribed(cmd, result, approvalDescribeRows)
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Decision reason")
	addOutputFlag(cmd, outputTable)
	return cmd
}

func shortApprovalID(id string) string {
	id = strings.TrimSpace(id)
	if colon := strings.LastIndex(id, ":"); colon >= 0 {
		id = id[colon+1:]
	}
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func resolveApproval(list any, arg string) (map[string]any, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return nil, fmt.Errorf("approval ID is required")
	}
	m, _ := list.(map[string]any)
	items := anySliceToMaps(m["approvals"])
	var matches []map[string]any
	for _, item := range items {
		id := firstString(item, "id")
		if id == arg {
			return item, nil
		}
		if strings.HasPrefix(id, arg) || strings.HasPrefix(shortApprovalID(id), arg) {
			matches = append(matches, item)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("no approval matches %q; run \"orka task approvals <task>\" to list them", arg)
	}
	lines := make([]string, 0, len(matches))
	for _, item := range matches {
		lines = append(lines, oneLine(fmt.Sprintf("  %s  %s  %s",
			shortApprovalID(firstString(item, "id")),
			firstString(item, "status"),
			firstString(item, "targetTool", "action"))))
	}
	return nil, fmt.Errorf("%q matches %d approvals; use a longer prefix:\n%s", arg, len(matches), strings.Join(lines, "\n"))
}

func resolveApprovalID(ctx context.Context, c *client.Client, task, arg string) (string, error) {
	path := "/api/v1/tasks/" + url.PathEscape(task) + "/approvals"
	result, err := c.DoJSON(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return "", err
	}
	approval, err := resolveApproval(result, arg)
	if err != nil {
		return "", err
	}
	return firstString(approval, "id"), nil
}

func newTaskForkCmd() *cobra.Command {
	var after int64 = -1
	var newName, agent, prompt string
	cmd := &cobra.Command{
		Use:   "fork <task>",
		Short: "Fork a task from an execution event checkpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bodyMap := map[string]any{}
			if cmd.Flags().Changed("after") {
				bodyMap["afterSeq"] = after
			}
			if newName != "" {
				bodyMap["newTaskName"] = newName
			}
			if agent != "" {
				bodyMap["agentRef"] = map[string]string{cliNameKey: agent}
			}
			if prompt != "" {
				bodyMap["prompt"] = prompt
			}
			body, _ := json.Marshal(bodyMap)
			c := newClientFromCmd(cmd)
			path := "/api/v1/tasks/" + url.PathEscape(args[0]) + "/fork"
			result, err := c.DoJSON(context.Background(), http.MethodPost, path, nil, body)
			if err != nil {
				return err
			}
			format, err := outputFormat(cmd)
			if err != nil {
				return err
			}
			if format != outputTable {
				return printStructured(cmd, result)
			}
			m, _ := result.(map[string]any)
			created := anyString(m["newTaskName"])
			fmt.Fprintf(cmd.OutOrStdout(), "Forked task created: %s\n", created)                    //nolint:errcheck
			fmt.Fprintf(cmd.OutOrStdout(), "Follow with: orka task follow %s --after 0\n", created) //nolint:errcheck
			return nil
		},
	}
	cmd.Flags().Int64Var(&after, "after", -1, "Checkpoint sequence (default: latest)")
	cmd.Flags().StringVar(&newName, cliNameKey, "", "Forked task name")
	cmd.Flags().StringVar(&agent, "agent", "", "Override agent reference")
	cmd.Flags().StringVar(&prompt, "prompt", "", "Override prompt")
	addOutputFlag(cmd, outputTable)
	return cmd
}

func newSessionEventsCmd() *cobra.Command {
	return newExecutionEventsCmd("events <session>", "List session execution events", "/api/v1/sessions", false)
}

func newSessionFollowCmd() *cobra.Command {
	return newExecutionFollowCmd("follow <session>", "Follow session execution events", "/api/v1/sessions")
}

func newExecutionEventsCmd(use, short, basePath string, includeType bool) *cobra.Command {
	var after int64
	var limit, tail int
	var wide bool
	var eventTypes []string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Long: short + `.

Table rows are cut to the terminal width; --wide prints full messages and
-o json is never truncated. --tail N keeps only the last N events that match
the filters, so "what did the agent say last?" is:

  orka task events <task> --type ModelMessage --tail 1

--type accepts these event types (case-insensitive):

  ` + strings.Join(events.ExecutionEventTypes(), "\n  "),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			canonical, err := canonicalEventTypes(eventTypes)
			if err != nil {
				return err
			}
			if tail < 0 {
				return fmt.Errorf("--tail must not be negative")
			}
			c := newClientFromCmd(cmd)
			path := basePath + "/" + url.PathEscape(args[0]) + "/events"
			var result any
			if tail > 0 {
				result, err = fetchEventsTail(context.Background(), c, path, after, canonical, tail)
			} else {
				query := map[string]string{queryAfter: strconv.FormatInt(after, 10)}
				if limit > 0 {
					query[queryLimit] = strconv.Itoa(limit)
				}
				result, err = c.DoJSON(context.Background(), http.MethodGet, appendRepeatedTypes(path, query, canonical), nil, nil)
			}
			if err != nil {
				return err
			}
			format, err := outputFormat(cmd)
			if err != nil {
				return err
			}
			if format != outputTable {
				return printStructured(cmd, result)
			}
			if err := printExecutionEventsTable(cmd, result, includeType, wide); err != nil {
				return err
			}
			if tail == 0 {
				noteLaterEvents(cmd, result, limit, len(canonical) > 0)
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&after, "after", 0, "Only return events after this sequence")
	cmd.Flags().IntVar(&limit, "limit", 100, "Maximum events to return")
	cmd.Flags().IntVar(&tail, "tail", 0, "Return only the last N matching events")
	cmd.Flags().BoolVar(&wide, "wide", false, "Print full messages instead of cutting rows to the terminal width")
	cmd.Flags().StringArrayVar(&eventTypes, "type", nil, "Filter by event type (repeatable; see --help for the names)")
	_ = cmd.RegisterFlagCompletionFunc("type", completeEventType)
	addOutputFlag(cmd, outputTable)
	return cmd
}

func noteLaterEvents(cmd *cobra.Command, value any, limit int, filtered bool) {
	if limit <= 0 {
		limit = store.DefaultExecutionEventLimit
	}
	page, _ := value.(map[string]any)
	items := anySliceToMaps(page["events"])
	if len(items) == 0 || filtered && len(items) < min(limit, store.MaxExecutionEventLimit) {
		return
	}
	last, latest := int64Field(items[len(items)-1], "seq"), int64Field(page, "latestSeq")
	if last < latest {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Stopped at event %d of %d; rerun with --after %d to continue.\n", last, latest, last)
	}
}

func completeEventType(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return completeWithPrefix(toComplete, events.ExecutionEventTypes()...), cobra.ShellCompDirectiveNoFileComp
}

func canonicalEventTypes(values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		canonical := events.CanonicalExecutionEventType(value)
		if canonical == "" {
			return nil, fmt.Errorf("unknown event type %q; valid types: %s", value, strings.Join(events.ExecutionEventTypes(), ", "))
		}
		out = append(out, canonical)
	}
	return out, nil
}

const eventsTailPageSize = 500

func fetchEventsTail(ctx context.Context, c *client.Client, path string, after int64, eventTypes []string, n int) (any, error) {
	var last map[string]any
	var kept []any
	cursor := after
	for {
		query := map[string]string{queryAfter: strconv.FormatInt(cursor, 10), queryLimit: strconv.Itoa(eventsTailPageSize)}
		result, err := c.DoJSON(ctx, http.MethodGet, appendRepeatedTypes(path, query, eventTypes), nil, nil)
		if err != nil {
			return nil, err
		}
		page, _ := result.(map[string]any)
		if page == nil {
			page = map[string]any{}
		}
		last = page
		pageEvents, _ := page["events"].([]any)
		kept = append(kept, pageEvents...)
		if len(kept) > n {
			kept = kept[len(kept)-n:]
		}
		if len(pageEvents) == 0 {
			break
		}
		lastSeq := int64Field(pageEvents[len(pageEvents)-1].(map[string]any), "seq")
		if lastSeq <= cursor || lastSeq >= int64Field(page, "latestSeq") || len(pageEvents) < eventsTailPageSize {
			break
		}
		cursor = lastSeq
	}
	if kept == nil {
		kept = []any{}
	}
	last["afterSeq"] = after
	last["events"] = kept
	return last, nil
}

func newExecutionFollowCmd(use, short, basePath string) *cobra.Command {
	var after int64
	var eventTypes []string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			canonical, err := canonicalEventTypes(eventTypes)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			c := newClientFromCmd(cmd)
			osc := newTerminalOSC(cmd.ErrOrStderr())
			isSessionFollow := strings.HasSuffix(basePath, "/sessions")
			canResume := !hasSensitiveResumeFlags(cmd)
			reportFollowResume := func(seq int64) {
				if !canResume {
					return
				}
				subcmd := cliTaskCommand
				if isSessionFollow {
					subcmd = "session"
				}
				argv := []string{resumeProgramName(), subcmd, "follow", args[0]}
				if seq > 0 {
					argv = append(argv, "--after", strconv.FormatInt(seq, 10))
				}
				for _, typ := range canonical {
					argv = append(argv, "--type", typ)
				}
				argv = appendSafeGlobalResumeFlags(cmd, argv)
				osc.ReportResume(argv)
			}
			query := map[string]string{queryAfter: strconv.FormatInt(after, 10)}
			path := basePath + "/" + url.PathEscape(args[0]) + "/stream"
			body, err := c.Stream(ctx, appendRepeatedTypes(path, query, canonical), nil)
			if err != nil {
				return err
			}
			defer body.Close() //nolint:errcheck
			reportFollowResume(after)
			defer osc.ClearResume()
			osc.ReportStatus(oscStatusReport{
				State: oscStateWorking,
				Title: args[0],
				Msg:   "Following events",
			})
			reader := client.NewSSEReader(body)
			lastSeq := after
			finalState := ""
			finalMsg := ""
			streamCompleted := false
			for {
				evt, ok := reader.Next()
				if !ok {
					break
				}
				if evt.Event == "execution_event" {
					var data map[string]any
					if err := json.Unmarshal([]byte(evt.Data), &data); err != nil {
						continue
					}
					if seq := int64Field(data, "seq"); seq > lastSeq {
						lastSeq = seq
						reportFollowResume(lastSeq)
					}
					evtType := anyString(data["type"])
					summary := anyString(data["summary"])
					_, _ = fmt.Fprintf(
						cmd.OutOrStdout(),
						"%d\t%s\t%s\t%s\n",
						lastSeq,
						evtType,
						anyString(data["severity"]),
						summary,
					)
					if state, msg := handleFollowEventOSC(osc, args[0], evtType, summary, isSessionFollow); state != "" {
						finalState, finalMsg = state, msg
					}
				}
				if evt.Event == "stream_complete" {
					streamCompleted = true
					lastSeq, finalState, finalMsg = applyFollowStreamComplete(evt.Data, lastSeq, finalState, finalMsg)
					fmt.Fprintln(cmd.OutOrStdout(), "stream complete") //nolint:errcheck
					break
				}
			}
			if !streamCompleted && ctx.Err() == nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "The event stream ended early. Resume with --after %d\n", lastSeq)
			}
			if ctx.Err() != nil {
				osc.ReportStatus(oscStatusReport{State: oscStateIdle, Title: args[0]})
				fmt.Fprintf(cmd.ErrOrStderr(), "Resume with --after %d\n", lastSeq) //nolint:errcheck
				return nil
			}
			if err := reader.Err(); err != nil {
				osc.ReportStatus(oscStatusReport{State: oscStateError, Title: args[0], Msg: err.Error()})
				return err
			}
			if finalState != "" {
				osc.ReportStatus(oscStatusReport{State: finalState, Title: args[0], Msg: finalMsg})
			} else if streamCompleted {
				osc.ReportStatus(oscStatusReport{State: oscStateDone, Title: args[0], Msg: "Stream complete"})
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&after, "after", 0, "Resume after this sequence")
	cmd.Flags().StringArrayVar(&eventTypes, "type", nil, "Filter by event type (repeatable)")
	_ = cmd.RegisterFlagCompletionFunc("type", completeEventType)
	return cmd
}

func handleFollowEventOSC(osc *terminalOSC, title, evtType, summary string, isSessionFollow bool) (string, string) {
	switch evtType {
	case events.ExecutionEventTypeTaskCreated, events.ExecutionEventTypeTaskStarted:
		if isSessionFollow {
			osc.ReportStatus(oscStatusReport{
				State: oscStateWorking,
				Title: title,
				Msg:   firstNonEmpty(summary, evtType),
			})
		}
	case events.ExecutionEventTypeApprovalRequested:
		osc.ReportStatus(oscStatusReport{
			State: oscStateBlocked,
			Kind:  oscBlockedPermission,
			Title: title,
			Msg:   firstNonEmpty(summary, "Approval requested"),
		})
	case events.ExecutionEventTypeApprovalApproved,
		events.ExecutionEventTypeApprovalDeclined,
		events.ExecutionEventTypeApprovalExpired,
		events.ExecutionEventTypeApprovalCancelled:
		osc.ReportStatus(oscStatusReport{
			State: oscStateWorking,
			Title: title,
			Msg:   summary,
		})
	case events.ExecutionEventTypeTaskSucceeded:
		msg := firstNonEmpty(summary, "Task succeeded")
		if isSessionFollow {
			osc.ReportStatus(oscStatusReport{State: oscStateDone, Title: title, Msg: msg})
			return "", ""
		}
		return oscStateDone, msg
	case events.ExecutionEventTypeTaskFailed, events.ExecutionEventTypeTaskCancelled:
		msg := firstNonEmpty(summary, evtType)
		if isSessionFollow {
			osc.ReportStatus(oscStatusReport{State: oscStateError, Title: title, Msg: msg})
			return "", ""
		}
		return oscStateError, msg
	}
	return "", ""
}

func applyFollowStreamComplete(raw string, lastSeq int64, finalState, finalMsg string) (int64, string, string) {
	var complete struct {
		LastSeq int64  `json:"lastSeq"`
		Type    string `json:"type"`
	}
	if json.Unmarshal([]byte(raw), &complete) != nil {
		return lastSeq, finalState, finalMsg
	}
	if complete.LastSeq > lastSeq {
		lastSeq = complete.LastSeq
	}
	switch complete.Type {
	case events.ExecutionEventTypeTaskSucceeded:
		finalState = oscStateDone
		if finalMsg == "" {
			finalMsg = "Task succeeded"
		}
	case events.ExecutionEventTypeTaskFailed, events.ExecutionEventTypeTaskCancelled, "TaskDeleted", "SessionDeleted":
		finalState = oscStateError
		if finalMsg == "" {
			finalMsg = complete.Type
		}
	}
	return lastSeq, finalState, finalMsg
}

func appendRepeatedTypes(path string, query map[string]string, eventTypes []string) string {
	values := url.Values{}
	for k, v := range query {
		if v != "" {
			values.Set(k, v)
		}
	}
	for _, typ := range eventTypes {
		if strings.TrimSpace(typ) != "" {
			values.Add("type", strings.TrimSpace(typ))
		}
	}
	if encoded := values.Encode(); encoded != "" {
		return path + "?" + encoded
	}
	return path
}

const (
	eventSummaryMinWidth    = 12
	columnSeq               = "SEQ"
	columnType              = "TYPE"
	eventTaskColumnMinWidth = 8
	eventTaskColumnMaxWidth = 32
)

func printExecutionEventsTable(cmd *cobra.Command, value any, includeTask, wide bool) error {
	m, _ := value.(map[string]any)
	items, _ := m["events"].([]any)
	if len(items) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No events found.") //nolint:errcheck
		return nil
	}
	headers := []string{columnSeq, columnType, columnSeverity}
	if !includeTask {
		headers = []string{columnSeq, "TASK", "TASKSEQ", columnType, columnSeverity}
	}
	taskCap := eventTaskColumnMaxWidth
	if !includeTask && !wide {
		otherRows := make([][]string, 0, len(items))
		for _, raw := range items {
			event, _ := raw.(map[string]any)
			otherRows = append(otherRows, []string{numberString(event["seq"]), numberString(event["taskSeq"]), anyString(event["type"]), anyString(event["severity"])})
		}
		others := fixedColumnsWidth([]string{columnSeq, "TASKSEQ", columnType, columnSeverity}, otherRows)
		taskCap = min(eventTaskColumnMaxWidth, max(eventTaskColumnMinWidth, terminalWidth()-others-eventSummaryMinWidth-2))
	}
	taskName := func(event map[string]any) string {
		name := anyString(event["taskName"])
		if wide {
			return sanitizeTerminalText(name)
		}
		return truncateToWidth(name, taskCap)
	}
	fixedRows := make([][]string, 0, len(items))
	for _, raw := range items {
		event, _ := raw.(map[string]any)
		if includeTask {
			fixedRows = append(fixedRows, []string{numberString(event["seq"]), anyString(event["type"]), anyString(event["severity"])})
		} else {
			fixedRows = append(fixedRows, []string{numberString(event["seq"]), taskName(event), numberString(event["taskSeq"]), anyString(event["type"]), anyString(event["severity"])})
		}
	}
	summaryWidth := max(terminalWidth()-fixedColumnsWidth(headers, fixedRows), eventSummaryMinWidth)
	summary := func(event map[string]any) string {
		text := firstNonEmpty(anyString(event["contentText"]), anyString(event["summary"]))
		if wide {
			return oneLine(text)
		}
		return truncateToWidth(text, summaryWidth)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	if includeTask {
		fmt.Fprintln(w, "SEQ\tTYPE\tSEVERITY\tSUMMARY") //nolint:errcheck
	} else {
		fmt.Fprintln(w, "SEQ\tTASK\tTASKSEQ\tTYPE\tSEVERITY\tSUMMARY") //nolint:errcheck
	}
	for _, raw := range items {
		event, _ := raw.(map[string]any)
		if includeTask {
			_, _ = fmt.Fprintf(
				w,
				"%s\t%s\t%s\t%s\n",
				numberString(event["seq"]),
				anyString(event["type"]),
				anyString(event["severity"]),
				summary(event),
			)
		} else {
			_, _ = fmt.Fprintf(
				w,
				"%s\t%s\t%s\t%s\t%s\t%s\n",
				numberString(event["seq"]),
				taskName(event),
				numberString(event["taskSeq"]),
				anyString(event["type"]),
				anyString(event["severity"]),
				summary(event),
			)
		}
	}
	return w.Flush()
}

func printTraceSummary(cmd *cobra.Command, value any) error {
	m, _ := value.(map[string]any)
	task, _ := m["task"].(map[string]any)
	_, _ = fmt.Fprintf(
		cmd.OutOrStdout(),
		"Task: %s/%s phase=%s latestSeq=%s\n",
		anyString(task["namespace"]),
		anyString(task[cliNameKey]),
		anyString(task["phase"]),
		numberString(m["latestSeq"]),
	) //nolint:errcheck
	for _, section := range []string{"modelRequests", "toolCalls", "childTasks", "errors"} {
		items, _ := m[section].([]any)
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %d\n", section, len(items)) //nolint:errcheck
	}
	return nil
}

const approvalArgsMinWidth = 24

func printApprovalsTable(cmd *cobra.Command, value any, wide bool, now time.Time) error {
	return renderApprovalsTable(cmd.OutOrStdout(), value, wide, now)
}

func renderApprovalsTable(out io.Writer, value any, wide bool, now time.Time) error {
	m, _ := value.(map[string]any)
	items := anySliceToMaps(m["approvals"])
	if len(items) == 0 {
		fmt.Fprintln(out, "No approvals found.") //nolint:errcheck
		return nil
	}
	fixedRows := make([][]string, 0, len(items))
	for _, item := range items {
		fixedRows = append(fixedRows, []string{shortApprovalID(firstString(item, "id")), firstString(item, "status"), approvalTool(item), approvalExpiry(item, now)})
	}
	fixed := fixedColumnsWidth([]string{"ID", columnStatus, "TOOL", "EXPIRES"}, fixedRows)
	argsWidth := max(terminalWidth()-fixed, approvalArgsMinWidth)
	hasExecution := false
	for _, item := range items {
		if _, ok := item["executionOutcome"]; ok {
			hasExecution = true
		}
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	header := "ID\tSTATUS\tTOOL\tARGUMENTS\tEXPIRES"
	if wide {
		header += "\tSEVERITY\tRISK\tDECIDED BY\tREASON"
		if hasExecution {
			header += "\tEXECUTION"
		}
	}
	fmt.Fprintln(w, header) //nolint:errcheck
	for _, item := range items {
		args := keyValuePairs(item["targetArgsPreview"])
		if !wide {
			args = truncateToWidth(args, argsWidth)
		}
		cells := []string{
			shortApprovalID(firstString(item, "id")),
			firstString(item, "status"),
			approvalTool(item),
			dash(args),
			dash(approvalExpiry(item, now)),
		}
		if wide {
			cells = append(cells,
				dash(firstString(item, "severity")),
				dash(firstString(item, "riskSummary")),
				dash(firstString(item, "decisionActor")),
				dash(firstString(item, "decisionReason")),
			)
			if hasExecution {
				cells = append(cells, dash(scalarOrJSON(item["executionOutcome"])))
			}
		}
		for i := range cells {
			cells[i] = oneLine(cells[i])
		}
		fmt.Fprintln(w, strings.Join(cells, "\t")) //nolint:errcheck
	}
	return w.Flush()
}

func approvalTool(item map[string]any) string {
	return dash(firstString(item, "targetTool", "action"))
}

func numberString(v any) string {
	switch n := v.(type) {
	case float64:
		return strconv.FormatInt(int64(n), 10)
	case int64:
		return strconv.FormatInt(n, 10)
	case int:
		return strconv.Itoa(n)
	case json.Number:
		return n.String()
	case string:
		return n
	default:
		return ""
	}
}

func int64Field(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	default:
		return 0
	}
}

/* Copyright (c) 2026. MIT License - see LICENSE file for details. */

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"

	"github.com/charmbracelet/glamour"
	"github.com/spf13/cobra"

	"github.com/orka-agents/orka/internal/cli/client"
)

func newRunCmd() *cobra.Command {
	var agent, session, model, provider string
	var verbose int

	cmd := &cobra.Command{
		Use:   "run [prompt]",
		Short: "Chat with the Orka AI assistant",
		Long: `Chat interface backed by Orka chat and provider configuration.

  One-shot:    orka run "explain kubernetes pods"
  Interactive: orka run
  Piped:       echo "fix bugs" | orka run`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.Join(args, " ") == "" {
				if stdinStat, err := os.Stdin.Stat(); err == nil && stdinStat.Mode()&os.ModeCharDevice == 0 {
					if err := rejectStdinCredential(cmd, "orka run uses for the prompt; pass the prompt as an argument"); err != nil {
						return err
					}
				}
			}
			c := newClientFromCmd(cmd)

			cfg, err := c.GetChatConfig(context.Background())
			if err != nil {
				clearPortForwardCache(cmd)
				c = newClientFromCmd(cmd)
				cfg, err = c.GetChatConfig(context.Background())
				if err != nil {
					return fmt.Errorf("cannot reach server: %w", err)
				}
			}
			if !cfg.Enabled {
				return fmt.Errorf("chat is disabled on this server")
			}

			if agent == "" && provider == "" {
				provider = cfg.Provider
			}
			displayModel := cfg.Model
			if model != "" {
				displayModel = model
			}
			displayProvider := provider
			if agent != "" {
				displayProvider = "agent:" + agent
			}

			if session == "" {
				b := make([]byte, 8)
				_, _ = rand.Read(b)
				session = "chat-" + hex.EncodeToString(b)
			}

			stderrTTY := isTTYCheck(os.Stderr)
			stdoutTTY := isTTYCheck(os.Stdout)

			if displayProvider != "" || displayModel != "" {
				switch {
				case displayProvider != "" && displayModel != "":
					fmt.Fprintf(os.Stderr, "Using %s/%s\n", displayProvider, displayModel)
				case displayProvider != "":
					fmt.Fprintf(os.Stderr, "Using %s\n", displayProvider)
				case displayModel != "":
					fmt.Fprintf(os.Stderr, "Using model %s\n", displayModel)
				}
			}
			fmt.Fprintf(os.Stderr, "Session: %s (use --session to continue)\n\n", session)

			prompt := strings.Join(args, " ")

			if prompt == "" {
				stdinStat, _ := os.Stdin.Stat()
				if stdinStat.Mode()&os.ModeCharDevice == 0 {
					data, err := io.ReadAll(os.Stdin)
					if err != nil {
						return fmt.Errorf("read stdin: %w", err)
					}
					prompt = strings.TrimSpace(string(data))
				}
			}

			osc := newTerminalOSC(os.Stderr)
			if prompt != "" {
				return runOneShotWithOSC(c, osc, client.ChatRequest{
					Message:   prompt,
					SessionID: session,
					Namespace: c.Namespace,
					Agent:     agent,
					Model:     model,
					Provider:  provider,
				}, verbose, stderrTTY, stdoutTTY)
			}

			return runREPLWithOSC(cmd, c, osc, session, agent, model, provider, verbose, stderrTTY, stdoutTTY)
		},
	}

	cmd.Flags().StringVar(&agent, "agent", "", "Agent to use for the task")
	cmd.Flags().StringVar(&session, "session", "", "Resume a specific session")
	cmd.Flags().StringVar(&model, "model", "", "Model to use")
	cmd.Flags().StringVar(&provider, "provider", "", "Chat Provider to use (also selects the coordinator Provider for a runtime --agent)")
	cmd.Flags().CountVarP(&verbose, "verbose", "v", "Verbosity level (-v, -vv)")

	return cmd
}

func runOneShotWithOSC(c *client.Client, osc *terminalOSC, req client.ChatRequest, verbosity int, stderrTTY, stdoutTTY bool) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	osc.ReportStatus(oscStatusReport{
		State: oscStateWorking,
		Title: req.SessionID,
		Msg:   "Running chat turn",
	})
	code := streamChatWithOSC(ctx, c, osc, req, verbosity, stderrTTY, stdoutTTY)
	switch {
	case ctx.Err() != nil:
		osc.ReportStatus(oscStatusReport{State: oscStateIdle, Title: req.SessionID})
	case code != 0:
		osc.ReportStatus(oscStatusReport{State: oscStateError, Title: req.SessionID, Msg: "Chat turn failed"})
	default:
		osc.ReportStatus(oscStatusReport{State: oscStateDone, Title: req.SessionID, Msg: "Chat turn complete"})
	}
	if code != 0 {
		os.Exit(code)
	}
	return nil
}

func buildRunResumeArgv(cmd *cobra.Command, session, agent, model, provider string, verbosity int) []string {
	argv := []string{resumeProgramName(), "run", "--session", session}
	if agent != "" {
		argv = append(argv, "--agent", agent)
	}
	if model != "" {
		argv = append(argv, "--model", model)
	}
	if provider != "" {
		argv = append(argv, "--provider", provider)
	}
	for range verbosity {
		argv = append(argv, "-v")
	}
	return appendSafeGlobalResumeFlags(cmd, argv)
}

func runREPL(c *client.Client, session, agent, model, provider string, verbosity int, stderrTTY, stdoutTTY bool) error { //nolint:unparam
	return runREPLWithOSC(nil, c, nil, session, agent, model, provider, verbosity, stderrTTY, stdoutTTY)
}

func runREPLWithOSC(cmd *cobra.Command, c *client.Client, osc *terminalOSC, session, agent, model, provider string, verbosity int, stderrTTY, stdoutTTY bool) error {
	canResume := !hasSensitiveResumeFlags(cmd)
	reportResume := func() {
		if canResume {
			osc.ReportResume(buildRunResumeArgv(cmd, session, agent, model, provider, verbosity))
		}
	}
	reportResume()
	defer osc.ClearResume()

	fmt.Fprintln(os.Stderr, "Type /help for commands, /quit to exit.")
	fmt.Fprintln(os.Stderr)

	scanner := bufio.NewScanner(os.Stdin)
	for {
		osc.ReportStatus(oscStatusReport{State: oscStateIdle, Title: session})
		fmt.Fprint(os.Stderr, ">>> ")
		if !scanner.Scan() {
			break
		}

		input := strings.TrimSpace(scanner.Text())
		if input == "" {
			continue
		}

		switch input {
		case "/quit", "/exit":
			fmt.Fprintln(os.Stderr, "Goodbye!")
			return nil
		case "/clear":
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			session = "chat-" + hex.EncodeToString(b)
			osc.ClearStatus("")
			reportResume()
			fmt.Fprintf(os.Stderr, "New session: %s\n\n", session)
			continue
		case "/help":
			fmt.Fprintln(os.Stderr, "Commands:")
			fmt.Fprintln(os.Stderr, "  /help      Show this help")
			fmt.Fprintln(os.Stderr, "  /clear     Start a new session")
			fmt.Fprintln(os.Stderr, "  /session   Show current session ID")
			fmt.Fprintln(os.Stderr, "  /quit      Exit")
			fmt.Fprintln(os.Stderr)
			continue
		case "/session":
			fmt.Fprintf(os.Stderr, "Session: %s\n\n", session)
			continue
		default:
			if strings.HasPrefix(input, "/") {
				fmt.Fprintf(os.Stderr, "Unknown command: %s (type /help for commands)\n\n", input)
				continue
			}
		}

		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)

		req := client.ChatRequest{
			Message:   input,
			SessionID: session,
			Namespace: c.Namespace,
			Agent:     agent,
			Model:     model,
			Provider:  provider,
		}

		osc.ClearStatus("task")
		osc.ReportStatus(oscStatusReport{
			State: oscStateWorking,
			Title: session,
			Msg:   "Running chat turn",
		})
		code := streamChatWithOSC(ctx, c, osc, req, verbosity, stderrTTY, stdoutTTY)
		cancel()

		if code == 2 {
			fmt.Fprintln(os.Stderr, "\nLLM error occurred, but you can continue chatting.")
		}
		fmt.Fprintln(os.Stdout) //nolint:errcheck
	}
	return nil
}

func streamChat(
	ctx context.Context, c *client.Client, req client.ChatRequest,
	verbosity int, stderrTTY, stdoutTTY bool, //nolint:unparam
) int {
	return streamChatWithOSC(ctx, c, nil, req, verbosity, stderrTTY, stdoutTTY)
}

func streamChatWithOSC(
	ctx context.Context, c *client.Client, osc *terminalOSC, req client.ChatRequest,
	verbosity int, stderrTTY, stdoutTTY bool,
) int {
	reader, resp, err := c.StreamChat(ctx, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	defer resp.Body.Close() //nolint:errcheck

	t := newTracker(os.Stderr, verbosity, stderrTTY)
	t.osc = osc
	t.startSpinner()
	defer t.stop()

	var contentBuf strings.Builder
	hadContent := false
	thinking := true

	if stderrTTY {
		fmt.Fprint(os.Stderr, "⠋ Thinking…")
	}

	for {
		evt, ok := reader.Next()
		if !ok {
			break
		}

		if thinking {
			if stderrTTY {
				fmt.Fprint(os.Stderr, "\r\033[2K")
			}
			thinking = false
		}

		t.handleEvent(evt)

		var data client.SSEEventData
		if err := json.Unmarshal([]byte(evt.Data), &data); err != nil {
			continue
		}

		switch evt.Event {
		case cliStatusKey:
		case "message":
			if data.Content != "" {
				contentBuf.WriteString(data.Content)
				hadContent = true
				if !stdoutTTY {
					fmt.Fprint(os.Stdout, data.Content) //nolint:errcheck
				}
			}
		case "tool_call":
			if hadContent {
				fmt.Fprintln(os.Stdout) //nolint:errcheck
				hadContent = false
			}
			handleToolCallEvent(data, verbosity)
		case "tool_result":
			handleToolResultEvent(data, verbosity)
		case "error":
			fmt.Fprintf(os.Stderr, "\n✗ Error: %s\n", data.Error)
			return 2
		case "done":
			return finishStream(&contentBuf, hadContent, stdoutTTY)
		}
	}

	if err := reader.Err(); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "\nStream error: %v\n", err)
		return 1
	}

	if hadContent {
		fmt.Fprintln(os.Stdout) //nolint:errcheck
	}
	fmt.Fprintln(os.Stderr, "\nStream error: response ended before terminal done event")
	return 1
}

func handleToolCallEvent(data client.SSEEventData, verbosity int) {
	switch data.Name {
	case toolCreateAgentTask, toolDelegateTask:
		var args map[string]any
		if json.Unmarshal(data.Args, &args) == nil {
			agentName, _ := args["agentRef"].(string)
			if agentName == "" {
				agentName, _ = args["agent"].(string)
			}
			if verbosity < VerbosityVV {
				fmt.Fprintf(os.Stderr, "⚙ Delegating to %s\n", agentName)
			}
		}
	case "check_task_progress", "wait_for_task":
	case "fetch_task_output":
		if verbosity >= VerbosityV {
			fmt.Fprintf(os.Stderr, "⚙ Fetching result\n")
		}
	default:
		if verbosity < VerbosityVV {
			fmt.Fprintf(os.Stderr, "⚙ %s\n", data.Name)
		}
	}
}

func handleToolResultEvent(data client.SSEEventData, verbosity int) {
	switch data.Name {
	case "check_task_progress", "wait_for_task":
		var result map[string]any
		if verbosity >= VerbosityVV || json.Unmarshal(data.Result, &result) != nil {
			return
		}
		if payload, ok := result["data"].(map[string]any); ok {
			result = payload
		}
		phase, _ := result["phase"].(string)
		if phase == "" {
			return
		}
		taskName, _ := result["name"].(string)
		if taskName == "" {
			taskName = cliTaskCommand
		}
		elapsed, _ := result["duration"].(string)
		if elapsed == "" {
			elapsed, _ = result["elapsed"].(string)
		}
		fmt.Fprintf(os.Stderr, "  ↻ %s: %s %s\n", taskName, phase, elapsed)
	case "fetch_task_output":
		if verbosity >= VerbosityV {
			fmt.Fprintf(os.Stderr, "✓ Result received\n")
		}
	default:
		if verbosity < VerbosityVV && verbosity >= VerbosityV {
			fmt.Fprintf(os.Stderr, "✓ %s\n", data.Name)
		}
	}
}

func finishStream(contentBuf *strings.Builder, hadContent, stdoutTTY bool) int {
	if stdoutTTY && contentBuf.Len() > 0 {
		rendered := renderMarkdown(contentBuf.String())
		if rendered != "" {
			fmt.Fprint(os.Stdout, rendered) //nolint:errcheck
		} else {
			fmt.Fprintln(os.Stdout, contentBuf.String()) //nolint:errcheck
		}
	} else if hadContent {
		fmt.Fprintln(os.Stdout) //nolint:errcheck
	}
	return 0
}

var trailingAnsiPad = regexp.MustCompile(`(?:\x1b\[[0-9;]*m[\t ]*)+[\t ]*$`)

func renderMarkdown(text string) string {
	r, err := glamour.NewTermRenderer(
		glamour.WithAutoStyle(),
		glamour.WithWordWrap(100),
	)
	if err != nil {
		return ""
	}
	out, err := r.Render(text)
	if err != nil {
		return ""
	}
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		lines[i] = trailingAnsiPad.ReplaceAllString(line, "")
	}
	return strings.Join(lines, "\n")
}

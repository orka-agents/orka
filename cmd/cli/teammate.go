package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/orka-agents/orka/internal/cli/client"
)

const (
	teammateTextLabel          = "Text"
	teammateMessageMaxBytes    = 128 << 10
	teammateUIDFlag            = "uid"
	teammateIdempotencyKeyFlag = "idempotency-key"
	teammateLimitFlag          = "limit"
	teammateLastWakeKey        = "lastWakeTime"
)

var teammateTokenPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func newTeammateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "teammate",
		Short: "Talk to and control your Teammates",
	}
	cmd.AddCommand(newTeammateSendCmd())
	cmd.AddCommand(newTeammateMessagesCmd())
	cmd.AddCommand(newTeammateStatusCmd())
	cmd.AddCommand(newTeammateSuspendCmd())
	cmd.AddCommand(newTeammateResumeCmd())
	cmd.AddCommand(newTeammateWikiProposalCmd())
	return cmd
}

func newTeammateSendCmd() *cobra.Command {
	var uid, idempotencyKey string
	cmd := &cobra.Command{
		Use:   "send <name>",
		Short: "Send a private message, read from stdin, to your Teammate",
		Long: `Send one message to a Teammate you own. The message is read from stdin, so it
stays out of process arguments. One trailing line break is removed; everything
else is sent as written, up to 128 KiB.

The command prints a receipt, not the answer. Read the answer with
"orka teammate messages".

If the outcome is unknown, for example because the connection dropped, the error
names the --uid and --idempotency-key to use. Send the same message again with
both, and the Teammate receives it once.`,
		Example: `  orka teammate send installation < question.txt
  orka teammate send installation`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 1 {
				return errors.New("pass only the Teammate name; the message is read from stdin")
			}
			return teammateNameArg(nil, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := outputFormat(cmd); err != nil {
				return err
			}
			if err := validateTeammateToken(cmd, teammateUIDFlag, uid); err != nil {
				return err
			}
			if err := validateTeammateToken(cmd, teammateIdempotencyKeyFlag, idempotencyKey); err != nil {
				return err
			}
			if idempotencyKey != "" && uid == "" {
				return errors.New("--idempotency-key requires --uid, so a retry cannot reach a replacement Teammate")
			}
			if err := rejectStdinCredential(cmd, "orka teammate send uses for the message"); err != nil {
				return err
			}
			text, err := readTeammateMessage(cmd)
			if err != nil {
				return err
			}
			if idempotencyKey == "" {
				idempotencyKey = uuid.NewString()
			}
			return withTeammate(cmd, args[0], uid, func(ctx context.Context, c *client.Client, uid string) error {
				receipt, err := c.SendTeammateMessage(ctx, args[0], client.SendTeammateMessageRequest{
					UID: uid, Text: text, IdempotencyKey: idempotencyKey,
				})
				if err != nil {
					return teammateSendError(err, teammateRetryCommand(args[0], c.Namespace, uid, idempotencyKey))
				}
				return printDescribed(cmd, receipt, func(receipt map[string]any) []describeRow {
					return []describeRow{
						{Label: "Entry", Value: firstString(receipt, "entryID")},
						{Label: labelState, Value: firstString(receipt, "state")},
					}
				})
			})
		},
	}
	addOutputFlag(cmd, outputTable)
	addTeammateUIDFlag(cmd, &uid)
	cmd.Flags().StringVar(&idempotencyKey, teammateIdempotencyKeyFlag, "",
		"Key of an earlier attempt to retry with the same message (requires --uid; default: a new key)")
	return cmd
}

func newTeammateMessagesCmd() *cobra.Command {
	var uid, after string
	var limit int
	var all bool
	cmd := &cobra.Command{
		Use:   "messages <name>",
		Short: "Read your private conversation with a Teammate",
		Long: `Read the retained messages of a Teammate you own, oldest first. A reply has the
same entry ID as the message it answers.

Without --all the command prints one page and names the cursor for the next one.`,
		Example: `  orka teammate messages installation --all
  orka teammate messages installation --after <id>`,
		Args: teammateNameArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := outputFormat(cmd)
			if err != nil {
				return err
			}
			if err := validateTeammateToken(cmd, teammateUIDFlag, uid); err != nil {
				return err
			}
			if cmd.Flags().Changed(teammateLimitFlag) && limit < 1 {
				return errors.New("--limit must be at least 1")
			}
			return withTeammate(cmd, args[0], uid, func(ctx context.Context, c *client.Client, uid string) error {
				page, err := listTeammateMessages(ctx, c, args[0], client.ListTeammateMessagesOptions{
					UID: uid, After: after, Limit: limit,
				}, all)
				if err != nil {
					return err
				}
				if format != outputTable {
					return printStructuredTo(cmd.OutOrStdout(), format, page)
				}
				return printTeammateMessages(cmd, page, uid)
			})
		},
	}
	addOutputFlag(cmd, outputTable)
	addTeammateUIDFlag(cmd, &uid)
	cmd.Flags().StringVar(&after, "after", "", "Show messages after this cursor (default: start at the oldest retained message)")
	cmd.Flags().IntVar(&limit, teammateLimitFlag, 0, "Maximum number of messages per page (default: chosen by the server)")
	cmd.Flags().BoolVar(&all, "all", false, "Read every page")
	return cmd
}

func newTeammateStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status <name>",
		Short: "Show a Teammate's status without its messages",
		Args:  teammateNameArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := outputFormat(cmd); err != nil {
				return err
			}
			c, err := resolveClient(cmd, "")
			if err != nil {
				return err
			}
			detail, err := c.GetTeammate(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return printDescribed(cmd, detail, teammateDescribeRows)
		},
	}
	addOutputFlag(cmd, outputTable)
	return cmd
}

func newTeammateSuspendCmd() *cobra.Command {
	return newTeammateSuspensionCmd("suspend", "Suspend",
		"Ask a Teammate to stop working",
		`Ask a Teammate to stop working. Active work is cancelled, pending wakes are
dropped, and waiting or new messages get a fixed suspended receipt.

The command returns when the request is recorded. Suspension is complete when
"orka teammate status" shows the Suspended condition as True.`,
		(*client.Client).SuspendTeammate)
}

func newTeammateResumeCmd() *cobra.Command {
	return newTeammateSuspensionCmd("resume", "Resume",
		"Let a suspended Teammate accept new work",
		`Let a suspended Teammate accept new work. Cancelled messages and missed
schedules are not replayed; send a message again if you still need an answer.

The command returns when the request is recorded.`,
		(*client.Client).ResumeTeammate)
}

func newTeammateSuspensionCmd(use, label, short, long string, apply func(*client.Client, context.Context, string, string) error) *cobra.Command {
	var uid string
	cmd := &cobra.Command{
		Use:   use + " <name>",
		Short: short,
		Long:  long,
		Args:  teammateNameArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateTeammateToken(cmd, teammateUIDFlag, uid); err != nil {
				return err
			}
			return withTeammate(cmd, args[0], uid, func(ctx context.Context, c *client.Client, uid string) error {
				if err := apply(c, ctx, args[0], uid); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s requested for %s. Check with 'orka teammate status %s'.\n", label, args[0], args[0])
				return nil
			})
		},
	}
	addTeammateUIDFlag(cmd, &uid)
	return cmd
}

func addTeammateUIDFlag(cmd *cobra.Command, uid *string) {
	cmd.Flags().StringVar(uid, teammateUIDFlag, "", "Require the Teammate to have this UID (default: its current UID)")
}

func teammateNameArg(_ *cobra.Command, args []string) error {
	if len(args) != 1 {
		return errors.New("exactly one Teammate name is required")
	}
	if len(validation.IsDNS1123Subdomain(args[0])) != 0 {
		return errors.New("the Teammate name must be a valid Kubernetes object name")
	}
	return nil
}

func validateTeammateToken(cmd *cobra.Command, flag, value string) error {
	if cmd.Flags().Changed(flag) && !teammateTokenPattern.MatchString(value) {
		return fmt.Errorf("--%s must be 1 to 128 letters, digits, '.', '_', ':' or '-', starting with a letter or digit", flag)
	}
	return nil
}

func withTeammate(cmd *cobra.Command, name, uid string, run func(context.Context, *client.Client, string) error) error {
	c, err := resolveClient(cmd, "")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if uid == "" {
		detail, err := c.GetTeammate(ctx, name)
		if err != nil {
			return err
		}
		if !teammateTokenPattern.MatchString(detail.UID) {
			return errors.New("the server returned an unusable Teammate UID")
		}
		uid = detail.UID
	}
	return run(ctx, c, uid)
}

func readTeammateMessage(cmd *cobra.Command) (string, error) {
	in := cmd.InOrStdin()
	if file, ok := in.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Type your message, then end it with Ctrl-D on a new line (Ctrl-Z and Enter on Windows).")
	}
	const longestLineBreak = 2
	data, err := io.ReadAll(io.LimitReader(in, teammateMessageMaxBytes+longestLineBreak+1))
	if err != nil {
		return "", fmt.Errorf("read the message from stdin: %w", err)
	}
	text := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	switch {
	case len(text) > teammateMessageMaxBytes:
		return "", fmt.Errorf("the message exceeds %d bytes", teammateMessageMaxBytes)
	case !utf8.ValidString(text):
		return "", errors.New("the message is not valid UTF-8 text")
	case strings.TrimSpace(text) == "":
		return "", errors.New("the message is empty; pass it on stdin")
	}
	return text, nil
}

func teammateRetryCommand(name, namespace, uid, idempotencyKey string) string {
	command := cliProgramName + " teammate send " + name
	if namespace != "" {
		command += " --" + cliNamespaceQuery + " " + namespace
	}
	return command + " --" + teammateUIDFlag + " " + uid + " --" + teammateIdempotencyKeyFlag + " " + idempotencyKey
}

func teammateSendError(err error, retryCommand string) error {
	if httpErr, ok := errors.AsType[*client.HTTPResponseError](err); ok &&
		httpErr.StatusCode < http.StatusInternalServerError && httpErr.StatusCode != http.StatusRequestTimeout {
		return err
	}
	return fmt.Errorf("%w\nThe message may already be accepted. To retry without sending it twice, pass the same message to:\n  %s", err, retryCommand)
}

func listTeammateMessages(ctx context.Context, c *client.Client, name string, opts client.ListTeammateMessagesOptions, all bool) (*client.TeammateMessagePage, error) {
	page, err := c.ListTeammateMessages(ctx, name, opts)
	if err != nil || !all {
		return page, err
	}
	seen := map[string]bool{opts.After: true}
	result := page
	for len(page.Messages) > 0 && page.Next != "" {
		if seen[page.Next] {
			return nil, errors.New("the server repeated a message cursor; the conversation could not be read completely")
		}
		seen[page.Next] = true
		opts.After = page.Next
		page, err = c.ListTeammateMessages(ctx, name, opts)
		if err != nil {
			return nil, err
		}
		result.Messages = append(result.Messages, page.Messages...)
		result.Next = page.Next
	}
	return result, nil
}

func printTeammateMessages(cmd *cobra.Command, page *client.TeammateMessagePage, uid string) error {
	if len(page.Messages) == 0 {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No messages.")
	}
	for i, message := range page.Messages {
		if i > 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
		}
		if err := printDescribe(cmd, []describeRow{
			{Label: "ID", Value: message.ID},
			{Label: "Entry", Value: message.EntryID},
			{Label: "From", Value: joinNonEmpty(message.Role, message.Kind, " / ")},
			{Label: labelCreated, Value: formatTimestamp(message.CreatedAt)},
			{Label: teammateTextLabel, Value: message.Text},
		}); err != nil {
			return err
		}
	}
	if len(page.Messages) > 0 && page.Next != "" {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Continue with --%s %s --after %s\n", teammateUIDFlag, uid, oneLine(page.Next))
	}
	return nil
}

func teammateDescribeRows(detail map[string]any) []describeRow {
	rows := []describeRow{
		{Label: labelName, Value: firstString(detail, "name")},
		{Label: labelNamespace, Value: firstString(detail, cliNamespaceQuery)},
		{Label: "UID", Value: firstString(detail, "uid")},
	}
	status := nestedMap(detail, "status")
	if conditions, ok := status["conditions"].([]any); ok {
		children := make([]describeRow, 0, len(conditions))
		for _, item := range conditions {
			condition, _ := item.(map[string]any)
			summary := joinNonEmpty(firstString(condition, "status"), firstString(condition, "reason"), " / ")
			children = append(children, describeRow{
				Label: firstString(condition, "type"),
				Value: joinNonEmpty(summary, firstString(condition, "message"), " — "),
			})
		}
		rows = append(rows, describeRow{Label: "Conditions", Children: children})
	}
	keys := make([]string, 0, len(status))
	for key := range status {
		if key != "conditions" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := scalarOrJSON(status[key])
		if key == teammateLastWakeKey {
			value = formatTimestamp(value)
		}
		rows = append(rows, describeRow{Label: key, Value: value})
	}
	return rows
}

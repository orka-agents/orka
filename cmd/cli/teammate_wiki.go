package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/orka-agents/orka/internal/cli/client"
)

const (
	teammateWikiMessageFlag   = "message"
	teammateWikiReleaseFlag   = "release"
	teammateWikiInputKind     = "message"
	teammateWikiInputRole     = "user"
	teammateWikiReplyKind     = "reply"
	teammateWikiReplyRole     = "assistant"
	teammateWikiReplyMaxBytes = 64 << 10
	teammateWikiTextMaxBytes  = 8 << 10
	teammateWikiMaxPages      = 1000
	teammateWikiMaxEntries    = 1 << 16
)

var (
	errTeammateWikiAmbiguous    = errors.New("the entry of this reply has more than one other message, so its origin is ambiguous")
	teammateWikiAudiencePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	teammateWikiPagePattern     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}\.md$`)
	teammateWikiBasePattern     = regexp.MustCompile(`^(?:[0-9a-f]{40}|empty)$`)
	teammateWikiDigestPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type teammateWikiProposal struct {
	audience, page, base, text string
}

type teammateWikiEntry struct {
	order, epoch    int64
	input, repeated bool
}

type teammateWikiEntries map[string]teammateWikiEntry

type teammateWikiExport struct {
	Namespace string `json:"namespace"`
	Teammate  string `json:"teammate"`
	UID       string `json:"uid"`
	Message   string `json:"message"`
	Audience  string `json:"audience"`
	Page      string `json:"page"`
	Base      string `json:"base"`
	Text      string `json:"text"`
}

func newTeammateWikiProposalCmd() *cobra.Command {
	var uid, messageID, release string
	cmd := &cobra.Command{
		Use:   "wiki-proposal <name>",
		Short: "Preview or release one private reply as a wiki proposal",
		Long: `Turn one reply from a Teammate you own into a wiki proposal file. The reply must
be a single JSON object with the string keys audience, page, base and text.

The reply must answer a message you sent. That message must still be retained and
belong to the same conversation epoch. Replies to scheduled and event inputs are
refused.

Without --release the command prints a private preview and the SHA256 of the
export. Text is quoted line by line, and characters outside printable ASCII are
shown as escapes. Pass that SHA256 to --release to write exactly those bytes to
stdout. The release is refused if anything in the export changed.

Nothing is published or signed.`,
		Example: `  orka teammate wiki-proposal installation --uid <uid> --message <id>
  umask 077
  orka teammate wiki-proposal installation --uid <uid> --message <id> --release <sha256> > proposal.json`,
		Args: teammateNameArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if uid == "" {
				return errors.New("--uid is required, so a proposal cannot come from a replacement Teammate")
			}
			if messageID == "" {
				return errors.New("--message is required; find the reply ID with 'orka teammate messages'")
			}
			if err := validateTeammateToken(cmd, teammateUIDFlag, uid); err != nil {
				return err
			}
			if err := validateTeammateToken(cmd, teammateWikiMessageFlag, messageID); err != nil {
				return err
			}
			releasing := cmd.Flags().Changed(teammateWikiReleaseFlag)
			if releasing && !teammateWikiDigestPattern.MatchString(release) {
				return errors.New("--release must be the 64 lowercase hex characters shown by the preview")
			}
			return withTeammate(cmd, args[0], uid, func(ctx context.Context, c *client.Client, uid string) error {
				export, err := loadTeammateWikiExport(ctx, c, args[0], uid, messageID)
				if err != nil {
					return err
				}
				output, err := json.Marshal(export)
				if err != nil {
					return errors.New("the wiki proposal could not be encoded")
				}
				sum := sha256.Sum256(output)
				digest := hex.EncodeToString(sum[:])
				if !releasing {
					return printTeammateWikiPreview(cmd.OutOrStdout(), export, digest)
				}
				if release != digest {
					return errors.New("the export does not match --release; preview it again before releasing")
				}
				if _, err := cmd.OutOrStdout().Write(output); err != nil {
					return errors.New("the export was not written completely; discard any partial file")
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&uid, teammateUIDFlag, "", "UID the Teammate must have (required)")
	cmd.Flags().StringVar(&messageID, teammateWikiMessageFlag, "", "ID of the reply to export (required)")
	cmd.Flags().StringVar(&release, teammateWikiReleaseFlag, "", "SHA256 from the preview; writes the export to stdout")
	return cmd
}

func loadTeammateWikiExport(ctx context.Context, c *client.Client, name, uid, messageID string) (*teammateWikiExport, error) {
	detail, err := c.GetTeammate(ctx, name)
	if err != nil {
		return nil, err
	}
	if detail.UID != uid {
		return nil, errors.New("the Teammate does not have the UID in --uid; check 'orka teammate status'")
	}
	if len(validation.IsDNS1123Label(detail.Namespace)) != 0 {
		return nil, errors.New("the server returned an unusable Teammate namespace")
	}
	c.Namespace = detail.Namespace
	reply, err := findTeammateWikiReply(ctx, c, name, uid, messageID)
	if err != nil {
		return nil, err
	}
	proposal, err := parseTeammateWikiProposal(reply)
	if err != nil {
		return nil, fmt.Errorf("the selected reply is not a wiki proposal: %w", err)
	}
	return &teammateWikiExport{
		Namespace: detail.Namespace, Teammate: name, UID: uid, Message: messageID,
		Audience: proposal.audience, Page: proposal.page, Base: proposal.base, Text: proposal.text,
	}, nil
}

func findTeammateWikiReply(ctx context.Context, c *client.Client, name, uid, messageID string) (string, error) {
	opts := client.ListTeammateMessagesOptions{UID: uid}
	seen := map[string]bool{"": true}
	scan := teammateWikiScan{entries: teammateWikiEntries{}}
	for range teammateWikiMaxPages {
		page, err := c.ListTeammateMessages(ctx, name, opts)
		if err != nil {
			return "", err
		}
		if len(page.Messages) == 0 && (opts.After != "" || page.Next != "") {
			return "", errors.New("the server returned an empty page during pagination")
		}
		if err := scan.checkPage(page.Messages, messageID); err != nil {
			return "", err
		}
		if page.Next == "" {
			if scan.reply.EntryID == "" {
				return "", errors.New("the message in --message is not in the retained conversation")
			}
			return scan.reply.Text, nil
		}
		if !teammateTokenPattern.MatchString(page.Next) {
			return "", errors.New("the server returned an unusable message cursor")
		}
		if seen[page.Next] {
			return "", errors.New("the server repeated a message cursor; the conversation could not be read completely")
		}
		seen[page.Next] = true
		opts.After = page.Next
	}
	return "", fmt.Errorf("could not verify the conversation in the first %d pages", teammateWikiMaxPages)
}

type teammateWikiScan struct {
	entries teammateWikiEntries
	reply   client.TeammateMessage
}

func (scan *teammateWikiScan) checkPage(messages []client.TeammateMessage, messageID string) error {
	selected := -1
	for i := range messages {
		if messages[i].ID == messageID {
			if selected >= 0 || scan.reply.EntryID != "" {
				return errors.New("the server returned more than one message with the ID in --message")
			}
			selected = i
		}
	}
	if scan.reply.EntryID == "" {
		if selected < 0 {
			return scan.entries.add(messages)
		}
		if err := scan.entries.verifyReply(messages, selected); err != nil {
			return err
		}
		scan.reply = messages[selected]
		scan.entries = nil
		messages = messages[selected+1:]
	}
	if slices.ContainsFunc(messages, func(m client.TeammateMessage) bool { return m.EntryID == scan.reply.EntryID }) {
		return errTeammateWikiAmbiguous
	}
	return nil
}

func (entries teammateWikiEntries) add(messages []client.TeammateMessage) error {
	for i := range messages {
		message := &messages[i]
		if !teammateTokenPattern.MatchString(message.EntryID) {
			continue
		}
		entry, found := entries[message.EntryID]
		switch {
		case found:
			entry.repeated = true
		case len(entries) == teammateWikiMaxEntries:
			return fmt.Errorf("the conversation before the reply has more than %d entries", teammateWikiMaxEntries)
		default:
			entry = teammateWikiEntry{
				order: message.Order, epoch: message.Epoch,
				input: message.Kind == teammateWikiInputKind && message.Role == teammateWikiInputRole,
			}
		}
		entries[message.EntryID] = entry
	}
	return nil
}

func (entries teammateWikiEntries) verifyReply(messages []client.TeammateMessage, selected int) error {
	reply := &messages[selected]
	if reply.Kind != teammateWikiReplyKind || reply.Role != teammateWikiReplyRole {
		return errors.New("the message in --message is not a reply from the Teammate")
	}
	if !teammateTokenPattern.MatchString(reply.EntryID) || reply.Epoch < 1 {
		return errors.New("the server returned a reply without a usable entry ID and epoch")
	}
	if err := entries.add(messages[:selected]); err != nil {
		return err
	}
	entry, found := entries[reply.EntryID]
	if !found {
		return errors.New("the message this reply answers is not retained before it; send the request again and use the new reply")
	}
	switch {
	case entry.repeated:
		return errTeammateWikiAmbiguous
	case !entry.input:
		return errors.New("the reply does not answer a message from the owner; replies to scheduled and event inputs cannot be exported")
	case entry.epoch != reply.Epoch:
		return errors.New("the reply and the message it answers are in different conversation epochs; send the request again and use the new reply")
	case entry.order >= reply.Order:
		return errors.New("the server returned a reply that is not ordered after the message it answers")
	}
	return nil
}

func parseTeammateWikiProposal(reply string) (*teammateWikiProposal, error) {
	if len(reply) > teammateWikiReplyMaxBytes {
		return nil, fmt.Errorf("it exceeds %d bytes", teammateWikiReplyMaxBytes)
	}
	if !utf8.ValidString(reply) || !json.Valid([]byte(reply)) {
		return nil, errors.New("it must be one JSON object and nothing else")
	}
	decoder := json.NewDecoder(strings.NewReader(reply))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return nil, errors.New("it must be one JSON object and nothing else")
	}
	var proposal teammateWikiProposal
	missing := map[string]*string{
		"audience": &proposal.audience,
		"page":     &proposal.page,
		"base":     &proposal.base,
		"text":     &proposal.text,
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, errors.New("it could not be decoded")
		}
		key, _ := token.(string)
		target, expected := missing[key]
		if !expected {
			return nil, errors.New("it has an unknown or repeated key")
		}
		delete(missing, key)
		token, err = decoder.Token()
		if err != nil {
			return nil, errors.New("it could not be decoded")
		}
		value, ok := token.(string)
		if !ok {
			return nil, errors.New("every value must be a string")
		}
		*target = value
	}
	if len(missing) != 0 {
		return nil, errors.New("it must have the keys audience, page, base and text")
	}
	return &proposal, proposal.validate()
}

func (proposal *teammateWikiProposal) validate() error {
	switch {
	case !teammateWikiAudiencePattern.MatchString(proposal.audience):
		return errors.New("audience must be 1 to 48 lowercase letters, digits or '-', starting with a letter")
	case !teammateWikiPagePattern.MatchString(proposal.page):
		return errors.New("page must be 1 to 48 lowercase letters, digits or '-', starting with a letter, followed by .md")
	case !teammateWikiBasePattern.MatchString(proposal.base):
		return errors.New("base must be 40 lowercase hex characters or the word empty")
	case strings.TrimSpace(proposal.text) == "" || len(proposal.text) > teammateWikiTextMaxBytes:
		return fmt.Errorf("text must be 1 to %d bytes", teammateWikiTextMaxBytes)
	case strings.ContainsFunc(proposal.text, forbiddenTeammateWikiRune):
		return errors.New("text has a control, format or replacement character")
	}
	return nil
}

func forbiddenTeammateWikiRune(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func printTeammateWikiPreview(w io.Writer, export *teammateWikiExport, digest string) error {
	var preview strings.Builder
	preview.WriteString("Private preview. Nothing has been released.\n\n")
	for _, field := range [][2]string{
		{"Namespace", export.Namespace},
		{"Teammate", export.Teammate},
		{"Teammate UID", export.UID},
		{"Message", export.Message},
		{"Audience", export.Audience},
		{"Page", export.Page},
		{"Base", export.Base},
	} {
		_, _ = fmt.Fprintf(&preview, "%s: %s\n", field[0], strconv.QuoteToASCII(field[1]))
	}
	_, _ = fmt.Fprintf(&preview, "%s (%d bytes):\n", teammateTextLabel, len(export.Text))
	for line := range strings.Lines(export.Text) {
		_, _ = fmt.Fprintf(&preview, "  %s\n", strconv.QuoteToASCII(line))
	}
	_, _ = fmt.Fprintf(&preview, "\nSHA256: %s\n", digest)
	_, _ = fmt.Fprintf(&preview, "To release these exact contents in a private directory, set umask 077 and redirect the output of\n  %s teammate wiki-proposal %s --%s %s --%s %s --%s %s --%s %s\n",
		cliProgramName, export.Teammate, cliNamespaceQuery, export.Namespace, teammateUIDFlag, export.UID,
		teammateWikiMessageFlag, export.Message, teammateWikiReleaseFlag, digest)
	if _, err := io.WriteString(w, preview.String()); err != nil {
		return errors.New("the preview was not written completely")
	}
	return nil
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

const (
	envOrkaNoOSC    = "ORKA_NO_OSC"
	envOSC7577Token = "OSC7577_TOKEN"

	flagTokenFile    = "token-file"
	flagTxnTokenFile = "txn-token-file"

	osc7501AppName     = "orka"
	osc7501MaxIDLen    = 128
	osc7501MaxSegLen   = 32
	osc7501MaxSegDepth = 8
	osc7501MaxTitleLen = 192
	osc7501MaxMsgLen   = 2048
	osc7501MaxSeqBytes = 4096
	osc7577MaxSeqBytes = 4096
	osc7577MinTokenLen = 22
	osc7577MaxTokenLen = 64

	oscStateIdle    = "idle"
	oscStateWorking = "working"
	oscStateDone    = "done"
	oscStateBlocked = "blocked"
	oscStateError   = "error"
	oscStateClear   = "clear"

	oscBlockedPermission = "permission"
	oscBlockedQuestion   = "question"
	oscBlockedAuth       = "auth"
)

var (
	oscNowFunc        = time.Now
	oscPIDFunc        = os.Getpid
	oscGetwdFunc      = os.Getwd
	oscExecutableFunc = os.Executable
	oscGetenvFunc     = os.Getenv
	oscTTYCheck       = isTTYCheck
)

type oscStatusReport struct {
	State    string
	ID       string
	Kind     string
	Progress *int
	App      string
	Title    string
	Msg      string
}

type terminalOSC struct {
	w       io.Writer
	enabled bool
}

func newTerminalOSC(w io.Writer) *terminalOSC {
	if w == nil || !oscEnabledForWriter(w) {
		return &terminalOSC{}
	}
	return &terminalOSC{w: w, enabled: true}
}

func oscEnabledForWriter(w io.Writer) bool {
	if strings.TrimSpace(oscGetenvFunc(envOrkaNoOSC)) != "" {
		return false
	}
	return oscTTYCheck(w)
}

func (o *terminalOSC) Enabled() bool {
	return o != nil && o.enabled && o.w != nil
}

func (o *terminalOSC) ReportStatus(r oscStatusReport) {
	if !o.Enabled() {
		return
	}
	seq, ok := formatOSC7501(r)
	if !ok {
		return
	}
	_, _ = io.WriteString(o.w, seq)
}

func (o *terminalOSC) ClearStatus(id string) {
	o.ReportStatus(oscStatusReport{State: oscStateClear, ID: id})
}

func (o *terminalOSC) ReportResume(argv []string) {
	if !o.Enabled() {
		return
	}
	token := oscGetenvFunc(envOSC7577Token)
	if !validOSC7577Token(token) {
		return
	}
	cwd, err := oscGetwdFunc()
	if err != nil {
		cwd = ""
	}
	seq, ok := formatOSC7577(oscPIDFunc(), oscNowFunc().Unix(), argv, cwd, token)
	if !ok {
		return
	}
	_, _ = io.WriteString(o.w, seq)
}

func (o *terminalOSC) ClearResume() {
	if !o.Enabled() {
		return
	}
	token := oscGetenvFunc(envOSC7577Token)
	if !validOSC7577Token(token) {
		return
	}
	seq, ok := formatOSC7577Clear(oscPIDFunc(), oscNowFunc().Unix(), token)
	if !ok {
		return
	}
	_, _ = io.WriteString(o.w, seq)
}

func formatOSC7501(r oscStatusReport) (string, bool) {
	switch r.State {
	case oscStateIdle, oscStateWorking, oscStateDone, oscStateBlocked, oscStateError, oscStateClear:
	default:
		return "", false
	}

	var pairs []string
	pairs = append(pairs, "state="+r.State)

	if r.ID != "" {
		sanitizedID := sanitizeOSC7501ID(r.ID)
		if sanitizedID == "" {
			return "", false
		}
		pairs = append(pairs, "id="+sanitizedID)
	}

	if r.State != oscStateClear {
		app := r.App
		if app == "" {
			app = osc7501AppName
		}
		if sanitizedApp := sanitizeOSC7501Segment(app); sanitizedApp != "" {
			pairs = append(pairs, "app="+sanitizedApp)
		}

		if r.State == oscStateBlocked {
			switch r.Kind {
			case oscBlockedPermission, oscBlockedQuestion, oscBlockedAuth:
				pairs = append(pairs, "kind="+r.Kind)
			}
		}

		if (r.State == oscStateWorking || r.State == oscStateBlocked) && r.Progress != nil {
			p := *r.Progress
			if p >= 0 && p <= 100 {
				pairs = append(pairs, "progress="+strconv.Itoa(p))
			}
		}

		if title := sanitizeOSCText(r.Title, osc7501MaxTitleLen); title != "" {
			pairs = append(pairs, "title="+base64.StdEncoding.EncodeToString([]byte(title)))
		}

		if msg := sanitizeOSCText(r.Msg, osc7501MaxMsgLen); msg != "" {
			pairs = append(pairs, "msg="+base64.StdEncoding.EncodeToString([]byte(msg)))
		}
	}

	seq := "\x1b]7501;" + strings.Join(pairs, ":") + "\x1b\\"
	if len(seq) > osc7501MaxSeqBytes {
		return "", false
	}
	return seq, true
}

func sanitizeOSC7501ID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "/")
	if len(parts) > osc7501MaxSegDepth {
		parts = parts[:osc7501MaxSegDepth]
	}
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		seg := sanitizeOSC7501Segment(part)
		if seg == "" {
			continue
		}
		clean = append(clean, seg)
	}
	if len(clean) == 0 {
		return ""
	}
	joined := strings.Join(clean, "/")
	for len(joined) > osc7501MaxIDLen && len(clean) > 1 {
		clean = clean[:len(clean)-1]
		joined = strings.Join(clean, "/")
	}
	if len(joined) > osc7501MaxIDLen {
		joined = joined[:osc7501MaxIDLen]
	}
	return joined
}

func sanitizeOSC7501Segment(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '+' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), "-")
	if len(clean) <= osc7501MaxSegLen {
		return clean
	}
	sum := sha256.Sum256([]byte(raw))
	suffix := hex.EncodeToString(sum[:4])
	prefix := strings.TrimRight(clean[:osc7501MaxSegLen-len(suffix)-1], "-")
	if prefix == "" {
		return suffix
	}
	return prefix + "-" + suffix
}

func sanitizeOSCText(raw string, maxBytes int) string {
	if raw == "" || maxBytes <= 0 {
		return ""
	}
	var b strings.Builder
	prevSpace := true
	for _, r := range raw {
		if r == utf8.RuneError {
			continue
		}
		if r == '\n' || r == '\r' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
			continue
		}
		if r == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		b.WriteRune(r)
	}
	text := strings.TrimSpace(b.String())
	if len(text) <= maxBytes {
		return text
	}
	truncated := text[:maxBytes]
	for len(truncated) > 0 && !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return strings.TrimSpace(truncated)
}

func isOSC7577TokenByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func validOSC7577Token(token string) bool {
	if len(token) < osc7577MinTokenLen || len(token) > osc7577MaxTokenLen {
		return false
	}
	for i := 0; i < len(token); i++ {
		if !isOSC7577TokenByte(token[i]) {
			return false
		}
	}
	return true
}

func validOSC7577Text(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
			return false
		}
	}
	return true
}

func validOSC7577Program(prog string) bool {
	if prog == "" || strings.HasPrefix(prog, "-") || !validOSC7577Text(prog) {
		return false
	}
	if strings.ContainsRune(prog, '/') || strings.ContainsRune(prog, '\\') {
		return filepath.IsAbs(prog)
	}
	return true
}

func computeOSC7577MAC(bodyWithoutMAC, token string) string {
	sum := sha256.Sum256([]byte(bodyWithoutMAC + ":" + token))
	return hex.EncodeToString(sum[:])
}

func formatOSC7577(pid int, unixSec int64, argv []string, cwd, token string) (string, bool) {
	if pid <= 0 || unixSec <= 0 || len(argv) == 0 || !validOSC7577Token(token) {
		return "", false
	}
	if !validOSC7577Program(argv[0]) {
		return "", false
	}
	encodedArgs := make([]string, len(argv))
	for i, arg := range argv {
		if !validOSC7577Text(arg) {
			return "", false
		}
		encodedArgs[i] = base64.StdEncoding.EncodeToString([]byte(arg))
	}
	pairs := []string{
		"pid=" + strconv.Itoa(pid),
		"time=" + strconv.FormatInt(unixSec, 10),
		"argv=" + strings.Join(encodedArgs, ","),
	}
	if cwd != "" && filepath.IsAbs(cwd) && validOSC7577Text(cwd) {
		pairs = append(pairs, "cwd="+base64.StdEncoding.EncodeToString([]byte(cwd)))
	}
	body := strings.Join(pairs, ":")
	mac := computeOSC7577MAC(body, token)
	seq := fmt.Sprintf("\x1b]7577;%s:mac=%s\x1b\\", body, mac)
	if len(seq) > osc7577MaxSeqBytes {
		return "", false
	}
	return seq, true
}

func formatOSC7577Clear(pid int, unixSec int64, token string) (string, bool) {
	if pid <= 0 || unixSec <= 0 || !validOSC7577Token(token) {
		return "", false
	}
	body := fmt.Sprintf("pid=%d:time=%d:clear=1", pid, unixSec)
	mac := computeOSC7577MAC(body, token)
	return fmt.Sprintf("\x1b]7577;%s:mac=%s\x1b\\", body, mac), true
}

func resumeProgramName() string {
	if len(os.Args) > 0 {
		prog := strings.TrimSpace(os.Args[0])
		if prog != "" {
			if filepath.IsAbs(prog) && validOSC7577Program(prog) {
				return prog
			}
			if !strings.ContainsRune(prog, '/') && !strings.ContainsRune(prog, '\\') && validOSC7577Program(prog) {
				return prog
			}
			if exe, err := oscExecutableFunc(); err == nil && filepath.IsAbs(exe) && validOSC7577Program(exe) {
				return exe
			}
		}
	}
	return cliProgramName
}

func hasSensitiveResumeFlags(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	for _, name := range []string{"token", "txn-token"} {
		if v, _ := cmd.Flags().GetString(name); strings.TrimSpace(v) != "" {
			return true
		}
	}
	for _, name := range []string{flagTokenFile, flagTxnTokenFile} {
		if v, _ := cmd.Flags().GetString(name); readsStdin(strings.TrimSpace(v)) {
			return true
		}
	}
	return false
}

func appendSafeGlobalResumeFlags(cmd *cobra.Command, argv []string) []string {
	if cmd == nil {
		return argv
	}
	server := ""
	if cmd.Flags().Changed("server") {
		server, _ = cmd.Flags().GetString("server")
	} else {
		server = strings.TrimSpace(oscGetenvFunc(envServer))
	}
	if server != "" {
		argv = append(argv, "--server", server)
	}
	ns := ""
	if cmd.Flags().Changed("namespace") {
		ns, _ = cmd.Flags().GetString("namespace")
	} else {
		ns = strings.TrimSpace(oscGetenvFunc(envNamespace))
	}
	if ns != "" {
		argv = append(argv, "--namespace", ns)
	}
	for _, flagName := range []string{"kubeconfig", flagTokenFile, flagTxnTokenFile} {
		if cmd.Flags().Changed(flagName) {
			if val, err := cmd.Flags().GetString(flagName); err == nil {
				val = strings.TrimSpace(val)
				if val != "" && !readsStdin(val) {
					argv = append(argv, "--"+flagName, val)
				}
			}
		}
	}
	return argv
}

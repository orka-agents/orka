package remediation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	pv "github.com/orka-agents/orka/internal/patchverification"
)

const maxProposalBytes = 256 << 10

type ProposedFile struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Executable bool   `json:"executable"`
}

type CheckProposal struct {
	Scope               []string                    `json:"scope"`
	Gaps                []string                    `json:"gaps"`
	Requirements        []pv.EnvironmentRequirement `json:"requirements"`
	BuildCommand        []string                    `json:"buildCommand,omitempty"`
	BuildTimeoutSeconds int                         `json:"buildTimeoutSeconds,omitempty"`
	Files               []ProposedFile              `json:"files"`
	Checks              []pv.Check                  `json:"checks"`
	Services            []pv.Service                `json:"services"`
}

type PatchProposal struct {
	Summary         string              `json:"summary"`
	Patch           string              `json:"patch"`
	Edits           []SourceEdit        `json:"edits,omitempty"`
	DeclaredChanges []pv.DeclaredChange `json:"declaredChanges"`
	Limitations     []string            `json:"limitations"`
}

type SourceEdit struct {
	Path        string `json:"path"`
	Old         string `json:"old"`
	New         string `json:"new"`
	Occurrences *int   `json:"occurrences,omitempty"`
}

const MaxEditOccurrences = 16

func decodeProposal(raw string, destination any) error {
	content := []byte(raw)
	if len(content) == 0 || len(content) > maxProposalBytes || !utf8.Valid(content) {
		return errors.New("agent proposal is empty, oversized, or not UTF-8")
	}
	if err := uniqueProposalJSON(json.NewDecoder(bytes.NewReader(content)), 0); err != nil {
		return errors.New("agent proposal must be one JSON object without duplicate fields")
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return errors.New("agent proposal does not match the required schema")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("agent proposal contains trailing data")
	}
	return nil
}

func uniqueProposalJSON(decoder *json.Decoder, depth int) error {
	if depth > 20 {
		return errors.New("proposal nesting limit exceeded")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, container := token.(json.Delim)
	if !container {
		if depth == 0 {
			return errors.New("proposal must be an object")
		}
		return nil
	}
	if depth == 0 && delim != '{' {
		return errors.New("proposal must be an object")
	}
	keys := make(map[string]bool)
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || keys[strings.ToLower(name)] {
				return errors.New("duplicate proposal key")
			}
			keys[strings.ToLower(name)] = true
		}
		if err := uniqueProposalJSON(decoder, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func DecodeCheckProposal(raw string) (CheckProposal, error) {
	var proposal CheckProposal
	if err := decodeProposal(raw, &proposal); err != nil {
		return proposal, err
	}
	if len(proposal.Scope) == 0 || len(proposal.Scope) > 100 || len(proposal.Gaps) > 100 ||
		len(proposal.Requirements) > 32 || len(proposal.Files) > pv.MaxFrozenFiles ||
		len(proposal.Checks) == 0 || len(proposal.Checks) > 100 || len(proposal.Services) > pv.MaxServices {
		return proposal, errors.New("check proposal is incomplete or exceeds its bounds")
	}
	return proposal, validateSourceCheckProposal(proposal)
}

func validateSourceCheckProposal(proposal CheckProposal) error {
	if len(proposal.Files) == 0 {
		return errors.New("source-harness checks require frozen executable files")
	}
	files := make(map[string]bool)
	for _, file := range proposal.Files {
		if file.Path == "" || path.IsAbs(file.Path) || path.Clean(file.Path) != file.Path ||
			file.Path == "." || file.Path == ".." || strings.HasPrefix(file.Path, "../") ||
			strings.ContainsAny(file.Path, "\\\x00\r\n") || len(file.Path) > 255 {
			return errors.New("check proposal contains an unsafe file path")
		}
		if _, found := files[file.Path]; found {
			return errors.New("check proposal contains duplicate files")
		}
		files[file.Path] = file.Executable
	}
	if len(proposal.BuildCommand) == 0 {
		if proposal.BuildTimeoutSeconds != 0 {
			return errors.New("buildTimeoutSeconds requires buildCommand")
		}
	} else if len(proposal.BuildCommand) > 128 || proposal.BuildTimeoutSeconds < 0 || proposal.BuildTimeoutSeconds > 1200 {
		return errors.New("buildCommand or buildTimeoutSeconds exceeds its bounds")
	}
	commands := make([][]string, 0, len(proposal.Checks)+len(proposal.Services)+1)
	if len(proposal.BuildCommand) > 0 {
		commands = append(commands, proposal.BuildCommand)
	}
	httpCount := 0
	for _, check := range proposal.Checks {
		if check.HTTP != nil {
			httpCount++
			commands = append(commands, check.HTTP.ServerCommand)
		} else {
			commands = append(commands, check.Command)
		}
	}
	if httpCount != 0 && httpCount != len(proposal.Checks) {
		return errors.New("checks cannot mix HTTP and command execution contracts")
	}
	for _, service := range proposal.Services {
		commands = append(commands, service.Command)
	}
	for _, command := range commands {
		if len(command) == 0 || !strings.HasPrefix(command[0], "/checks/") ||
			path.Clean(command[0]) != command[0] || !files[strings.TrimPrefix(command[0], "/checks/")] {
			return errors.New("check commands must use executable frozen files under /checks")
		}
	}
	return nil
}

func DecodePatchProposal(raw string) (PatchProposal, error) {
	var proposal PatchProposal
	if err := decodeProposal(raw, &proposal); err != nil {
		return proposal, err
	}
	if strings.TrimSpace(proposal.Summary) == "" || len(proposal.Summary) > 16384 ||
		(proposal.Patch == "") == (len(proposal.Edits) == 0) || strings.ContainsRune(proposal.Patch, '\x00') ||
		len(proposal.DeclaredChanges) == 0 || len(proposal.DeclaredChanges) > 100 || len(proposal.Limitations) > 100 {
		return proposal, errors.New("patch proposal must contain a bounded summary, Git diff, and declared changes")
	}
	if proposal.Patch != "" && !strings.HasPrefix(proposal.Patch, "diff --git ") {
		return proposal, errors.New("candidate patch must be a Git unified diff")
	}
	if len(proposal.Edits) > 64 {
		return proposal, errors.New("candidate edit count exceeds its limit")
	}
	for index, edit := range proposal.Edits {
		if edit.Old == "" || edit.Old == edit.New || edit.Path == "" || path.IsAbs(edit.Path) ||
			path.Clean(edit.Path) != edit.Path || edit.Path == ".." || strings.HasPrefix(edit.Path, "../") ||
			strings.ContainsAny(edit.Path, "\\\x00\r\n") {
			return proposal, fmt.Errorf("candidate edit %d must change exact source text in a safe relative file; empty and unchanged edits are forbidden", index)
		}
		if edit.Occurrences != nil && (*edit.Occurrences < 1 || *edit.Occurrences > MaxEditOccurrences) {
			return proposal, fmt.Errorf("candidate edit %d occurrences must be between 1 and %d", index, MaxEditOccurrences)
		}
	}
	return proposal, nil
}

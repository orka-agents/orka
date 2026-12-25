package publisher

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/workspacedelta"
)

const (
	payloadHashBatch   = 512
	maxObjectLineBytes = 65
)

type treeEntry struct {
	kind workspacedelta.EntryKind
	mode string
	oid  string
}

//nolint:gocyclo // Prepare keeps the ordered durable security boundary explicit.
func (p *Publisher) Prepare(ctx context.Context, request PrepareRequest) (PreparedPublication, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := validatePrepareRequest(request); err != nil {
		return PreparedPublication{}, err
	}
	requestDigest, err := prepareRequestDigest(request)
	if err != nil {
		return PreparedPublication{}, err
	}
	publicationDirectory, err := p.ensurePublicationDirectory(request.PublicationID, request.PublicationGeneration)
	if err != nil {
		return PreparedPublication{}, err
	}
	metadataPath := filepath.Join(publicationDirectory, preparedMetadataName)
	if prepared, found, err := p.replayPrepared(request, metadataPath, requestDigest); err != nil || found {
		return prepared, err
	}
	delta, err := parseDeltaArtifact(request.DeltaArtifact, request.DeltaArtifactDigest, p.maxDeltaBytes)
	if err != nil {
		return PreparedPublication{}, err
	}
	delta, err = delta.withRelativeRoot(request.RelativeRoot)
	if err != nil {
		return PreparedPublication{}, err
	}
	if err := ctx.Err(); err != nil {
		return PreparedPublication{}, err
	}
	box, err := p.newSandbox("prepare")
	if err != nil {
		return PreparedPublication{}, err
	}
	defer box.Close() //nolint:errcheck
	repositoryPath := filepath.Join(box.root, "source.git")
	if err := p.fetchVerifiedBaseline(ctx, box, repositoryPath, request); err != nil {
		return PreparedPublication{}, err
	}
	treeOID, err := p.writePublicationTree(ctx, box, repositoryPath, delta, request)
	if err != nil {
		return PreparedPublication{}, err
	}
	commitOID, err := p.createVerifiedCommit(ctx, box, repositoryPath, treeOID, request)
	if err != nil {
		return PreparedPublication{}, err
	}
	bundleRef, bundleBytes, err := p.createVerifiedBundle(ctx, box, repositoryPath, commitOID, request)
	if err != nil {
		return PreparedPublication{}, err
	}
	bundlePath := filepath.Join(publicationDirectory, bundleFileName)
	if err := writeDurableFile(bundlePath, bundleBytes, 0o600); err != nil {
		return PreparedPublication{}, fmt.Errorf("persist durable Git bundle: %w", err)
	}
	prepared := PreparedPublication{
		PublicationID: request.PublicationID, PublicationGeneration: request.PublicationGeneration,
		OperationID: request.OperationID, RequestDigest: requestDigest,
		Source: request.Source, SourceRef: request.SourceRef, Target: request.Target, TargetRef: request.TargetRef,
		BranchClaimGeneration: request.BranchClaimGeneration, BaselineOID: request.BaselineOID, Merge: request.Merge,
		RemoteBefore: request.RemoteBefore, DeltaArtifactDigest: request.DeltaArtifactDigest,
		RelativeRoot:   request.RelativeRoot,
		ManifestDigest: delta.manifestDigest, TreeOID: treeOID, CommitOID: commitOID,
		BundleDigest: digestBytes(bundleBytes), BundleSize: int64(len(bundleBytes)), BundleRef: bundleRef, BundlePath: bundlePath,
		CommitMessage: request.CommitMessage, CommitTimestamp: request.CommitTimestamp,
	}
	if err := writeCanonicalDurable(metadataPath, prepared); err != nil {
		return PreparedPublication{}, fmt.Errorf("persist prepared publication receipt: %w", err)
	}
	return prepared, nil
}

func (p *Publisher) replayPrepared(request PrepareRequest, metadataPath, requestDigest string) (PreparedPublication, bool, error) {
	if _, statErr := os.Stat(metadataPath); statErr == nil {
		prepared, loadErr := p.loadPrepared(request.PublicationID)
		if loadErr != nil {
			return PreparedPublication{}, false, loadErr
		}
		if prepared.RequestDigest != requestDigest {
			return PreparedPublication{}, false, operationError(ErrIdempotencyConflict, "prepare publication", "publication ID already has a different prepared request digest", nil)
		}
		prepared.OperationID = request.OperationID
		return prepared, true, nil
	} else if !os.IsNotExist(statErr) {
		return PreparedPublication{}, false, statErr
	}
	return PreparedPublication{}, false, nil
}

func (p *Publisher) fetchVerifiedBaseline(ctx context.Context, box *sandbox, repositoryPath string, request PrepareRequest) error {
	if err := p.initBare(ctx, box, repositoryPath, request.BaselineOID); err != nil {
		return fmt.Errorf("initialize fresh source clone: %w", err)
	}
	if request.Merge == nil || request.SourceRef != request.BaselineOID {
		observed, err := p.observeSource(ctx, box, request.Source, request.SourceRef)
		if err != nil {
			return operationError(ErrSourceMoved, "observe source ref", "remote baseline could not be established", err)
		}
		if observed.Absent || observed.OID != request.BaselineOID {
			return operationError(ErrSourceMoved, "observe source ref", fmt.Sprintf("expected %s, observed %s", request.BaselineOID, formatRemoteRef(observed)), nil)
		}
	}
	if err := p.fetchRepository(ctx, box, repositoryPath, request.Merge, request.Source.URL, request.SourceRef+":refs/orka/source"); err != nil {
		if request.Merge != nil {
			return fmt.Errorf("fetch merge head: %w", err)
		}
		return operationError(ErrSourceMoved, "fetch exact source baseline", "", err)
	}
	fetched, err := p.revParse(ctx, box, repositoryPath, "refs/orka/source^{commit}")
	if request.Merge != nil && err != nil {
		return fmt.Errorf("verify fetched merge head: %w", err)
	}
	if err != nil || fetched != request.BaselineOID {
		return operationError(ErrSourceMoved, "verify fetched source baseline", fmt.Sprintf("expected %s, fetched %s", request.BaselineOID, fetched), err)
	}
	if err := p.fsckCommit(ctx, box, repositoryPath, request.BaselineOID); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if gitExitCode(err) < 1 {
			return fmt.Errorf("verify fetched source objects: %w", err)
		}
		return operationError(ErrPreparedArtifactCorrupt, "verify fetched source objects", "strict fsck failed", err)
	}
	return nil
}

func (p *Publisher) writePublicationTree(ctx context.Context, box *sandbox, repositoryPath string, delta parsedDelta, request PrepareRequest) (string, error) {
	baselineTreeOID, err := p.revParse(ctx, box, repositoryPath, request.BaselineOID+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve baseline tree: %w", err)
	}
	baseline, err := p.readTree(ctx, box, repositoryPath, request.BaselineOID)
	if err != nil {
		return "", err
	}
	if err := validateDeltaAgainstBaseline(delta, baseline); err != nil {
		return "", err
	}
	indexPath := filepath.Join(box.root, "publication.index")
	indexEnv := map[string]string{"GIT_INDEX_FILE": indexPath}
	if _, err := p.runGit(ctx, box, box.root, indexEnv, nil, "--git-dir="+repositoryPath, "read-tree", request.BaselineOID+"^{tree}"); err != nil {
		return "", fmt.Errorf("seed clean publication index: %w", err)
	}
	if err := p.applyDelta(ctx, box, repositoryPath, indexEnv, delta, baseline); err != nil {
		return "", err
	}
	written, err := p.runGit(ctx, box, box.root, indexEnv, nil, "--git-dir="+repositoryPath, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write deterministic publication tree: %w", err)
	}
	treeOID := strings.TrimSpace(written.stdout)
	if err := validateObjectID("prepared tree", treeOID); err != nil {
		return "", err
	}
	if request.Merge != nil {
		if err := p.checkMergeTree(ctx, box, repositoryPath, request, treeOID); err != nil {
			return "", err
		}
	} else if treeOID == baselineTreeOID {
		return "", rejectDelta(ErrUnsupportedDelta, DeltaRejectionNoTreeChange, "prepare publication", "delta does not change the Git tree (for example, it only changes empty directories)", nil)
	}
	return treeOID, nil
}

func (p *Publisher) createVerifiedCommit(ctx context.Context, box *sandbox, repositoryPath, treeOID string, request PrepareRequest) (string, error) {
	authorName, authorEmail, err := ValidateCommitIdentity(request.CommitAuthorName, request.CommitAuthorEmail)
	if err != nil {
		return "", err
	}
	var commitOID string
	if len(request.SigningKey) > 0 {
		commitOID, err = p.createSignedCommit(ctx, box, repositoryPath, treeOID, authorName, authorEmail, request)
		if err != nil {
			return "", err
		}
	} else {
		commitEnv := map[string]string{
			"GIT_AUTHOR_NAME":     authorName,
			"GIT_AUTHOR_EMAIL":    authorEmail,
			"GIT_AUTHOR_DATE":     gitDate(request.CommitTimestamp),
			"GIT_COMMITTER_NAME":  authorName,
			"GIT_COMMITTER_EMAIL": authorEmail,
			"GIT_COMMITTER_DATE":  gitDate(request.CommitTimestamp),
		}
		args := []string{"--git-dir=" + repositoryPath, "commit-tree", treeOID}
		for _, parent := range request.parents() {
			args = append(args, "-p", parent)
		}
		committed, commitErr := p.runGit(ctx, box, box.root, commitEnv, []byte(request.CommitMessage), append(args, "-F", "-")...)
		if commitErr != nil {
			return "", fmt.Errorf("create deterministic Orka commit: %w", commitErr)
		}
		commitOID = strings.TrimSpace(committed.stdout)
	}
	if err := validateObjectID("prepared commit", commitOID); err != nil {
		return "", err
	}
	if err := p.verifyPreparedCommit(ctx, box, repositoryPath, commitOID, treeOID, authorName, authorEmail, request); err != nil {
		return "", err
	}
	return commitOID, nil
}

func (p *Publisher) createSignedCommit(ctx context.Context, box *sandbox, repositoryPath, treeOID, authorName, authorEmail string, request PrepareRequest) (string, error) {
	signer, fingerprint, signErr := ParseSSHSigningKey(request.SigningKey)
	if signErr != nil {
		return "", signErr
	}
	if request.SigningKeyFingerprint != "" && request.SigningKeyFingerprint != fingerprint {
		return "", invalid("commit signing key", "signing key fingerprint does not match private key")
	}
	commitDate := gitCommitObjectDate(request.CommitTimestamp)
	unsignedPayload := buildUnsignedCommitObject(treeOID, request.parents(), authorName, authorEmail, commitDate, request.CommitMessage)
	armoredSig, signErr := SignGitCommitPayload(signer, unsignedPayload)
	if signErr != nil {
		return "", fmt.Errorf("sign deterministic Orka commit: %w", signErr)
	}
	if verifyErr := VerifyGitCommitSignature(signer.PublicKey(), unsignedPayload, armoredSig); verifyErr != nil {
		return "", operationError(ErrPreparedArtifactCorrupt, "verify prepared commit signature", "", verifyErr)
	}
	signedPayload := buildSignedCommitObject(treeOID, request.parents(), authorName, authorEmail, commitDate, armoredSig, request.CommitMessage)
	committed, hashErr := p.runGit(ctx, box, box.root, nil, signedPayload, "--git-dir="+repositoryPath, "hash-object", "-t", "commit", "-w", "--stdin")
	if hashErr != nil {
		return "", fmt.Errorf("create signed deterministic Orka commit: %w", hashErr)
	}
	return strings.TrimSpace(committed.stdout), nil
}

func (p *Publisher) createVerifiedBundle(ctx context.Context, box *sandbox, repositoryPath, commitOID string, request PrepareRequest) (string, []byte, error) {
	bundleRef := "refs/orka/publications/" + strings.TrimPrefix(digestBytes([]byte(request.PublicationID)), DigestPrefix)
	if _, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+repositoryPath, "update-ref", bundleRef, commitOID, strings.Repeat("0", len(commitOID))); err != nil {
		return "", nil, fmt.Errorf("create immutable bundle ref: %w", err)
	}
	temporaryBundle := filepath.Join(box.root, bundleFileName)
	if _, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+repositoryPath, "bundle", "create", "--version=3", temporaryBundle, bundleRef); err != nil {
		return "", nil, fmt.Errorf("create durable Git bundle: %w", err)
	}
	bundleBytes, err := readBoundedFile(temporaryBundle, p.maxBundleBytes)
	if err != nil {
		return "", nil, operationError(ErrPreparedArtifactCorrupt, "read prepared Git bundle", "", err)
	}
	if err := p.verifyBundle(ctx, box, temporaryBundle, commitOID, bundleRef, request.Merge); err != nil {
		return "", nil, err
	}
	return bundleRef, bundleBytes, nil
}

func validatePrepareRequest(request PrepareRequest) error {
	if err := validateIdentifier("publication ID", request.PublicationID); err != nil {
		return err
	}
	if request.PublicationGeneration < 1 || request.BranchClaimGeneration < 1 {
		return invalid("publication generation", "publication and branch claim generations must be at least 1")
	}
	if err := validateIdentifier("operation ID", request.OperationID); err != nil {
		return err
	}
	if err := validateRepository(request.Source); err != nil {
		return err
	}
	if err := validateRepository(request.Target); err != nil {
		return err
	}
	if err := validateSourceRef(request.SourceRef); err != nil {
		return err
	}
	if err := validateBranchRef(request.TargetRef); err != nil {
		return err
	}
	if err := validateObjectID("baseline", request.BaselineOID); err != nil {
		return err
	}
	if err := validateSourceRefBaseline(request.SourceRef, request.BaselineOID); err != nil {
		return err
	}
	if err := validateRemoteRef("remote before", request.RemoteBefore); err != nil {
		return err
	}
	if request.RemoteBefore.OID != "" && len(request.RemoteBefore.OID) != len(request.BaselineOID) {
		return invalid("remote before", "object format differs from source baseline")
	}
	if err := request.validateMerge(); err != nil {
		return err
	}
	if err := validateDigest("workspace delta digest", request.DeltaArtifactDigest); err != nil {
		return err
	}
	if len(request.DeltaArtifact) == 0 {
		return invalid("workspace delta", "artifact must not be empty")
	}
	if request.RelativeRoot != "" && request.RelativeRoot != "." {
		if len(request.RelativeRoot) > maxRelativeRootBytes {
			return invalid("workspace relative root", "must be at most %d bytes", maxRelativeRootBytes)
		}
		if err := validateWorkspacePath(request.RelativeRoot); err != nil {
			return invalid("workspace relative root", "must be a canonical relative path")
		}
	}
	if err := validatePrepareCommitFields(request); err != nil {
		return err
	}
	return nil
}

func validatePrepareCommitFields(request PrepareRequest) error {
	if request.CommitMessage == "" || len(request.CommitMessage) > 4096 || !utf8.ValidString(request.CommitMessage) ||
		strings.ContainsRune(request.CommitMessage, 0) || strings.Contains(request.CommitMessage, "\r") || !strings.HasSuffix(request.CommitMessage, "\n") {
		return invalid("commit message", "must be non-empty UTF-8, at most 4096 bytes, contain no NUL/CR, and end with newline")
	}
	if request.CommitTimestamp.Location() != time.UTC || request.CommitTimestamp.Nanosecond() != 0 || request.CommitTimestamp.IsZero() {
		return invalid("commit timestamp", "must be a non-zero whole-second UTC timestamp")
	}
	if _, _, err := ValidateCommitIdentity(request.CommitAuthorName, request.CommitAuthorEmail); err != nil {
		return err
	}
	if len(request.SigningKey) == 0 {
		if request.SigningKeyFingerprint != "" {
			return invalid("commit signing key", "signing key fingerprint requires a signing key")
		}
		return nil
	}
	_, fingerprint, err := ParseSSHSigningKey(request.SigningKey)
	if err != nil {
		return err
	}
	if request.SigningKeyFingerprint != "" && request.SigningKeyFingerprint != fingerprint {
		return invalid("commit signing key", "signing key fingerprint does not match private key")
	}
	return nil
}

func prepareRequestDigest(request PrepareRequest) (string, error) {
	authorName, authorEmail, err := ValidateCommitIdentity(request.CommitAuthorName, request.CommitAuthorEmail)
	if err != nil {
		return "", err
	}
	fingerprint := request.SigningKeyFingerprint
	if fingerprint == "" && len(request.SigningKey) > 0 {
		fingerprint, err = SSHSigningKeyFingerprint(request.SigningKey)
		if err != nil {
			return "", err
		}
	}
	return digestCanonical(struct {
		Domain                string     `json:"domain"`
		PublicationID         string     `json:"publicationId"`
		PublicationGeneration int64      `json:"publicationGeneration"`
		Source                Repository `json:"source"`
		SourceRef             string     `json:"sourceRef"`
		Target                Repository `json:"target"`
		TargetRef             string     `json:"targetRef"`
		BranchClaimGeneration int64      `json:"branchClaimGeneration"`
		BaselineOID           string     `json:"baselineOid"`
		Merge                 *BaseMerge `json:"merge,omitempty"`
		DeliberateEdits       []string   `json:"deliberateEdits,omitempty"`
		RemoteBefore          RemoteRef  `json:"remoteBefore"`
		DeltaArtifactDigest   string     `json:"deltaArtifactDigest"`
		RelativeRoot          string     `json:"relativeRoot,omitempty"`
		CommitAuthorName      string     `json:"commitAuthorName"`
		CommitAuthorEmail     string     `json:"commitAuthorEmail"`
		CommitMessage         string     `json:"commitMessage"`
		CommitTimestamp       time.Time  `json:"commitTimestamp"`
		SigningKeyFingerprint string     `json:"signingKeyFingerprint,omitempty"`
	}{
		Domain: "orka.publisher.prepare.v1", PublicationID: request.PublicationID,
		PublicationGeneration: request.PublicationGeneration, Source: request.Source, SourceRef: request.SourceRef,
		Target: request.Target, TargetRef: request.TargetRef, BranchClaimGeneration: request.BranchClaimGeneration,
		BaselineOID: request.BaselineOID, RemoteBefore: request.RemoteBefore, Merge: request.Merge, DeliberateEdits: request.DeliberateEdits,
		DeltaArtifactDigest: request.DeltaArtifactDigest, RelativeRoot: request.RelativeRoot, CommitAuthorName: authorName,
		CommitAuthorEmail: authorEmail, CommitMessage: request.CommitMessage, CommitTimestamp: request.CommitTimestamp,
		SigningKeyFingerprint: fingerprint,
	})
}

func (p *Publisher) readTree(ctx context.Context, box *sandbox, repositoryPath, revision string) (map[string]treeEntry, error) {
	result, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+repositoryPath, "ls-tree", "-r", "-t", "-z", "--full-tree", revision+"^{tree}")
	if err != nil {
		return nil, fmt.Errorf("inspect trusted baseline tree: %w", err)
	}
	entries := make(map[string]treeEntry)
	for record := range bytes.SplitSeq([]byte(result.stdout), []byte{0}) {
		if len(record) == 0 {
			continue
		}
		parts := bytes.SplitN(record, []byte{'\t'}, 2)
		if len(parts) != 2 {
			return nil, operationError(ErrPreparedArtifactCorrupt, "inspect trusted baseline tree", "malformed ls-tree record", nil)
		}
		metadata := strings.Fields(string(parts[0]))
		entryPath := string(parts[1])
		if len(metadata) != 3 {
			return nil, operationError(ErrPreparedArtifactCorrupt, "inspect trusted baseline tree", "malformed ls-tree metadata", nil)
		}
		if err := validateWorkspacePath(entryPath); err != nil {
			return nil, rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineTree, "validate trusted baseline tree", entryPath, err)
		}
		var kind workspacedelta.EntryKind
		switch metadata[0] {
		case "040000":
			kind = workspacedelta.EntryDirectory
		case "100644", "100755":
			kind = workspacedelta.EntryFile
		case "120000":
			kind = workspacedelta.EntrySymlink
		case "160000":
			return nil, rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineTree, "validate trusted baseline tree", fmt.Sprintf("submodule gitlink %q is forbidden", entryPath), nil)
		default:
			return nil, rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineTree, "validate trusted baseline tree", fmt.Sprintf("unsupported mode %s for %q", metadata[0], entryPath), nil)
		}
		entries[entryPath] = treeEntry{kind: kind, mode: metadata[0], oid: metadata[2]}
	}
	return entries, nil
}

func validateDeltaAgainstBaseline(delta parsedDelta, baseline map[string]treeEntry) error {
	deletions := make(map[string]workspacedelta.Deletion, len(delta.deletions))
	for _, deletion := range delta.deletions {
		before, ok := baseline[deletion.Path]
		if !ok || before.kind != deletion.Kind {
			return rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineDeletion, "validate delta deletion", fmt.Sprintf("%q does not match trusted baseline", deletion.Path), nil)
		}
		deletions[deletion.Path] = deletion
	}
	for _, change := range delta.manifest.Entries {
		before, exists := baseline[change.Path]
		switch change.Operation {
		case workspacedelta.ChangeAdded:
			if _, deleted := deletions[change.Path]; deleted {
				return rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineAddition, "validate delta addition", fmt.Sprintf("%q is both added and deleted", change.Path), nil)
			}
			if exists {
				return rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineAddition, "validate delta addition", fmt.Sprintf("%q already exists in trusted baseline", change.Path), nil)
			}
		case workspacedelta.ChangeModified:
			if _, deleted := deletions[change.Path]; deleted {
				return rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineModification, "validate delta modification", fmt.Sprintf("%q is both modified and deleted", change.Path), nil)
			}
			if !exists || before.kind != change.Kind {
				return rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineModification, "validate delta modification", fmt.Sprintf("%q does not match trusted baseline kind", change.Path), nil)
			}
		case workspacedelta.ChangeReplaced:
			if !exists || before.kind == change.Kind {
				return rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineReplacement, "validate delta replacement", fmt.Sprintf("%q is not a type replacement", change.Path), nil)
			}
			if _, ok := deletions[change.Path]; !ok {
				return rejectDelta(ErrUnsafeDelta, DeltaRejectionBaselineReplacement, "validate delta replacement", fmt.Sprintf("%q lacks matching deletion metadata", change.Path), nil)
			}
		}
	}
	for deletionPath, deletion := range deletions {
		if deletion.Kind != workspacedelta.EntryDirectory {
			continue
		}
		prefix := deletionPath + "/"
		for entryPath, entry := range baseline {
			if entry.kind == workspacedelta.EntryDirectory || !strings.HasPrefix(entryPath, prefix) {
				continue
			}
			if _, ok := deletions[entryPath]; !ok {
				return rejectDelta(ErrUnsafeDelta, DeltaRejectionDirectoryDeletion, "validate directory deletion", fmt.Sprintf("%q omits descendant %q", deletionPath, entryPath), nil)
			}
		}
	}
	return nil
}

func (p *Publisher) applyDelta(ctx context.Context, box *sandbox, repositoryPath string, indexEnv map[string]string, delta parsedDelta, baseline map[string]treeEntry) error {
	var index bytes.Buffer
	for _, deletion := range delta.deletions {
		if deletion.Kind == workspacedelta.EntryDirectory {
			continue
		}
		index.WriteString("0 " + strings.Repeat("0", len(baseline[deletion.Path].oid)) + "\t" + deletion.Path + "\x00")
	}
	payloads := make([]workspacedelta.Change, 0, len(delta.manifest.Entries))
	for _, change := range delta.manifest.Entries {
		if change.Kind != workspacedelta.EntryDirectory {
			payloads = append(payloads, change)
		}
	}
	batchSize := max(1, min(payloadHashBatch, p.maxCommandOutput/maxObjectLineBytes))
	for batch := range slices.Chunk(payloads, int(batchSize)) {
		oids, err := p.hashPayloads(ctx, box, repositoryPath, delta, batch)
		if err != nil {
			return err
		}
		for position, change := range batch {
			mode := "100644"
			switch {
			case change.Kind == workspacedelta.EntrySymlink:
				mode = "120000"
			case change.Mode&0o111 != 0:
				mode = "100755"
			}
			index.WriteString(mode + " " + oids[position] + "\t" + change.Path + "\x00")
		}
	}
	if index.Len() == 0 {
		return nil
	}
	if _, err := p.runGit(ctx, box, box.root, indexEnv, index.Bytes(), "--git-dir="+repositoryPath, "update-index", "-z", "--index-info"); err != nil {
		return fmt.Errorf("stage clean publication index: %w", err)
	}
	return nil
}

func (p *Publisher) hashPayloads(ctx context.Context, box *sandbox, repositoryPath string, delta parsedDelta, batch []workspacedelta.Change) ([]string, error) {
	directory, err := os.MkdirTemp(box.root, "payloads-")
	if err != nil {
		return nil, fmt.Errorf("create clean payload directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(directory) }()
	var names bytes.Buffer
	for position, change := range batch {
		content := delta.files[change.Path]
		if change.Kind == workspacedelta.EntrySymlink {
			content = []byte(change.Target)
		}
		name := strconv.Itoa(position)
		if err := os.WriteFile(filepath.Join(directory, name), content, 0o600); err != nil {
			return nil, fmt.Errorf("write clean payload for %q: %w", change.Path, err)
		}
		names.WriteString(name + "\n")
	}
	hashed, err := p.runGit(ctx, box, directory, nil, names.Bytes(), "--git-dir="+repositoryPath, "hash-object", "-w", "--no-filters", "--stdin-paths")
	if err != nil {
		return nil, fmt.Errorf("hash clean payloads: %w", err)
	}
	oids := strings.Fields(hashed.stdout)
	if len(oids) != len(batch) {
		return nil, operationError(ErrPreparedArtifactCorrupt, "hash clean payloads", fmt.Sprintf("expected %d objects, received %d", len(batch), len(oids)), nil)
	}
	for _, oid := range oids {
		if err := validateObjectID("payload object", oid); err != nil {
			return nil, err
		}
	}
	return oids, nil
}

func (p *Publisher) verifyPreparedCommit(ctx context.Context, box *sandbox, repositoryPath, commitOID, treeOID, authorName, authorEmail string, request PrepareRequest) error {
	resolvedTree, err := p.revParse(ctx, box, repositoryPath, commitOID+"^{tree}")
	if err != nil || resolvedTree != treeOID {
		return operationError(ErrPreparedArtifactCorrupt, "verify prepared commit tree", fmt.Sprintf("expected %s, resolved %s", treeOID, resolvedTree), err)
	}
	parents, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+repositoryPath, "show", "-s", "--format=%P", commitOID)
	if err != nil || strings.TrimSpace(parents.stdout) != strings.Join(request.parents(), " ") {
		return operationError(ErrPreparedArtifactCorrupt, "verify prepared commit parent", fmt.Sprintf("expected %s, resolved %s", strings.Join(request.parents(), " "), strings.TrimSpace(parents.stdout)), err)
	}
	identity, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+repositoryPath, "show", "-s", "--format=%an%x00%ae%x00%cn%x00%ce%x00%at%x00%ct%x00%B", commitOID)
	if err != nil {
		return operationError(ErrPreparedArtifactCorrupt, "verify prepared commit identity", "", err)
	}
	parts := strings.SplitN(identity.stdout, "\x00", 7)
	if len(parts) != 7 || parts[0] != authorName || parts[1] != authorEmail || parts[2] != authorName ||
		parts[3] != authorEmail || parts[4] != strconv.FormatInt(request.CommitTimestamp.Unix(), 10) ||
		parts[5] != strconv.FormatInt(request.CommitTimestamp.Unix(), 10) || strings.TrimSuffix(parts[6], "\n") != request.CommitMessage {
		return operationError(ErrPreparedArtifactCorrupt, "verify prepared commit identity", fmt.Sprintf("commit metadata differs from immutable request: %#v", parts), nil)
	}
	if len(request.SigningKey) > 0 {
		rawCommit, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+repositoryPath, "cat-file", "commit", commitOID)
		if err != nil || !strings.Contains(rawCommit.stdout, "gpgsig "+sshSigArmorHeader) {
			return operationError(ErrPreparedArtifactCorrupt, "verify prepared commit signature", "signed commit is missing gpgsig header", err)
		}
	}
	return nil
}

func (p *Publisher) verifyBundle(ctx context.Context, box *sandbox, bundlePath, commitOID, bundleRef string, merge *BaseMerge) error {
	verifyRepository := filepath.Join(box.root, "verify.git")
	if err := p.initBare(ctx, box, verifyRepository, commitOID); err != nil {
		return err
	}
	if _, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+verifyRepository, "bundle", "verify", bundlePath); err != nil {
		return operationError(ErrPreparedArtifactCorrupt, "verify prepared Git bundle", "bundle verification failed", err)
	}
	if err := p.fetchRepository(ctx, box, verifyRepository, merge, bundlePath, bundleRef+":refs/orka/verified"); err != nil {
		return operationError(ErrPreparedArtifactCorrupt, "verify prepared Git bundle", "bundle import failed", err)
	}
	resolved, err := p.revParse(ctx, box, verifyRepository, "refs/orka/verified^{commit}")
	if err != nil || resolved != commitOID {
		return operationError(ErrPreparedArtifactCorrupt, "verify prepared Git bundle", fmt.Sprintf("expected %s, resolved %s", commitOID, resolved), err)
	}
	return nil
}

func (p *Publisher) fsckCommit(ctx context.Context, box *sandbox, repositoryPath, commitOID string) error {
	_, err := p.runGit(ctx, box, box.root, nil, nil, "--git-dir="+repositoryPath, "fsck", "--strict", "--no-reflogs", "--no-progress", commitOID)
	return err
}

func gitDate(value time.Time) string {
	return "@" + strconv.FormatInt(value.Unix(), 10) + " +0000"
}

func gitCommitObjectDate(value time.Time) string {
	return strconv.FormatInt(value.Unix(), 10) + " +0000"
}

func formatRemoteRef(value RemoteRef) string {
	if value.Absent {
		return "Absent"
	}
	return value.OID
}

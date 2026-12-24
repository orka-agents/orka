package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	"github.com/orka-agents/orka/internal/codexstate"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/workspacedelta"
)

type Server struct {
	cfg                    Config
	mux                    *http.ServeMux
	providerProxy          *providerProxy
	mcpProxy               *mcpProxy
	genai                  *supervisorGenAI
	azureAuthority         azureGatewayAuthority
	identityLock           io.Closer
	e2ePromptWriteFaultDir string
	e2ePromptWriteRecorder E2EPromptWriteFaultRecorder

	mu                 sync.Mutex
	lifecycle          harnessv2.SupervisorLifecycle
	poisoned           bool
	drain              harnessv2.DrainStatus
	sessions           map[harnessv2.RuntimeSessionID]*sessionState
	tombstones         map[harnessv2.RuntimeSessionUID]sessionTombstone
	failedCreates      map[harnessv2.RuntimeSessionUID]failedCreateReplay
	poolOps            map[harnessv2.OperationID]harnessv2.OperationRecord
	statusNonces       map[string]time.Time
	foundryIdentity    *harnessv2.FoundryBrokerIdentity
	foundryRecoveryOps map[harnessv2.OperationID]foundryRecoveryOperation
	promptSlots        chan struct{}
	operator           operatorAccessState
}

var (
	recordSessionWorkspaceIdentity = acp.RecordWorkspaceIdentity
	finalizeSessionOwnership       = acp.FinalizeSessionOwnership
)

const e2ePromptWriteAmbiguityLedgerDir = ".orka-e2e-prompt-write-ambiguity"

func prepareE2EPromptWriteAmbiguityLedger(identityStateDir string) (string, error) {
	dir := filepath.Join(identityStateDir, e2ePromptWriteAmbiguityLedgerDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("create ledger directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("inspect ledger directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("ledger directory must be a real mode 0700 directory")
	}
	return dir, nil
}

func (s *Server) consumeE2EPromptWriteFaultLocked(
	ctx context.Context,
	metadata harnessv2.MutationMetadata,
) (bool, error) {
	if s.e2ePromptWriteFaultDir == "" {
		if s.e2ePromptWriteRecorder == nil {
			return false, fmt.Errorf("E2E prompt write fault recorder is unavailable")
		}
		return s.e2ePromptWriteRecorder.Consume(ctx, metadata)
	}

	digest := sha256.Sum256([]byte(metadata.OperationID))
	recordPath := filepath.Join(s.e2ePromptWriteFaultDir, "operation-"+hex.EncodeToString(digest[:]))
	record, err := os.OpenFile(recordPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		info, statErr := os.Lstat(recordPath)
		if statErr != nil {
			return false, fmt.Errorf("inspect existing operation record: %w", statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != 0 {
			return false, fmt.Errorf("existing operation record must be an empty mode 0600 regular file")
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("create operation record: %w", err)
	}
	removeRecord := func() {
		_ = record.Close()
		_ = os.Remove(recordPath)
	}
	if err := record.Chmod(0o600); err != nil {
		removeRecord()
		return false, fmt.Errorf("chmod operation record: %w", err)
	}
	if err := record.Sync(); err != nil {
		removeRecord()
		return false, fmt.Errorf("sync operation record: %w", err)
	}
	if err := record.Close(); err != nil {
		_ = os.Remove(recordPath)
		return false, fmt.Errorf("close operation record: %w", err)
	}
	directory, err := os.Open(s.e2ePromptWriteFaultDir)
	if err != nil {
		_ = os.Remove(recordPath)
		return false, fmt.Errorf("open ledger directory for sync: %w", err)
	}
	defer directory.Close() //nolint:errcheck
	if err := directory.Sync(); err != nil {
		_ = os.Remove(recordPath)
		return false, fmt.Errorf("sync ledger directory: %w", err)
	}
	return true, nil
}

const statusNonceRetentionSlack = 30 * time.Second

const operationReplayRetentionSlack = 30 * time.Second

const sessionDeletionOperationReserve = 1

const tombstoneRetention = time.Hour

type sessionTombstone struct {
	harnessv2.RuntimeSessionTombstone
	sessionID              harnessv2.RuntimeSessionID
	prompt                 *retiredPromptSettlement
	cancellations          map[harnessv2.OperationID]*operationReplay
	cancellationOperations map[harnessv2.OperationID]harnessv2.OperationRecord
	drainCleaned           bool
}

type retiredPromptSettlement struct {
	metadata   harnessv2.MutationMetadata
	settlement harnessv2.PromptSettlement
}

func (s *Server) pruneTombstonesLocked(now time.Time) {
	for uid, tombstone := range s.tombstones {
		if now.Sub(tombstone.DeletedAt) > tombstoneRetention {
			delete(s.tombstones, uid)
			delete(s.failedCreates, uid)
		}
	}
}

type sessionCreationError struct {
	stage               acp.SessionCreationStage
	cause               error
	workspaceResumeLost bool
	rejectedMessage     string
}

type failedCreateReplay struct {
	operationID   harnessv2.OperationID
	requestDigest harnessv2.RequestDigest
	statusCode    int
	code          harnessv2.ErrorCode
	message       string
	retryable     bool
}

func (e *sessionCreationError) Error() string {
	return e.stage.String() + ": " + e.cause.Error()
}

func (e *sessionCreationError) Unwrap() error { return e.cause }

func sessionCreationFailed(stage acp.SessionCreationStage, err error) error {
	if err == nil {
		return nil
	}
	return &sessionCreationError{stage: stage, cause: err}
}

func sessionCreationResumeLost(err error) error {
	if err == nil {
		return nil
	}
	return &sessionCreationError{
		stage:               acp.SessionStageDurableResumeVerification,
		cause:               err,
		workspaceResumeLost: true,
	}
}

func isSessionCreationResumeLost(err error) bool {
	creation, ok := errors.AsType[*sessionCreationError](err)
	return ok && creation.workspaceResumeLost
}

type workspaceRejectedError struct {
	publicMessage string
	detail        string
}

func (e *workspaceRejectedError) Error() string {
	return e.publicMessage + ": " + e.detail
}

func mergeCaptureFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return sessionCreationFailed(acp.SessionStageMergeWorkspaceCapture, ctx.Err())
	}
	for _, reason := range []error{
		workspacedelta.ErrIgnoredMergePath, workspacedelta.ErrUnsupportedMergeConflict, workspacedelta.ErrPathTraversal,
		workspacedelta.ErrReservedPath, workspacedelta.ErrExcludedPathModified, workspacedelta.ErrUnsafeFileType,
		workspacedelta.ErrHardlinkAmbiguous, workspacedelta.ErrUnsafeSymlink, workspacedelta.ErrLimitExceeded,
	} {
		if errors.Is(err, reason) {
			return sessionCreationRejected(&workspaceRejectedError{publicMessage: acp.WorkspaceValidationFailedMessage, detail: reason.Error()})
		}
	}
	return sessionCreationFailed(acp.SessionStageMergeWorkspaceCapture, err)
}

func sessionCreationRejected(err error) error {
	if err == nil {
		return nil
	}
	message := acp.WorkspaceValidationFailedMessage
	if rejected, ok := errors.AsType[*workspaceRejectedError](err); ok {
		message = rejected.publicMessage
		slog.Warn("ACP runtime session workspace rejected", "reason", rejected.detail)
	}
	return &sessionCreationError{stage: acp.SessionStageWorkspaceValidation, cause: err, rejectedMessage: message}
}

func validateWorkspaceAsSessionChild(validate func(acp.SessionPaths) error, paths acp.SessionPaths, uid, gid int) func() error {
	return func() error {
		return asSessionChild(uid, gid, func() error { return validate(paths) })
	}
}

func (s *Server) quiesceOperatorsBeforeRelaunch(sessionID harnessv2.RuntimeSessionID, runtime *acp.RuntimeSession) error {
	s.mu.Lock()
	state := s.sessions[sessionID]
	current := state != nil && runtime != nil && state.runtime == runtime
	s.mu.Unlock()
	if !current {
		return fmt.Errorf("runtime session changed before adapter relaunch")
	}
	if err := s.quiesceOperatorsBeforeTeardown(state); err != nil {
		return fmt.Errorf("quiesce operator access before adapter relaunch: %w", err)
	}
	return nil
}

func sessionCreationRejection(err error) (string, bool) {
	creation, ok := errors.AsType[*sessionCreationError](err)
	if !ok || creation.rejectedMessage == "" {
		return "", false
	}
	return creation.rejectedMessage, true
}

func durableWorkspacePreparationFailed(expectResume bool, err error) error {
	if expectResume && errors.Is(err, acp.ErrDurableWorkspaceCheckpointUnusable) {
		return sessionCreationResumeLost(err)
	}
	return sessionCreationFailed(acp.SessionStageDurableWorkspacePreparation, err)
}

func sessionCreationStage(err error) string {
	if creation, ok := errors.AsType[*sessionCreationError](err); ok {
		return creation.stage.String()
	}
	return "unclassified"
}

type sessionState struct {
	supportsNativeSessions  bool
	nativeInstallUnresolved *failedCreateReplay
	createCleanupUnproven   *failedCreateReplay
	nativeInstallJournal    string
	id                      harnessv2.RuntimeSessionID
	runtime                 *acp.RuntimeSession
	promptMutations         promptMutationExecutor
	descriptor              harnessv2.RuntimeSessionDescriptor
	operations              map[harnessv2.OperationID]harnessv2.OperationRecord
	operationRetention      map[harnessv2.OperationID]time.Time
	operationReplays        map[harnessv2.OperationID]*operationReplay
	prompt                  *promptState
	permissions             map[harnessv2.PermissionRequestID]permissionState
	paths                   acp.SessionPaths
	baseline                *workspacedelta.Snapshot
	workspaceIntent         harnessv2.WorkspaceIntent
	workspaceRelativeRoot   string
	deltas                  map[harnessv2.WorkspaceDeltaID]harnessv2.CreateWorkspaceDeltaResponse
	providerProxy           *providerProxySession
	mcpProxy                *mcpProxySession
	profile                 harnessv2.RuntimeProfile
	agentConfiguration      harnessv2.AgentSessionConfiguration
	agentDiagnosticFilter   *AgentDiagnosticFilter
	creating                bool
	drainCleanupScheduled   bool
	publicationFinalization *harnessv2.PublicationFinalizationReceipt
	nativeCapture           *nativeSessionCapture
	nativeCaptureReceipts   map[harnessv2.OperationID]*nativeSessionCapture
	operators               map[uint64]*operatorRegistration
	operatorSeq             uint64
	operatorsClosed         bool
}

type promptState struct {
	request                  harnessv2.StartPromptRequest
	operation                harnessv2.OperationRecord
	lease                    harnessv2.PromptLease
	startedAt                time.Time
	acceptedAt               time.Time
	sequence                 uint64
	assistant                strings.Builder
	assistantOverflow        bool
	finalAnswer              strings.Builder
	finalAnswerSeen          bool
	finalAnswerOverflow      bool
	lastMessage              strings.Builder
	lastMessageID            string
	lastMessageOverflow      bool
	untagged                 strings.Builder
	untaggedOverflow         bool
	settlement               *harnessv2.PromptSettlement
	settlementDigest         string
	cancelInferenceFailure   error
	providerDrainTimedOut    bool
	remoteSettlementUnproven bool
	permissionRequestIDs     map[harnessv2.PermissionRequestID]struct{}
	toolCallNames            map[string]string
	live                     bool
	partialUsage             bool
	extendedUsage            bool
	redactor                 *credentialRedactor
	assistantRedaction       *redactionStream
	thoughtRedaction         *redactionStream
	rawInputs                map[string]string
	lastEventAt              time.Time
	genai                    *promptGenAI
}

type promptMutationExecutor interface {
	ResolvePermission(promptID, requestID string, outcome acp.RequestPermissionOutcome) error
	CancelPrompt(context.Context, string) (acp.PromptResult, error)
}

type operationReplay struct {
	done           chan struct{}
	isCancellation bool
	admission      *harnessv2.PromptAdmissionResponse
	permission     *harnessv2.PermissionResolutionResponse
	cancellation   *harnessv2.CancelPromptResponse
	lease          *harnessv2.PromptLeaseResponse
	failure        *operationFailure
}

type operationFailure struct {
	status    int
	code      harnessv2.ErrorCode
	message   string
	retryable bool
}

func recordSessionOperationLocked(
	state *sessionState,
	metadata harnessv2.MutationMetadata,
	phase harnessv2.OperationPhase,
	terminal harnessv2.EventType,
	at time.Time,
) {
	if state.operations == nil {
		state.operations = make(map[harnessv2.OperationID]harnessv2.OperationRecord)
	}
	if state.operationRetention == nil {
		state.operationRetention = make(map[harnessv2.OperationID]time.Time)
	}
	state.operations[metadata.OperationID] = operationRecord(metadata, phase, terminal, at)
	state.operationRetention[metadata.OperationID] = metadata.ExpiresAt.Add(operationReplayRetentionSlack)
}

func pruneSessionOperationsLocked(state *sessionState, now time.Time) {
	if state == nil {
		return
	}
	for operationID, retainUntil := range state.operationRetention {
		if retainUntil.After(now) {
			continue
		}
		delete(state.operationRetention, operationID)
		delete(state.operations, operationID)
		delete(state.operationReplays, operationID)
	}
}

func sessionOperationPtrLocked(state *sessionState, operationID harnessv2.OperationID, now time.Time) *harnessv2.OperationRecord {
	pruneSessionOperationsLocked(state, now)
	return operationPtr(state.operations, operationID)
}

func ensureSessionOperationCapacityLocked(state *sessionState, reservedSlots int) error {
	if state == nil || reservedSlots < 0 || reservedSlots >= harnessv2.MaxRuntimeSessionTombstoneOperations {
		return fmt.Errorf("invalid runtime session operation capacity request")
	}
	if len(state.operations) >= harnessv2.MaxRuntimeSessionTombstoneOperations-reservedSlots {
		return fmt.Errorf("runtime session operation journal is full and the session must be retired")
	}
	return nil
}

type permissionState struct {
	requestID   harnessv2.PermissionRequestID
	toolCallID  string
	toolName    string
	title       string
	requestedAt time.Time
	expiresAt   time.Time
	options     map[string]harnessv2.PermissionOptionKind
}

type drainCleanupCandidate struct {
	id    harnessv2.RuntimeSessionID
	state *sessionState
}

func New(cfg Config) (*Server, error) {
	return newServer(cfg, prepareSessionIdentityState)
}

func newServer(cfg Config, prepareIdentityState func(string, *acp.UIDAllocator) (io.Closer, error)) (*Server, error) {
	nativeSessionMaxBytes, err := harnessv2.NormalizeNativeSessionMaxBytes(cfg.Capabilities.Limits.MaxNativeSessionBytes)
	if err != nil {
		return nil, err
	}
	cfg.Capabilities.Limits.MaxNativeSessionBytes = nativeSessionMaxBytes
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.UIDAllocator.Remaining() != cfg.UIDAllocator.Capacity() {
		return nil, fmt.Errorf("UID allocator must be fresh when the supervisor starts")
	}
	if prepareIdentityState == nil {
		return nil, fmt.Errorf("session identity state preparation is required")
	}
	identityStateDir := cfg.SessionBaseDir
	if strings.TrimSpace(cfg.DurableWorkspaceDir) != "" {
		identityStateDir = filepath.Join(cfg.DurableWorkspaceDir, ".session-identity")
		if err := validateDurableCheckpointIdentityState(cfg.DurableWorkspaceDir, identityStateDir); err != nil {
			return nil, fmt.Errorf("inspect durable session identity state: %w", err)
		}
	}
	identityLock, err := prepareIdentityState(identityStateDir, cfg.UIDAllocator)
	if err != nil {
		return nil, fmt.Errorf("prepare session identity state: %w", err)
	}
	keepIdentityLock := false
	defer func() {
		if !keepIdentityLock {
			_ = identityLock.Close()
		}
	}()
	e2ePromptWriteFaultDir := ""
	if cfg.E2EPromptWriteAmbiguityMarker != "" && cfg.DurableWorkspaceDir != "" {
		e2ePromptWriteFaultDir, err = prepareE2EPromptWriteAmbiguityLedger(identityStateDir)
		if err != nil {
			return nil, fmt.Errorf("prepare E2E prompt write ambiguity ledger: %w", err)
		}
	}
	proxy, err := newProviderProxy(cfg.ProviderProxy)
	if err != nil {
		return nil, err
	}
	mcp, err := newMCPProxy(cfg.MCPBroker)
	if err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = proxy.close(closeCtx)
		return nil, err
	}
	cfg.ProviderProxy.UpstreamBearerToken = ""
	cfg.MCPBroker = nil
	server := &Server{
		cfg:                    cfg,
		mux:                    http.NewServeMux(),
		providerProxy:          proxy,
		mcpProxy:               mcp,
		genai:                  newSupervisorGenAI(cfg.GenAITracer, cfg.Meter, cfg.Provider.Kind, cfg.Provider.Model),
		identityLock:           identityLock,
		e2ePromptWriteFaultDir: e2ePromptWriteFaultDir,
		e2ePromptWriteRecorder: cfg.E2EPromptWriteFaultRecorder,
		lifecycle:              harnessv2.SupervisorLifecycleReady,
		drain:                  harnessv2.DrainStatus{AcceptingNewSessions: true},
		sessions:               make(map[harnessv2.RuntimeSessionID]*sessionState),
		tombstones:             make(map[harnessv2.RuntimeSessionUID]sessionTombstone),
		failedCreates:          make(map[harnessv2.RuntimeSessionUID]failedCreateReplay),
		poolOps:                make(map[harnessv2.OperationID]harnessv2.OperationRecord),
		foundryRecoveryOps:     make(map[harnessv2.OperationID]foundryRecoveryOperation),
		promptSlots:            make(chan struct{}, cfg.Capabilities.Limits.MaxConcurrentPrompts),
	}
	if server.sessionIdentityCapacity().RotationRequired() {
		server.drain.AcceptingNewSessions = false
	}
	server.registerRoutes()
	keepIdentityLock = true
	return server, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET "+harnessv2.HealthPath, s.handleHealth)
	s.mux.HandleFunc("GET "+harnessv2.CapabilitiesPath, s.handleCapabilities)
	s.mux.HandleFunc("GET "+harnessv2.StatusPath, s.handleStatus)
	s.mux.HandleFunc("PUT "+harnessv2.DrainPath, s.handleDrain)
	s.mux.HandleFunc("PUT "+harnessv2.FoundryBootRetirementPath, s.handleRetireFoundryBoot)
	s.mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}", s.handleCreateSession)
	s.mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/publication-finalization", s.handleFinalizeSessionPublication)
	s.mux.HandleFunc("DELETE /v2/runtime-sessions/{sessionID}", s.handleDeleteSession)
	s.mux.HandleFunc("POST /v2/runtime-sessions/{sessionID}/native-session", s.handleCaptureNativeSession)
	s.mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}", s.handleStartPrompt)
	s.mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}/lease", s.handleRenewLease)
	s.mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}/permissions/{requestID}", s.handleResolvePermission)
	s.mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}/cancel", s.handleCancelPrompt)
	s.mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/workspace-deltas/{deltaID}", s.handleWorkspaceDelta)
	s.registerOperatorRoutes()
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	status := harnessv2.HealthStatusOK
	switch {
	case s.poisoned || s.lifecycle == harnessv2.SupervisorLifecycleUnhealthy:
		status = harnessv2.HealthStatusUnhealthy
	case s.lifecycle == harnessv2.SupervisorLifecycleDraining || s.lifecycle == harnessv2.SupervisorLifecycleTerminating:
		status = harnessv2.HealthStatusDegraded
	}
	if status == harnessv2.HealthStatusOK && !s.drain.AcceptingNewSessions {
		status = harnessv2.HealthStatusDegraded
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, harnessv2.HealthResponse{Protocol: harnessv2.ProtocolVersion, Status: status, Timestamp: time.Now().UTC()})
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	capabilities := s.cfg.Capabilities
	if r.Header.Get(harnessv2.NativeSessionLimitsHeader) != "1" {
		capabilities.Limits.MaxNativeSessionBytes = 0
		capabilities.SupportsNativeSessions = false
	}
	if r.Header.Get(OperatorAccessCapabilityHeader) != "1" {
		capabilities.SupportsOperatorAccess = false
	}
	if r.Header.Get(harnessv2.WorkspaceMergeHeader) != "1" {
		capabilities.SupportsWorkspaceMerge = false
	}
	if values := r.Header.Values(harnessv2.ProviderHostedToolsHeader); len(values) != 1 || values[0] != "1" {
		capabilities.ProviderHostedTools = harnessv2.ProviderHostedTools{}
	}
	w.Header().Set("Vary", strings.Join([]string{
		harnessv2.NativeSessionLimitsHeader, OperatorAccessCapabilityHeader,
		harnessv2.WorkspaceMergeHeader, harnessv2.ProviderHostedToolsHeader,
	}, ", "))
	writeJSON(w, http.StatusOK, capabilities)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeController(w, r) {
		return
	}
	if s.cfg.RequireCapabilities {
		binding := harnessv2.StatusCapabilityBinding{
			RuntimeProfileDigest: s.cfg.Fence.RuntimeProfileDigest,
			RuntimeInstanceID:    s.cfg.Fence.RuntimeInstanceID,
		}
		nonce, err := harnessv2.VerifyStatusCapability(s.cfg.CapabilitySecret, r.Header.Get(OperationCapabilityHeader), binding, time.Now().UTC())
		if err != nil || !s.consumeStatusNonce(nonce) {
			writeError(w, http.StatusForbidden, harnessv2.ErrorCodeForbidden, "status authorization failed", nil, false)
			return
		}
	}
	identity, err := s.foundryStatusIdentity(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, harnessv2.ErrorCodeCleanupUnproven, "Foundry broker recovery identity changed", nil, true)
		return
	}
	status := s.status()
	status.FoundryBroker = identity
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) tombstoneFailedCreateLocked(
	sessionID harnessv2.RuntimeSessionID,
	metadata harnessv2.MutationMetadata,
	recordedAt time.Time,
	replay *failedCreateReplay,
) {
	state, ok := s.sessions[sessionID]
	if !ok || !state.creating {
		return
	}
	delete(s.sessions, sessionID)
	s.pruneTombstonesLocked(time.Now().UTC())
	s.tombstones[metadata.Fence.RuntimeSessionUID] = sessionTombstone{RuntimeSessionTombstone: harnessv2.RuntimeSessionTombstone{
		RuntimeSessionUID:        metadata.Fence.RuntimeSessionUID,
		RuntimeSessionGeneration: metadata.Fence.RuntimeSessionGeneration,
		RuntimeProfileDigest:     s.cfg.Fence.RuntimeProfileDigest,
		DeletedAt:                time.Now().UTC(),
		Operations:               []harnessv2.OperationRecord{operationRecord(metadata, harnessv2.OperationPhaseRecorded, "", recordedAt)},
	}}
	if replay == nil {
		delete(s.failedCreates, metadata.Fence.RuntimeSessionUID)
		return
	}
	if s.failedCreates == nil {
		s.failedCreates = make(map[harnessv2.RuntimeSessionUID]failedCreateReplay)
	}
	s.failedCreates[metadata.Fence.RuntimeSessionUID] = *replay
}

func (s *Server) rejectTombstonedSessionCreateLocked(
	w http.ResponseWriter,
	metadata harnessv2.MutationMetadata,
	expected harnessv2.Fence,
	now time.Time,
) bool {
	tombstone, ok := s.tombstones[metadata.Fence.RuntimeSessionUID]
	if !ok || tombstone.RuntimeSessionGeneration < metadata.Fence.RuntimeSessionGeneration {
		return false
	}
	operations := make(map[harnessv2.OperationID]harnessv2.OperationRecord, len(tombstone.Operations))
	for i := range tombstone.Operations {
		operations[tombstone.Operations[i].OperationID] = tombstone.Operations[i]
	}
	classification, classifyErr := harnessv2.ClassifyOperation(expected, metadata, operationPtr(operations, metadata.OperationID), true, now)
	replay, replayExists := s.failedCreates[metadata.Fence.RuntimeSessionUID]
	s.mu.Unlock()
	if classifyErr != nil {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, classifyErr.Error(), nil, false)
		return true
	}
	slog.Info("ACP runtime session create rejected by deletion tombstone",
		"runtimeSessionUID", metadata.Fence.RuntimeSessionUID, "runtimeSessionGeneration", metadata.Fence.RuntimeSessionGeneration,
		"tombstonedGeneration", tombstone.RuntimeSessionGeneration, "operationID", metadata.OperationID,
		"classification", classification.Class, "existingPhase", classification.Phase)
	if classification.Class == harnessv2.RequestClassificationFresh {
		writeError(w, http.StatusGone, harnessv2.ErrorCodeStaleFence, "runtime session was deleted", nil, false)
		return true
	}
	if classification.Class == harnessv2.RequestClassificationDuplicate {
		if replayExists &&
			replay.operationID == metadata.OperationID && replay.requestDigest == metadata.RequestDigest {
			writeError(w, replay.statusCode, replay.code, replay.message, nil, replay.retryable)
			return true
		}
	}
	writeClassificationError(w, classification)
	return true
}

func (s *Server) consumeStatusNonce(nonce string) bool {
	if nonce == "" {
		return false
	}
	now := time.Now().UTC()
	expiry := now.Add(harnessv2.DefaultStatusCapabilityTTL + statusNonceRetentionSlack)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statusNonces == nil {
		s.statusNonces = make(map[string]time.Time)
	}
	for seen, seenExpiry := range s.statusNonces {
		if !seenExpiry.After(now) {
			delete(s.statusNonces, seen)
		}
	}
	if _, replayed := s.statusNonces[nonce]; replayed {
		return false
	}
	s.statusNonces[nonce] = expiry
	return true
}

func (s *Server) status() harnessv2.StatusResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	response := harnessv2.StatusResponse{
		Protocol:                harnessv2.ProtocolVersion,
		Fence:                   s.cfg.Fence,
		Lifecycle:               s.lifecycle,
		Drain:                   s.drain,
		SessionIdentityCapacity: s.sessionIdentityCapacity(),
		Timestamp:               now,
	}
	for _, state := range s.sessions {
		pruneSessionOperationsLocked(state, now)
		status := harnessv2.RuntimeSessionStatus{
			NativeInstallUnresolved: state.nativeInstallUnresolved != nil,
			NativeRestoration:       state.descriptor.NativeRestoration,
			RuntimeSessionID:        state.descriptor.RuntimeSessionID,
			RuntimeSessionUID:       state.descriptor.RuntimeSessionUID,
			Generation:              state.descriptor.Generation,
			State:                   state.descriptor.State,
			ReservedForFinalization: state.descriptor.State == harnessv2.RuntimeSessionStateFinalizing && state.publicationFinalization != nil,
			LiveDescendantCount:     liveDescendantCount(state.runtime),
			LastTransitionAt:        state.descriptor.LastTransitionAt,
		}
		if state.descriptor.State == harnessv2.RuntimeSessionStatePromptRunning && state.prompt != nil && state.prompt.settlement == nil {
			status.ActivePromptID = state.prompt.request.Metadata.PromptID
			status.PendingPermissionCount = uint32(len(state.permissions))
			response.ActivePrompts = append(response.ActivePrompts, harnessv2.ActivePromptStatus{
				RuntimeSessionUID:  state.descriptor.RuntimeSessionUID,
				SessionGeneration:  state.descriptor.Generation,
				TaskUID:            state.prompt.request.Metadata.TaskUID,
				TaskAttempt:        state.prompt.request.Metadata.TaskAttempt,
				PromptID:           state.prompt.request.Metadata.PromptID,
				LeaseExpiresAt:     state.prompt.lease.ExpiresAt,
				FrameSequence:      max(state.prompt.sequence, 1),
				PendingPermissions: uint32(len(state.permissions)),
				StartedAt:          state.prompt.startedAt,
			})
			for _, permission := range state.permissions {
				response.PendingPermissions = append(response.PendingPermissions, harnessv2.PendingPermissionStatus{
					RuntimeSessionUID: state.descriptor.RuntimeSessionUID,
					PromptID:          state.prompt.request.Metadata.PromptID,
					RequestID:         permission.requestID,
					RequestedAt:       permission.requestedAt,
					ExpiresAt:         permission.expiresAt,
				})
			}
		}
		response.Sessions = append(response.Sessions, status)
	}
	response.Pressure = harnessv2.PressureMetadata{
		ResidentSessions:   uint32(len(response.Sessions)),
		ActivePrompts:      uint32(len(response.ActivePrompts)),
		PendingPermissions: uint32(len(response.PendingPermissions)),
		LiveDescendants:    totalLiveDescendants(response.Sessions),
	}
	return response
}

func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	var request harnessv2.DrainRequest
	if !s.decodeMutation(w, r, &request, false, request.Metadata) {
		return
	}
	now := time.Now().UTC()
	if err := request.ValidateAt(now); err != nil {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, err.Error(), nil, false)
		return
	}
	if !s.authorizeMutation(w, r, request.Metadata, false) {
		return
	}
	_, span := s.traceOperation(r, request.Metadata, "drain")
	defer span.End()
	s.mu.Lock()
	classification, err := harnessv2.ClassifyOperation(s.cfg.Fence, request.Metadata, operationPtr(s.poolOps, request.Metadata.OperationID), false, now)
	if err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, err.Error(), nil, false)
		return
	}
	var cleanup []drainCleanupCandidate
	if classification.Class == harnessv2.RequestClassificationFresh {
		s.poolOps[request.Metadata.OperationID] = operationRecord(request.Metadata, harnessv2.OperationPhaseApplied, "", now)
		cleanup = s.beginDrainLocked(request.Reason, now)
	}
	response := harnessv2.DrainResponse{Protocol: harnessv2.ProtocolVersion, Classification: classification, Drain: s.drain}
	s.mu.Unlock()
	s.startDrainCleanup(cleanup)
	status := classification.HTTPStatus()
	if status == 0 {
		status = http.StatusOK
	}
	writeJSON(w, status, response)
}

//nolint:gocyclo // Session admission keeps authentication, request validation, and replay handling together.
func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var request harnessv2.CreateRuntimeSessionRequest
	if !s.decodeAuthenticatedCreateJSON(w, r, &request) {
		return
	}
	now := time.Now().UTC()
	if err := request.ValidateAt(now); err != nil {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, err.Error(), nil, false)
		return
	}
	if request.Workspace.Merge != nil && !s.cfg.Capabilities.SupportsWorkspaceMerge {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "workspace merges are not supported", nil, false)
		return
	}
	if request.AgentConfiguration == nil && s.cfg.Capabilities.SupportsAgentSessionConfiguration {
		writeError(w, http.StatusTooManyRequests, harnessv2.ErrorCodeRateLimited, "runtime is waiting for a controller that supports Agent session configuration", nil, true)
		return
	}
	if string(request.RuntimeSessionID) != r.PathValue("sessionID") {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "runtime session path does not match request", nil, false)
		return
	}
	if !s.authorizeMutation(w, r, request.Metadata, true) {
		return
	}
	r, span := s.traceOperation(r, request.Metadata, "session.create")
	defer span.End()
	if handled := s.rejectUnsupportedSessionProfile(w, request); handled {
		return
	}
	expected := s.expectedFence(request.Metadata.Fence.RuntimeSessionUID, request.Metadata.Fence.RuntimeSessionGeneration)
	if mismatch := harnessv2.CompareFence(expected, request.Metadata.Fence, true); mismatch != harnessv2.FenceMatch {
		writeClassificationError(w, harnessv2.Classification{Class: harnessv2.RequestClassificationStaleFence, FenceMismatch: mismatch})
		return
	}

	state, uid, gid := s.admitSessionCreate(w, request, expected, now)
	if state == nil {
		return
	}

	timings := newSessionStartTimings()
	runtimeSession, descriptor, paths, baseline, providerProxy, mcpProxy, diagnosticFilter, createErr := s.createSession(r.Context(), request, now, uid, gid, timings)
	timings.finish()
	span.SetAttributes(timings.spanAttributes()...)
	if createErr != nil {
		slog.Error("ACP runtime session creation failed",
			append([]any{"stage", sessionCreationStage(createErr), "runtimeSessionID", request.RuntimeSessionID}, timings.logAttrs()...)...)
		if isNativeInstallUnknown(createErr) && paths.Root != "" {
			s.retainUnresolvedCreate(state, request, paths, nil, nativeInstallUnknownMessage, now)
			writeError(w, http.StatusConflict, harnessv2.ErrorCodeCleanupUnproven, nativeInstallUnknownMessage, nil, false)
			return
		}
		if _, retained := errors.AsType[*createCleanupUnprovenError](createErr); retained && paths.Root != "" {
			s.retainUnresolvedCreate(state, request, paths, runtimeSession, createCleanupUnprovenMessage, now)
			writeError(w, http.StatusConflict, harnessv2.ErrorCodeCleanupUnproven, createCleanupUnprovenMessage, nil, false)
			return
		}
		failure, replayable := classifyFailedSessionCreate(request.Metadata, createErr)
		var replay *failedCreateReplay
		if replayable {
			replay = &failure
		}
		s.mu.Lock()
		s.tombstoneFailedCreateLocked(request.RuntimeSessionID, request.Metadata, now, replay)
		s.mu.Unlock()
		writeError(w, failure.statusCode, failure.code, failure.message, nil, failure.retryable)
		return
	}
	s.mu.Lock()
	state.runtime = runtimeSession
	state.promptMutations = runtimeSession
	setSessionState(state, descriptor.State)
	state.descriptor = descriptor
	state.paths = paths
	state.baseline = baseline
	state.workspaceIntent = request.Workspace.Intent
	state.workspaceRelativeRoot = strings.TrimSpace(request.Workspace.RelativeRoot)
	state.providerProxy = providerProxy
	state.mcpProxy = mcpProxy
	providerProxy.redactUpstreamDetailWith(s.sessionCredentialRedactor(state))
	state.profile = request.Profile
	if request.AgentConfiguration == nil {
		state.agentConfiguration.MaxTurns = defaultProviderProxyMaxTurns
	} else {
		state.agentConfiguration = *request.AgentConfiguration
	}
	state.agentDiagnosticFilter = diagnosticFilter
	state.creating = false
	recordSessionOperationLocked(state, request.Metadata, harnessv2.OperationPhaseApplied, "", now)
	drainCleanup := s.drain.Requested && !state.drainCleanupScheduled && isDrainCleanupState(state)
	if drainCleanup {
		state.drainCleanupScheduled = true
	}
	s.mu.Unlock()
	if drainCleanup {
		go s.cleanupDrainedSession(request.RuntimeSessionID, state)
	}
	slog.Info("ACP runtime session created",
		append([]any{"runtimeSessionID", request.RuntimeSessionID, "nativeRestore", request.NativeRestore != nil}, timings.logAttrs()...)...)
	writeJSON(w, http.StatusCreated, harnessv2.CreateRuntimeSessionResponse{
		Protocol:       harnessv2.ProtocolVersion,
		Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
		Session:        descriptor,
	})
}

func (s *Server) rejectUnsupportedSessionProfile(w http.ResponseWriter, request harnessv2.CreateRuntimeSessionRequest) bool {
	profileDigest, err := harnessv2.CanonicalProfileDigest(request.Profile)
	if err != nil || profileDigest != s.cfg.Fence.RuntimeProfileDigest || request.Metadata.Fence.RuntimeProfileDigest != profileDigest {
		writeError(w, http.StatusGone, harnessv2.ErrorCodeStaleFence, "runtime profile does not match this supervisor instance", nil, false)
		return true
	}
	if request.Profile.ProviderKind != s.cfg.Provider.Kind || request.Profile.Model != s.cfg.Provider.Model {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "requested provider profile is not available in this image", nil, false)
		return true
	}
	if request.MCPConfiguration.ApprovalPolicy.NeedsRuntimeApprovals(request.MCPConfiguration.ToolPolicy) &&
		!s.cfg.Capabilities.Provider.SupportsBrokeredToolApprovals {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "provider does not support controller-owned brokered tool approvals", nil, false)
		return true
	}
	if request.MCPConfiguration.NativePermissions == harnessv2.NativePermissionsAsk && !s.cfg.Capabilities.Provider.SupportsNativePermissionAsk {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "provider cannot launch a session that asks before each native tool", nil, false)
		return true
	}
	if err := s.validateProviderHostedToolPolicy(request.MCPConfiguration.ToolPolicy); err != nil {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, err.Error(), nil, false)
		return true
	}
	return false
}

func (s *Server) admitSessionCreate(
	w http.ResponseWriter,
	request harnessv2.CreateRuntimeSessionRequest,
	expected harnessv2.Fence,
	now time.Time,
) (*sessionState, int, int) {
	s.mu.Lock()
	if existing := s.sessions[request.RuntimeSessionID]; existing != nil {
		classification, classifyErr := harnessv2.ClassifyOperation(expected, request.Metadata, sessionOperationPtrLocked(existing, request.Metadata.OperationID, now), true, now)
		if classifyErr != nil {
			s.mu.Unlock()
			writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, classifyErr.Error(), nil, false)
			return nil, 0, 0
		}
		if classification.Class == harnessv2.RequestClassificationDuplicate && !existing.creating {
			replay := existing.nativeInstallUnresolved
			if replay == nil {
				replay = existing.createCleanupUnproven
			}
			if replay != nil {
				s.mu.Unlock()
				writeError(w, replay.statusCode, replay.code, replay.message, nil, replay.retryable)
				return nil, 0, 0
			}
			response := harnessv2.CreateRuntimeSessionResponse{Protocol: harnessv2.ProtocolVersion, Classification: classification, Session: existing.descriptor}
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, response)
			return nil, 0, 0
		}
		existingState, existingCreating := existing.descriptor.State, existing.creating
		s.mu.Unlock()
		slog.Info("ACP runtime session create rejected by replay classification",
			"runtimeSessionID", request.RuntimeSessionID, "operationID", request.Metadata.OperationID,
			"classification", classification.Class, "existingPhase", classification.Phase,
			"sessionState", existingState, "creating", existingCreating)
		writeClassificationError(w, classification)
		return nil, 0, 0
	}
	if handled := s.rejectTombstonedSessionCreateLocked(w, request.Metadata, expected, now); handled {
		return nil, 0, 0
	}
	if !s.drain.AcceptingNewSessions || s.lifecycle != harnessv2.SupervisorLifecycleReady {
		s.mu.Unlock()
		writeError(w, http.StatusTooManyRequests, harnessv2.ErrorCodeRateLimited, "runtime pool is not accepting new sessions", nil, true)
		return nil, 0, 0
	}
	if len(s.sessions) >= int(s.cfg.Capabilities.Limits.MaxResidentSessions) {
		s.mu.Unlock()
		writeError(w, http.StatusTooManyRequests, harnessv2.ErrorCodeRateLimited, "runtime pool is at resident-session capacity", nil, true)
		return nil, 0, 0
	}
	uid, gid, err := s.cfg.UIDAllocator.AllocateAboveReserve(sessionIdentityExhaustionReserve)
	if err != nil {
		s.drain.AcceptingNewSessions = false
		s.mu.Unlock()
		if errors.Is(err, acp.ErrUIDReserveReached) || errors.Is(err, acp.ErrUIDRangeExhausted) {
			writeError(w, http.StatusTooManyRequests, harnessv2.ErrorCodeRateLimited, "runtime pool is rotating before session identity exhaustion", nil, true)
			return nil, 0, 0
		}
		writeError(w, http.StatusInternalServerError, harnessv2.ErrorCodeSessionPoisoned, acp.SessionStageIdentityAllocation.FailureMessage(), nil, true)
		return nil, 0, 0
	}
	state := s.newCreatingSessionState(request, now)
	delete(s.failedCreates, request.Metadata.Fence.RuntimeSessionUID)
	recordSessionOperationLocked(state, request.Metadata, harnessv2.OperationPhaseRecorded, "", now)
	s.sessions[request.RuntimeSessionID] = state
	if s.sessionIdentityCapacity().RotationRequired() {
		s.drain.AcceptingNewSessions = false
	}
	s.mu.Unlock()
	return state, uid, gid
}

func (s *Server) newCreatingSessionState(request harnessv2.CreateRuntimeSessionRequest, now time.Time) *sessionState {
	return &sessionState{
		id:                     request.RuntimeSessionID,
		creating:               true,
		supportsNativeSessions: s.cfg.Capabilities.SupportsNativeSessions,
		descriptor: harnessv2.RuntimeSessionDescriptor{
			RuntimeSessionID: request.RuntimeSessionID, RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID,
			Generation: request.Metadata.Fence.RuntimeSessionGeneration, RuntimeInstanceID: s.cfg.Fence.RuntimeInstanceID,
			SupervisorBootID: s.cfg.Fence.SupervisorBootID, RuntimeProfileDigest: s.cfg.Fence.RuntimeProfileDigest,
			State: harnessv2.RuntimeSessionStateCreating, WorkspaceBaseline: request.Workspace.Baseline,
			CreatedAt: now, LastTransitionAt: now,
		},
		operations:         make(map[harnessv2.OperationID]harnessv2.OperationRecord),
		operationRetention: make(map[harnessv2.OperationID]time.Time),
		operationReplays:   make(map[harnessv2.OperationID]*operationReplay),
		permissions:        make(map[harnessv2.PermissionRequestID]permissionState),
		deltas:             make(map[harnessv2.WorkspaceDeltaID]harnessv2.CreateWorkspaceDeltaResponse),
	}
}

func classifyFailedSessionCreate(metadata harnessv2.MutationMetadata, createErr error) (failedCreateReplay, bool) {
	failure := failedCreateReplay{
		operationID: metadata.OperationID, requestDigest: metadata.RequestDigest,
		statusCode: http.StatusInternalServerError, code: harnessv2.ErrorCodeSessionPoisoned,
		message: safeError(createErr), retryable: true,
	}
	if isSessionCreationResumeLost(createErr) {
		failure.statusCode = http.StatusConflict
		failure.code = harnessv2.ErrorCodeWorkspaceResumeLost
		failure.retryable = false
		return failure, true
	}
	if rejection, rejected := sessionCreationRejection(createErr); rejected {
		failure.statusCode = http.StatusBadRequest
		failure.code = harnessv2.ErrorCodeInvalidRequest
		failure.retryable = false
		failure.message = rejection
		return failure, true
	}
	return failure, false
}

//nolint:gocyclo // Session creation and its resource cleanup paths form one admission transaction.
func (s *Server) createSession(
	ctx context.Context,
	request harnessv2.CreateRuntimeSessionRequest,
	now time.Time,
	uid int,
	gid int,
	timings *sessionStartTimings,
) (
	resultRuntime *acp.RuntimeSession, resultDescriptor harnessv2.RuntimeSessionDescriptor, resultPaths acp.SessionPaths,
	resultBaseline *workspacedelta.Snapshot, resultProviderProxy *providerProxySession, resultMCPProxy *mcpProxySession,
	resultDiagnosticFilter *AgentDiagnosticFilter, resultErr error,
) {
	if err := s.validateNativeRestoreSize(request); err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageNativeSessionSize, err)
	}
	pathID := sessionPathID(request.Metadata.Fence.RuntimeSessionUID, request.Metadata.Fence.RuntimeSessionGeneration)
	paths, err := acp.PrepareSessionPaths(s.cfg.SessionBaseDir, pathID)
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStagePathPreparation, err)
	}
	timings.mark("sessionPaths")
	cleanup := true
	journal := nativeInstallJournal{}
	defer func() {
		if !cleanup {
			return
		}
		paths.ReleaseWorkspaceIdentity()
		if journal.dir == "" {
			_ = os.RemoveAll(paths.Root)
			return
		}
		if cleanupErr := cleanupFailedNativeCreate(paths, journal.dir, journal.owned); cleanupErr != nil {
			resultPaths = paths
			resultErr = sessionCreationFailed(acp.SessionStageNativeCreateFilesystemCleanup, &createCleanupUnprovenError{Err: errors.Join(resultErr, cleanupErr)})
		}
	}()
	sessionComponent := s.cfg.DurableWorkspaceKey
	if sessionComponent == "" {
		sessionComponent = string(request.Metadata.Fence.RuntimeSessionUID)
	}
	resumedFromCheckpoint, err := s.attachDurableWorkspace(request, sessionComponent, &paths)
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, err
	}
	if s.cfg.DurableWorkspaceDir != "" {
		timings.mark("durableWorkspace")
	}
	if request.Workspace.Merge != nil && resumedFromCheckpoint {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationRejected(errors.New("base merge requires fresh workspace materialization"))
	}
	if !resumedFromCheckpoint {
		if err := s.materializeSessionWorkspace(ctx, request, paths.Workspace); err != nil {
			return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, err
		}
		timings.mark("workspaceMaterialization")
	}
	baseline, err := s.captureSessionBaseline(ctx, request, paths, resumedFromCheckpoint)
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, err
	}
	timings.mark("baselineCapture")
	if s.cfg.Provider.ValidateWorkspace != nil {
		if err := s.cfg.Provider.ValidateWorkspace(paths); err != nil {
			return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationRejected(err)
		}
		timings.mark("workspaceValidation")
	}
	if s.cfg.Provider.PrepareSession != nil {
		if err := s.cfg.Provider.PrepareSession(paths); err != nil {
			return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageProviderHomePreparation, err)
		}
		timings.mark("providerHome")
	}
	providerProxy, proxyBinding, err := s.providerProxy.newSessionForRequest(request)
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageProviderProxySetup, err)
	}
	cleanupProviderProxy := true
	defer func() {
		if cleanupProviderProxy {
			providerProxy.close()
		}
	}()
	if s.cfg.Provider.BindProviderProxy != nil {
		if err := s.cfg.Provider.BindProviderProxy(paths, proxyBinding); err != nil {
			return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageProviderHomePreparation, err)
		}
	}
	mcpProxy, mcpServer, err := s.mcpProxy.newSession(request.Metadata.Fence, request.MCPConfiguration)
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageMCPProxySetup, err)
	}
	cleanupMCPProxy := true
	defer func() {
		if cleanupMCPProxy {
			mcpProxy.close()
		}
	}()
	timings.mark("proxySetup")
	projection, envValues, err := s.projectProviderSession(request, paths, proxyBinding)
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, err
	}
	if err := writeToolboxLoginProfile(paths.Home, s.cfg.Toolboxes); err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageToolboxLoginProfile, err)
	}
	if err := materializeSessionSkills(s.cfg.Provider.Kind, s.cfg.Skills, skillMountRoot, paths); err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageSkillProjection, err)
	}
	azureEnvironment, err := s.attachAzureGateway(mcpProxy, request.MCPConfiguration, paths.Home, uid, gid)
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageAzureGatewaySetup, err)
	}
	maps.Copy(envValues, azureEnvironment)
	timings.mark("providerConfiguration")
	resumeSessionID := ""
	if request.NativeRestore != nil {
		retainFiles, err := s.restoreNativeSession(ctx, request.NativeRestore.Snapshot, paths, pathID, &journal)
		if retainFiles {
			cleanup = false
			return nil, harnessv2.RuntimeSessionDescriptor{}, paths, nil, nil, nil, nil, err
		}
		if err != nil {
			return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, err
		}
		resumeSessionID = request.NativeRestore.Snapshot.ProviderSessionID
		timings.mark("nativeRestore")
	}
	if err := s.secureSessionTree(&paths, projection.Instructions, request.Workspace.Intent, uid, gid); err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, err
	}
	environment, err := acp.BuildChildEnvironment(paths, acp.EnvironmentConfig{
		PATH: harnessv2.RuntimeToolboxChildPath(acp.DefaultChildPath, s.cfg.Toolboxes), Values: envValues,
	})
	if err != nil {
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageProviderEnvironmentSetup, err)
	}
	if resumedFromCheckpoint {
		if err := acp.MarkDurableSessionWorkspaceResumePending(
			s.cfg.DurableWorkspaceDir, sessionComponent,
		); err != nil {
			return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageDurableWorkspacePendingMark, err)
		}
	}
	timings.mark("ownershipAndEnvironment")
	var (
		validateAdapterRelaunch func() error
		relaunched              *acp.RuntimeSession
	)
	if validate := s.cfg.Provider.ValidateWorkspace; validate != nil {
		check := validateWorkspaceAsSessionChild(validate, paths, uid, gid)
		sessionID := request.RuntimeSessionID
		validateAdapterRelaunch = func() error {
			if err := s.quiesceOperatorsBeforeRelaunch(sessionID, relaunched); err != nil {
				return err
			}
			return check()
		}
	}
	runtimeSession, err := acp.NewRuntimeSession(ctx, acp.RuntimeSessionConfig{
		ID:            string(request.RuntimeSessionID),
		Generation:    int64(request.Metadata.Fence.RuntimeSessionGeneration),
		ProfileDigest: string(request.Metadata.Fence.RuntimeProfileDigest),
		Process: acp.ProcessConfig{
			Command:       s.cfg.Provider.Command,
			Args:          append(append([]string(nil), s.cfg.Provider.Args...), projection.AdditionalArgs...),
			Environment:   environment,
			Paths:         paths,
			UID:           uid,
			GID:           gid,
			ClientOptions: acp.Options{MaxMessageBytes: s.cfg.Capabilities.Limits.MaxRequestBytes},
		},
		MCPServers:              []acp.MCPServer{mcpServer},
		NewSessionMeta:          projection.NewSessionMeta,
		RequiredModeID:          projection.RequiredModeID,
		ResumeSessionID:         resumeSessionID,
		AuthMethodID:            s.cfg.Provider.AuthMethodID,
		ValidateAdapterRelaunch: validateAdapterRelaunch,
		InitializeTimeout:       defaultDuration(s.cfg.InitializeTimeout, acp.DefaultInitializeTimeout),
		PromptLease:             time.Duration(s.cfg.Capabilities.Limits.MaxPromptLeaseMillis) * time.Millisecond,
		PermissionTimeout:       defaultDuration(s.cfg.PermissionTimeout, acp.DefaultPermissionTimeout),
		CancelGrace:             defaultDuration(s.cfg.CancelGrace, acp.DefaultStopGrace),
		MaxBufferedEvents:       s.cfg.Capabilities.Limits.MaxBufferedEvents,
		MaxBufferedEventBytes:   supervisorMaxBufferedPromptEventBytes,
	})
	timings.mark("adapterStartup")
	if err != nil {
		initialization, failed := errors.AsType[*acp.InitializationError](err)
		if failed && initialization.RuntimeSession() != nil {
			timings.recordAdapter(initialization.RuntimeSession().StartupTimings())
		}
		if failed && !initialization.Cleanup.Proven {
			cleanup = false
			return initialization.RuntimeSession(), harnessv2.RuntimeSessionDescriptor{}, paths, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageProviderAdapterInitialization, &createCleanupUnprovenError{Err: err})
		}
		return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, sessionCreationFailed(acp.SessionStageProviderAdapterInitialization, err)
	}
	timings.recordAdapter(runtimeSession.StartupTimings())
	relaunched = runtimeSession
	if s.cfg.DurableWorkspaceDir != "" {
		retainFiles, err := s.commitDurableWorkspace(ctx, request, sessionComponent, runtimeSession)
		if retainFiles {
			cleanup = false
			return runtimeSession, harnessv2.RuntimeSessionDescriptor{}, paths, nil, nil, nil, nil, err
		}
		if err != nil {
			return nil, harnessv2.RuntimeSessionDescriptor{}, acp.SessionPaths{}, nil, nil, nil, nil, err
		}
		timings.mark("durableCommit")
	}
	cleanup = false
	cleanupProviderProxy = false
	cleanupMCPProxy = false
	descriptor := harnessv2.RuntimeSessionDescriptor{
		RuntimeSessionID:     request.RuntimeSessionID,
		RuntimeSessionUID:    request.Metadata.Fence.RuntimeSessionUID,
		Generation:           request.Metadata.Fence.RuntimeSessionGeneration,
		RuntimeInstanceID:    s.cfg.Fence.RuntimeInstanceID,
		SupervisorBootID:     s.cfg.Fence.SupervisorBootID,
		RuntimeProfileDigest: s.cfg.Fence.RuntimeProfileDigest,
		State:                harnessv2.RuntimeSessionStateIdle,
		ProviderSessionID:    runtimeSession.ProviderSessionID(),
		WorkspaceBaseline:    request.Workspace.Baseline,
		CreatedAt:            now,
		LastTransitionAt:     now,
	}
	if request.NativeRestore != nil {
		descriptor.NativeRestoration = &harnessv2.NativeSessionRestoration{DataDigest: request.NativeRestore.Snapshot.DataDigest, ProviderSessionID: resumeSessionID, Loaded: true}
	}
	return runtimeSession, descriptor, paths, baseline, providerProxy, mcpProxy, projection.AgentDiagnosticFilter, nil
}

func (s *Server) attachDurableWorkspace(
	request harnessv2.CreateRuntimeSessionRequest,
	sessionComponent string,
	paths *acp.SessionPaths,
) (bool, error) {
	if request.Workspace.ExpectDurableResume && s.cfg.DurableWorkspaceDir == "" {
		return false, sessionCreationResumeLost(
			errors.New("controller expects a committed durable checkpoint, but this runtime has no durable workspace root"))
	}
	if s.cfg.DurableWorkspaceDir == "" {
		return false, nil
	}
	sessionIdentityHighWater := s.cfg.UIDAllocator.Capacity() - s.cfg.UIDAllocator.Remaining()
	workspaceDir, committed, durableErr := acp.PrepareDurableSessionWorkspace(
		s.cfg.DurableWorkspaceDir, sessionComponent, sessionIdentityHighWater,
	)
	if durableErr != nil {
		return false, durableWorkspacePreparationFailed(request.Workspace.ExpectDurableResume, durableErr)
	}
	if request.Workspace.ExpectDurableResume && committed == nil {
		if err := s.verifyAuthorizedDurableTransition(request, sessionComponent); err != nil {
			return false, err
		}
	}
	paths.Workspace = workspaceDir
	if committed != nil {
		if request.Workspace.ExpectDurableResume &&
			committed.SessionGeneration < request.Workspace.ExpectDurableResumeMinGeneration {
			return false, sessionCreationResumeLost(
				fmt.Errorf(
					"committed durable checkpoint records session generation %d, older than the controller's floor %d; a stale snapshot restore is refused",
					committed.SessionGeneration, request.Workspace.ExpectDurableResumeMinGeneration))
		}
		if acp.SameDurableWorkspaceIdentity(
			acp.StableDurableWorkspaceIdentity(committed.RepositoryIdentity, committed.Revision),
			acp.StableDurableWorkspaceIdentity(request.Workspace.Baseline.RepositoryIdentity, request.Workspace.Baseline.Revision),
		) {
			if err := acp.ReclaimSessionOwnership(paths.Workspace); err != nil {
				return false, sessionCreationFailed(acp.SessionStageDurableWorkspaceOwnershipReclaim, err)
			}
			return true, nil
		}
		if request.Workspace.ExpectDurableResume {
			if !durableResumeTransitionAuthorized(
				committed.RepositoryIdentity, committed.Revision, request.Workspace.ExpectDurableResumeFrom,
			) {
				return false, sessionCreationResumeLost(
					errors.New("committed durable checkpoint binds a different repository identity than the resumed lineage; refusing to wipe it"))
			}
		}
		workspaceDir, err := s.replaceDurableWorkspace(request, sessionComponent, sessionIdentityHighWater)
		if err != nil {
			return false, err
		}
		paths.Workspace = workspaceDir
	}
	return false, nil
}

func (s *Server) verifyAuthorizedDurableTransition(request harnessv2.CreateRuntimeSessionRequest, sessionComponent string) error {
	transition, transitionErr := acp.DurableWorkspaceTransitionTarget(s.cfg.DurableWorkspaceDir, sessionComponent)
	if transitionErr != nil {
		return sessionCreationFailed(acp.SessionStageDurableWorkspaceTransitionRecord, transitionErr)
	}
	if transition == nil || !acp.SameDurableWorkspaceIdentity(
		acp.StableDurableWorkspaceIdentity(transition.RepositoryIdentity, transition.Revision),
		acp.StableDurableWorkspaceIdentity(request.Workspace.Baseline.RepositoryIdentity, request.Workspace.Baseline.Revision),
	) {
		return sessionCreationResumeLost(
			errors.New("controller expects a committed durable checkpoint for this session, but none exists on the durable volume"))
	}
	if transition.SessionGeneration < request.Workspace.ExpectDurableResumeMinGeneration {
		return sessionCreationResumeLost(
			fmt.Errorf(
				"authorized durable transition records session generation %d, older than the controller's floor %d; a stale snapshot restore is refused",
				transition.SessionGeneration, request.Workspace.ExpectDurableResumeMinGeneration))
	}
	return nil
}

func (s *Server) replaceDurableWorkspace(
	request harnessv2.CreateRuntimeSessionRequest,
	sessionComponent string,
	sessionIdentityHighWater int,
) (string, error) {
	if err := acp.MarkDurableWorkspaceTransitionAuthorized(
		s.cfg.DurableWorkspaceDir, sessionComponent,
		s.durableWorkspaceBinding(request),
	); err != nil {
		return "", sessionCreationFailed(acp.SessionStageDurableWorkspaceTransitionStaging, err)
	}
	if err := acp.WipeDurableSessionWorkspace(s.cfg.DurableWorkspaceDir, sessionComponent); err != nil {
		return "", sessionCreationFailed(acp.SessionStageDurableWorkspaceTransition, err)
	}
	workspaceDir, _, durableErr := acp.PrepareDurableSessionWorkspace(
		s.cfg.DurableWorkspaceDir, sessionComponent, sessionIdentityHighWater,
	)
	if durableErr != nil {
		return "", durableWorkspacePreparationFailed(request.Workspace.ExpectDurableResume, durableErr)
	}
	return workspaceDir, nil
}

func (s *Server) durableWorkspaceBinding(request harnessv2.CreateRuntimeSessionRequest) acp.DurableWorkspaceBinding {
	return acp.DurableWorkspaceBinding{
		RepositoryIdentity: request.Workspace.Baseline.RepositoryIdentity,
		Revision:           request.Workspace.Baseline.Revision,
		SessionIdentityHighWater: s.cfg.UIDAllocator.Capacity() -
			s.cfg.UIDAllocator.Remaining(),
		SessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration,
	}
}

func (s *Server) materializeSessionWorkspace(ctx context.Context, request harnessv2.CreateRuntimeSessionRequest, workspace string) error {
	materialization := request
	if merge := request.Workspace.Merge; merge != nil {
		materialization.Workspace.Merge = nil
		materialization.Workspace.Baseline.MergeRevision = ""
		materialization.Workspace.Baseline.Artifact = &merge.Artifact
		materialization.WorkspaceArtifactAuthorization = request.MergeArtifactAuthorization
		materialization.MergeArtifactAuthorization = nil
	}
	if err := s.cfg.WorkspaceMaterializer.Materialize(ctx, materialization, workspace); err != nil {
		return sessionCreationFailed(acp.SessionStageWorkspaceMaterialization, err)
	}
	return nil
}

func (s *Server) captureSessionBaseline(
	ctx context.Context,
	request harnessv2.CreateRuntimeSessionRequest,
	paths acp.SessionPaths,
	resumedFromCheckpoint bool,
) (*workspacedelta.Snapshot, error) {
	var baseline *workspacedelta.Snapshot
	var err error
	if resumedFromCheckpoint || request.Workspace.Merge != nil {
		baseline, err = s.reconstructSessionBaseline(ctx, request, paths.Root)
		if err != nil {
			return nil, err
		}
	} else {
		if request.Workspace.Intent == harnessv2.WorkspaceIntentRead {
			if err = acp.PrepareReadOnlyWorkspaceModes(paths.Workspace); err != nil {
				return nil, sessionCreationFailed(acp.SessionStageWorkspaceReadOnlyModes, err)
			}
		}
		baseline, err = workspacedelta.CaptureContext(ctx, paths.Workspace, s.baselineCaptureOptions())
		if err != nil {
			return nil, sessionCreationFailed(acp.SessionStageWorkspaceBaselineCapture, err)
		}
	}
	if merge := request.Workspace.Merge; merge != nil {
		if err = baseline.CaptureMerge(ctx, paths.Workspace, merge.Conflicts); err != nil {
			return nil, mergeCaptureFailure(ctx, err)
		}
	}
	return baseline, nil
}

func (s *Server) reconstructSessionBaseline(
	ctx context.Context,
	request harnessv2.CreateRuntimeSessionRequest,
	sessionRoot string,
) (*workspacedelta.Snapshot, error) {
	baselineDir := filepath.Join(sessionRoot, "baseline-reconstruction")
	if err := os.MkdirAll(baselineDir, 0o700); err != nil {
		return nil, sessionCreationFailed(acp.SessionStageBaselineReconstructionRoot, err)
	}
	if err := s.cfg.WorkspaceMaterializer.Materialize(ctx, request, baselineDir); err != nil {
		return nil, sessionCreationFailed(acp.SessionStageBaselineReconstructionMaterialization, err)
	}
	if request.Workspace.Intent == harnessv2.WorkspaceIntentRead {
		if err := acp.PrepareReadOnlyWorkspaceModes(baselineDir); err != nil {
			return nil, sessionCreationFailed(acp.SessionStageBaselineReconstructionReadOnlyModes, err)
		}
	}
	baseline, err := workspacedelta.CaptureContext(ctx, baselineDir, s.baselineCaptureOptions())
	if err != nil {
		return nil, sessionCreationFailed(acp.SessionStageBaselineReconstructionCapture, err)
	}
	if err := os.RemoveAll(baselineDir); err != nil {
		return nil, sessionCreationFailed(acp.SessionStageBaselineReconstructionCleanup, err)
	}
	return baseline, nil
}

func (s *Server) projectProviderSession(
	request harnessv2.CreateRuntimeSessionRequest,
	paths acp.SessionPaths,
	proxyBinding ProviderProxyBinding,
) (ProviderSessionProjection, map[string]string, error) {
	projection := ProviderSessionProjection{}
	if s.cfg.Provider.ProjectSession != nil {
		var err error
		projection, err = s.cfg.Provider.ProjectSession(request, paths, proxyBinding)
		if err != nil {
			return ProviderSessionProjection{}, nil, sessionCreationFailed(acp.SessionStageProviderSessionProjection, err)
		}
	}
	envValues := cloneStringMap(s.cfg.Provider.Environment)
	if s.cfg.Provider.EnvironmentForSession != nil {
		values, envErr := s.cfg.Provider.EnvironmentForSession(request, paths, proxyBinding)
		if envErr != nil {
			return ProviderSessionProjection{}, nil, sessionCreationFailed(acp.SessionStageProviderEnvironmentSetup, envErr)
		}
		maps.Copy(envValues, values)
	}
	maps.Copy(envValues, projection.Environment)
	return projection, envValues, nil
}

type nativeInstallJournal struct {
	dir   string
	owned bool
}

func (s *Server) restoreNativeSession(
	ctx context.Context,
	snapshot harnessv2.NativeSessionSnapshot,
	paths acp.SessionPaths,
	pathID string,
	journal *nativeInstallJournal,
) (retainFiles bool, err error) {
	if !s.cfg.Capabilities.SupportsNativeSessions || s.cfg.Provider.Kind != providerKindCodex || snapshot.ProviderVersion != acp.CodexCLIVersion {
		return false, sessionCreationFailed(acp.SessionStageNativeSessionCompatibility, fmt.Errorf("native session requires the pinned Codex provider"))
	}
	summary, inspectErr := codexstate.Inspect(ctx, snapshot.Data, s.cfg.Capabilities.Limits.EffectiveMaxNativeSessionBytes())
	if inspectErr != nil || summary.ThreadID != snapshot.ProviderSessionID || summary.DataDigest != snapshot.DataDigest {
		return false, sessionCreationFailed(acp.SessionStageNativeSessionValidation, fmt.Errorf("native bundle does not match restore metadata"))
	}
	journal.dir = filepath.Join(s.cfg.SessionBaseDir, ".native-install", pathID)
	_, journalErr := os.Lstat(journal.dir)
	if journalErr != nil && !errors.Is(journalErr, os.ErrNotExist) {
		return false, sessionCreationFailed(acp.SessionStageNativeSessionJournalInspection, journalErr)
	}
	journal.owned = errors.Is(journalErr, os.ErrNotExist)
	if _, installErr := codexstate.Install(ctx, snapshot.Data, filepath.Join(paths.Home, ".codex"), paths.Workspace, journal.dir, s.cfg.Capabilities.Limits.EffectiveMaxNativeSessionBytes()); installErr != nil {
		if isNativeInstallUnknown(installErr) {
			return true, sessionCreationFailed(acp.SessionStageNativeSessionInstallation, installErr)
		}
		return false, sessionCreationFailed(acp.SessionStageNativeSessionInstallation, installErr)
	}
	return false, nil
}

func (s *Server) secureSessionTree(
	paths *acp.SessionPaths,
	instructions *acp.InstructionProjection,
	intent harnessv2.WorkspaceIntent,
	uid, gid int,
) error {
	if err := recordSessionWorkspaceIdentity(paths); err != nil {
		return sessionCreationFailed(acp.SessionStageWorkspaceIdentity, err)
	}
	if err := finalizeSessionOwnership(paths.Root, uid, gid); err != nil {
		return sessionCreationFailed(acp.SessionStageOwnershipFinalization, err)
	}
	if instructions != nil {
		if err := acp.ProjectInstructions(*paths, *instructions, gid); err != nil {
			return sessionCreationFailed(acp.SessionStageProtectedInstructionProjection, err)
		}
	}
	if s.cfg.DurableWorkspaceDir != "" {
		if err := finalizeSessionOwnership(paths.Workspace, uid, gid); err != nil {
			return sessionCreationFailed(acp.SessionStageDurableWorkspaceOwnershipFinalization, err)
		}
	}
	if intent == harnessv2.WorkspaceIntentRead {
		if err := acp.ProtectReadOnlySessionWorkspace(*paths, uid, gid); err != nil {
			return sessionCreationFailed(acp.SessionStageReadOnlyWorkspaceProtection, err)
		}
	}
	return nil
}

func (s *Server) commitDurableWorkspace(
	ctx context.Context,
	request harnessv2.CreateRuntimeSessionRequest,
	sessionComponent string,
	runtimeSession *acp.RuntimeSession,
) (retainFiles bool, err error) {
	if commitErr := acp.CommitDurableSessionWorkspace(
		s.cfg.DurableWorkspaceDir,
		sessionComponent,
		s.durableWorkspaceBinding(request),
	); commitErr != nil {
		cleanupResult, deleteErr := runtimeSession.Delete(ctx)
		if deleteErr != nil || !cleanupResult.Proven {
			if request.NativeRestore != nil {
				return true, sessionCreationFailed(acp.SessionStageDurableWorkspaceCommit, &createCleanupUnprovenError{Err: errors.Join(commitErr, deleteErr)})
			}
			s.poisonPool("durable_commit_session_cleanup_unproven")
		}
		return false, sessionCreationFailed(acp.SessionStageDurableWorkspaceCommit, commitErr)
	}
	return false, nil
}

func (s *Server) authorizeController(w http.ResponseWriter, r *http.Request) bool {
	if !s.cfg.bearerMatches(r.Header.Get("Authorization")) {
		writeError(w, http.StatusUnauthorized, harnessv2.ErrorCodeUnauthenticated, "controller authentication failed", nil, false)
		return false
	}
	return true
}

func (s *Server) authorizeMutation(w http.ResponseWriter, r *http.Request, metadata harnessv2.MutationMetadata, requireSession bool) bool {
	if !s.authorizeController(w, r) {
		return false
	}
	if !s.cfg.RequireCapabilities {
		return true
	}
	if err := harnessv2.VerifyOperationCapability(s.cfg.CapabilitySecret, r.Header.Get(OperationCapabilityHeader), metadata, requireSession, time.Now().UTC()); err != nil {
		writeError(w, http.StatusForbidden, harnessv2.ErrorCodeForbidden, "operation capability authorization failed", nil, false)
		return false
	}
	return true
}

func (s *Server) expectedFence(sessionUID harnessv2.RuntimeSessionUID, generation uint64) harnessv2.Fence {
	fence := s.cfg.Fence
	fence.RuntimeSessionUID = sessionUID
	fence.RuntimeSessionGeneration = generation
	return fence
}

func (s *Server) decodeMutation(w http.ResponseWriter, r *http.Request, target any, requireSession bool, _ harnessv2.MutationMetadata) bool {
	_ = requireSession
	return s.decodeAuthenticatedJSON(w, r, target)
}

func (s *Server) decodeAuthenticatedJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if !s.authorizeController(w, r) {
		return false
	}
	return decodeJSON(w, r, s.cfg.Capabilities.Limits.MaxRequestBytes, target)
}

func (s *Server) decodeAuthenticatedCreateJSON(w http.ResponseWriter, r *http.Request, target *harnessv2.CreateRuntimeSessionRequest) bool {
	if !s.authorizeController(w, r) {
		return false
	}
	limits := s.cfg.Capabilities.Limits
	body := &createRequestBodyCounter{ReadCloser: r.Body}
	r.Body = body
	if !decodeJSON(w, r, harnessv2.NativeSessionJSONLimit(limits.EffectiveMaxNativeSessionBytes()), target) {
		return false
	}
	if err := s.validateNativeRestoreSize(*target); err != nil {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, err.Error(), nil, false)
		return false
	}
	ordinaryBytes := body.bytesRead
	if target.NativeRestore != nil {
		ordinaryBytes -= base64.StdEncoding.EncodedLen(len(target.NativeRestore.Snapshot.Data)) + 2
	}
	if ordinaryBytes > limits.MaxRequestBytes {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "non-native create request exceeds the ordinary request limit", nil, false)
		return false
	}
	return true
}

func (s *Server) validateNativeRestoreSize(request harnessv2.CreateRuntimeSessionRequest) error {
	limit := s.cfg.Capabilities.Limits.EffectiveMaxNativeSessionBytes()
	if request.NativeRestore != nil && len(request.NativeRestore.Snapshot.Data) > limit {
		return fmt.Errorf("native session data exceeds configured maximum of %d bytes", limit)
	}
	return nil
}

type createRequestBodyCounter struct {
	io.ReadCloser
	bytesRead int
}

func (b *createRequestBodyCounter) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytesRead += n
	return n, err
}

func decodeJSON(w http.ResponseWriter, r *http.Request, limit int, target any) bool {
	body := http.MaxBytesReader(w, r.Body, int64(limit))
	defer body.Close() //nolint:errcheck
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "invalid JSON request", nil, false)
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, harnessv2.ErrorCodeInvalidRequest, "request contains trailing or invalid JSON", nil, false)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code harnessv2.ErrorCode, message string, classification *harnessv2.Classification, retryable bool) {
	writeJSON(w, status, harnessv2.ErrorResponse{
		Protocol: harnessv2.ProtocolVersion, Code: code, Message: message, Classification: classification, Retryable: retryable,
	})
}

func writeClassificationError(w http.ResponseWriter, classification harnessv2.Classification) {
	status := classification.HTTPStatus()
	code := harnessv2.ErrorCodeInvalidRequest
	switch classification.Class {
	case harnessv2.RequestClassificationDigestConflict:
		code = harnessv2.ErrorCodeDigestConflict
	case harnessv2.RequestClassificationStaleFence:
		code = harnessv2.ErrorCodeStaleFence
	case harnessv2.RequestClassificationExpired:
		code = harnessv2.ErrorCodeExpired
	case harnessv2.RequestClassificationAlreadyAccepted:
		code = harnessv2.ErrorCodeAlreadyAccepted
	case harnessv2.RequestClassificationSettled:
		code = harnessv2.ErrorCodeSettled
	case harnessv2.RequestClassificationDuplicate:
		status = http.StatusConflict
	case harnessv2.RequestClassificationFresh:
	}
	if status == 0 {
		status = http.StatusConflict
	}
	writeError(w, status, code, string(classification.Class), &classification, false)
}

func operationRecord(metadata harnessv2.MutationMetadata, phase harnessv2.OperationPhase, terminal harnessv2.EventType, now time.Time) harnessv2.OperationRecord {
	return harnessv2.OperationRecord{
		OperationID: metadata.OperationID, RequestDigest: metadata.RequestDigest, Phase: phase,
		TerminalEvent: terminal, RecordedAt: now, UpdatedAt: now,
	}
}

func operationPtr(records map[harnessv2.OperationID]harnessv2.OperationRecord, id harnessv2.OperationID) *harnessv2.OperationRecord {
	record, ok := records[id]
	if !ok {
		return nil
	}
	return &record
}

func sessionPathID(uid harnessv2.RuntimeSessionUID, generation uint64) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s:%d", uid, generation))
	return "session-" + hex.EncodeToString(sum[:])
}

func cloneStringMap(input map[string]string) map[string]string {
	result := make(map[string]string, len(input))
	maps.Copy(result, input)
	return result
}

func defaultDuration(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func safeError(err error) string {
	if creation, ok := errors.AsType[*sessionCreationError](err); ok {
		return creation.stage.FailureMessage()
	}
	return "runtime operation failed; consult bounded supervisor diagnostics"
}

func liveDescendantCount(runtime *acp.RuntimeSession) uint32 {
	if runtime == nil || runtime.Process() == nil || runtime.Process().PID() <= 0 {
		return 0
	}
	select {
	case <-runtime.Process().Done():
		return 0
	default:
		return 1
	}
}

func totalLiveDescendants(sessions []harnessv2.RuntimeSessionStatus) uint32 {
	var total uint32
	for _, session := range sessions {
		total += session.LiveDescendantCount
	}
	return total
}

func (s *Server) sessionIdentityCapacity() *harnessv2.SessionIdentityCapacity {
	return &harnessv2.SessionIdentityCapacity{
		Total:             uint64(s.cfg.UIDAllocator.Capacity()),
		Remaining:         uint64(s.cfg.UIDAllocator.Remaining()),
		ExhaustionReserve: sessionIdentityExhaustionReserve,
	}
}

func (s *Server) beginDrainLocked(reason string, now time.Time) []drainCleanupCandidate {
	if !s.drain.Requested {
		s.drain = harnessv2.DrainStatus{
			AcceptingNewSessions: false,
			Requested:            true,
			RequestedAt:          now,
			Reason:               reason,
		}
		s.lifecycle = drainingLifecycle(s.lifecycle)
	}
	cleanup := make([]drainCleanupCandidate, 0, len(s.sessions))
	for id, state := range s.sessions {
		if state.creating || state.drainCleanupScheduled || !isDrainCleanupState(state) {
			continue
		}
		state.drainCleanupScheduled = true
		cleanup = append(cleanup, drainCleanupCandidate{id: id, state: state})
	}
	return cleanup
}

func (s *Server) startDrainCleanup(cleanup []drainCleanupCandidate) {
	for _, candidate := range cleanup {
		go s.cleanupDrainedSession(candidate.id, candidate.state)
	}
}

func isDrainCleanupState(state *sessionState) bool {
	if state == nil || state.createCleanupUnproven != nil || retainsNativeCaptureEvidence(state) {
		return false
	}
	switch state.descriptor.State {
	case harnessv2.RuntimeSessionStateIdle, harnessv2.RuntimeSessionStatePoisoned, harnessv2.RuntimeSessionStatePublicationPrepared:
		return true
	case harnessv2.RuntimeSessionStateFinalizing:
		return state.publicationFinalization != nil
	case harnessv2.RuntimeSessionStateCreating, harnessv2.RuntimeSessionStatePromptRunning,
		harnessv2.RuntimeSessionStateValidating, harnessv2.RuntimeSessionStatePreparingPublication,
		harnessv2.RuntimeSessionStatePublishing, harnessv2.RuntimeSessionStateVerifying,
		harnessv2.RuntimeSessionStateCancelling, harnessv2.RuntimeSessionStateDeleting,
		harnessv2.RuntimeSessionStateDeleted:
	}
	return false
}

func (s *Server) cleanupDrainedSession(sessionID harnessv2.RuntimeSessionID, state *sessionState) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s.mu.Lock()
	if s.sessions[sessionID] != state || !state.drainCleanupScheduled {
		s.mu.Unlock()
		return
	}
	settled := state.prompt == nil || state.prompt.settlement != nil
	if state.creating || state.runtime == nil || !settled || !isDrainCleanupState(state) {
		state.drainCleanupScheduled = false
		s.mu.Unlock()
		return
	}
	setSessionState(state, harnessv2.RuntimeSessionStateDeleting)
	state.descriptor.LastTransitionAt = time.Now().UTC()
	s.mu.Unlock()
	if err := s.quiesceOperatorsBeforeTeardown(state); err != nil {
		s.failDrainCleanup(sessionID, state, "operator_quiesce_unproven")
		return
	}
	if state.mcpProxy != nil {
		state.mcpProxy.close()
	}
	var proxyErr error
	if state.providerProxy != nil {
		state.providerProxy.close()
		proxyErr = state.providerProxy.wait(ctx)
	}
	cleanup, deleteErr := state.runtime.Delete(ctx)
	if proxyErr != nil || deleteErr != nil || !cleanup.Proven {
		s.failDrainCleanup(sessionID, state, "drain_session_cleanup_unproven")
		return
	}
	if err := reclaimStoppedSessionOwnership(state.paths); err != nil {
		slog.Error("ACP drained runtime session cleanup failed", "stage", "ownership reclaim")
		s.failDrainCleanup(sessionID, state, "drain_session_root_ownership_reclaim_unproven")
		return
	}
	if err := s.removeSessionPrivateFiles(state); err != nil {
		s.failDrainCleanup(sessionID, state, "drain_session_root_cleanup_unproven")
		return
	}
	deletedAt := time.Now().UTC()
	s.mu.Lock()
	if s.sessions[sessionID] == state {
		tombstone := s.tombstoneSessionLocked(state, deletedAt)
		tombstone.drainCleaned = true
		s.tombstones[tombstone.RuntimeSessionUID] = tombstone
	}
	s.mu.Unlock()
}

func (s *Server) failDrainCleanup(sessionID harnessv2.RuntimeSessionID, state *sessionState, reason string) {
	s.mu.Lock()
	cleanup := s.poisonPoolLocked(reason)
	if s.sessions[sessionID] == state {
		setSessionState(state, harnessv2.RuntimeSessionStatePoisoned)
		state.descriptor.LastTransitionAt = time.Now().UTC()
		state.drainCleanupScheduled = false
	}
	s.mu.Unlock()
	s.startDrainCleanup(cleanup)
}

func (s *Server) tombstoneSessionLocked(state *sessionState, deletedAt time.Time) sessionTombstone {
	pruneSessionOperationsLocked(state, deletedAt)
	operations := make([]harnessv2.OperationRecord, 0, len(state.operations))
	for _, operation := range state.operations {
		operations = append(operations, operation)
	}
	tombstone := sessionTombstone{
		RuntimeSessionTombstone: harnessv2.RuntimeSessionTombstone{
			RuntimeSessionUID: state.descriptor.RuntimeSessionUID, RuntimeSessionGeneration: state.descriptor.Generation,
			RuntimeProfileDigest: state.descriptor.RuntimeProfileDigest, DeletedAt: deletedAt, Operations: operations,
		},
		sessionID:              state.id,
		cancellations:          make(map[harnessv2.OperationID]*operationReplay),
		cancellationOperations: make(map[harnessv2.OperationID]harnessv2.OperationRecord),
	}
	if state.prompt != nil && state.prompt.settlement != nil && state.prompt.settlement.Validate() == nil {
		tombstone.prompt = &retiredPromptSettlement{metadata: state.prompt.request.Metadata, settlement: *state.prompt.settlement}
	}
	for operationID, replay := range state.operationReplays {
		if replay.isCancellation {
			tombstone.cancellations[operationID] = replay
		}
	}
	delete(s.sessions, state.id)
	s.pruneTombstonesLocked(deletedAt)
	delete(s.failedCreates, tombstone.RuntimeSessionUID)
	s.tombstones[tombstone.RuntimeSessionUID] = tombstone
	return tombstone
}

func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	s.lifecycle = harnessv2.SupervisorLifecycleTerminating
	s.drain.AcceptingNewSessions = false
	sessions := make([]*sessionState, 0, len(s.sessions))
	for _, state := range s.sessions {
		if state.runtime != nil || state.providerProxy != nil || state.mcpProxy != nil {
			sessions = append(sessions, state)
		}
	}
	s.mu.Unlock()
	var errs []error
	for _, state := range sessions {
		s.mu.Lock()
		capture := state.nativeCapture
		retainEvidence := retainsNativeCaptureEvidence(state)
		s.mu.Unlock()
		if capture != nil {
			select {
			case <-capture.done:
			case <-ctx.Done():
				errs = append(errs, fmt.Errorf("native session capture still in progress: %w", ctx.Err()))
				continue
			}
		}
		if state.runtime != nil {
			if err := s.quiesceOperatorsBeforeTeardown(state); err != nil {
				errs = append(errs, fmt.Errorf("runtime session operator quiesce: %w", err))
				continue
			}
		}
		if state.mcpProxy != nil {
			state.mcpProxy.close()
		}
		if state.providerProxy != nil {
			state.providerProxy.close()
			if err := state.providerProxy.wait(ctx); err != nil {
				errs = append(errs, fmt.Errorf("provider proxy session cleanup: %w", err))
			}
		}
		if state.runtime != nil {
			cleanup, err := state.runtime.Delete(ctx)
			if err != nil || !cleanup.Proven {
				errs = append(errs, fmt.Errorf("runtime session cleanup unproven: %w", err))
			} else if err := reclaimStoppedSessionOwnership(state.paths); err != nil {
				errs = append(errs, fmt.Errorf("runtime session filesystem ownership reclaim: %w", err))
			} else if !retainEvidence {
				if err := s.removeSessionPrivateFiles(state); err != nil {
					errs = append(errs, fmt.Errorf("runtime session filesystem cleanup: %w", err))
				}
			}
		}
	}
	if err := s.providerProxy.close(ctx); err != nil {
		errs = append(errs, fmt.Errorf("provider proxy shutdown: %w", err))
	}
	if err := s.mcpProxy.close(ctx); err != nil {
		errs = append(errs, fmt.Errorf("MCP proxy shutdown: %w", err))
	}
	if s.identityLock != nil {
		if err := s.identityLock.Close(); err != nil {
			errs = append(errs, fmt.Errorf("session identity lock shutdown: %w", err))
		}
		s.identityLock = nil
	}
	return errors.Join(errs...)
}

func (s *Server) poisonPool(reason string) {
	s.mu.Lock()
	cleanup := s.poisonPoolLocked(reason)
	s.mu.Unlock()
	s.startDrainCleanup(cleanup)
}

func (s *Server) poisonPoolLocked(reason string) []drainCleanupCandidate {
	firstPoison := !s.poisoned
	for _, state := range s.sessions {
		if state.providerProxy != nil {
			state.providerProxy.revoke()
		}
		if state.mcpProxy != nil {
			state.mcpProxy.revoke(harnessv2.RuntimeSessionStatePoisoned)
		}
	}
	s.poisoned = true
	s.lifecycle = harnessv2.SupervisorLifecycleTerminating
	s.drain = harnessv2.DrainStatus{AcceptingNewSessions: false, Requested: true, RequestedAt: time.Now().UTC(), Reason: reason, WorkerEvictionAt: s.drain.WorkerEvictionAt}
	if !firstPoison {
		return nil
	}
	return s.beginDrainLocked(reason, s.drain.RequestedAt)
}

func (s *Server) BeginDrain(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drain.Requested {
		return
	}
	s.drain = harnessv2.DrainStatus{
		AcceptingNewSessions: false,
		Requested:            true,
		RequestedAt:          time.Now().UTC(),
		Reason:               reason,
	}
	s.lifecycle = drainingLifecycle(s.lifecycle)
}

func drainingLifecycle(current harnessv2.SupervisorLifecycle) harnessv2.SupervisorLifecycle {
	if current == harnessv2.SupervisorLifecycleTerminating {
		return current
	}
	return harnessv2.SupervisorLifecycleDraining
}

func durableResumeTransitionAuthorized(committedIdentity, committedRevision, expectedPrior string) bool {
	expectedPrior = strings.TrimSpace(expectedPrior)
	if expectedPrior == "" {
		return false
	}
	return acp.SameDurableWorkspaceIdentity(
		acp.StableDurableWorkspaceIdentity(committedIdentity, committedRevision),
		expectedPrior,
	)
}

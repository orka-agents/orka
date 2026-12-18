package service

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/publisher"
	"github.com/orka-agents/orka/internal/workspacedelta"
)

const (
	ProtocolVersion = "orka.workspace-publisher.v1"

	BaseMergeFeature               = "base-merge.v1"
	PullRequestPresentationFeature = "pull-request-presentation.v1"

	HealthPath                    = "/v1/health"
	CapabilitiesPath              = "/v1/capabilities"
	WorkspaceResolvePath          = "/v1/workspaces/resolve"
	WorkspacePreparePath          = "/v1/workspaces/prepare"
	PublicationPreflightPath      = "/v1/publications/preflight"
	PublicationPreparePath        = "/v1/publications/prepare"
	PublicationPublishPath        = "/v1/publications/publish"
	PublicationVerifyPath         = "/v1/publications/verify"
	PublicationReclaimPath        = "/v1/publications/reclaim"
	PullRequestCommentPath        = "/v1/pull-requests/comment"
	PullRequestCommentReceiptPath = "/v1/pull-requests/comment/receipt"
	PullRequestReconcilePath      = "/v1/pull-requests/reconcile"
	BranchRebasePath              = "/v1/branches/rebase"
	OperationCapabilityHeader     = "X-Orka-Publisher-Operation-Capability"
	OperationRequestDigestHeader  = "X-Orka-Publisher-Request-Digest"
	DeltaRejectionStageHeader     = "X-Orka-Publisher-Delta-Rejection-Stage"
)

type Operation string

const (
	OperationWorkspaceResolve          Operation = "workspace.resolve"
	OperationWorkspacePrepare          Operation = "workspace.prepare"
	OperationPublicationPreflight      Operation = "publication.preflight"
	OperationPublicationPrepare        Operation = "publication.prepare"
	OperationPublicationPublish        Operation = "publication.publish"
	OperationPublicationVerify         Operation = "publication.verify"
	OperationPublicationReclaim        Operation = "publication.reclaim"
	OperationPullRequestComment        Operation = "pull-request.comment"
	OperationPullRequestCommentReceipt Operation = "pull-request.comment-receipt"
	OperationPullRequestReconcile      Operation = "pull-request.reconcile"
	OperationBranchRebase              Operation = "branch.rebase"
)

func (o Operation) Path() string {
	switch o {
	case OperationWorkspaceResolve:
		return WorkspaceResolvePath
	case OperationWorkspacePrepare:
		return WorkspacePreparePath
	case OperationPublicationPreflight:
		return PublicationPreflightPath
	case OperationPublicationPrepare:
		return PublicationPreparePath
	case OperationPublicationPublish:
		return PublicationPublishPath
	case OperationPublicationVerify:
		return PublicationVerifyPath
	case OperationPublicationReclaim:
		return PublicationReclaimPath
	case OperationPullRequestComment:
		return PullRequestCommentPath
	case OperationPullRequestCommentReceipt:
		return PullRequestCommentReceiptPath
	case OperationPullRequestReconcile:
		return PullRequestReconcilePath
	case OperationBranchRebase:
		return BranchRebasePath
	default:
		return ""
	}
}

type OperationMetadata struct {
	Namespace     string `json:"namespace"`
	OperationID   string `json:"operationId"`
	TaskID        string `json:"taskId,omitempty"`
	PublicationID string `json:"publicationId,omitempty"`
}

type CredentialKind string

type CredentialRole string

const (
	CredentialHTTPExtraHeader CredentialKind = "http-extra-header"
	CredentialForgeToken      CredentialKind = "forge-token"
	CredentialSSHSigningKey   CredentialKind = "ssh-signing-key"

	CredentialRoleSourceRead  CredentialRole = "SourceRead"
	CredentialRoleTargetRead  CredentialRole = "TargetRead"
	CredentialRoleTargetWrite CredentialRole = "TargetWrite"
	CredentialRoleForge       CredentialRole = "Forge"
	CredentialRoleCommitSign  CredentialRole = "CommitSign"
)

type CredentialReference struct {
	Name string         `json:"name"`
	Kind CredentialKind `json:"kind"`
	Role CredentialRole `json:"role,omitempty"`
}

type WorkspaceLimits struct {
	MaxEntries       int   `json:"maxEntries,omitempty"`
	MaxFileBytes     int64 `json:"maxFileBytes,omitempty"`
	MaxExpandedBytes int64 `json:"maxExpandedBytes,omitempty"`
	MaxArtifactBytes int64 `json:"maxArtifactBytes,omitempty"`
	MaxPathBytes     int   `json:"maxPathBytes,omitempty"`
}

type WorkspaceResolveRequest struct {
	Metadata      OperationMetadata    `json:"metadata"`
	Source        publisher.Repository `json:"source"`
	SourceRef     string               `json:"sourceRef"`
	CredentialRef *CredentialReference `json:"credentialRef,omitempty"`
}

type WorkspaceResolveResponse struct {
	OperationID   string `json:"operationId"`
	RequestDigest string `json:"requestDigest"`
	RepositoryID  string `json:"repositoryId"`
	SourceRef     string `json:"sourceRef"`
	BaselineOID   string `json:"baselineOid"`
}

type WorkspacePrepareRequest struct {
	Merge         *publisher.BaseMerge `json:"merge,omitempty"`
	Metadata      OperationMetadata    `json:"metadata"`
	Source        publisher.Repository `json:"source"`
	SourceRef     string               `json:"sourceRef"`
	BaselineOID   string               `json:"baselineOid"`
	CredentialRef *CredentialReference `json:"credentialRef,omitempty"`
	Limits        WorkspaceLimits      `json:"limits,omitempty"`
}

type WorkspacePrepareResponse struct {
	Merge          *harnessv2.WorkspaceMerge   `json:"merge,omitempty"`
	OperationID    string                      `json:"operationId"`
	RequestDigest  string                      `json:"requestDigest"`
	RepositoryID   string                      `json:"repositoryId"`
	SourceRef      string                      `json:"sourceRef"`
	BaselineOID    string                      `json:"baselineOid"`
	TreeOID        string                      `json:"treeOid"`
	ManifestDigest string                      `json:"manifestDigest"`
	EntryCount     int                         `json:"entryCount"`
	ExpandedBytes  int64                       `json:"expandedBytes"`
	Artifact       harnessv2.ArtifactReference `json:"artifact"`
}

type PublicationPreflightRequest struct {
	Metadata      OperationMetadata          `json:"metadata"`
	CredentialRef *CredentialReference       `json:"credentialRef,omitempty"`
	Request       publisher.PreflightRequest `json:"request"`
}

type PublicationPreflightResponse struct {
	OperationID   string                    `json:"operationId"`
	RequestDigest string                    `json:"requestDigest"`
	Result        publisher.PreflightResult `json:"result"`
}

type PublicationPrepareRequest struct {
	Metadata             OperationMetadata           `json:"metadata"`
	SourceCredentialRef  *CredentialReference        `json:"sourceCredentialRef,omitempty"`
	SigningCredentialRef *CredentialReference        `json:"signingCredentialRef,omitempty"`
	DeltaArtifact        harnessv2.ArtifactReference `json:"deltaArtifact"`
	Request              publisher.PrepareRequest    `json:"request"`
}

type PreparedPublication struct {
	Merge                 *publisher.BaseMerge        `json:"merge,omitempty"`
	PublicationID         string                      `json:"publicationId"`
	PublicationGeneration int64                       `json:"publicationGeneration"`
	OperationID           string                      `json:"operationId"`
	RequestDigest         string                      `json:"requestDigest"`
	Source                publisher.Repository        `json:"source"`
	SourceRef             string                      `json:"sourceRef"`
	Target                publisher.Repository        `json:"target"`
	TargetRef             string                      `json:"targetRef"`
	BranchClaimGeneration int64                       `json:"branchClaimGeneration"`
	BaselineOID           string                      `json:"baselineOid"`
	RemoteBefore          publisher.RemoteRef         `json:"remoteBefore"`
	DeltaArtifactDigest   string                      `json:"deltaArtifactDigest"`
	RelativeRoot          string                      `json:"relativeRoot,omitempty"`
	ManifestDigest        string                      `json:"manifestDigest"`
	TreeOID               string                      `json:"treeOid"`
	CommitOID             string                      `json:"commitOid"`
	BundleDigest          string                      `json:"bundleDigest"`
	BundleSize            int64                       `json:"bundleSize"`
	BundleRef             string                      `json:"bundleRef"`
	BundleArtifact        harnessv2.ArtifactReference `json:"bundleArtifact"`
	CommitMessage         string                      `json:"commitMessage"`
	CommitTimestamp       time.Time                   `json:"commitTimestamp"`
}

type PublicationPrepareResponse struct {
	OperationID   string              `json:"operationId"`
	RequestDigest string              `json:"requestDigest"`
	Prepared      PreparedPublication `json:"prepared"`
}

type PublicationPublishRequest struct {
	Metadata      OperationMetadata        `json:"metadata"`
	CredentialRef *CredentialReference     `json:"credentialRef,omitempty"`
	Prepared      PreparedPublication      `json:"prepared"`
	Request       publisher.PublishRequest `json:"request"`
}

type PublicationPublishResponse struct {
	OperationID   string                   `json:"operationId"`
	RequestDigest string                   `json:"requestDigest"`
	Receipt       publisher.PublishReceipt `json:"receipt"`
}

type PublicationVerifyRequest struct {
	Metadata      OperationMetadata       `json:"metadata"`
	CredentialRef *CredentialReference    `json:"credentialRef,omitempty"`
	Prepared      PreparedPublication     `json:"prepared"`
	Request       publisher.VerifyRequest `json:"request"`
}

type PublicationVerifyResponse struct {
	OperationID   string                        `json:"operationId"`
	RequestDigest string                        `json:"requestDigest"`
	Receipt       publisher.VerificationReceipt `json:"receipt"`
}

type PublicationReclaimRequest struct {
	Metadata OperationMetadata        `json:"metadata"`
	Request  publisher.ReclaimRequest `json:"request"`
}

type PublicationReclaimResponse struct {
	OperationID   string                  `json:"operationId"`
	RequestDigest string                  `json:"requestDigest"`
	Result        publisher.ReclaimResult `json:"result"`
}

type PullRequestReconcileRequest struct {
	Metadata      OperationMetadata           `json:"metadata"`
	CredentialRef *CredentialReference        `json:"credentialRef,omitempty"`
	Intent        publisher.PullRequestIntent `json:"intent"`
}

type PullRequestReconcileResponse struct {
	OperationID   string                       `json:"operationId"`
	RequestDigest string                       `json:"requestDigest"`
	Receipt       publisher.PullRequestReceipt `json:"receipt"`
}

type BranchRebaseRequest struct {
	Metadata             OperationMetadata             `json:"metadata"`
	CredentialRef        *CredentialReference          `json:"credentialRef,omitempty"`
	SigningCredentialRef *CredentialReference          `json:"signingCredentialRef,omitempty"`
	Request              publisher.RebaseBranchRequest `json:"request"`
}

type BranchRebaseResponse struct {
	OperationID   string                       `json:"operationId"`
	RequestDigest string                       `json:"requestDigest"`
	Result        publisher.RebaseBranchResult `json:"result"`
}

type ErrorResponse struct {
	Code          string `json:"code"`
	Message       string `json:"message"`
	Retryable     bool   `json:"retryable"`
	Stage         string `json:"-"`
	OperationID   string `json:"operationId,omitempty"`
	RequestDigest string `json:"requestDigest,omitempty"`
}

type HealthResponse struct {
	Status string `json:"status"`
	Ready  bool   `json:"ready"`
}

type CapabilityLimits struct {
	MaxConcurrentOperations   int   `json:"maxConcurrentOperations"`
	MaxRequestBytes           int64 `json:"maxRequestBytes"`
	MaxResponseBytes          int64 `json:"maxResponseBytes"`
	MaxWorkspaceEntries       int   `json:"maxWorkspaceEntries"`
	MaxWorkspaceFileBytes     int64 `json:"maxWorkspaceFileBytes"`
	MaxWorkspaceBytes         int64 `json:"maxWorkspaceBytes"`
	MaxWorkspaceArtifactBytes int64 `json:"maxWorkspaceArtifactBytes"`
	MaxDeltaBytes             int64 `json:"maxDeltaBytes"`
	MaxBundleBytes            int64 `json:"maxBundleBytes"`
	MaxJournalBytes           int64 `json:"maxJournalBytes"`
}

type CapabilitiesResponse struct {
	BaseMerge                 bool             `json:"baseMerge,omitempty"`
	Protocol                  string           `json:"protocol"`
	NetworkIdentity           string           `json:"networkIdentity"`
	Operations                []Operation      `json:"operations"`
	Authentication            []string         `json:"authentication"`
	CredentialKinds           []CredentialKind `json:"credentialKinds"`
	SCMSchemes                []string         `json:"scmSchemes"`
	GitVersion                string           `json:"gitVersion"`
	RedirectsAllowed          bool             `json:"redirectsAllowed"`
	ProviderOrMCPAccess       bool             `json:"providerOrMcpAccess"`
	PullRequestReconciliation bool             `json:"pullRequestReconciliation"`
	PullRequestPresentation   bool             `json:"pullRequestPresentation,omitempty"`
	Limits                    CapabilityLimits `json:"limits"`
}

type PRReconcilerFactory interface {
	New(ctx context.Context, credentialPath string) (publisher.PullRequestReconciler, error)
}

type Config struct {
	ListenAddress                  string
	ControllerBearerToken          []byte
	OperationCapabilitySecret      []byte
	ArtifactCapabilitySecret       []byte
	ArtifactAuthorizationBrokerURL string
	ArtifactAPIURL                 string
	ArtifactRoot                   string
	JournalRoot                    string
	TempRoot                       string
	CredentialRoot                 string
	CredentialBrokerURL            string
	DefaultGitCredential           *CredentialReference
	GitBinary                      string
	RequiredGitVersion             string
	AllowedSCMHosts                []string
	ProxyEnvironment               publisher.ProxyEnvironment
	AllowFileRepositories          bool
	MaxConcurrentOperations        int
	MaxRequestBytes                int64
	MaxResponseBytes               int64
	MaxJournalBytes                int64
	MaxDeltaBytes                  int64
	MaxBundleBytes                 int64
	MaxCommandOutput               int64
	PublishTimeout                 time.Duration
	VerifyAttempts                 int
	VerifyBackoff                  time.Duration
	WorkspaceLimits                WorkspaceLimits
	ArtifactTimeout                time.Duration
	CapabilityTTL                  time.Duration
	PRFactory                      PRReconcilerFactory
	HTTPClient                     *http.Client
	Now                            func() time.Time
	Logger                         *slog.Logger
}

func defaultWorkspaceLimits() WorkspaceLimits {
	limits := workspacedelta.DefaultLimits()
	return WorkspaceLimits{
		MaxEntries: limits.MaxEntries, MaxFileBytes: min(limits.MaxFileBytes, int64(64<<20)),
		MaxExpandedBytes: min(limits.MaxTotalBytes, int64(96<<20)),
		MaxArtifactBytes: min(limits.MaxArtifactBytes, artifactcap.DefaultWorkspaceArtifactMaxBytes),
		MaxPathBytes:     limits.MaxPathBytes,
	}
}

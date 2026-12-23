package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/envutil"
	"github.com/orka-agents/orka/internal/teammate"
	"github.com/orka-agents/orka/internal/workerenv"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateEvidenceClaimPath        = "/api/v1/internal/teammates/claim"
	teammateEvidenceTurnPath         = "/api/v1/internal/teammates/turn"
	teammateEvidenceTokenPath        = "/var/run/secrets/orka.ai/teammate-evidence/token" // #nosec G101
	teammateEvidenceTimeout          = 4 * time.Second
	teammateEvidenceMaxResponseBytes = 16 << 10
	teammateInspectAction            = "inspect"
)

var (
	errTeammateEvidenceReadOnly     = errors.New("teammate evidence supports only inspect")
	errTeammateEvidenceUnconfigured = errors.New("teammate evidence endpoint is not configured")
	errTeammateEvidenceInvalid      = errors.New("teammate evidence response is invalid")
)

type teammateOptions struct {
	enabled           bool
	enabledErr        error
	owners            string
	evidenceURL       string
	evidenceTokenFile string
}

type teammateSettings struct {
	owners   teammateOwners
	evidence *teammateEvidenceClient
}

type teammateOwners struct {
	registry *teammate.Registry
}

type teammateEvidenceClient struct {
	endpoint  *url.URL
	tokenFile string
	http      *http.Client
}

type teammateEvidence struct {
	Namespace   string                 `json:"namespace"`
	TeammateUID string                 `json:"teammateUID"`
	Found       *bool                  `json:"found"`
	Claim       *teammateClaimEvidence `json:"claim"`
	Turn        *teammateTurnEvidence  `json:"turn"`
}

type teammateClaimEvidence struct {
	UID               string `json:"uid"`
	AgentUID          string `json:"agentUID"`
	ServiceAccountUID string `json:"serviceAccountUID"`
	State             string `json:"state"`
	ActiveEntryID     string `json:"activeEntryID"`
	Generation        int64  `json:"generation"`
	StopGeneration    int64  `json:"stopGeneration"`
	Epoch             int64  `json:"epoch"`
}

type teammateTurnEvidence struct {
	EntryID         string    `json:"entryID"`
	TaskName        string    `json:"taskName"`
	TaskUID         string    `json:"taskUID"`
	State           string    `json:"state"`
	ClaimGeneration int64     `json:"claimGeneration"`
	StopGeneration  int64     `json:"stopGeneration"`
	Epoch           int64     `json:"epoch"`
	LeaseUntil      time.Time `json:"leaseUntil"`
}

func (o *teammateOptions) bind(fs *flag.FlagSet) {
	enabled, err := envutil.Bool("ORKA_TEAMMATES_ENABLED")
	o.enabledErr = err
	fs.BoolVar(&o.enabled, "teammates-enabled", enabled,
		"Require the Teammate evidence endpoint at startup. Teammate admission guards stay active when this is false.")
	o.owners = os.Getenv("ORKA_TEAMMATE_OWNERS")
	fs.Func("teammate-owners",
		"Exact issuer and subject pairs enrolled as Teammate owners; defaults to ORKA_TEAMMATE_OWNERS.",
		func(value string) error {
			o.owners = value
			return nil
		})
	fs.StringVar(&o.evidenceURL, "teammate-evidence-url", os.Getenv("ORKA_TEAMMATE_EVIDENCE_URL"),
		"Base URL of the Orka controller API that serves read-only Teammate claim and turn evidence.")
	fs.StringVar(&o.evidenceTokenFile, "teammate-evidence-token-file",
		envutil.String("ORKA_TEAMMATE_EVIDENCE_TOKEN_FILE", teammateEvidenceTokenPath),
		"File containing the projected ServiceAccount token for the orka.ai/teammate-evidence audience.")
}

func (o teammateOptions) resolve() (teammateSettings, error) {
	if o.enabledErr != nil {
		return teammateSettings{}, o.enabledErr
	}
	settings := teammateSettings{evidence: &teammateEvidenceClient{}}
	if strings.TrimSpace(o.owners) != "" {
		registry, err := teammate.ParseRegistry(o.owners)
		if err != nil {
			return teammateSettings{}, errors.New("--teammate-owners must list exact issuer and subject pairs")
		}
		settings.owners.registry = registry
	}
	if strings.TrimSpace(o.evidenceURL) == "" {
		if o.enabled {
			return teammateSettings{}, errors.New("--teammates-enabled requires --teammate-evidence-url")
		}
		return settings, nil
	}
	evidence, err := newTeammateEvidenceClient(o.evidenceURL, o.evidenceTokenFile)
	if err != nil {
		return teammateSettings{}, err
	}
	settings.evidence = evidence
	return settings, nil
}

func (o teammateOwners) TeammateOwnerEnrolled(_ context.Context, issuer, subject string) (bool, error) {
	return o.registry != nil && o.registry.IsEnrolled(issuer, subject), nil
}

func newTeammateEvidenceClient(rawURL, tokenFile string) (*teammateEvidenceClient, error) {
	endpoint, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery ||
		endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, errors.New("--teammate-evidence-url must be an origin without credentials, path, query, or fragment")
	}
	if endpoint.Scheme != "https" && (endpoint.Scheme != "http" || !teammateEvidenceLocalHost(endpoint.Hostname())) {
		return nil, errors.New("--teammate-evidence-url must use https unless it names a cluster Service")
	}
	if strings.TrimSpace(tokenFile) == "" {
		return nil, errors.New("--teammate-evidence-token-file is required with --teammate-evidence-url")
	}
	return &teammateEvidenceClient{
		endpoint:  endpoint,
		tokenFile: tokenFile,
		http: &http.Client{
			Timeout: teammateEvidenceTimeout,
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
				TLSHandshakeTimeout: 2 * time.Second,
				IdleConnTimeout:     30 * time.Second,
				MaxIdleConnsPerHost: 8,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func teammateEvidenceLocalHost(host string) bool {
	host = strings.ToLower(host)
	ip := net.ParseIP(host)
	return strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster.local") ||
		(ip != nil && ip.IsLoopback())
}

func (c *teammateEvidenceClient) ReconcileTeammateClaim(
	ctx context.Context, request storagev1.TeammateClaimRequest,
) (storagev1.TeammateClaim, error) {
	if request.Action != teammateInspectAction {
		return storagev1.TeammateClaim{}, errTeammateEvidenceReadOnly
	}
	evidence, err := c.inspect(ctx, teammateEvidenceClaimPath, request.TeammateScope, "")
	if err != nil {
		return storagev1.TeammateClaim{}, err
	}
	claim := evidence.Claim
	if claim == nil || claim.UID != request.UID {
		return storagev1.TeammateClaim{}, errTeammateEvidenceInvalid
	}
	return storagev1.TeammateClaim{
		UID: claim.UID, AgentUID: claim.AgentUID, ServiceAccountUID: claim.ServiceAccountUID,
		State: claim.State, ActiveEntryID: claim.ActiveEntryID,
		Generation: claim.Generation, StopGeneration: claim.StopGeneration, Epoch: claim.Epoch,
	}, nil
}

func (c *teammateEvidenceClient) AdvanceTeammateTurn(
	ctx context.Context, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	if request.Action != teammateInspectAction {
		return storagev1.TeammateTurn{}, errTeammateEvidenceReadOnly
	}
	evidence, err := c.inspect(ctx, teammateEvidenceTurnPath, request.TeammateScope, request.EntryID)
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	turn := evidence.Turn
	if turn == nil || turn.EntryID == "" || (request.EntryID != "" && turn.EntryID != request.EntryID) {
		return storagev1.TeammateTurn{}, errTeammateEvidenceInvalid
	}
	return storagev1.TeammateTurn{
		EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID, State: turn.State,
		ClaimGeneration: turn.ClaimGeneration, StopGeneration: turn.StopGeneration, Epoch: turn.Epoch,
		LeaseUntil: turn.LeaseUntil,
	}, nil
}

func (c *teammateEvidenceClient) inspect(
	ctx context.Context, path string, scope storagev1.TeammateScope, entryID string,
) (teammateEvidence, error) {
	if c == nil || c.endpoint == nil {
		return teammateEvidence{}, errTeammateEvidenceUnconfigured
	}
	if scope.Namespace == "" || scope.UID == "" {
		return teammateEvidence{}, errors.New("teammate evidence requires a namespace and Teammate UID")
	}
	query := url.Values{"namespace": {scope.Namespace}, "teammateUID": {scope.UID}}
	if entryID != "" {
		query.Set("entryID", entryID)
	}
	body, err := c.get(ctx, path, query)
	if err != nil {
		return teammateEvidence{}, err
	}
	var evidence teammateEvidence
	if err := json.Unmarshal(body, &evidence); err != nil || evidence.Found == nil ||
		evidence.Namespace != scope.Namespace || evidence.TeammateUID != scope.UID {
		return teammateEvidence{}, errTeammateEvidenceInvalid
	}
	if !*evidence.Found {
		if evidence.Claim != nil || evidence.Turn != nil {
			return teammateEvidence{}, errTeammateEvidenceInvalid
		}
		return teammateEvidence{}, storagev1.ErrNotFound
	}
	return evidence, nil
}

func (c *teammateEvidenceClient) get(ctx context.Context, path string, query url.Values) ([]byte, error) {
	token, err := workerenv.ReadTokenFile(c.tokenFile, "teammate evidence token")
	if err != nil {
		return nil, fmt.Errorf("teammate evidence token is unavailable: %w", storagev1.ErrUnavailable)
	}
	target := c.endpoint.JoinPath(path)
	target.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, errors.New("build teammate evidence request")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("teammate evidence endpoint is unavailable: %w", storagev1.ErrUnavailable)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("teammate evidence endpoint returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, teammateEvidenceMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("teammate evidence response is unavailable: %w", storagev1.ErrUnavailable)
	}
	if len(body) > teammateEvidenceMaxResponseBytes {
		return nil, errTeammateEvidenceInvalid
	}
	return body, nil
}

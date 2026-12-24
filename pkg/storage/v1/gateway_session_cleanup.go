package v1

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	GatewayRoomSessionPrefix = "gateway-room-v1-"

	gatewaySessionSuccessorPrefix = "gateway-"
	maxGatewaySessionNameLength   = 63
)

var ErrGatewaySessionCleanupPending = errors.New("gateway session cleanup is pending")

type GatewaySessionCleanupProof struct {
	GatewayUID     string    `json:"gatewayUid"`
	BindingUID     string    `json:"bindingUid"`
	CreatedAt      time.Time `json:"createdAt"`
	TerminalCutoff time.Time `json:"terminalCutoff"`
}

type GatewaySessionCleanupCandidate struct {
	Namespace   string                     `json:"namespace"`
	SessionName string                     `json:"sessionName"`
	SessionUID  string                     `json:"sessionUid,omitempty"`
	Proof       GatewaySessionCleanupProof `json:"proof"`
}

type GatewaySessionCleanupFilter struct {
	Namespace        string
	TerminalCutoff   time.Time
	AfterNamespace   string
	AfterSessionName string
	Limit            int
}

type GatewaySessionCleanupPage struct {
	Candidates      []GatewaySessionCleanupCandidate
	NextNamespace   string
	NextSessionName string
	Complete        bool
}

type GatewaySessionCleanupCandidateStore interface {
	ListGatewaySessionCleanupCandidates(ctx context.Context, filter GatewaySessionCleanupFilter) (GatewaySessionCleanupPage, error)
}

func GatewaySessionSuccessorName(namespace, logicalName, operationDigest string) string {
	encoded, _ := json.Marshal([]string{"orka.gateway.session-continuation.v1", namespace, logicalName, operationDigest})
	digest := sha256.Sum256(encoded)
	prefix := gatewaySessionSuccessorPrefix
	if strings.HasPrefix(logicalName, GatewayRoomSessionPrefix) {
		prefix = GatewayRoomSessionPrefix
	}
	name := prefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:]))
	return name[:min(len(name), maxGatewaySessionNameLength)]
}

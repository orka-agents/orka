package store

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"strings"
	"time"
)

const (
	GatewaySessionCleanupOperationPrefix = "gateway-retention-v1-"
	GatewayRoomSessionPrefix             = "gateway-room-v1-"

	gatewaySessionSuccessorPrefix = "gateway-"
	maxGatewaySessionNameLength   = 63
)

type GatewaySessionCleanupStore interface {
	ReclaimGatewaySession(context.Context, ReclaimGatewaySessionRequest) error
}

type ReclaimGatewaySessionRequest struct {
	Session     GatewaySessionCleanupCandidate
	Fence       ControllerEpochFence
	RequestedAt time.Time
}

func GatewaySessionCleanupOperation(namespace, sessionName, sessionUID, gatewayUID, bindingUID string) (string, string) {
	encoded, _ := json.Marshal([]string{"orka.gateway.session-retention.v1", namespace, sessionName, sessionUID, gatewayUID, bindingUID})
	digest := CanonicalBytesDigest(encoded)
	return GatewaySessionCleanupOperationPrefix + strings.TrimPrefix(digest, "sha256:"), digest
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

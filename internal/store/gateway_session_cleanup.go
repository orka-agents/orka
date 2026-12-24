package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	GatewaySessionCleanupOperationPrefix = "gateway-retention-v1-"
	GatewayRoomSessionPrefix             = storagev1.GatewayRoomSessionPrefix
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
	return storagev1.GatewaySessionSuccessorName(namespace, logicalName, operationDigest)
}

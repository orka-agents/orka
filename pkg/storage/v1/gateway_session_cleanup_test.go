package v1_test

import (
	"testing"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

func TestGatewaySessionSuccessorNamesAreStable(t *testing.T) {
	for logical, want := range map[string]string{
		"gateway-session-one": "gateway-eu3nve7opai5l4fogd6br7lakci4p42dtqwn6w4rbnbt2w2d4qyq",
		"gateway-room-v1-one": "gateway-room-v1-j3ray3kqgy55sarrwp5wbofflxv264irp4sgcvwqjecwc2e",
	} {
		require.Equal(t, want, storagev1.GatewaySessionSuccessorName("default", logical, "sha256:one"))
	}
}

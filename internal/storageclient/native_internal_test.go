package storageclient

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func TestNativeSessionSizePolicyConfiguration(t *testing.T) {
	client := &Client{}
	require.Equal(t, harnessv2.DefaultMaxNativeSessionBytes, client.nativeSessionLimit())
	for _, limit := range []int{640 << 10, harnessv2.MaxNativeSessionBytes, 0} {
		require.NoError(t, client.SetNativeSessionMaxBytes(limit))
		want := limit
		if want == 0 {
			want = harnessv2.DefaultMaxNativeSessionBytes
		}
		require.Equal(t, want, client.nativeSessionLimit())
	}
	require.NoError(t, client.SetNativeSessionMaxBytes(640<<10))
	for _, limit := range []int{-1, harnessv2.MaxNativeSessionBytes + 1} {
		require.Error(t, client.SetNativeSessionMaxBytes(limit))
		require.Equal(t, 640<<10, client.nativeSessionLimit(), "rejected configuration must not change the previous policy")
	}
}

func TestNativeSessionsAtTheRuntimeCeilingSealWithinTheContractBound(t *testing.T) {
	require.Equal(t, harnessv2.MaxNativeSessionBytes, storagev1.MaxNativeSessionBundleBytes,
		"the contract's bundle ceiling is the runtime's")
	custody, err := newKeyCustody(make([]byte, SnapshotKeyBytes))
	require.NoError(t, err)
	identifier := strings.Repeat("<", storagev1.MaxControlIdentifierBytes)
	record := store.NativeSessionRecord{
		Namespace: identifier, SessionName: identifier, SessionUID: identifier, SourceOperationID: identifier,
		ThroughMessageID: identifier, MessageCount: math.MaxInt, RuntimeSessionGeneration: math.MaxInt64,
		Snapshot: harnessv2.NativeSessionSnapshot{
			Data:                 bytes.Repeat([]byte{0xff}, harnessv2.MaxNativeSessionBytes),
			DataDigest:           identifier,
			ProviderSessionID:    identifier,
			ProviderKind:         identifier,
			ProviderVersion:      identifier,
			RuntimeSessionUID:    harnessv2.RuntimeSessionUID(identifier),
			RuntimeProfileDigest: harnessv2.ProfileDigest(identifier),
			WorkingDirectory:     "/" + strings.Repeat("<", harnessv2.MaxProtocolStringBytes-1),
		},
		CreatedAt: time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.FixedZone("", -(23*3600+59*60))),
	}
	sealed, err := sealNativeSession(custody, record)
	require.NoError(t, err)
	require.LessOrEqual(t, len(sealed.Ciphertext), storagev1.MaxSealedNativeSessionBytes)
	require.Greater(t, len(sealed.Ciphertext), 64<<20, "the sealed form outgrows the general 64 MiB blob limit")
}

func TestExecutionSnapshotsAtTheCanonicalCeilingSealWithinTheGeneralBlobLimit(t *testing.T) {
	custody, err := newKeyCustody(make([]byte, SnapshotKeyBytes))
	require.NoError(t, err)
	body := bytes.Repeat([]byte{'x'}, harnessv2.MaxCanonicalJSONBytes)
	_, ciphertext, err := custody.seal(snapshotAdditionalData("task", "sha256:digest", 1), body)
	require.NoError(t, err)
	require.Len(t, ciphertext, harnessv2.MaxCanonicalJSONBytes+custody.aead.Overhead())
	require.Less(t, len(ciphertext), storagev1.MaxResultBytes)
}

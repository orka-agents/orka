package v1_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func TestGitHubMutationProvenanceStaysOutOfJSON(t *testing.T) {
	record := storagev1.GitHubMutationRecord{ID: "mutation-1", MonitorNamespace: "tenant", MonitorName: "monitor", Operation: "comment"}
	pinned := record
	pinned.ProvenanceJSON = `{"version":1}`

	plain, err := json.Marshal(record)
	require.NoError(t, err)
	encoded, err := json.Marshal(pinned)
	require.NoError(t, err)
	require.JSONEq(t, string(plain), string(encoded), "the provenance is never served")

	var decoded storagev1.GitHubMutationRecord
	require.NoError(t, json.Unmarshal(
		[]byte(`{"id":"mutation-1","ProvenanceJSON":"x","provenanceJSON":"x","provenance_json":"x"}`), &decoded))
	require.Equal(t, "mutation-1", decoded.ID)
	require.Empty(t, decoded.ProvenanceJSON, "JSON input cannot set provenance")
}

func TestRequestDigestCoversGitHubMutationProvenance(t *testing.T) {
	type earlierRecord struct {
		ID                string
		MonitorNamespace  string
		MonitorName       string
		RunID             string
		CommandEventID    string
		WorkActionID      string
		MonitorGeneration int64
		Operation         string
		TargetKind        string
		TargetNumber      int64
		TargetSHA         string
		Actor             string
		Reason            string
		RequestDigest     string
		GitHubURL         string
		GitHubRequestID   string
		ExternalID        string
		Status            string
		Error             string
		PendingAt         *time.Time
		CreatedAt         time.Time
	}
	pendingAt := time.Unix(5, 7)
	earlier := earlierRecord{
		ID: "mutation-1", MonitorNamespace: "tenant", MonitorName: "monitor", MonitorGeneration: 3, Operation: "comment",
		TargetKind: "pull_request", TargetNumber: 12, RequestDigest: "sha256:request", Status: "pending",
		PendingAt: &pendingAt, CreatedAt: pendingAt,
	}
	record := storagev1.GitHubMutationRecord{
		ID: earlier.ID, MonitorNamespace: earlier.MonitorNamespace, MonitorName: earlier.MonitorName,
		MonitorGeneration: earlier.MonitorGeneration, Operation: earlier.Operation, TargetKind: earlier.TargetKind,
		TargetNumber: earlier.TargetNumber, RequestDigest: earlier.RequestDigest, Status: earlier.Status,
		PendingAt: earlier.PendingAt, CreatedAt: earlier.CreatedAt,
	}
	pinned := record
	pinned.ProvenanceJSON = `{"version":1}`
	for _, method := range []string{"CreateGitHubMutationRecord", "UpdateGitHubMutationRecord"} {
		require.Equal(t, requestDigest(t, method, &earlier), requestDigest(t, method, &record),
			"%s without provenance keeps the digest it had", method)
		require.NotEqual(t, requestDigest(t, method, &record), requestDigest(t, method, &pinned), method)
	}
}

func TestGitHubMutationExportCarriesProvenance(t *testing.T) {
	schema, ok := storagev1.LookupExportSchema("github_mutation_records")
	require.True(t, ok)
	require.Contains(t, schema.Fields, storagev1.ExportField{Name: "provenance_json", Kind: storagev1.ExportString})

	record, err := schema.Encode(exampleValues(schema, 1))
	require.NoError(t, err)
	require.Equal(t, "orka.storage.v1/export/github_mutation_records/v2", record.Encoding)
	record.Encoding = "orka.storage.v1/export/github_mutation_records/v1"
	_, err = schema.Decode(record)
	require.ErrorIs(t, err, storagev1.ErrValidation, "a record without provenance is refused, not imported as unattributed")
}

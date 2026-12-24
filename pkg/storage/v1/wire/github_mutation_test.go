package wire_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func TestGitHubMutationProvenanceCrossesTheWire(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	for name, provenance := range map[string]string{"default": "", "pinned": `{"version":1}`} {
		t.Run(name, func(t *testing.T) {
			record := storagev1.GitHubMutationRecord{ID: "mutation-1", MonitorNamespace: "n", MonitorName: "m",
				Operation: "comment", ProvenanceJSON: provenance}
			created := record
			ctx := storagev1.WithWriteEnvelope(t.Context(), testEnvelope(t, "CreateGitHubMutationRecord", &created))
			require.NoError(t, client.CreateGitHubMutationRecord(ctx, &created))
			require.Equal(t, provenance, created.ProvenanceJSON)
			calls := provider.callsTo("CreateGitHubMutationRecord")
			require.Equal(t, provenance, calls[len(calls)-1].args[0].(*storagev1.GitHubMutationRecord).ProvenanceJSON)

			provider.setWritten("UpdateGitHubMutationRecord", []any{record})
			updated := record
			updated.ProvenanceJSON = ""
			ctx = storagev1.WithWriteEnvelope(t.Context(), testEnvelope(t, "UpdateGitHubMutationRecord", &updated))
			require.NoError(t, client.UpdateGitHubMutationRecord(ctx, &updated))
			require.Equal(t, provenance, updated.ProvenanceJSON, "the stored provenance is written back")

			provider.set("GetGitHubMutationRecord", []any{&record}, nil)
			got, err := client.GetGitHubMutationRecord(t.Context(), "n", "mutation-1")
			require.NoError(t, err)
			require.Equal(t, provenance, got.ProvenanceJSON)

			provider.set("ListGitHubMutationRecords", []any{[]storagev1.GitHubMutationRecord{record}, ""}, nil)
			listed, _, err := client.ListGitHubMutationRecords(t.Context(), storagev1.GitHubMutationRecordFilter{Namespace: "n"})
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, provenance, listed[0].ProvenanceJSON)
		})
	}
}

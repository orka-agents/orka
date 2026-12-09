package sqlite

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	verification "github.com/orka-agents/orka/internal/patchverification"
)

func applicationProvenanceFixture(t *testing.T, action verification.Action) (verification.Manifest, verification.Binding, map[string][]byte) {
	t.Helper()
	manifest, _, legacy, _ := patchVerificationFixture(t)
	manifest.Action = action
	manifest.Sources.Repository = "https://github.com/example/public-source"
	manifest.Environment.Profile = verification.Offline
	manifest.Environment.Services = nil
	manifest.Environment.Dependencies = map[string]string{
		verification.FullCheckoutPolicyKey: verification.FullCheckoutPolicy,
	}
	manifest.ApplicationSourceMetadata = &verification.ApplicationSourceMetadata{
		Version: verification.ApplicationProtocolVersion,
		Original: verification.ApplicationArchiveMetadata{
			ArchiveDigest: manifest.Sources.Original.ArchiveDigest, ArchiveBytes: 280 << 20, ContentBytes: 256 << 20, Entries: 24000,
		},
	}
	provenance := make(map[string][]byte)
	for _, file := range manifest.Files {
		provenance[file.Digest] = file.Content
	}
	patchedTask := ""
	if action == verification.ValidateReport {
		manifest.Sources.Patched, manifest.Sources.DiffDigest, manifest.Sources.DeltaDigest = verification.SourceIdentity{}, "", ""
	} else {
		patchedTask = "full-checkout-patched-task"
		delta := []byte("delta-tar-bytes")
		manifest.Sources.DeltaDigest = verification.Digest(delta)
		manifest.ApplicationSourceMetadata.Patched = &verification.ApplicationArchiveMetadata{
			ArchiveDigest: manifest.Sources.Patched.ArchiveDigest, ArchiveBytes: 280 << 20, ContentBytes: 256 << 20, Entries: 24000,
		}
		manifest.DeclaredChanges = []verification.DeclaredChange{{Kind: "source", Description: "repair behavior"}}
		provenance[manifest.Sources.DiffDigest] = legacy[manifest.Sources.DiffDigest]
		provenance[manifest.Sources.DeltaDigest] = delta
	}
	var err error
	manifest.ReportDigest, err = verification.StableReportDigest(manifest.Problem, manifest.Scope)
	if err != nil {
		t.Fatal(err)
	}
	for index := range manifest.Checks {
		manifest.Checks[index].Healthy.Services = nil
		manifest.Checks[index].Failure.Services = nil
	}
	metadata, err := json.Marshal(manifest.ApplicationSourceMetadata)
	if err != nil {
		t.Fatal(err)
	}
	provenance[verification.Digest(metadata)] = metadata
	binding, err := verification.NewRunBinding(manifest, "full-checkout-attempt", "full-checkout-original-task", patchedTask)
	if err != nil {
		t.Fatal(err)
	}
	return manifest, binding, provenance
}

func TestApplicationProvenancePersistsMetadataWithoutArchivePayloads(t *testing.T) {
	for _, action := range []verification.Action{verification.ValidateReport, verification.VerifyPatch} {
		t.Run(string(action), func(t *testing.T) {
			storage := setupTestStore(t)
			if err := storage.InitializePatchVerificationStore(t.Context()); err != nil {
				t.Fatal(err)
			}
			manifest, binding, provenance := applicationProvenanceFixture(t, action)
			if err := storage.CreatePatchVerificationRun(t.Context(), manifest, binding, provenance); err != nil {
				t.Fatal(err)
			}
			record, err := storage.GetPatchVerificationRun(t.Context(), binding.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if len(record.Provenance) != len(provenance) {
				t.Fatalf("unexpected retained provenance count: %d", len(record.Provenance))
			}
			for _, reference := range record.Provenance {
				if reference.Digest == manifest.Sources.Original.ArchiveDigest || reference.Digest == manifest.Sources.Patched.ArchiveDigest {
					t.Fatal("application source archive was retained in the controller store")
				}
				content, err := storage.GetPatchVerificationBlob(t.Context(), binding.RunID, reference.Digest)
				if err != nil || !bytes.Equal(content, provenance[reference.Digest]) {
					t.Fatalf("metadata provenance mismatch: %v", err)
				}
			}
		})
	}
}

func TestApplicationProvenanceRejectsMissingMetadataAndArchiveSubstitution(t *testing.T) {
	manifest, _, provenance := applicationProvenanceFixture(t, verification.ValidateReport)
	if _, _, err := patchVerificationProvenance(manifest, nil); !errors.Is(err, verification.ErrIntegrity) {
		t.Fatalf("missing application metadata accepted: %v", err)
	}
	archive := []byte("original")
	provenance[verification.Digest(archive)] = archive
	if _, _, err := patchVerificationProvenance(manifest, provenance); !errors.Is(err, verification.ErrEvidence) {
		t.Fatalf("unexpected complete source archive accepted: %v", err)
	}
	delete(provenance, verification.Digest(archive))
	manifest.ApplicationSourceMetadata.Original.ContentBytes++
	if _, _, err := patchVerificationProvenance(manifest, provenance); !errors.Is(err, verification.ErrIntegrity) {
		t.Fatalf("inconsistent source metadata accepted: %v", err)
	}
}

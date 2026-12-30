package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

type allowingArtifactAuthorizer struct{}

func (allowingArtifactAuthorizer) Authorize(context.Context, ArtifactAuthorizationRequest) (artifactcap.Authorization, error) {
	return artifactcap.Authorization{}, nil
}

func TestArtifactClientReportsUnexpectedStatusesAsFailures(t *testing.T) {
	data := []byte("workspace")
	digest := artifactcap.DigestBytes(data)
	artifactID, err := artifactcap.ArtifactIDForDigest(digest)
	if err != nil {
		t.Fatal(err)
	}
	reference := harnessv2.ArtifactReference{
		ArtifactID: harnessv2.ArtifactID(artifactID), Digest: digest,
		SizeBytes: int64(len(data)), MediaType: artifactcap.MediaTypeWorkspaceTar,
	}
	for answered, want := range map[int]int{
		http.StatusNoContent:          http.StatusBadGateway,
		http.StatusNotModified:        http.StatusBadGateway,
		http.StatusForbidden:          http.StatusForbidden,
		http.StatusServiceUnavailable: http.StatusServiceUnavailable,
	} {
		t.Run(http.StatusText(answered), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(answered)
			}))
			defer server.Close()
			client, err := newArtifactClient(server.URL, server.Client(), allowingArtifactAuthorizer{}, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			uploadErr := client.upload(
				t.Context(), OperationWorkspacePrepare, OperationMetadata{}, 1, reference, bytes.NewReader(data))
			_, downloadErr := client.download(
				t.Context(), OperationWorkspacePrepare, OperationMetadata{}, 1, reference, reference.SizeBytes)
			for name, err := range map[string]error{"upload": uploadErr, "download": downloadErr} {
				typed, ok := errors.AsType[*operationError](err)
				if !ok || typed.code != "artifact_"+name+"_failed" || typed.status != want {
					t.Errorf("%s error = %#v, want status %d", name, err, want)
				}
			}
		})
	}
}

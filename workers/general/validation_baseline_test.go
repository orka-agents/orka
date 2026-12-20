package main

import (
	"archive/tar"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/workspacedelta"
)

func TestValidationBaselineRawWorkspace(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	contents := map[string]string{
		".gitattributes": "*.txt text eol=crlf\n", "kept.txt": "unconverted\n",
		"edit.txt": "before\n", "check": "test -e kept.txt\n",
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, value := range contents {
		mode := int64(0644)
		if name == "check" {
			mode = 0755
		}
		header := &tar.Header{Name: name, Size: int64(len(value)), Mode: mode, Typeflag: tar.TypeReg}
		require.NoError(t, tw.WriteHeader(header))
		_, err := tw.Write([]byte(value))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(value), os.FileMode(mode)))
	}
	require.NoError(t, tw.Close())
	before, err := workspacedelta.CaptureContext(t.Context(), src, workspacedelta.Options{})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(src, "edit.txt"), []byte("after\n"), 0644))
	built, err := workspacedelta.BuildWithLimitsContext(
		t.Context(), before, src, workspacedelta.IntentWrite, workspacedelta.BuildLimits{},
	)
	require.NoError(t, err)
	original := buf.Bytes()
	deltaPath, err := artifactcap.ObjectPath(built.ArtifactDigest)
	require.NoError(t, err)
	baselineDigest := artifactcap.DigestBytes(original)
	baselinePath, err := artifactcap.ObjectPath(baselineDigest)
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		media := r.Header.Get(artifactcap.MediaTypeHeader)
		switch {
		case r.URL.Path == baselinePath && media == artifactcap.MediaTypeWorkspaceTar:
			_, _ = w.Write(original)
		case r.URL.Path == deltaPath && media == artifactcap.MediaTypeWorkspaceDelta:
			_, _ = w.Write(built.Artifact)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	auth := filepath.Join(t.TempDir(), "grant")
	require.NoError(t, os.WriteFile(auth, []byte("fixture"), 0600))
	t.Setenv(applyDeltaArtifactAPIURLEnv, srv.URL)
	t.Setenv(applyDeltaCapabilityFileEnv, auth)
	t.Setenv(applyDeltaRequestDigestEnv, artifactcap.DigestBytes([]byte("request")))
	t.Setenv(applyDeltaRelativeRootEnv, "")
	t.Setenv(applyDeltaMediaTypeEnv, artifactcap.MediaTypeWorkspaceTar)
	t.Setenv(applyDeltaObjectDigestEnv, baselineDigest)
	t.Setenv(applyDeltaContentLengthEnv, strconv.Itoa(len(original)))
	require.NoError(t, applyWorkspaceDeltaInit(t.Context(), []string{root}))
	require.Error(t, applyWorkspaceDeltaInit(t.Context(), []string{root}))
	t.Setenv(applyDeltaMediaTypeEnv, artifactcap.MediaTypeWorkspaceDelta)
	t.Setenv(applyDeltaObjectDigestEnv, built.ArtifactDigest)
	t.Setenv(applyDeltaContentLengthEnv, strconv.Itoa(len(built.Artifact)))
	require.NoError(t, applyWorkspaceDeltaInit(t.Context(), []string{root}))
	contents["edit.txt"] = "after\n"
	for name, expected := range contents {
		data, err := os.ReadFile(filepath.Join(root, name))
		require.NoError(t, err)
		require.Equal(t, expected, string(data))
	}
	info, err := os.Stat(filepath.Join(root, "check"))
	require.NoError(t, err)
	require.NotZero(t, info.Mode().Perm()&0111)
	require.NoDirExists(t, filepath.Join(root, ".git"))
}

func TestValidationBaselineRejectsInvalidArchives(t *testing.T) {
	var buf bytes.Buffer
	writer := tar.NewWriter(&buf)
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: "file", Mode: 0644, Typeflag: tar.TypeReg}))
	require.NoError(t, writer.Close())
	data := buf.Bytes()
	digest := artifactcap.DigestBytes(data)
	size := int64(len(data))
	other := artifactcap.DigestBytes([]byte("other"))
	require.Error(t, extractValidationBaseline(bytes.NewReader(data), t.TempDir(), other, size))
	require.Error(t, extractValidationBaseline(bytes.NewReader(data), t.TempDir(), digest, size+1))
	extra := append(bytes.Clone(data), 1)
	extraDigest := artifactcap.DigestBytes(extra)
	require.Error(t, extractValidationBaseline(bytes.NewReader(extra), t.TempDir(), extraDigest, int64(len(extra))))
	require.Error(t, extractValidationBaseline(bytes.NewReader(extra), t.TempDir(), digest, size))
}

func TestValidationBaselineWaitsForProjectedGrant(t *testing.T) {
	file := filepath.Join(t.TempDir(), "grant")
	require.NoError(t, os.WriteFile(file, []byte("previous"), 0600))
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			if err := os.WriteFile(file, []byte("renewed"), 0600); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get(artifactcap.CapabilityHeader) != "renewed" ||
			r.Header.Get(artifactcap.RequestDigestHeader) != "bound" {
			t.Error("expected fresh authorization for the same object")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	req.Header.Set(artifactcap.CapabilityHeader, "previous")
	req.Header.Set(artifactcap.RequestDigestHeader, "bound")
	resp, err := validationArtifactResponse(req, file, true)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.EqualValues(t, 2, calls.Load())
}

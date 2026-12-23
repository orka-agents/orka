package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiReaderTracksSignedDecisions(t *testing.T) {
	for _, tool := range []string{"python3", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the offline wiki desk requires %s", tool)
		}
	}
	cmd := exec.CommandContext(t.Context(), "python3", "-B", "test_wiki.py", "--snapshots")
	cmd.Dir = "../../examples/adaptive-retrieval"
	output, err := cmd.Output()
	require.NoError(t, err)
	snapshots := bytes.SplitAfter(output, []byte{'\n'})
	require.Len(t, snapshots, 5)
	require.Empty(t, snapshots[4])

	seen := map[string]bool{}
	for i, want := range []string{"Wait 17 seconds.", "Wait 29 seconds.", "Wait 17 seconds.", ""} {
		raw := snapshots[i]
		sum := sha256.Sum256(raw)
		pin := hex.EncodeToString(sum[:])
		_, err = loadBundle(bytes.NewReader(raw), pin, "other")
		require.Error(t, err)
		handler, err := loadBundle(bytes.NewReader(raw), pin, "guild")
		require.NoError(t, err)
		var head struct {
			Revision string `json:"revision"`
		}
		require.NoError(t, json.Unmarshal(raw, &head))
		require.Regexp(t, `^[a-f0-9]{40}$`, head.Revision)
		require.False(t, seen[head.Revision])
		seen[head.Revision] = true

		req := httptest.NewRequest(http.MethodPost, "/pages/alpha.md", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if want == "" {
			require.Equal(t, http.StatusNotFound, response.Code)
			require.JSONEq(t, `{"error":"source_not_found"}`, response.Body.String())
			continue
		}
		require.Equal(t, http.StatusOK, response.Code)
		expected, err := json.Marshal(map[string]string{"revision": head.Revision, "source": "alpha.md", "text": want})
		require.NoError(t, err)
		require.JSONEq(t, string(expected), response.Body.String())
	}
}

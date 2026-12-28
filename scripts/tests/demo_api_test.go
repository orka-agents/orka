package scriptstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDemoAPIHelperReportsFailures(t *testing.T) {
	library := filepath.Join("..", "..", "hack", "demos", "lib", "common.sh")
	_, err := os.ReadFile(library)
	require.NoError(t, err)

	const fixture = `
. "$1"
ORKA_API_BASE=http://orka.test
calls="$TEST_DIR/calls"
: >"$calls"
get_orka_token() { printf example; }
refresh_orka_token() { printf 'refresh\n' >>"$calls"; }
require_orka_api_reachable() { printf 'reconnect\n' >>"$calls"; }
curl() {
  printf 'request\n' >>"$calls"
  attempt="$(grep -c request "$calls")"
  if (( attempt <= FAILURES )); then
    return "$CURL_STATUS"
  fi
  printf '{"ok":true}'
}
status=0
body="$(orka_api "$METHOD" /api/v1/tasks/example)" || status=$?
printf '%s|%s|%s' "$status" "$body" "$(paste -sd, "$calls")"
`
	for _, tc := range []struct {
		name, method, curlStatus, failures, managed, want string
	}{
		{name: "success", method: "GET", curlStatus: "0", failures: "0", managed: "1", want: `0|{"ok":true}|request`},
		{name: "HTTP error", method: "GET", curlStatus: "22", failures: "9", managed: "0", want: `22||request`},
		{name: "HTTP error refreshes a managed token", method: "GET", curlStatus: "22", failures: "1", managed: "1", want: `0|{"ok":true}|request,refresh,request`},
		{name: "repeated HTTP error", method: "GET", curlStatus: "22", failures: "9", managed: "1", want: `22||request,refresh,request,refresh,request`},
		{name: "HTTP error on a write is not repeated", method: "POST", curlStatus: "22", failures: "9", managed: "1", want: `22||request`},
		{name: "connection refused reconnects", method: "POST", curlStatus: "7", failures: "1", managed: "0", want: `0|{"ok":true}|request,reconnect,request`},
		{name: "connection stays refused", method: "GET", curlStatus: "7", failures: "9", managed: "0", want: `7||request,reconnect,request,reconnect,request`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command("bash", "-c", fixture, "bash", library)
			cmd.Env = append(os.Environ(),
				"TEST_DIR="+dir, "DEMO_WORKDIR="+dir, "METHOD="+tc.method, "CURL_STATUS="+tc.curlStatus,
				"FAILURES="+tc.failures, "ORKA_TOKEN_MANAGED="+tc.managed,
			)
			cmd.Stderr = os.Stderr
			output, err := cmd.Output()
			require.NoError(t, err)
			require.Equal(t, tc.want, string(output))
		})
	}
}

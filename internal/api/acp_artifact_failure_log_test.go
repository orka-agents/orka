package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/artifactcap"
)

func TestACPArtifactServerFailuresAreLogged(t *testing.T) {
	t.Parallel()
	logged := captureLogs(t)
	app := fiber.New()
	app.Get("/disk", func(c fiber.Ctx) error {
		return writeACPArtifactError(c, errors.New("write artifact: no space left on the test volume"))
	})
	app.Get("/client", func(c fiber.Ctx) error {
		return writeACPArtifactError(c, artifactcap.ErrTooLarge)
	})
	for path, want := range map[string]int{"/disk": http.StatusInternalServerError, "/client": http.StatusRequestEntityTooLarge} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, want, resp.StatusCode)
		require.NotContains(t, string(body), "no space left")
	}
	require.Contains(t, logged(), "no space left on the test volume")
	require.NotContains(t, logged(), artifactcap.ErrTooLarge.Error())
}

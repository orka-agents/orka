package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/llm/anthropic/anthropictest"
)

func TestMessagesNamesTheMatchedStopSequence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stop string
		want       []string
		absent     string
	}{
		{"matched", `"stop_reason":"stop_sequence","stop_sequence":"END"`, []string{`"stop_reason":"stop_sequence"`, `"stop_sequence":"END"`}, `"stop_sequence":null`},
		{"finished", `"stop_reason":"end_turn","stop_sequence":null`, []string{`"stop_reason":"end_turn"`}, `"stop_sequence":"`},
	} {
		for _, mode := range []struct{ stream, orkaTools string }{{"false", "disabled"}, {"true", "disabled"}, {"false", "enabled"}, {"true", "enabled"}} {
			t.Run(tc.name+"/stream="+mode.stream+"/tools="+mode.orkaTools, func(t *testing.T) {
				t.Parallel()
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_ = anthropictest.WriteMessage(w, `{"id":"fixture","type":"message","role":"assistant","model":"fixture","content":[{"type":"text","text":"`+goalStateSentinel+`\nhello"}],"usage":{"input_tokens":10,"output_tokens":2},`+tc.stop+`}`)
				}))
				defer upstream.Close()
				handler, app := setupTestAnthropicHandler(
					&corev1alpha1.Provider{
						ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: defaultNamespace},
						Spec: corev1alpha1.ProviderSpec{
							Type: corev1alpha1.ProviderTypeAnthropic, DefaultModel: "test-model", BaseURL: upstream.URL,
							SecretRef: &corev1alpha1.ProviderSecretRef{Name: "fixture", Key: "key"},
						},
					},
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fixture", Namespace: defaultNamespace}, Data: map[string][]byte{"key": []byte("local-fixture-only")}},
				)
				app.Post("/anthropic/v1/messages", handler.HandleMessages)
				request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(
					`{"model":"test-model","max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"hello"}],"stream":`+mode.stream+`}`))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Orka-Tools", mode.orkaTools)
				response, err := app.Test(request)
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				data, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, response.StatusCode, string(data))
				for _, want := range tc.want {
					require.Contains(t, string(data), want)
				}
				require.NotContains(t, lastStopFields(string(data)), tc.absent)
			})
		}
	}
}

func lastStopFields(body string) string {
	return body[strings.LastIndex(body, `"stop_reason"`):]
}

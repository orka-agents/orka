package main

import (
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestConnectorToolErrorPreviewKeepsWholeCharacters(t *testing.T) {
	_, err := decodeConnectorToolResponse(
		"lookup", http.StatusForbidden, []byte("x"+strings.Repeat("é", connectorToolErrorBodyLimit)),
	)
	if err == nil || !utf8.ValidString(err.Error()) || !strings.HasSuffix(err.Error(), "é") {
		t.Fatalf("error = %q, want whole characters", err)
	}
}

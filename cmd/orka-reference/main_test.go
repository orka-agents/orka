package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPinnedBundle(t *testing.T) {
	const body = `{"revision":"0123456789012345678901234567890123456789",` +
		`"documents":[{"path":"guide.md","text":"Approved reference"}]}`
	sum := sha256.Sum256([]byte(body))
	pin := hex.EncodeToString(sum[:])
	handler, err := loadBundle(strings.NewReader(body), pin)
	require.NoError(t, err)
	require.NotNil(t, handler)
	for _, text := range []string{
		body + " ", body + "{}", strings.Repeat("x", bundleLimit+1),
		strings.Replace(body, "documents", "unexpected", 1),
	} {
		_, err = loadBundle(strings.NewReader(text), pin)
		require.Error(t, err)
		if text != body+" " {
			digest := sha256.Sum256([]byte(text))
			_, err = loadBundle(strings.NewReader(text), hex.EncodeToString(digest[:]))
			require.Error(t, err)
		}
	}
}

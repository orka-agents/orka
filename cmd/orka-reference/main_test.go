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
	handler, err := loadBundle(strings.NewReader(body), pin, "")
	require.NoError(t, err)
	require.NotNil(t, handler)
	for _, text := range []string{
		body + " ", body + "{}", strings.Repeat("x", bundleLimit+1),
		strings.Replace(body, "documents", "unexpected", 1),
	} {
		_, err = loadBundle(strings.NewReader(text), pin, "")
		require.Error(t, err)
		if text != body+" " {
			digest := sha256.Sum256([]byte(text))
			_, err = loadBundle(strings.NewReader(text), hex.EncodeToString(digest[:]), "")
			require.Error(t, err)
		}
	}
}

func TestApprovedWikiRequiresAnIndependentAudience(t *testing.T) {
	const contents = `"revision":"0123456789012345678901234567890123456789",` +
		`"documents":[{"path":"retry.md","text":"Wait 17 seconds."}]}`
	const guild = `{"audience":"guild",` + contents
	load := func(body, name string) error {
		sum := sha256.Sum256([]byte(body))
		_, err := loadBundle(strings.NewReader(body), hex.EncodeToString(sum[:]), name)
		return err
	}
	require.NoError(t, load(guild, "guild"))
	require.Error(t, load(guild, ""))
	require.Error(t, load(guild, "other"))
	require.Error(t, load(`{"audience":"other","audience":"guild",`+contents, "guild"))
	require.Error(t, load(`{"Audience":"other","audience":"guild",`+contents, "guild"))
	require.Error(t, load(`{"Audience":"guild",`+contents, "guild"))
	require.Error(t, load(`{"audience":"other","audien\u0063e":"guild",`+contents, "guild"))
	require.Error(t, load("{"+contents, "guild"))
	require.Error(t, load(`{"audience":null,`+contents, ""))
	require.Error(t, load(`{"audience":"",`+contents, ""))
	require.Error(t, load(`{"audience":"bad name",`+contents, "bad name"))
}

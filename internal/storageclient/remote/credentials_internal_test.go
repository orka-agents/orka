package remote

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type tokenFileFixture struct {
	t       *testing.T
	path    string
	settled time.Time
	clock   time.Time
	bearer  *bearerCredentials
}

func newTokenFileFixture(t *testing.T) *tokenFileFixture {
	t.Helper()
	f := &tokenFileFixture{t: t, path: filepath.Join(t.TempDir(), "token"), clock: time.Now()}
	f.settled = f.clock.Add(-time.Hour).Truncate(time.Second)
	f.bearer = &bearerCredentials{source: FileToken(f.path), now: func() time.Time { return f.clock }}
	return f
}

func (f *tokenFileFixture) write(path, token string, modified time.Time) {
	f.t.Helper()
	require.NoError(f.t, os.WriteFile(path, []byte(token+"\n"), 0o600))
	require.NoError(f.t, os.Chtimes(path, modified, modified))
}

func (f *tokenFileFixture) header() string {
	f.t.Helper()
	metadata, err := f.bearer.GetRequestMetadata(f.t.Context())
	require.NoError(f.t, err)
	require.NoError(f.t, f.bearer.lastFailure())
	return metadata["authorization"]
}

func tokenOf(letter string) string { return strings.Repeat(letter, 64) }

func TestBearerCredentialsKeepASettledTokenFileUntilItsMaxAge(t *testing.T) {
	t.Parallel()
	f := newTokenFileFixture(t)
	f.write(f.path, tokenOf("a"), f.settled)
	require.Equal(t, "Bearer "+tokenOf("a"), f.header())

	f.write(f.path, tokenOf("b"), f.settled)
	require.Equal(t, "Bearer "+tokenOf("a"), f.header(), "a file whose identity, size and modification time are unchanged is not read again")

	f.clock = f.clock.Add(tokenFileMaxAge)
	require.Equal(t, "Bearer "+tokenOf("b"), f.header(), "the kept token is dropped at its maximum age")
}

func TestBearerCredentialsUseAChangedTokenFileOnTheNextCall(t *testing.T) {
	t.Parallel()
	changes := map[string]func(f *tokenFileFixture){
		"replaced by rename": func(f *tokenFileFixture) {
			next := f.path + ".next"
			f.write(next, tokenOf("b"), f.settled)
			require.NoError(t, os.Rename(next, f.path))
		},
		"rewritten later": func(f *tokenFileFixture) { f.write(f.path, tokenOf("b"), f.settled.Add(time.Minute)) },
		"rewritten with another size": func(f *tokenFileFixture) {
			f.write(f.path, tokenOf("b")+"b", f.settled)
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTokenFileFixture(t)
			f.write(f.path, tokenOf("a"), f.settled)
			require.Equal(t, "Bearer "+tokenOf("a"), f.header())
			require.Equal(t, "Bearer "+tokenOf("a"), f.header())
			change(f)
			require.True(t, strings.HasPrefix(f.header(), "Bearer "+tokenOf("b")))
		})
	}
}

func TestBearerCredentialsReadAFreshlyWrittenTokenFileOnEveryCall(t *testing.T) {
	t.Parallel()
	f := newTokenFileFixture(t)
	fresh := f.clock.Add(-tokenFileSettle / 2)
	f.write(f.path, tokenOf("a"), fresh)
	require.Equal(t, "Bearer "+tokenOf("a"), f.header())
	f.write(f.path, tokenOf("b"), fresh)
	require.Equal(t, "Bearer "+tokenOf("b"), f.header(), "a file modified just before it was read can change again within the same timestamp")
}

func TestBearerCredentialsDoNotKeepAFailedTokenRead(t *testing.T) {
	t.Parallel()
	f := newTokenFileFixture(t)
	f.write(f.path, tokenOf("a"), f.settled)
	require.Equal(t, "Bearer "+tokenOf("a"), f.header())

	require.NoError(t, os.Remove(f.path))
	_, err := f.bearer.GetRequestMetadata(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, f.bearer.lastFailure(), "read the storage adapter token")

	f.write(f.path, "not a token", f.settled)
	_, err = f.bearer.GetRequestMetadata(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, f.bearer.lastFailure(), "visible ASCII")

	f.write(f.path, tokenOf("a"), f.settled)
	require.Equal(t, "Bearer "+tokenOf("a"), f.header())
}

func TestBearerCredentialsRejectRevokedReadAccess(t *testing.T) {
	t.Parallel()
	f := newTokenFileFixture(t)
	f.write(f.path, tokenOf("a"), f.settled)
	if f.header() == "" {
		t.Fatal("empty initial metadata")
	}
	if err := os.Chmod(f.path, 0); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(f.path)
	if err == nil {
		_ = file.Close()
		t.Skip("process can read a file with no permissions")
	}
	if !os.IsPermission(err) {
		t.Fatal("unexpected open error")
	}
	if metadata, err := f.bearer.GetRequestMetadata(t.Context()); err == nil || metadata != nil || f.bearer.lastFailure() == nil {
		t.Fatal("returned cached metadata after the file became unreadable")
	}
	if err := os.Chmod(f.path, 0o600); err != nil {
		t.Fatal(err)
	}
	f.write(f.path, tokenOf("b"), f.settled)
	if f.header() != "Bearer "+tokenOf("b") {
		t.Fatal("failed read did not clear cached metadata")
	}
}

func TestBearerCredentialsDiscardAnUnstableRead(t *testing.T) {
	t.Parallel()
	f := newTokenFileFixture(t)
	f.write(f.path, tokenOf("a"), f.settled)
	file, err := os.Open(f.path)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	before, err := file.Stat()
	require.NoError(t, err)
	f.write(f.path, tokenOf("b"), f.settled.Add(time.Second))
	if data, err := readStableTokenFile(file, before); err == nil || data != nil {
		t.Fatal("returned data for a changed token file")
	}
	var calls sync.WaitGroup
	for range 16 {
		calls.Go(func() {
			m, err := f.bearer.GetRequestMetadata(t.Context())
			if err != nil || m["authorization"] != "Bearer "+tokenOf("b") {
				t.Error("concurrent request missed stable contents")
			}
		})
	}
	calls.Wait()
}

package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

const maxTokenBytes = 64 << 10

type TokenSource interface {
	Token() ([]byte, error)
}

type StaticToken []byte

func (t StaticToken) Token() ([]byte, error) { return bytes.Clone(t), nil }

func (t StaticToken) String() string { return "remote.StaticToken{<redacted>}" }

func (t StaticToken) GoString() string { return t.String() }

type FileToken string

func (path FileToken) Token() ([]byte, error) {
	token, _, err := path.read()
	return token, err
}

func (path FileToken) read() ([]byte, os.FileInfo, error) {
	file, err := os.Open(string(path)) // #nosec G304 -- operator-configured token path.
	if err != nil {
		return nil, nil, fmt.Errorf("read the storage adapter token: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("read the storage adapter token %s: %w", path, err)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read the storage adapter token %s: %w", path, err)
	}
	if len(data) > maxTokenBytes {
		return nil, nil, fmt.Errorf("storage adapter token %s exceeds %d bytes", path, maxTokenBytes)
	}
	return bytes.TrimSpace(data), info, nil
}

const (
	tokenFileMaxAge = 30 * time.Second
	tokenFileSettle = 2 * time.Second
)

type tokenFileHeader struct {
	info   os.FileInfo
	readAt time.Time
	value  string
}

type bearerCredentials struct {
	source TokenSource
	now    func() time.Time

	mu      sync.Mutex
	failure error
	file    *tokenFileHeader
}

func (c *bearerCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	header, err := c.header()
	c.mu.Lock()
	c.failure = err
	c.mu.Unlock()
	if err != nil {
		return nil, status.Error(codes.Unavailable, "the storage adapter credential is unavailable")
	}
	return map[string]string{"authorization": header}, nil
}

func (c *bearerCredentials) header() (string, error) {
	path, fromFile := c.source.(FileToken)
	if !fromFile {
		token, err := c.source.Token()
		if err == nil {
			err = validateToken(token)
		}
		if err != nil {
			return "", err
		}
		return "Bearer " + string(token), nil
	}
	now := time.Now()
	if c.now != nil {
		now = c.now()
	}
	if kept := c.keptFileHeader(path, now); kept != "" {
		return kept, nil
	}
	token, info, err := path.read()
	if err == nil {
		err = validateToken(token)
	}
	var keep *tokenFileHeader
	header := ""
	if err == nil {
		header = "Bearer " + string(token)
		if now.Sub(info.ModTime()) >= tokenFileSettle {
			keep = &tokenFileHeader{info: info, readAt: now, value: header}
		}
	}
	c.mu.Lock()
	c.file = keep
	c.mu.Unlock()
	return header, err
}

func (c *bearerCredentials) keptFileHeader(path FileToken, now time.Time) string {
	c.mu.Lock()
	kept := c.file
	c.mu.Unlock()
	if kept == nil || now.Before(kept.readAt) || now.Sub(kept.readAt) >= tokenFileMaxAge {
		return ""
	}
	info, err := os.Stat(string(path))
	if err != nil || !os.SameFile(kept.info, info) || !kept.info.ModTime().Equal(info.ModTime()) || kept.info.Size() != info.Size() {
		return ""
	}
	return kept.value
}

func (*bearerCredentials) RequireTransportSecurity() bool { return true }

func (c *bearerCredentials) lastFailure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failure
}

func validateToken(token []byte) error {
	if len(token) == 0 {
		return errors.New("the storage adapter token is empty")
	}
	for _, b := range token {
		if b < 0x21 || b > 0x7e {
			return errors.New("the storage adapter token must contain only visible ASCII characters")
		}
	}
	return nil
}

type handshakes struct {
	mu      sync.Mutex
	failure error
}

func (h *handshakes) record(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failure = err
}

func (h *handshakes) lastFailure() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failure
}

type recordingTLS struct {
	credentials.TransportCredentials
	handshakes *handshakes
}

func (r recordingTLS) ClientHandshake(ctx context.Context, authority string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	secured, info, err := r.TransportCredentials.ClientHandshake(ctx, authority, conn)
	r.handshakes.record(err)
	return secured, info, err
}

func (r recordingTLS) Clone() credentials.TransportCredentials {
	return recordingTLS{TransportCredentials: r.TransportCredentials.Clone(), handshakes: r.handshakes}
}

func tlsCredentials(serverName string, caBundle []byte, handshakes *handshakes) (credentials.TransportCredentials, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: serverName}
	if len(caBundle) > 0 {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(caBundle) {
			return nil, errors.New("the CA bundle holds no PEM certificate")
		}
		config.RootCAs = roots
	}
	return recordingTLS{TransportCredentials: credentials.NewTLS(config), handshakes: handshakes}, nil
}

func certificateFailure(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	if refusal, ok := errors.AsType[*net.OpError](err); ok && refusal.Op == "remote error" {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	return false
}

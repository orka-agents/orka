package remotetest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/orka-agents/orka/internal/storageclient/remote"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

const ServerName = "storage-adapter.remotetest.invalid"

type Config struct {
	State             storagev1.StateProvider
	Artifacts         storagev1.ArtifactProvider
	ProtocolRevision  int64
	Unimplemented     []string
	DeclareNoFamilies bool
	TLSMaxVersion     uint16
	Listener          net.Listener
}

type partialState struct {
	storagev1.StateProvider
	unimplemented []string
}

func (p partialState) UnimplementedMethods() []string { return p.unimplemented }

type partialArtifacts struct {
	storagev1.ArtifactProvider
	unimplemented []string
}

func (p partialArtifacts) UnimplementedMethods() []string { return p.unimplemented }

type Adapter struct {
	Address  string
	CABundle []byte
	Token    []byte
	server   *grpc.Server
}

func OpenSQLite(t testing.TB) *sqlite.Store {
	t.Helper()
	store, err := sqlite.OpenLockedStore(filepath.Join(t.TempDir(), "orka.db"))
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.RequireWriteEnvelopes()
	return store
}

func Serve(t testing.TB, config Config) *Adapter {
	t.Helper()
	material, err := loadMaterial()
	if err != nil {
		t.Fatalf("create test TLS material: %v", err)
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		t.Fatalf("create test token: %v", err)
	}
	bearer := []byte(hex.EncodeToString(token))
	state, artifacts := config.State, config.Artifacts
	if len(config.Unimplemented) > 0 {
		if state != nil {
			state = partialState{StateProvider: state, unimplemented: config.Unimplemented}
		}
		if artifacts != nil {
			artifacts = partialArtifacts{ArtifactProvider: artifacts, unimplemented: config.Unimplemented}
		}
	}
	storageServer, err := wire.NewServer(wire.ServerConfig{
		State: state, Artifacts: artifacts,
		Info:          wire.ServerInfo{AdapterName: "remotetest", AdapterVersion: "test"},
		Authenticator: bearerAuthenticator{token: bearer},
	})
	if err != nil {
		t.Fatalf("create storage server: %v", err)
	}
	serverTLS := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{material.certificate}}
	if config.TLSMaxVersion != 0 {
		serverTLS.MinVersion, serverTLS.MaxVersion = tls.VersionTLS12, config.TLSMaxVersion
	}
	options := append(storageServer.ServerOptions(), grpc.Creds(credentials.NewTLS(serverTLS)), grpc.WaitForHandlers(true))
	if config.ProtocolRevision > 0 || config.DeclareNoFamilies {
		options = append(options, grpc.ChainUnaryInterceptor(rewriteDescribe(config)))
	}
	server := grpc.NewServer(options...)
	storageServer.Register(server)
	listener := config.Listener
	if listener == nil {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		if err := <-served; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("storage adapter: %v", err)
		}
	})
	return &Adapter{Address: listener.Addr().String(), CABundle: material.caPEM, Token: bearer, server: server}
}

func (a *Adapter) Options() remote.Options {
	return remote.Options{
		Backend:        "remotetest",
		Contracts:      []string{storagev1.StateContract, storagev1.ArtifactsContract},
		Target:         "dns:///" + a.Address,
		ServerName:     ServerName,
		CABundle:       a.CABundle,
		Token:          remote.StaticToken(a.Token),
		ConnectTimeout: 5 * time.Second,
	}
}

func (a *Adapter) Stop() { a.server.Stop() }

func rewriteDescribe(config Config) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)
		described, ok := resp.(*storagepb.DescribeResponse)
		if !ok || described.GetServer() == nil {
			return resp, err
		}
		if config.ProtocolRevision > 0 {
			described.Server.ProtocolRevision = config.ProtocolRevision
		}
		if config.DeclareNoFamilies {
			described.Server.Families = nil
		}
		return resp, err
	}
}

type bearerAuthenticator struct{ token []byte }

func (a bearerAuthenticator) Authenticate(_ context.Context, _ string, header metadata.MD) error {
	values := header.Get("authorization")
	want := "Bearer " + string(a.token)
	if len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(want)) != 1 {
		return errors.New("invalid bearer token")
	}
	return nil
}

type material struct {
	caPEM       []byte
	certificate tls.Certificate
}

var (
	materialOnce sync.Once
	materialData *material
	materialErr  error
)

func loadMaterial() (*material, error) {
	materialOnce.Do(func() { materialData, materialErr = newMaterial() })
	return materialData, materialErr
}

func NewCABundle(t testing.TB) []byte {
	t.Helper()
	_, caPEM, _, err := newAuthority("remotetest unrelated CA")
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	return caPEM
}

func newAuthority(name string) (*x509.Certificate, []byte, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, err
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key, nil
}

func newMaterial() (*material, error) {
	ca, caPEM, caKey, err := newAuthority("remotetest CA")
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: ServerName}, DNSNames: []string{ServerName},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	return &material{caPEM: caPEM, certificate: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}}, nil
}

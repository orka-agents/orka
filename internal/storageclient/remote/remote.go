package remote

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/storageconfig"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

const (
	describeAttemptTimeout = 10 * time.Second
	initialRetryDelay      = 250 * time.Millisecond
	maxRetryDelay          = 5 * time.Second
	defaultHealthInterval  = 30 * time.Second
	healthTimeout          = 5 * time.Second
)

var optionalFamilies = []string{
	familyName[storagev1.GatewayDeliveryStore](),
	familyName[storagev1.GatewayTaskCleanupReceiptStore](),
	familyName[storagev1.GatewayTaskCleanupReceiptMaintenanceStore](),
	familyName[storagev1.GatewaySessionCleanupCandidateStore](),
}

func familyName[F any]() string { return reflect.TypeFor[F]().Name() }

func FamilyName[F any]() string { return familyName[F]() }

func RequiredFamilies() []string {
	return slices.DeleteFunc(wire.WiredFamilies(), func(family string) bool {
		return slices.Contains(optionalFamilies, family)
	})
}

func OptionalFamilies() []string { return slices.Clone(optionalFamilies) }

func requiredAmong(families []string) []string {
	return slices.DeleteFunc(RequiredFamilies(), func(family string) bool { return !slices.Contains(families, family) })
}

type Options struct {
	Backend          string
	Contracts        []string
	Target           string
	ServerName       string
	CABundle         []byte
	Token            TokenSource
	ClusterToken     bool
	ConnectTimeout   time.Duration
	AllowPartialWire bool
	HealthInterval   time.Duration
}

func NewOptions(config *storageconfig.Config, plan *storageconfig.AdapterPlan,
	credentials *storageconfig.Credentials, namespace string) (Options, error) {
	if plan == nil || plan.Source == nil {
		return Options{}, configError(storageconfig.ReasonInvalidConfiguration, "", errors.New("no storage adapter is bound"))
	}
	source := plan.Source
	options := Options{
		Backend:          plan.Name,
		ConnectTimeout:   config.AdapterConnectTimeout,
		AllowPartialWire: config.AllowPartialWire,
	}
	for _, contract := range storageconfig.Contracts {
		if config.Bindings[contract].Backend == plan.Name {
			options.Contracts = append(options.Contracts, contract)
		}
	}
	switch {
	case source.ServiceRef != nil:
		if namespace == "" {
			return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
				errors.New("the installation namespace is unknown, so the adapter Service cannot be resolved"))
		}
		host := source.ServiceRef.Name + "." + namespace + ".svc"
		options.Target = "dns:///" + net.JoinHostPort(host, strconv.Itoa(int(source.ServiceRef.Port)))
		options.ServerName = host
	case source.URL != "":
		endpoint, err := url.Parse(source.URL)
		if err != nil || endpoint.Hostname() == "" {
			return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
				errors.New("the adapter URL must name a host"))
		}
		if endpoint.Path != "" && endpoint.Path != "/" {
			return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
				errors.New("the adapter URL must not have a path: the storage wire is gRPC and routes by method"))
		}
		port := endpoint.Port()
		if port == "" {
			port = "443"
		}
		options.Target = "dns:///" + net.JoinHostPort(endpoint.Hostname(), port)
		options.ServerName = endpoint.Hostname()
	default:
		return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
			errors.New("the adapter has neither serviceRef nor url"))
	}
	if source.TLS != nil && source.TLS.ServerName != "" {
		options.ServerName = source.TLS.ServerName
	}
	if credentials == nil {
		return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
			errors.New("the adapter's credentials are not resolved"))
	}
	options.CABundle = credentials.CABundle()
	if source.ClientAuth != nil && source.ClientAuth.ServiceAccountToken != nil {
		if source.ServiceRef == nil {
			return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
				errors.New("a ServiceAccount token is sent only to a serviceRef adapter, never to a url"))
		}
		if source.ClientAuth.ServiceAccountToken.TokenPath == "" {
			return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
				errors.New("the ServiceAccount token has no tokenPath"))
		}
		options.Token = FileToken(source.ClientAuth.ServiceAccountToken.TokenPath)
		options.ClusterToken = true
		return options, nil
	}
	token := credentials.BearerToken()
	if len(token) == 0 {
		return Options{}, configError(storageconfig.ReasonInvalidConfiguration, plan.Name,
			errors.New("the adapter has no client credential"))
	}
	options.Token = StaticToken(token)
	return options, nil
}

func clusterServiceTarget(target string) bool {
	hostPort, ok := strings.CutPrefix(target, "dns:///")
	if !ok {
		return false
	}
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		return false
	}
	labels := strings.Split(host, ".")
	return len(labels) == 3 && labels[0] != "" && labels[1] != "" && labels[2] == "svc"
}

type Connection struct {
	backend   string
	contracts []string
	conn      *grpc.ClientConn
	bulk      *grpc.ClientConn
	provider  *wire.Provider
	info      storagev1.ProviderInfo
	server    wire.ServerInfo
	unserved  []string
	interval  time.Duration

	closeOnce sync.Once
	closeErr  error
}

func Open(ctx context.Context, options Options) (*Connection, error) {
	if options.Token == nil || options.Target == "" || options.ServerName == "" || len(options.Contracts) == 0 {
		return nil, configError(storageconfig.ReasonInvalidConfiguration, options.Backend,
			errors.New("a storage adapter needs a target, a server name, a credential and a bound contract"))
	}
	if options.ClusterToken && !clusterServiceTarget(options.Target) {
		return nil, configError(storageconfig.ReasonInvalidConfiguration, options.Backend,
			errors.New("a ServiceAccount token is sent only to an in-cluster Service target"))
	}
	timeout := options.ConnectTimeout
	if timeout <= 0 {
		timeout = storageconfig.DefaultAdapterConnectTimeout
	}
	handshakes := &handshakes{}
	transport, err := tlsCredentials(options.ServerName, options.CABundle, handshakes)
	if err != nil {
		return nil, configError(storageconfig.ReasonInvalidSecret, options.Backend, err)
	}
	bearer := &bearerCredentials{source: options.Token}
	dial := wire.DialConfig{TransportCredentials: transport, PerRPCCredentials: bearer}
	conn, err := wire.Dial(options.Target, dial)
	if err != nil {
		return nil, configError(storageconfig.ReasonInvalidConfiguration, options.Backend, fmt.Errorf("dial the storage adapter: %w", err))
	}
	bulk, err := wire.Dial(options.Target, dial)
	if err != nil {
		_ = conn.Close()
		return nil, configError(storageconfig.ReasonInvalidConfiguration, options.Backend, fmt.Errorf("dial the storage adapter: %w", err))
	}
	connection := &Connection{
		backend: options.Backend, contracts: slices.Clone(options.Contracts), conn: conn, bulk: bulk,
		interval: options.HealthInterval,
	}
	if connection.interval <= 0 {
		connection.interval = defaultHealthInterval
	}
	success := false
	defer func() {
		if !success {
			_ = connection.Close()
		}
	}()
	info, server, err := describe(ctx, conn, timeout, handshakes, bearer, options.Backend)
	if err != nil {
		return nil, err
	}
	unserved, err := check(info, server, options)
	if err != nil {
		return nil, err
	}
	connection.info, connection.server, connection.unserved = info, server, unserved
	connection.provider = wire.NewProvider(wire.NewClient(conn, wire.ClientConfig{
		Dataset: info.DatasetID, ServerRevision: int(server.ProtocolRevision), Families: server.Families,
		Bulk: bulk, Limits: info.Limits, Capabilities: info.Capabilities,
	}))
	connection.report(true)
	success = true
	return connection, nil
}

func describe(ctx context.Context, conn *grpc.ClientConn, timeout time.Duration, handshakes *handshakes,
	bearer *bearerCredentials, backend string) (storagev1.ProviderInfo, wire.ServerInfo, error) {
	log := logf.FromContext(ctx).WithValues("backend", backend)
	client := wire.NewClient(conn, wire.ClientConfig{})
	deadline := time.Now().Add(timeout)
	delay := initialRetryDelay
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, min(describeAttemptTimeout, max(time.Until(deadline), time.Millisecond)))
		info, server, err := client.DescribeServer(attemptCtx)
		cancel()
		if err == nil {
			return info, server, nil
		}
		if handshake := handshakes.lastFailure(); certificateFailure(handshake) {
			return storagev1.ProviderInfo{}, wire.ServerInfo{}, configError(storageconfig.ReasonAdapterTLSFailed, backend,
				fmt.Errorf("the TLS handshake with the storage adapter failed: %w", handshake))
		}
		switch {
		case errors.Is(err, storagev1.ErrUnauthenticated):
			return storagev1.ProviderInfo{}, wire.ServerInfo{}, configError(storageconfig.ReasonAdapterAuthRefused, backend,
				fmt.Errorf("the storage adapter refused Orka's credentials: %w", err))
		case errors.Is(err, storagev1.ErrIncompatible):
			return storagev1.ProviderInfo{}, wire.ServerInfo{}, configError(storageconfig.ReasonAdapterIncompatible, backend,
				fmt.Errorf("the storage adapter cannot serve its dataset: %w", err))
		}
		if tokenErr := bearer.lastFailure(); tokenErr != nil {
			err = fmt.Errorf("%w (%w)", err, tokenErr)
		} else if handshake := handshakes.lastFailure(); handshake != nil {
			err = fmt.Errorf("%w (TLS handshake: %w)", err, handshake)
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return storagev1.ProviderInfo{}, wire.ServerInfo{}, configError(storageconfig.ReasonAdapterUnavailable, backend,
				fmt.Errorf("the storage adapter did not answer within %s (%d attempts): %w", timeout, attempt, err))
		}
		log.Info("storage adapter is not answering yet; retrying", "attempt", attempt, "error", err.Error())
		timer := time.NewTimer(min(delay, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		delay = min(2*delay, maxRetryDelay)
		conn.ResetConnectBackoff()
	}
}

func check(info storagev1.ProviderInfo, server wire.ServerInfo, options Options) ([]string, error) {
	backend := options.Backend
	switch {
	case info.ContractVersion != storagev1.ContractVersion:
		return nil, configError(storageconfig.ReasonAdapterIncompatible, backend,
			fmt.Errorf("the adapter implements contract %q, not %q", info.ContractVersion, storagev1.ContractVersion))
	case info.ContractRevision < storagev1.ContractRevision:
		return nil, configError(storageconfig.ReasonAdapterIncompatible, backend,
			fmt.Errorf("the adapter implements contract revision %d; this controller requires %d", info.ContractRevision, storagev1.ContractRevision))
	case server.ProtocolRevision < 1 || (!options.AllowPartialWire && server.ProtocolRevision < wire.ProtocolRevision):
		return nil, configError(storageconfig.ReasonAdapterIncompatible, backend,
			fmt.Errorf("the adapter serves protocol revision %d; this controller requires %d", server.ProtocolRevision, wire.ProtocolRevision))
	case info.State == storagev1.DatasetIncompatible:
		return nil, configError(storageconfig.ReasonAdapterIncompatible, backend,
			fmt.Errorf("the adapter reports dataset %s as incompatible with its schema", info.DatasetID))
	case info.DatasetID == "":
		return nil, configError(storageconfig.ReasonAdapterIncompatible, backend, errors.New("the adapter reports no dataset ID"))
	}
	revision := int(min(server.ProtocolRevision, int64(wire.ProtocolRevision)))
	unserved := wire.UnservedFamilies(revision)
	if missing := requiredAmong(unserved); len(missing) > 0 {
		return nil, configError(storageconfig.ReasonAdapterIncompatible, backend,
			fmt.Errorf("the adapter serves protocol revision %d, which does not serve the families every controller needs: %s",
				server.ProtocolRevision, strings.Join(missing, ", ")))
	}
	if len(server.Families) == 0 {
		return nil, configError(storageconfig.ReasonAdapterIncompatible, backend,
			errors.New("the adapter declares no contract families, so its storage library predates this controller; "+
				"rebuild it with the current library"))
	}
	for _, contract := range options.Contracts {
		if !slices.Contains(info.Contracts, contract) {
			return nil, &storageconfig.Error{
				Reason: storageconfig.ReasonAdapterContractMissing, Contract: contract, Backend: backend,
				Err: fmt.Errorf("the adapter serves %v, not %s", info.Contracts, contract),
			}
		}
	}
	undeclared := slices.DeleteFunc(wire.WiredFamilies(), func(family string) bool {
		return slices.Contains(server.Families, family)
	})
	if missing := requiredAmong(undeclared); len(missing) > 0 {
		return nil, configError(storageconfig.ReasonAdapterWireIncomplete, backend,
			fmt.Errorf("the adapter does not implement the families every controller needs: %s", strings.Join(missing, ", ")))
	}
	unserved = append(unserved, undeclared...)
	slices.Sort(unserved)
	unserved = slices.Compact(unserved)
	if len(unserved) > 0 && !options.AllowPartialWire {
		return nil, configError(storageconfig.ReasonAdapterWireIncomplete, backend,
			fmt.Errorf("the adapter does not serve the contract families %s; "+
				"set --storage-allow-partial-wire to run without them (experimental)", strings.Join(unserved, ", ")))
	}
	return unserved, nil
}

func (c *Connection) Provider() *wire.Provider { return c.provider }

func (c *Connection) Info() storagev1.ProviderInfo { return c.info }

func (c *Connection) Server() wire.ServerInfo { return c.server }

func (c *Connection) UnservedFamilies() []string { return slices.Clone(c.unserved) }

func (c *Connection) Serves(family string) bool {
	if family == wire.TeammateInboxFamily {
		return c.provider.TeammateInboxAvailable()
	}
	return !slices.Contains(c.unserved, family)
}

func (c *Connection) Close() error {
	c.closeOnce.Do(func() { c.closeErr = errors.Join(c.conn.Close(), c.bulk.Close()) })
	return c.closeErr
}

func (c *Connection) Start(ctx context.Context) error {
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.report(false)
			return c.Close()
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, healthTimeout)
			err := c.provider.HealthCheck(checkCtx)
			cancel()
			if ctx.Err() == nil {
				c.report(err == nil)
			}
		}
	}
}

func (c *Connection) NeedLeaderElection() bool { return false }

func (c *Connection) report(up bool) {
	value := 0.0
	if up {
		value = 1
	}
	for _, contract := range c.contracts {
		metrics.StorageAdapterUp.WithLabelValues(contract, c.backend).Set(value)
	}
}

func configError(reason storageconfig.Reason, backend string, err error) error {
	return &storageconfig.Error{Reason: reason, Backend: backend, Err: err}
}

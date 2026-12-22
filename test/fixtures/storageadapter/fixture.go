/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package storageadapter

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/adapterkit"
)

const AdapterName = "orka-storage-adapter-fixture"

type Config struct {
	Database               string
	CertFile               string
	KeyFile                string
	Audiences              []string
	AllowedServiceAccounts []string
	Address                string
	ProbeAddress           string
}

func ParseFlags(args []string, output io.Writer) (Config, error) {
	var config Config
	var audiences, serviceAccounts string
	flags := flag.NewFlagSet(AdapterName, flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&config.Database, "database", "", "SQLite database file to serve")
	flags.StringVar(&config.CertFile, "tls-cert", "", "PEM serving certificate")
	flags.StringVar(&config.KeyFile, "tls-key", "", "PEM serving key")
	flags.StringVar(&audiences, "audience", "", "comma-separated ServiceAccount token audiences to accept")
	flags.StringVar(&serviceAccounts, "allowed-service-account", "",
		"comma-separated ServiceAccounts to accept, as system:serviceaccount:<namespace>:<name>")
	flags.StringVar(&config.Address, "address", adapterkit.DefaultAddress, "storage listen address")
	flags.StringVar(&config.ProbeAddress, "probe-address", adapterkit.DefaultProbeAddress,
		"health and metrics listen address")
	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}
	if flags.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	config.Audiences = splitList(audiences)
	config.AllowedServiceAccounts = splitList(serviceAccounts)
	var missing []string
	for _, required := range []struct {
		flag string
		set  bool
	}{
		{"--database", config.Database != ""},
		{"--tls-cert", config.CertFile != ""},
		{"--tls-key", config.KeyFile != ""},
		{"--audience", len(config.Audiences) > 0},
		{"--allowed-service-account", len(config.AllowedServiceAccounts) > 0},
	} {
		if !required.set {
			missing = append(missing, required.flag)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required flags: %s", strings.Join(missing, ", "))
	}
	return config, nil
}

func splitList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func Run(ctx context.Context, config Config, logger *slog.Logger) error {
	if config.Database == "" {
		return errors.New("a database file is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	store, err := sqlite.OpenLockedStore(config.Database)
	if err != nil {
		return fmt.Errorf("open the SQLite database: %w", err)
	}
	store.RequireWriteEnvelopes()
	served := adapterkit.Serve(ctx, adapterkit.Config{
		State:          store,
		Artifacts:      store,
		AdapterName:    AdapterName,
		AdapterVersion: "test",
		Address:        config.Address,
		ProbeAddress:   config.ProbeAddress,
		CertFile:       config.CertFile,
		KeyFile:        config.KeyFile,
		ServiceAccountTokens: &adapterkit.ServiceAccountTokens{
			Audiences:              config.Audiences,
			AllowedServiceAccounts: config.AllowedServiceAccounts,
		},
		Logger: logger,
	})
	if err := store.Close(); err != nil {
		return errors.Join(served, fmt.Errorf("close the SQLite database: %w", err))
	}
	return served
}

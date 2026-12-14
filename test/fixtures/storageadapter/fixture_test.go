/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package storageadapter

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/adapterkit"
)

func TestParseFlagsReadsEverySetting(t *testing.T) {
	config, err := ParseFlags([]string{
		"--database=/data/orka.db", "--tls-cert=/tls/tls.crt", "--tls-key=/tls/tls.key",
		"--audience= orka.ai/storage/fixture ,,second",
		"--allowed-service-account=system:serviceaccount:orka-system:orka",
		"--address=:9443", "--probe-address=:9080",
	}, io.Discard)
	if err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if config.Database != "/data/orka.db" || config.CertFile != "/tls/tls.crt" || config.KeyFile != "/tls/tls.key" ||
		config.Address != ":9443" || config.ProbeAddress != ":9080" {
		t.Fatalf("config = %+v", config)
	}
	if want := []string{"orka.ai/storage/fixture", "second"}; !slices.Equal(config.Audiences, want) {
		t.Fatalf("audiences = %q, want %q", config.Audiences, want)
	}
	if want := []string{"system:serviceaccount:orka-system:orka"}; !slices.Equal(config.AllowedServiceAccounts, want) {
		t.Fatalf("allowed ServiceAccounts = %q, want %q", config.AllowedServiceAccounts, want)
	}
}

func TestParseFlagsDefaultsTheListenAddresses(t *testing.T) {
	config, err := ParseFlags([]string{
		"--database=orka.db", "--tls-cert=tls.crt", "--tls-key=tls.key",
		"--audience=a", "--allowed-service-account=system:serviceaccount:ns:sa",
	}, io.Discard)
	if err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if config.Address != adapterkit.DefaultAddress || config.ProbeAddress != adapterkit.DefaultProbeAddress {
		t.Fatalf("addresses = %q, %q", config.Address, config.ProbeAddress)
	}
}

func TestParseFlagsNamesEveryMissingFlag(t *testing.T) {
	_, err := ParseFlags([]string{"--audience= , "}, io.Discard)
	if err == nil {
		t.Fatal("ParseFlags accepted an empty configuration")
	}
	for _, flag := range []string{"--database", "--tls-cert", "--tls-key", "--audience", "--allowed-service-account"} {
		if !strings.Contains(err.Error(), flag) {
			t.Errorf("error %q does not name %s", err, flag)
		}
	}
}

func TestParseFlagsRefusesPositionalArguments(t *testing.T) {
	_, err := ParseFlags([]string{
		"--database=orka.db", "--tls-cert=tls.crt", "--tls-key=tls.key",
		"--audience=a", "--allowed-service-account=system:serviceaccount:ns:sa", "extra",
	}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("error = %v, want one naming the extra argument", err)
	}
}

func TestRunRequiresADatabase(t *testing.T) {
	if err := Run(t.Context(), Config{}, nil); err == nil {
		t.Fatal("Run started without a database")
	}
}

func TestRunReleasesTheDatabaseWhenServingFails(t *testing.T) {
	database := filepath.Join(t.TempDir(), "orka.db")
	err := Run(t.Context(), Config{
		Database: database, CertFile: "tls.crt", KeyFile: "tls.key",
		Audiences: []string{"orka.ai/storage/fixture"}, AllowedServiceAccounts: []string{"orka"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "system:serviceaccount") {
		t.Fatalf("error = %v, want the invalid ServiceAccount named", err)
	}
	store, err := sqlite.OpenLockedStore(database)
	if err != nil {
		t.Fatalf("reopen the database: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the database: %v", err)
	}
}

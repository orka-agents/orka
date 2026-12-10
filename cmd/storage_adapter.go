/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/
package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/remote"
	"github.com/orka-agents/orka/internal/storageconfig"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const adapterBootstrapRetry = 30 * time.Second

type storageFeature struct {
	flag     string
	enabled  bool
	families []string
}

func partialWireFeatures(ahpAPI, githubSignIn, connectors, gateway, remediation bool) []storageFeature {
	return []storageFeature{
		{flag: "--enable-ahp-api", enabled: ahpAPI, families: []string{remote.FamilyName[storagev1.AHPStore]()}},
		{flag: "--github-sign-in-enabled", enabled: githubSignIn, families: []string{
			remote.FamilyName[storagev1.AuthSessionStore](),
		}},
		{flag: "--connectors-enabled", enabled: connectors, families: []string{
			remote.FamilyName[storagev1.SealedConnectorCustodyStore](),
			remote.FamilyName[storagev1.SealedConnectorConsentStore](),
		}},
		{flag: "--gateway-enabled", enabled: gateway, families: []string{
			remote.FamilyName[storagev1.GatewayDeliveryStore](),
			remote.FamilyName[storagev1.GatewayTaskCleanupReceiptStore](),
			remote.FamilyName[storagev1.GatewayTaskCleanupReceiptMaintenanceStore](),
			remote.FamilyName[storagev1.GatewaySessionCleanupCandidateStore](),
		}},
		{flag: "--remediation-enabled", enabled: remediation, families: []string{
			remote.FamilyName[storagev1.VerificationStore](),
		}},
	}
}

func requireFeatureFamilies(serves func(family string) bool, backend string, features []storageFeature) error {
	var refused []string
	for _, feature := range features {
		if !feature.enabled {
			continue
		}
		var missing []string
		for _, family := range feature.families {
			if !serves(family) {
				missing = append(missing, family)
			}
		}
		if len(missing) > 0 {
			refused = append(refused, fmt.Sprintf("%s needs %s", feature.flag, strings.Join(missing, ", ")))
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return &storageconfig.Error{
		Reason: storageconfig.ReasonAdapterWireIncomplete, Backend: backend,
		Err: fmt.Errorf("the adapter does not serve the families enabled features need (%s); "+
			"disable those features or use an adapter that serves them", strings.Join(refused, "; ")),
	}
}

func canBootstrapRemoteSnapshotKey(info storagev1.ProviderInfo) bool {
	return info.DatasetOrigin == storagev1.DatasetOriginNew && info.State == storagev1.DatasetReady &&
		!info.Bootstrap.Complete && info.Bootstrap.Empty
}

func openControllerAdapterStore(
	ctx context.Context, options remote.Options, features []storageFeature,
	loadKey func(storagev1.ProviderInfo) ([]byte, error),
) (*remote.Connection, *storageclient.Client, []byte, error) {
	connection, err := remote.Open(ctx, options)
	if err != nil {
		return nil, nil, nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = connection.Close()
		}
	}()
	if err := requireFeatureFamilies(connection.Serves, options.Backend, features); err != nil {
		return nil, nil, nil, err
	}
	info := connection.Info()
	key, err := loadKey(info)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load the snapshot key of storage adapter %q dataset %s: %w",
			options.Backend, info.DatasetID, err)
	}
	provider := connection.Provider()
	client, err := storageclient.New(storageclient.Options{
		State: provider, Artifacts: provider, Embedded: provider, PartialWire: options.AllowPartialWire,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	if err := client.ActivateSnapshotKey(ctx, key); err != nil {
		return nil, nil, nil, err
	}
	if !info.Bootstrap.Complete {
		if err := completeRemoteDatasetBootstrap(ctx, provider, info.DatasetID, adapterBootstrapRetry); err != nil {
			return nil, nil, nil, err
		}
	}
	success = true
	return connection, client, key, nil
}

func completeRemoteDatasetBootstrap(
	ctx context.Context, provider storagev1.DatasetBindingStore, datasetID string, timeout time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	delay := 250 * time.Millisecond
	for {
		err := provider.CompleteDatasetBootstrap(ctx, datasetID)
		if err == nil {
			return nil
		}
		if !store.IsTemporaryStorageError(err) {
			return fmt.Errorf("complete the bootstrap of dataset %s: %w", datasetID, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("complete the bootstrap of dataset %s: %w", datasetID, errors.Join(err, ctx.Err()))
		case <-timer.C:
		}
		delay = min(2*delay, 5*time.Second)
	}
}

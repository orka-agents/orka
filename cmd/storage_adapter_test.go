/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/
package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/orka-agents/orka/internal/storageclient/remote"
	"github.com/orka-agents/orka/internal/storageclient/remote/remotetest"
	"github.com/orka-agents/orka/internal/storageclient/storageclienttest"
	"github.com/orka-agents/orka/internal/storageconfig"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

type adapterStartup struct {
	options remote.Options
	secrets client.Client
	ref     types.NamespacedName
}

func newAdapterStartup(t *testing.T, adapter *remotetest.Adapter) *adapterStartup {
	t.Helper()
	ref := types.NamespacedName{Namespace: "orka-system", Name: "snapshot"}
	secrets := fake.NewClientBuilder().WithScheme(snapshotSecretTestScheme(t)).WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name},
	}).Build()
	options := adapter.Options()
	options.AllowPartialWire = true
	return &adapterStartup{options: options, secrets: secrets, ref: ref}
}

func (s *adapterStartup) start(t *testing.T, features []storageFeature) ([]byte, error) {
	t.Helper()
	loadKey := func(info storagev1.ProviderInfo) ([]byte, error) {
		return ensureDatasetSnapshotKey(t.Context(), s.secrets, s.secrets, s.ref.Namespace,
			agentExecutionSnapshotSecretOptions{Name: s.ref.Name, Key: "key"}, canBootstrapRemoteSnapshotKey(info),
			`dataset of storage adapter "remotetest"`)
	}
	connection, _, key, err := openControllerAdapterStore(t.Context(), s.options, features, loadKey)
	if err != nil {
		return nil, err
	}
	require.NoError(t, connection.Close())
	return key, nil
}

func (s *adapterStartup) secretKey(t *testing.T) []byte {
	t.Helper()
	secret := &corev1.Secret{}
	require.NoError(t, s.secrets.Get(context.Background(), s.ref, secret))
	return secret.Data["key"]
}

func TestControllerAdapterBootstrapSecretLifecycle(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	startup := newAdapterStartup(t, remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store}))
	before, err := store.Describe(t.Context())
	require.NoError(t, err)
	require.False(t, before.Bootstrap.Complete)
	require.True(t, canBootstrapRemoteSnapshotKey(before))

	key, err := startup.start(t, nil)
	require.NoError(t, err)
	require.Len(t, key, 32)
	require.NotEmpty(t, startup.secretKey(t), "the minted key is stored in the Secret")
	after, err := store.Describe(t.Context())
	require.NoError(t, err)
	require.True(t, after.Bootstrap.Complete, "startup completed the dataset's bootstrap over the wire")

	again, err := startup.start(t, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(key, again), "a restart reuses the key")

	secret := &corev1.Secret{}
	require.NoError(t, startup.secrets.Get(context.Background(), startup.ref, secret))
	secret.Data = nil
	require.NoError(t, startup.secrets.Update(context.Background(), secret))
	_, err = startup.start(t, nil)
	require.ErrorContains(t, err, `the dataset of storage adapter "remotetest" requires an existing key`)
	require.Empty(t, startup.secretKey(t), "no new key is minted for a bootstrapped dataset")
}

func TestControllerAdapterBootstrapRefusesANonEmptyDatasetWithoutAKey(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	require.NoError(t, storageclienttest.NewEmbedded(t, store).SaveResult(t.Context(), "ns", "task", []byte("retained")))
	info, err := store.Describe(t.Context())
	require.NoError(t, err)
	require.False(t, info.Bootstrap.Empty)
	require.False(t, canBootstrapRemoteSnapshotKey(info))

	startup := newAdapterStartup(t, remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store}))
	_, err = startup.start(t, nil)
	require.ErrorContains(t, err, "restore the Secret from backup")
	require.Empty(t, startup.secretKey(t))
}

func TestControllerAdapterBootstrapActivatesAnExistingKey(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	startup := newAdapterStartup(t, remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store}))
	key, err := startup.start(t, nil)
	require.NoError(t, err)
	require.NoError(t, storageclienttest.NewEmbedded(t, store).SaveResult(t.Context(), "ns", "task", []byte("retained")))

	again, err := startup.start(t, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(key, again))
}

func TestCanBootstrapRemoteSnapshotKey(t *testing.T) {
	fresh := storagev1.ProviderInfo{
		DatasetOrigin: storagev1.DatasetOriginNew, State: storagev1.DatasetReady,
		Bootstrap: storagev1.DatasetBootstrap{Empty: true},
	}
	require.True(t, canBootstrapRemoteSnapshotKey(fresh))
	for name, change := range map[string]func(*storagev1.ProviderInfo){
		"adopted":   func(info *storagev1.ProviderInfo) { info.DatasetOrigin = storagev1.DatasetOriginAdopted },
		"migrated":  func(info *storagev1.ProviderInfo) { info.DatasetOrigin = storagev1.DatasetOriginMigrated },
		"migrating": func(info *storagev1.ProviderInfo) { info.State = storagev1.DatasetMigrating },
		"complete":  func(info *storagev1.ProviderInfo) { info.Bootstrap.Complete = true },
		"not empty": func(info *storagev1.ProviderInfo) { info.Bootstrap.Empty = false },
	} {
		info := fresh
		change(&info)
		require.False(t, canBootstrapRemoteSnapshotKey(info), name)
	}
}

func TestControllerAdapterStartupRefusesAnIncompleteWireWithoutTheFlag(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	startup := newAdapterStartup(t, remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store}))
	startup.options.AllowPartialWire = false
	_, err := startup.start(t, nil)
	reason, ok := storageconfig.ReasonOf(err)
	require.True(t, ok, "error %v", err)
	require.Equal(t, storageconfig.ReasonAdapterWireIncomplete, reason)
	for _, family := range wire.UnservedFamilies(0) {
		require.ErrorContains(t, err, family)
	}
	require.Empty(t, startup.secretKey(t), "nothing happens before the wire is accepted")
}

func TestControllerAdapterStartupRefusesFeaturesWithUnservedFamilies(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	startup := newAdapterStartup(t, remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store}))
	_, err := startup.start(t, partialWireFeatures(true, true, true, true, true))
	reason, _ := storageconfig.ReasonOf(err)
	require.Equal(t, storageconfig.ReasonAdapterWireIncomplete, reason, "error %v", err)
	unserved := wire.UnservedFamilies(0)
	for _, feature := range partialWireFeatures(true, true, true, true, true) {
		var missing []string
		for _, family := range feature.families {
			if slices.Contains(unserved, family) {
				missing = append(missing, family)
			}
		}
		if len(missing) == 0 {
			require.NotContains(t, err.Error(), feature.flag)
			continue
		}
		require.ErrorContains(t, err, feature.flag+" needs "+strings.Join(missing, ", "))
	}
	require.Empty(t, startup.secretKey(t))

	_, err = startup.start(t, partialWireFeatures(false, false, false, false, false))
	require.NoError(t, err, "features that are off need nothing")
}

func TestControllerAdapterStartupRefusesTheGatewayWhenTheAdapterStubsItsFamilies(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	startup := newAdapterStartup(t, remotetest.Serve(t, remotetest.Config{
		State: store, Artifacts: store, Unimplemented: []string{"ListGatewaySessionCleanupCandidates"},
	}))
	_, err := startup.start(t, partialWireFeatures(false, false, false, true, false))
	reason, _ := storageconfig.ReasonOf(err)
	require.Equal(t, storageconfig.ReasonAdapterWireIncomplete, reason, "error %v", err)
	require.ErrorContains(t, err, "--gateway-enabled needs GatewaySessionCleanupCandidateStore")
	require.Empty(t, startup.secretKey(t))

	_, err = startup.start(t, partialWireFeatures(false, false, false, false, false))
	require.NoError(t, err, "with the gateway off the controller needs none of its delivery and cleanup families")
}

func TestEveryOptionalFamilyBelongsToAFeature(t *testing.T) {
	var mapped []string
	for _, feature := range partialWireFeatures(true, true, true, true, true) {
		for _, family := range feature.families {
			require.NotContains(t, remote.RequiredFamilies(), family,
				"%s needs %s, which every controller needs", feature.flag, family)
			mapped = append(mapped, family)
		}
	}
	require.Subset(t, mapped, remote.OptionalFamilies(),
		"an optional family no feature flag needs would fail only when called")
}

func TestRequireFeatureFamiliesNamesOnlyMissingFamilies(t *testing.T) {
	serves := func(family string) bool { return family != "GatewayDeliveryStore" }
	err := requireFeatureFamilies(serves, "pg", partialWireFeatures(true, true, true, true, true))
	var configErr *storageconfig.Error
	require.True(t, errors.As(err, &configErr))
	require.Equal(t, "pg", configErr.Backend)
	require.ErrorContains(t, err, "--gateway-enabled needs GatewayDeliveryStore)")
	require.NotContains(t, err.Error(), "--connectors-enabled")
	require.NotContains(t, err.Error(), "--remediation-enabled")
	servesAll := func(string) bool { return true }
	require.NoError(t, requireFeatureFamilies(servesAll, "pg", partialWireFeatures(true, true, true, true, true)))
}

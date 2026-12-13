/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/harness/v2/conformance/conformancetest"
	"github.com/orka-agents/orka/internal/storageclient/remote"
	"github.com/orka-agents/orka/internal/storageconfig"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func main() {
	if len(os.Args) < 2 {
		fail(errors.New("usage: e2ehelper agent-runtime|probe [flags]"))
	}
	var err error
	switch os.Args[1] {
	case "agent-runtime":
		err = agentRuntime(os.Args[2:])
	case "probe":
		err = probe(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "e2ehelper:", err)
	os.Exit(1)
}

func agentRuntime(args []string) error {
	flags := flag.NewFlagSet("agent-runtime", flag.ContinueOnError)
	name := flags.String("name", "", "AgentRuntime name; also the fixture's ORKA_E2E_RUNTIME_NAME")
	namespace := flags.String("namespace", "", "AgentRuntime namespace")
	endpoint := flags.String("endpoint", "", "fixture endpoint URL")
	authSecret := flags.String("auth-secret", "", "Secret holding controller-token and capability-secret")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *name == "" || *namespace == "" || *endpoint == "" || *authSecret == "" {
		return errors.New("--name, --namespace, --endpoint and --auth-secret are required")
	}
	profile, err := conformancetest.DeterministicProfile(*name)
	if err != nil {
		return err
	}
	digest, err := harnessv2.CanonicalProfileDigest(profile)
	if err != nil {
		return err
	}
	limits := harnessv2.DefaultProtocolLimits()
	governance := harnessv2.StrictWorkspaceGovernanceCapabilities()
	manifest := map[string]any{
		"apiVersion": "core.orka.ai/v1alpha1",
		"kind":       "AgentRuntime",
		"metadata":   map[string]any{"name": *name, "namespace": *namespace}, //nolint:goconst // Kubernetes field names.
		"spec": map[string]any{
			"contractVersion": "orka.harness.v2",
			"deployment":      map[string]any{"mode": "external-endpoint", "endpoint": *endpoint},
			"clientAuth": map[string]any{
				"controllerBearerTokenSecretRef": map[string]any{"name": *authSecret, "key": "controller-token"},
				"operationCapabilitySecretRef":   map[string]any{"name": *authSecret, "key": "capability-secret"},
			},
			"capabilities": map[string]any{
				"runtimeInstanceID": *name,
				"profile": map[string]any{
					"digest":                   string(digest),
					"digestSchemaVersion":      harnessv2.ProfileDigestSchemaVersion,
					"acpProfile":               profile.ACPProfile,
					"adapterName":              *name,
					"adapterDigest":            profile.AdapterDigests[*name],
					"providerKind":             profile.ProviderKind,
					"model":                    profile.Model,
					"agentConfigurationDigest": profile.AgentConfigurationDigest,
					"toolPolicyDigest":         profile.ToolPolicyDigest,
					"approvalPolicyDigest":     profile.ApprovalPolicyDigest,
					"mcpConfigurationDigest":   profile.MCPConfigurationDigest,
					"workspaceIntent":          string(profile.WorkspaceIntent),
					"proxyCredentialRole":      profile.ProxyCredentialRole,
					"proxyCredentialScope":     profile.ProxyCredentialScope,
					"resourceClass":            profile.ResourceClass,
				},
				"mcpPolicy": map[string]any{
					"allowedTools": []any{}, "disallowedTools": []any{}, "allowBash": false, "approvalRequiredTools": []any{},
				},
				"limits": map[string]any{
					"maxResidentSessions":      limits.MaxResidentSessions,
					"maxConcurrentPrompts":     limits.MaxConcurrentPrompts,
					"maxRequestBytes":          limits.MaxRequestBytes,
					"maxEventLineBytes":        limits.MaxEventLineBytes,
					"maxTerminalResultBytes":   limits.MaxTerminalResultBytes,
					"maxBufferedEvents":        limits.MaxBufferedEvents,
					"maxUpdateEventsPerSecond": limits.MaxUpdateEventsPerSecond,
					"minPromptLeaseMillis":     limits.MinPromptLeaseMillis,
					"maxPromptLeaseMillis":     limits.MaxPromptLeaseMillis,
					"maxPendingPermissions":    limits.MaxPendingPermissions,
					"maxWorkspaceDeltaBytes":   limits.MaxWorkspaceDeltaBytes,
				},
				"supportsDrain":                   true,
				"supportsPublicationFinalization": false,
				"workspaceGovernance": map[string]any{
					"mode":                            string(governance.Mode),
					"trusted":                         governance.Trusted,
					"orkaOwnedWorkspaceDeltas":        governance.OrkaOwnedWorkspaceDeltas,
					"promptScopedBrokerAuthorization": governance.PromptScopedBrokerAuthorization,
					"noDirectSCMPublication":          governance.NoDirectSCMPublication,
					"orkaOwnedCleanRoomPublication":   governance.OrkaOwnedCleanRoomPublication,
					"exactInstanceFencing":            governance.ExactInstanceFencing,
					"duplicateSafeMutations":          governance.DuplicateSafeMutations,
					"cancellationSettlement":          governance.CancellationSettlement,
				},
			},
		},
	}
	return json.NewEncoder(os.Stdout).Encode(manifest)
}

func probe(args []string) error {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	address := flags.String("address", "", "adapter host:port, such as a port-forward")
	serverName := flags.String("server-name", "", "name the adapter's certificate must carry")
	caFile := flags.String("ca", "", "PEM CA bundle the adapter's certificate chains to")
	tokenFile := flags.String("token-file", "", "file holding the bearer token to present")
	timeout := flags.Duration("timeout", 30*time.Second, "how long to retry an adapter that does not answer")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *address == "" || *serverName == "" || *caFile == "" || *tokenFile == "" {
		return errors.New("--address, --server-name, --ca and --token-file are required")
	}
	ca, err := os.ReadFile(*caFile)
	if err != nil {
		return err
	}
	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	connection, err := remote.Open(context.Background(), remote.Options{
		Backend:          "probe",
		Contracts:        []string{storagev1.StateContract, storagev1.ArtifactsContract},
		Target:           "dns:///" + *address,
		ServerName:       *serverName,
		CABundle:         ca,
		Token:            remote.StaticToken(strings.TrimSpace(string(token))),
		ConnectTimeout:   *timeout,
		AllowPartialWire: true,
	})
	if refusal, ok := errors.AsType[*storageconfig.Error](err); ok {
		fmt.Println("refused", refusal.Reason)
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	fmt.Println("accepted", connection.Info().DatasetID)
	return nil
}

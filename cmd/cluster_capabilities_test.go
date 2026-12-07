// Copyright (c) 2026. MIT License - see LICENSE file for details.

package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/k8scaps"
)

func TestResolveClusterCapabilitiesRefusesUnavailableRequestedIsolation(t *testing.T) {
	discoveryErr := errors.New("discovery unavailable")
	cases := []struct {
		name          string
		detected      k8scaps.Capabilities
		detectErr     error
		userNS        bool
		strictGroups  bool
		wantErrSubstr []string
	}{
		{
			name: "user namespaces with discovery failure", detectErr: discoveryErr, userNS: true,
			wantErrSubstr: []string{"--pod-user-namespaces-enabled", "discovery unavailable"},
		},
		{
			name: "strict supplemental groups with discovery failure", detectErr: discoveryErr, strictGroups: true,
			wantErrSubstr: []string{"--pod-supplemental-groups-strict-enabled", "discovery unavailable"},
		},
		{
			name: "user namespaces on old server", detected: k8scaps.Capabilities{ServerVersion: "v1.32.4"}, userNS: true,
			wantErrSubstr: []string{"--pod-user-namespaces-enabled", "1.33", "v1.32.4"},
		},
		{
			name:     "strict supplemental groups on old server",
			detected: k8scaps.Capabilities{ServerVersion: "v1.32.4"}, strictGroups: true,
			wantErrSubstr: []string{"--pod-supplemental-groups-strict-enabled", "1.33"},
		},
		{
			name:     "both requested on unparsable version",
			detected: k8scaps.Capabilities{ServerVersion: "garbage"}, userNS: true, strictGroups: true,
			wantErrSubstr: []string{"--pod-user-namespaces-enabled and --pod-supplemental-groups-strict-enabled"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caps, err := resolveClusterCapabilities(tc.detected, tc.detectErr, tc.userNS, tc.strictGroups)
			if err == nil {
				t.Fatalf("resolveClusterCapabilities() = %+v, nil; want error", caps)
			}
			for _, want := range tc.wantErrSubstr {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestResolveClusterCapabilitiesAppliesSupportedIsolation(t *testing.T) {
	detected := k8scaps.Capabilities{ServerVersion: "v1.35.1", PodLevelResources: true}
	caps, err := resolveClusterCapabilities(detected, nil, true, true)
	if err != nil {
		t.Fatalf("resolveClusterCapabilities() error = %v", err)
	}
	if !caps.PodUserNamespaces || !caps.SupplementalGroupsStrict || !caps.PodLevelResources {
		t.Fatalf("resolveClusterCapabilities() = %+v; want isolation applied and detected features kept", caps)
	}
}

func TestResolveClusterCapabilitiesBestEffortWithoutRequestedIsolation(t *testing.T) {
	caps, err := resolveClusterCapabilities(
		k8scaps.Capabilities{ServerVersion: "v1.30.0"}, errors.New("discovery unavailable"), false, false)
	if err != nil {
		t.Fatalf("resolveClusterCapabilities() error = %v; want best-effort defaults", err)
	}
	if caps != (k8scaps.Capabilities{}) {
		t.Fatalf("resolveClusterCapabilities() = %+v; want minimum-compatible defaults", caps)
	}
	caps, err = resolveClusterCapabilities(k8scaps.Capabilities{ServerVersion: "v1.32.0"}, nil, false, false)
	if err != nil || caps.PodUserNamespaces || caps.SupplementalGroupsStrict {
		t.Fatalf("resolveClusterCapabilities() = %+v, %v; want detected caps without isolation", caps, err)
	}
}

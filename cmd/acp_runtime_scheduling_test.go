// Copyright (c) 2026. MIT License - see LICENSE file for details.

package main

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestResolveACPRuntimeScheduling(t *testing.T) {
	scheduling, err := resolveACPRuntimeScheduling(
		"orka.example.com/pool=agent-runtimes,node-role.kubernetes.io/worker=",
		`[{"key":"orka.example.com/pool","operator":"Equal","value":"agent-runtimes","effect":"NoSchedule"}]`,
		" kata ",
		map[string]string{"orka.example.com/pool": "agent-runtimes", "kubernetes.io/arch": "amd64"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(scheduling.NodeSelector, map[string]string{
		"orka.example.com/pool":          "agent-runtimes",
		"node-role.kubernetes.io/worker": "",
	}) {
		t.Fatalf("node selector = %v", scheduling.NodeSelector)
	}
	wantTolerations := []corev1.Toleration{{
		Key: "orka.example.com/pool", Operator: corev1.TolerationOpEqual,
		Value: "agent-runtimes", Effect: corev1.TaintEffectNoSchedule,
	}}
	if !reflect.DeepEqual(scheduling.Tolerations, wantTolerations) {
		t.Fatalf("tolerations = %v, want %v", scheduling.Tolerations, wantTolerations)
	}
	if scheduling.RuntimeClassName != "kata" {
		t.Fatalf("runtime class name = %q, want kata", scheduling.RuntimeClassName)
	}

	empty, err := resolveACPRuntimeScheduling("", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty.NodeSelector != nil || empty.Tolerations != nil || empty.RuntimeClassName != "" {
		t.Fatalf("empty flags produced scheduling %+v", empty)
	}

	for name, tc := range map[string]struct {
		selector, tolerations, runtimeClass string
		toolboxSelector                     map[string]string
		want                                string
	}{
		"malformed selector": {selector: "pool", want: "--acp-runtime-node-selector"},
		"empty selector key": {selector: "=agents", want: "--acp-runtime-node-selector"},
		"os override":        {selector: "kubernetes.io/os=windows", want: "Linux-only"},
		"empty os selector":  {selector: "kubernetes.io/os=", want: "Linux-only"},
		"toolbox conflict": {
			selector: "pool=agents", toolboxSelector: map[string]string{"pool": "tools"},
			want: "conflicts with --acp-toolbox-node-selector",
		},
		"malformed toleration": {tolerations: `{"key":"pool"}`, want: "--acp-runtime-tolerations"},
		"invalid toleration": {
			tolerations: `[{"key":"pool","operator":"Exists","value":"x"}]`, want: "runtime tolerations[0]",
		},
		"invalid class name": {runtimeClass: "Kata_VM", want: "runtime class name"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := resolveACPRuntimeScheduling(tc.selector, tc.tolerations, tc.runtimeClass, tc.toolboxSelector)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

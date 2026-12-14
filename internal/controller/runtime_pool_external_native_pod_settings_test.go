// Copyright (c) 2026. MIT License - see LICENSE file for details.

package controller

import (
	"slices"
	"testing"

	"github.com/orka-agents/orka/internal/k8scaps"
)

func TestExternalRuntimePoolNativeProcessRequestOmitsPodOnlySettings(t *testing.T) {
	caps := k8scaps.Capabilities{ServerVersion: "v1.35.0", InPlacePodResize: true, PodUserNamespaces: true, SupplementalGroupsStrict: true}
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "pod", true: "native-process"}[native], func(t *testing.T) {
			f := newExternalRuntimePoolFixture(t)
			f.r.ClusterCapabilities = caps
			if native {
				f.advertiseNativeProcess(t)
			}
			spec := f.publish(t).Spec.Workload.Runtime.Template.Spec
			resize := false
			for _, container := range append(slices.Clone(spec.InitContainers), spec.Containers...) {
				resize = resize || len(container.ResizePolicy) > 0
			}
			strict := spec.SecurityContext != nil && spec.SecurityContext.SupplementalGroupsPolicy != nil
			if native {
				if spec.HostUsers != nil || resize || strict {
					t.Fatalf("native-process request carries Pod-only settings: hostUsers=%v resizePolicy=%v strictGroups=%v",
						spec.HostUsers, resize, strict)
				}
				return
			}
			if spec.HostUsers == nil || *spec.HostUsers || !resize || !strict {
				t.Fatalf("Pod request lost isolation or resize settings: hostUsers=%v resizePolicy=%v strictGroups=%v",
					spec.HostUsers, resize, strict)
			}
		})
	}
}

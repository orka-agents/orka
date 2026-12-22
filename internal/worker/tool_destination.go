/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package worker

import (
	"errors"
	"fmt"
	"net/http"

	"k8s.io/apimachinery/pkg/api/meta"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/taskwebhook"
)

type toolDestinationMode int

const (
	toolDestinationDefault toolDestinationMode = iota
	toolDestinationEnforced
)

var ErrToolNotReady = errors.New("tool has not passed validation for its current generation")

func CheckToolReady(tool *corev1alpha1.Tool) error {
	if tool == nil {
		return ErrToolNotReady
	}
	condition := meta.FindStatusCondition(tool.Status.Conditions, corev1alpha1.ToolConditionAvailable)
	if condition == nil || condition.ObservedGeneration != tool.Generation ||
		condition.Reason == corev1alpha1.ToolReasonInvalidConfiguration {
		return fmt.Errorf("tool %q: %w", tool.Name, ErrToolNotReady)
	}
	return nil
}

func (e *ToolExecutor) toolDestinationRestricted() bool {
	if e.toolDestination == toolDestinationEnforced {
		return true
	}
	return !allowPrivateToolEndpoints.Load()
}

func (e *ToolExecutor) destinationGuardedHTTPClient(base *http.Client) (*http.Client, error) {
	if base == nil {
		base = http.DefaultClient
	}
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	httpTransport, ok := transport.(*http.Transport)
	if !ok {
		return nil, errors.New("tool destination enforcement requires an *http.Transport")
	}
	dialContext := privateConnectionEndpointDialContext
	if e.toolDestinationRestricted() {
		dialContext = (&taskwebhook.Dialer{Resolver: e.destinationResolver, Policy: e.destinationPolicy}).DialContext
	}
	clone := httpTransport.Clone()
	clone.Proxy = nil
	clone.DisableKeepAlives = true
	clone.DialTLS = nil //nolint:staticcheck
	clone.DialTLSContext = nil
	clone.DialContext = dialContext
	client := *base
	client.Transport = clone
	return &client, nil
}

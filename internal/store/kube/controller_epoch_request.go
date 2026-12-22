package kube

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/orka-agents/orka/internal/store"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	epochRequestPrefix    = "controller-epoch-takeover-"
	requestFromEpoch      = "core.orka.ai/epoch-takeover-from-epoch"
	requestBy             = "core.orka.ai/epoch-takeover-requested-by"
	requestNonce          = "core.orka.ai/epoch-takeover-nonce"
	requestProbeInterval  = 250 * time.Millisecond
	requestRenewInterval  = 500 * time.Millisecond
	requestLifetime       = 1750 * time.Millisecond
	requestClockAllowance = 30 * time.Second
)

type epochRequests struct {
	nextProbe    time.Time
	observed     requestObservation
	mu           sync.Mutex
	sent         *coordinationv1.Lease
	sentAt       time.Time
	sentRevision string
	stableSince  time.Time
}

type requestObservation struct {
	uid       types.UID
	version   string
	firstSeen time.Time
}

func targetsEpoch(req, authority *coordinationv1.Lease) bool {
	return req != nil && authority.UID != "" && req.Annotations[annotationControllerEpochLeaseUID] == string(authority.UID) &&
		req.Annotations[requestFromEpoch] == authority.Annotations[annotationControllerEpoch] &&
		req.Annotations[requestBy] != "" && req.Annotations[requestNonce] != ""
}

func (s *Store) requestKey(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: s.controlNamespace, Name: objectName(epochRequestPrefix, name)}
}

func (s *Store) requestWaiting(ctx context.Context, name string, lease *coordinationv1.Lease) (bool, error) {
	r := &s.requests
	now := time.Now()
	if r.nextProbe.IsZero() {
		r.nextProbe = now.Add(requestProbeInterval)
	}
	if now.Before(r.nextProbe) {
		return false, nil
	}
	req := &coordinationv1.Lease{}
	err := s.readClient().Get(ctx, s.requestKey(name), req)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, mapKubernetesError("read controller epoch handoff", err)
	}
	r.nextProbe = now.Add(requestProbeInterval)
	if err != nil || !targetsEpoch(req, lease) {
		return false, nil
	}
	if renewed := req.Spec.RenewTime; renewed != nil && time.Since(renewed.Time) > requestLifetime+requestClockAllowance {
		return false, nil
	}
	seen := &r.observed
	if seen.uid != req.UID || seen.version != req.ResourceVersion {
		*seen = requestObservation{uid: req.UID, version: req.ResourceVersion, firstSeen: time.Now()}
	}
	if time.Since(seen.firstSeen) >= requestLifetime {
		return false, nil
	}
	r.nextProbe = now
	return true, nil
}

func (s *Store) requestHandoff(ctx context.Context, lease *coordinationv1.Lease, epoch store.ControllerEpoch, holder string) {
	if lease.UID == "" || holder == "" {
		return
	}
	r := &s.requests
	r.mu.Lock()
	defer r.mu.Unlock()
	same := targetsEpoch(r.sent, lease)
	stable := same && r.sentRevision == lease.ResourceVersion
	quiet := stable && time.Since(r.stableSince) >= interlockReuseLimit+requestLifetime
	interval := requestRenewInterval
	if quiet {
		interval = interlockReuseLimit
	}
	if same && time.Since(r.sentAt) < interval {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	key := s.requestKey(epoch.Name)
	req := &coordinationv1.Lease{}
	err := s.readClient().Get(ctx, key, req)
	create := apierrors.IsNotFound(err)
	if err != nil && !create {
		return
	}
	if create {
		req.Namespace, req.Name = key.Namespace, key.Name
	} else if quiet && targetsEpoch(req, lease) {
		r.sentAt = time.Now()
		return
	} else if !targetsEpoch(req, lease) {
		current := &coordinationv1.Lease{}
		if err := s.readClient().Get(ctx, client.ObjectKeyFromObject(lease), current); err != nil || current.UID != lease.UID ||
			current.Annotations[annotationControllerEpoch] != lease.Annotations[annotationControllerEpoch] {
			return
		}
	}
	if req.Annotations == nil {
		req.Annotations = map[string]string{}
	}
	req.Annotations[annotationControllerEpochLeaseUID] = string(lease.UID)
	req.Annotations[requestFromEpoch] = strconv.FormatInt(epoch.Epoch, 10)
	req.Annotations[requestBy] = holder
	req.Annotations[requestNonce] = uuid.NewString()
	renewed := metav1.NewMicroTime(time.Now())
	req.Spec.RenewTime = &renewed
	if create {
		err = s.client.Create(ctx, req)
	} else {
		err = s.client.Update(ctx, req)
	}
	if err == nil {
		r.sent = req.DeepCopy()
		r.sentAt = time.Now()
		if !stable || create {
			r.stableSince = r.sentAt
			r.sentRevision = lease.ResourceVersion
		}
	}
}

func (s *Store) clearHandoff(ctx context.Context, lease *coordinationv1.Lease) {
	r := &s.requests
	r.mu.Lock()
	req := r.sent
	if !targetsEpoch(req, lease) {
		r.mu.Unlock()
		return
	}
	r.sent = nil
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = s.client.Delete(ctx, req, client.Preconditions{UID: &req.UID, ResourceVersion: &req.ResourceVersion})
}

func (s *Store) RequestControllerEpochHandoff(ctx context.Context, name, holder string, expected int64) {
	normalized, err := store.NormalizeControllerEpochName(name)
	if err != nil || store.ValidateControlIdentifier("controller epoch holder ID", holder) != nil || expected < 0 {
		return
	}
	lease := &coordinationv1.Lease{}
	key := client.ObjectKey{Namespace: s.controlNamespace, Name: controllerEpochLeaseName(normalized)}
	if err := s.readClient().Get(ctx, key, lease); err != nil {
		return
	}
	current, err := controllerEpochFromLease(normalized, lease)
	if err != nil || expected != 0 && expected != current.Epoch {
		return
	}
	s.requestHandoff(ctx, lease, current, holder)
}

package kube

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const maxLookupRecords = 64

type mutationList[T client.ObjectList] struct {
	requests map[string]*mutationRead[T]
	last     *mutationRead[T]
}

type mutationRead[T client.ObjectList] struct {
	hashes  []string
	started atomic.Bool
	done    chan struct{}
	items   T
	err     error
}

func (m *mutationList[T]) add(id string) {
	if m.requests == nil {
		m.requests = make(map[string]*mutationRead[T])
	}
	if m.last == nil || len(m.last.hashes) >= maxLookupRecords {
		m.last = &mutationRead[T]{done: make(chan struct{})}
	}
	m.requests[id] = m.last
	m.last.hashes = append(m.last.hashes, dnsDigest(id))
}

func (batch *mutationList[T]) read(ctx context.Context, s *Store, id string, list T) (T, error) {
	var request *mutationRead[T]
	if batch != nil {
		request = batch.requests[id]
	}
	selector := client.MatchingLabels{corev1alpha1.ControlRecordIDHashLabel: dnsDigest(id)}
	return request.load(ctx, s, list, selector)
}

func (m *mutationRead[T]) load(ctx context.Context, s *Store, list T, options ...client.ListOption) (T, error) {
	single := func() (T, error) {
		return list, s.readClient().List(ctx, list, s.namespacedListOptions(options...)...)
	}
	if m == nil || m.done == nil || len(m.hashes) == 1 {
		return single()
	}
	if m.started.CompareAndSwap(false, true) {
		m.items = list
		if len(m.hashes) == 0 {
			_, m.err = single()
		} else {
			m.err = m.fetch(ctx, s)
		}
		close(m.done)
	} else {
		select {
		case <-m.done:
		case <-ctx.Done():
			return list, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return list, err
	}
	if errors.Is(m.err, context.Canceled) || errors.Is(m.err, context.DeadlineExceeded) {
		return single()
	}
	return m.items, m.err
}

func (m *mutationRead[T]) fetch(ctx context.Context, s *Store) error {
	req, err := labels.NewRequirement(corev1alpha1.ControlRecordIDHashLabel, selection.In, m.hashes)
	if err != nil {
		return err
	}
	selector := client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*req)}
	return s.readClient().List(ctx, m.items, s.namespacedListOptions(selector)...)
}

type sessionInventory struct {
	mu      sync.Mutex
	active  <-chan struct{}
	pending *mutationRead[*corev1alpha1.RuntimeSessionControlList]
}

func (inventory *sessionInventory) next(ctx context.Context) (*mutationRead[*corev1alpha1.RuntimeSessionControlList], error) {
	inventory.mu.Lock()
	if inventory.pending == nil {
		inventory.pending = &mutationRead[*corev1alpha1.RuntimeSessionControlList]{done: make(chan struct{})}
	}
	read, active := inventory.pending, inventory.active
	inventory.mu.Unlock()

	if active != nil {
		select {
		case <-active:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	inventory.mu.Lock()
	if inventory.pending == read {
		inventory.pending = nil
		inventory.active = read.done
	}
	inventory.mu.Unlock()
	return read, nil
}

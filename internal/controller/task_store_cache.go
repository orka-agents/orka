package controller

import "sync"

const maxTaskStoreCacheEntries = 4096

type taskStoreCache[K comparable, V comparable] struct {
	mu      sync.Mutex
	signal  <-chan struct{}
	entries map[K]V
}

func (c *taskStoreCache[K, V]) contains(epochs *ControllerEpochManager, observed <-chan struct{}, key K, value V) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := epochs.StorageChanged()
	c.syncLocked(current)
	if observed != current {
		return false
	}
	existing, ok := c.entries[key]
	return ok && existing == value
}

func (c *taskStoreCache[K, V]) store(epochs *ControllerEpochManager, observed <-chan struct{}, key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := epochs.StorageChanged()
	c.syncLocked(current)
	if observed != current {
		return
	}
	if c.entries == nil {
		c.entries = make(map[K]V)
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= maxTaskStoreCacheEntries {
		clear(c.entries)
	}
	c.entries[key] = value
}

func (c *taskStoreCache[K, V]) syncLocked(signal <-chan struct{}) {
	if c.signal != signal {
		clear(c.entries)
		c.signal = signal
	}
}

func (r *TaskReconciler) storeCacheSignal() <-chan struct{} {
	return r.ControllerEpochManager.StorageChanged()
}

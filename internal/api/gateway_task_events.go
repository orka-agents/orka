package api

import (
	"context"

	"github.com/gofiber/fiber/v3"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type gatewayTaskEventsKey struct{}

type gatewayTaskEvents map[store.GatewayTaskKey]*store.GatewayEvent

func gatewayTaskKeyOf(task *corev1alpha1.Task) (store.GatewayTaskKey, bool) {
	if task == nil || task.UID == "" {
		return store.GatewayTaskKey{}, false
	}
	return store.GatewayTaskKey{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, true
}

func (h *Handlers) prefetchGatewayTaskEvents(c fiber.Ctx, tasks []corev1alpha1.Task) {
	if h.gatewayEventStore == nil {
		return
	}
	loaded, _ := c.Locals(gatewayTaskEventsKey{}).(gatewayTaskEvents)
	if loaded == nil {
		loaded = gatewayTaskEvents{}
	}
	requested := map[store.GatewayTaskKey]bool{}
	var keys []store.GatewayTaskKey
	for i := range tasks {
		key, ok := gatewayTaskKeyOf(&tasks[i])
		if _, known := loaded[key]; !ok || known || requested[key] {
			continue
		}
		requested[key] = true
		keys = append(keys, key)
	}
	for start := 0; start < len(keys); start += store.MaxGatewayTaskKeys {
		chunk := keys[start:min(start+store.MaxGatewayTaskKeys, len(keys))]
		events, err := h.gatewayEventStore.ListGatewayEventsForTasks(c.Context(), chunk)
		if err != nil {
			break
		}
		found := make(gatewayTaskEvents, len(events))
		for i := range events {
			key := store.GatewayTaskKey{Namespace: events[i].Namespace, TaskName: events[i].TaskName, TaskUID: events[i].TaskUID}
			if found[key] == nil {
				found[key] = &events[i]
			}
		}
		for _, key := range chunk {
			loaded[key] = found[key]
		}
	}
	c.Locals(gatewayTaskEventsKey{}, loaded)
}

type prefetchedGatewayEventStore struct {
	store.GatewayEventStore
	loaded gatewayTaskEvents
}

func (s prefetchedGatewayEventStore) GetGatewayEventForTask(
	ctx context.Context, namespace, taskName, taskUID string,
) (*store.GatewayEvent, error) {
	event, loaded := s.loaded[store.GatewayTaskKey{Namespace: namespace, TaskName: taskName, TaskUID: taskUID}]
	if !loaded {
		return s.GatewayEventStore.GetGatewayEventForTask(ctx, namespace, taskName, taskUID)
	}
	if event == nil {
		return nil, store.ErrNotFound
	}
	found := *event
	return &found, nil
}

func (h *Handlers) gatewayEventsFor(c fiber.Ctx) store.GatewayEventStore {
	loaded, _ := c.Locals(gatewayTaskEventsKey{}).(gatewayTaskEvents)
	if h.gatewayEventStore == nil || len(loaded) == 0 {
		return h.gatewayEventStore
	}
	return prefetchedGatewayEventStore{GatewayEventStore: h.gatewayEventStore, loaded: loaded}
}

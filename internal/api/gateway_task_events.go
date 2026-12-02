package api

import (
	"github.com/gofiber/fiber/v3"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/store"
)

type gatewayTaskOwnersKey struct{}

type gatewayTaskOwners map[store.GatewayTaskKey]*gatewayruntime.TaskOwnerIdentity

func gatewayTaskKeyOf(task *corev1alpha1.Task) (store.GatewayTaskKey, bool) {
	if task == nil || task.UID == "" {
		return store.GatewayTaskKey{}, false
	}
	return store.GatewayTaskKey{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, true
}

func gatewayEventOwner(event *store.GatewayEvent) *gatewayruntime.TaskOwnerIdentity {
	return &gatewayruntime.TaskOwnerIdentity{
		GatewayNamespace: event.Namespace, NamespaceUID: event.NamespaceUID,
		GatewayName: event.GatewayName, GatewayUID: event.GatewayUID,
	}
}

func gatewayTaskOwnersFrom(c fiber.Ctx) gatewayTaskOwners {
	owners, _ := c.Locals(gatewayTaskOwnersKey{}).(gatewayTaskOwners)
	return owners
}

func (h *Handlers) prefetchGatewayTaskEvents(c fiber.Ctx, tasks []*corev1alpha1.Task) {
	if h.gatewayEventStore == nil {
		return
	}
	owners := gatewayTaskOwnersFrom(c)
	if owners == nil {
		owners = gatewayTaskOwners{}
	}
	requested := map[store.GatewayTaskKey]bool{}
	var keys []store.GatewayTaskKey
	for _, task := range tasks {
		key, ok := gatewayTaskKeyOf(task)
		if _, known := owners[key]; !ok || known || requested[key] {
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
		found := make(gatewayTaskOwners, len(events))
		for i := range events {
			key := store.GatewayTaskKey{Namespace: events[i].Namespace, TaskName: events[i].TaskName, TaskUID: events[i].TaskUID}
			if found[key] == nil {
				found[key] = gatewayEventOwner(&events[i])
			}
		}
		for _, key := range chunk {
			owners[key] = found[key]
		}
	}
	c.Locals(gatewayTaskOwnersKey{}, owners)
}

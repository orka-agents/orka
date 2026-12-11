/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/gofiber/fiber/v3"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

func (h *InternalHandlers) ListMemories(c fiber.Ctx) error {
	namespace := c.Params("namespace")
	if namespace == "" {
		return fiber.NewError(fiber.StatusBadRequest, "namespace is required")
	}
	if err := requireMemoryStore(h.memoryStore); err != nil {
		return err
	}
	authorizer := h.internalCallerAuthorizer()
	var memories []store.Memory
	if err := withInternalTaskData(c, h.memoryStore, "", func(context.Context) error {
		_, err := authorizer.resolveActiveTaskCaller(c, namespace)
		return err
	}, func(context.Context) error {
		var err error
		memories, err = listNamespaceMemories(c, h.memoryStore, namespace)
		return err
	}); err != nil {
		return err
	}
	if c.Query(tools.MemoryListPurposeParam, "") != tools.MemoryListPurposeRecall || len(memories) == 0 {
		return c.JSON(memories)
	}
	encoded, err := json.Marshal(memories)
	if err != nil {
		return err
	}
	if caller := GetUserInfo(c); caller != nil && len(encoded) <= tools.MemoryRecallResultLimit {
		namespace := strings.Clone(namespace)
		callerCopy := *caller
		tools.RecordAuthorizedMemoryRecall(c.Context(), func(ctx context.Context) bool {
			task, err := authorizer.resolveTaskWorker(ctx, &callerCopy, namespace)
			return err == nil && activeInternalWorkerTask(task)
		}, h.memoryStore, namespace, memories)
	}
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	return c.Send(encoded)
}

func (h *InternalHandlers) CreateMemoryProposal(c fiber.Ctx) error {
	namespace := c.Params("namespace")
	if namespace == "" {
		return fiber.NewError(fiber.StatusBadRequest, "namespace is required")
	}
	if err := requireMemoryProposalStore(h.memoryProposalStore); err != nil {
		return err
	}
	var caller *corev1alpha1.Task
	var proposal store.MemoryProposal
	if err := withInternalTaskData(c, h.memoryProposalStore, "", func(context.Context) error {
		var err error
		caller, err = h.internalCallerAuthorizer().resolveActiveTaskCaller(c, namespace)
		return err
	}, func(ctx context.Context) error {
		var err error
		proposal, err = workerMemoryProposal(c, caller)
		if err != nil {
			return err
		}
		if err := h.memoryProposalStore.CreateMemoryProposal(ctx, &proposal); err != nil {
			return memoryStoreError("create memory proposal", "memory proposal", err)
		}
		return nil
	}); err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(proposal)
}

func workerMemoryProposal(c fiber.Ctx, caller *corev1alpha1.Task) (store.MemoryProposal, error) {
	var req store.MemoryProposal
	if err := c.Bind().JSON(&req); err != nil {
		return store.MemoryProposal{}, fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	return boundWorkerMemoryProposal(caller, req)
}

func boundWorkerMemoryProposal(caller *corev1alpha1.Task, req store.MemoryProposal) (store.MemoryProposal, error) {
	if caller == nil || caller.Namespace == "" || caller.Name == "" {
		return store.MemoryProposal{}, fiber.NewError(fiber.StatusForbidden, "caller task identity required")
	}
	if strings.TrimSpace(req.Title) == "" {
		return store.MemoryProposal{}, fiber.NewError(fiber.StatusBadRequest, "title is required")
	}
	if err := rejectClientProposalDecision(req); err != nil {
		return store.MemoryProposal{}, err
	}
	if store.IsMemoryConsolidationProposalType(strings.ToLower(strings.TrimSpace(req.Type))) ||
		len(req.Targets) > 0 || len(req.Sources) > 0 {
		return store.MemoryProposal{}, fiber.NewError(fiber.StatusForbidden,
			"a worker proposal cannot change existing memories or cite sources; consolidation runs and the API do that")
	}
	return store.MemoryProposal{
		Namespace:   caller.Namespace,
		TaskName:    caller.Name,
		AgentName:   agentNameOf(caller),
		Type:        req.Type,
		SkillName:   req.SkillName,
		Title:       req.Title,
		Description: req.Description,
		Content:     req.Content,
		Patch:       req.Patch,
	}, nil
}

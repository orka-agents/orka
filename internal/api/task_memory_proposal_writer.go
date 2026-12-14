package api

import (
	"context"

	"github.com/gofiber/fiber/v3"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

type taskMemoryProposalWriter struct {
	access    brokeredTaskDataAccess
	proposals tools.MemoryProposalWriter
}

func NewTaskMemoryProposalWriter(reader client.Reader, proposals tools.MemoryProposalWriter, taskKey client.ObjectKey, taskUID string, guard func(context.Context, func(context.Context) error) error) tools.MemoryProposalWriter {
	return &taskMemoryProposalWriter{
		access: brokeredTaskDataAccess{
			authorizer: internalCallerAuthorizer{k8sReader: reader},
			taskKey:    taskKey, taskUID: taskUID, guard: guard,
		},
		proposals: proposals,
	}
}

func (w *taskMemoryProposalWriter) CreateMemoryProposal(ctx context.Context, proposal *store.MemoryProposal) error {
	if proposal == nil {
		return fiber.NewError(fiber.StatusBadRequest, "memory proposal is required")
	}
	if w.proposals == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "memory proposal storage unavailable")
	}
	var caller *corev1alpha1.Task
	return w.access.withData(ctx, w.proposals, func(_ context.Context, task *corev1alpha1.Task) error {
		caller = task
		return nil
	}, func(txCtx context.Context) error {
		bound, err := boundWorkerMemoryProposal(caller, *proposal)
		if err != nil {
			return err
		}
		if err := w.proposals.CreateMemoryProposal(txCtx, &bound); err != nil {
			return err
		}
		*proposal = bound
		return nil
	})
}

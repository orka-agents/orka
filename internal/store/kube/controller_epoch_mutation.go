package kube

import (
	"context"

	"github.com/orka-agents/orka/internal/store"
)

func (s *Store) WithControllerEpochMutation(ctx context.Context, fence store.ControllerEpochFence, mutate func(context.Context) error) error {
	if err := s.requireClient(); err != nil {
		return err
	}
	if mutate == nil {
		return store.ValidationErrorf("controller epoch mutation callback is required")
	}
	ctx, snapshot, err := s.requireControllerEpoch(ctx, fence)
	if err != nil {
		return err
	}
	defer s.releaseControllerEpochMutation(snapshot)
	mutationCtx, cancel := context.WithTimeout(ctx, epochMutationWorkTimeout)
	defer cancel()
	return mutate(mutationCtx)
}

package contract

import (
	"context"
	"time"
)

const (
	MaxRunDuration = 90 * time.Minute
	MaxModelCalls  = 10

	BoundedModelRequestsEnv = "ORKA_MODEL_MAX_REQUESTS"
	ModelBudgetRunEnv       = "ORKA_MODEL_BUDGET_RUN"
	ModelBudgetRoleEnv      = "ORKA_MODEL_BUDGET_ROLE"
	ModelBudgetDeadlineEnv  = "ORKA_MODEL_BUDGET_DEADLINE"
)

type ModelCallClaim struct {
	Namespace string
	TaskName  string
	TaskUID   string
	JobUID    string
	PodUID    string
}

type ModelCallBudgetService interface {
	ClaimModelCall(context.Context, ModelCallClaim) error
}

package api

import (
	"errors"
	"fmt"

	"github.com/gofiber/fiber/v3"

	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

const serviceUnavailableRetryAfterSeconds = "1"

func storageHTTPError(err error) *fiber.Error {
	if errors.Is(err, store.ErrOutcomeUnknown) {
		return fiber.NewError(fiber.StatusConflict, "storage write outcome is unknown; do not retry this request")
	}
	if unserved, ok := errors.AsType[wire.UnservedFamilyError](err); ok {
		return fiber.NewError(fiber.StatusNotImplemented,
			fmt.Sprintf("the configured storage adapter does not serve the %s family", unserved.Family))
	}
	if !store.IsTemporaryStorageError(err) {
		return nil
	}
	return fiber.NewError(fiber.StatusServiceUnavailable, "storage is temporarily unavailable; retry the request")
}

func storageFailure(err error, message string) error {
	if mapped := storageHTTPError(err); mapped != nil {
		return mapped
	}
	return fiber.NewError(fiber.StatusInternalServerError, message)
}

func storageFailureAfterCommit(err error, message string) error {
	if mapped := storageHTTPError(err); mapped != nil && mapped.Code != fiber.StatusServiceUnavailable {
		return mapped
	}
	return fiber.NewError(fiber.StatusInternalServerError, message)
}

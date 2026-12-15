package models

import "github.com/alwitt/goutils"

// ======================================================================================
// Workspace Module Error

// WorkspaceManagerError encountered error operating the workspace manager
type WorkspaceManagerError struct{ goutils.BaseError }

var _ error = *new(WorkspaceManagerError)

// NewWorkspaceManagerError build a WorkspaceManagerError, optionally capturing the call stack.
func NewWorkspaceManagerError(message string, core error, getCallStack bool) WorkspaceManagerError {
	base := goutils.BaseError{Name: "WorkspaceManagerError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkspaceManagerError{BaseError: base}
}

// ======================================================================================
// Artifact Module Error

// ArtifactManagerError encountered error operating the artifact manager
type ArtifactManagerError struct{ goutils.BaseError }

var _ error = *new(ArtifactManagerError)

// NewArtifactManagerError build an ArtifactManagerError, optionally capturing the call stack.
func NewArtifactManagerError(message string, core error, getCallStack bool) ArtifactManagerError {
	base := goutils.BaseError{Name: "ArtifactManagerError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return ArtifactManagerError{BaseError: base}
}

// ArtifactRevisionConflictError a guarded artifact content update found the artifact no
// longer at the revision it expected.
//
// Raised when a content update carries an expected revision and the row has moved past it,
// so the update was refused rather than written over a change it never saw (see DESIGN
// §7.5.2). Its core is a `goutils.ConsistencyError`, so `errors.As` against either type finds
// it: a caller that retries on a conflict looks for this type, while generic handling treats it
// like any other precondition the caller can act on.
type ArtifactRevisionConflictError struct{ goutils.BaseError }

var _ error = *new(ArtifactRevisionConflictError)

// NewArtifactRevisionConflictError build a ArtifactRevisionConflictError, optionally capturing
// the call stack.
func NewArtifactRevisionConflictError(
	message string, core error, getCallStack bool,
) ArtifactRevisionConflictError {
	base := goutils.BaseError{Name: "ArtifactRevisionConflictError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return ArtifactRevisionConflictError{BaseError: base}
}

// ======================================================================================
// Storage Object Error

// StorageObjectExistsError a new storage object entry was refused because an entry with the
// same checksum already exists.
//
// The checksum is the de-dup key, so this is not a failure the caller should give up on: the
// content is already stored, and the caller can look up the existing entry by checksum and use
// it instead. The refused insert leaves the transaction usable, so that lookup can run in the
// same transaction. Its core is a `goutils.ConsistencyError`, so `errors.As` against either
// type finds it.
type StorageObjectExistsError struct{ goutils.BaseError }

var _ error = *new(StorageObjectExistsError)

// NewStorageObjectExistsError build a StorageObjectExistsError, optionally capturing the call
// stack.
func NewStorageObjectExistsError(
	message string, core error, getCallStack bool,
) StorageObjectExistsError {
	base := goutils.BaseError{Name: "StorageObjectExistsError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return StorageObjectExistsError{BaseError: base}
}

// StorageObjectInUseError a storage object entry was not deleted because an artifact version
// still points at it.
//
// Raised by the routine delete the object reaper uses. Deleting the entry anyway would set the
// version's object to NULL and so empty it, which is only right when the bytes are really gone.
// Its core is a `goutils.ConsistencyError`, so `errors.As` against either type finds it.
type StorageObjectInUseError struct{ goutils.BaseError }

var _ error = *new(StorageObjectInUseError)

// NewStorageObjectInUseError build a StorageObjectInUseError, optionally capturing the call
// stack.
func NewStorageObjectInUseError(
	message string, core error, getCallStack bool,
) StorageObjectInUseError {
	base := goutils.BaseError{Name: "StorageObjectInUseError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return StorageObjectInUseError{BaseError: base}
}

// ======================================================================================
// Artifact Operator Error

// ArtifactOperatorError encountered error operating the artifact operator.
//
// Distinct from ArtifactManagerError so a caller can tell an orchestration failure - a sidecar
// that would not start, a source path outside the workspace volume - from the artifact
// manager rejecting the work itself. A manager error raised mid-operation still surfaces
// nested inside this one, so `errors.As` against either finds what it is looking for.
type ArtifactOperatorError struct{ goutils.BaseError }

var _ error = *new(ArtifactOperatorError)

// NewArtifactOperatorError build a ArtifactOperatorError, optionally capturing the call stack.
func NewArtifactOperatorError(
	message string, core error, getCallStack bool,
) ArtifactOperatorError {
	base := goutils.BaseError{Name: "ArtifactOperatorError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return ArtifactOperatorError{BaseError: base}
}

// ======================================================================================
// Maintenance Module Error

// MaintenanceError encountered error operating the system maintenance manager.
//
// Reconciliation reports what it could not settle through this, with the failure that caused
// it nested inside - a `goutils.SQLError` from cairn's own DB, a `goutils.DockerError` from an
// unreachable daemon. The nesting is what the maintenance loop's failure policy relies on: it
// halts on a DB error but rides out a transient external one, and `errors.As` is how it tells
// them apart (see DESIGN §8.3.2).
type MaintenanceError struct{ goutils.BaseError }

var _ error = *new(MaintenanceError)

// NewMaintenanceError build a MaintenanceError, optionally capturing the call stack.
func NewMaintenanceError(message string, core error, getCallStack bool) MaintenanceError {
	base := goutils.BaseError{Name: "MaintenanceError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return MaintenanceError{BaseError: base}
}

// ======================================================================================
// Work Errors

// WorkSchedulerError a failure in the Work Scheduler: building its `tasking` engine schedulers.
type WorkSchedulerError struct{ goutils.BaseError }

var _ error = *new(WorkSchedulerError)

// NewWorkSchedulerError build a WorkSchedulerError, optionally capturing the call stack.
func NewWorkSchedulerError(message string, core error, getCallStack bool) WorkSchedulerError {
	base := goutils.BaseError{Name: "WorkSchedulerError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkSchedulerError{BaseError: base}
}

// WorkRunnerError a failure in the Work Runner: building its `tasking` receiver.
type WorkRunnerError struct{ goutils.BaseError }

var _ error = *new(WorkRunnerError)

// NewWorkRunnerError build a WorkRunnerError, optionally capturing the call stack.
func NewWorkRunnerError(message string, core error, getCallStack bool) WorkRunnerError {
	base := goutils.BaseError{Name: "WorkRunnerError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkRunnerError{BaseError: base}
}

// WorkClientError a failure in the Work Client: building its `tasking` client, or submitting or
// deleting tasks.
type WorkClientError struct{ goutils.BaseError }

var _ error = *new(WorkClientError)

// NewWorkClientError build a WorkClientError, optionally capturing the call stack.
func NewWorkClientError(message string, core error, getCallStack bool) WorkClientError {
	base := goutils.BaseError{Name: "WorkClientError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkClientError{BaseError: base}
}

// WorkTriggerError a failure in the Periodic Trigger: building, starting or stopping its timers.
type WorkTriggerError struct{ goutils.BaseError }

var _ error = *new(WorkTriggerError)

// NewWorkTriggerError build a WorkTriggerError, optionally capturing the call stack.
func NewWorkTriggerError(message string, core error, getCallStack bool) WorkTriggerError {
	base := goutils.BaseError{Name: "WorkTriggerError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkTriggerError{BaseError: base}
}

// WorkOperatorError a failure in the Work Operator: building, starting or stopping a worker's
// parts.
type WorkOperatorError struct{ goutils.BaseError }

var _ error = *new(WorkOperatorError)

// NewWorkOperatorError build a WorkOperatorError, optionally capturing the call stack.
func NewWorkOperatorError(message string, core error, getCallStack bool) WorkOperatorError {
	base := goutils.BaseError{Name: "WorkOperatorError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkOperatorError{BaseError: base}
}

// WorkSetupError a failure building the parts a worker runs on, such as a database client or a
// task type's processor.
type WorkSetupError struct{ goutils.BaseError }

var _ error = *new(WorkSetupError)

// NewWorkSetupError build a WorkSetupError, optionally capturing the call stack.
func NewWorkSetupError(message string, core error, getCallStack bool) WorkSetupError {
	base := goutils.BaseError{Name: "WorkSetupError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkSetupError{BaseError: base}
}

// WorkCleanupError a failure releasing a part a worker ran on, such as a task type's processor.
type WorkCleanupError struct{ goutils.BaseError }

var _ error = *new(WorkCleanupError)

// NewWorkCleanupError build a WorkCleanupError, optionally capturing the call stack.
func NewWorkCleanupError(message string, core error, getCallStack bool) WorkCleanupError {
	base := goutils.BaseError{Name: "WorkCleanupError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return WorkCleanupError{BaseError: base}
}

// ======================================================================================
// Application Lifecycle Errors

// BootStrapError application boot strap error
type BootStrapError struct{ goutils.BaseError }

var _ error = *new(BootStrapError)

// NewBootStrapError builds a BootStrapError, optionally capturing the call stack.
func NewBootStrapError(message string, core error, getCallStack bool) BootStrapError {
	base := goutils.BaseError{Name: "BootStrapError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return BootStrapError{BaseError: base}
}

// ShutdownError application shutdown error
type ShutdownError struct{ goutils.BaseError }

var _ error = *new(ShutdownError)

// NewShutdownError builds a ShutdownError, optionally capturing the call stack.
func NewShutdownError(message string, core error, getCallStack bool) ShutdownError {
	base := goutils.BaseError{Name: "ShutdownError", Message: message, Core: core}
	if getCallStack {
		base.Stack = goutils.GetCallStack(1)
	}
	return ShutdownError{BaseError: base}
}

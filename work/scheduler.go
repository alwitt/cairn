// Package work - cairn's background work, run on the tasking engines
package work

import (
	"context"
	"fmt"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	goutilsRedis "github.com/alwitt/goutils/redis"
	"github.com/alwitt/tasking"
	taskingDB "github.com/alwitt/tasking/db"
	taskingModel "github.com/alwitt/tasking/models"
	taskEngine "github.com/alwitt/tasking/task"
	"github.com/apex/log"
	"github.com/go-playground/validator/v10"
)

/*
TaskSchedulerFactory defines the Task Engine scheduler group for one scheduler instance.

It is injected so a unit test can build a Scheduler without a live Redis or Postgres. It has the
same signature as `tasking.NewTaskScheduler`, which is the default when it is nil.

	@param parentCtx context.Context - the parent execution context of the scheduler
	@param schedulerConfig taskingModel.TaskSchedulerConfig - task scheduler config
	@param instanceIndex int - this scheduler instance's index, in [0, TotalInstances)
	@param dbClient taskingDB.Client - Task Engine persistence client
	@param redisClient goutilsRedis.Client - REDIS client
	@param onFatalCB taskingModel.OnFatalCB - called when a partition goroutine hits a fault it
	    can't recover from; nil keeps the library's default, which logs and ends the process
	@returns the new task scheduler
*/
type TaskSchedulerFactory func(
	parentCtx context.Context,
	schedulerConfig taskingModel.TaskSchedulerConfig,
	instanceIndex int,
	dbClient taskingDB.Client,
	redisClient goutilsRedis.Client,
	onFatalCB taskingModel.OnFatalCB,
) (taskEngine.Scheduler, error)

// Compile time proof that the seam still matches its default. A signature change in `tasking`
// fails here, next to the type to update.
var _ TaskSchedulerFactory = tasking.NewTaskScheduler

/*
Scheduler the `tasking` engine schedulers this worker runs.

Today that is the Task Engine scheduler group: the partitions this scheduler instance owns. The
periodic timers are not part of it; they are the PeriodicTrigger.
*/
type Scheduler interface {
	/*
		Start the engine schedulers

			@param ctx context.Context - execution context
	*/
	Start(ctx context.Context) error

	/*
		Stop the engine schedulers

			@param ctx context.Context - execution context
	*/
	Stop(ctx context.Context) error
}

// schedulerImpl implements Scheduler
type schedulerImpl struct {
	goutils.Component

	// taskScheduler the Task Engine scheduler group
	taskScheduler taskEngine.Scheduler
}

// NewSchedulerParams the parameters a Scheduler is built from.
type NewSchedulerParams struct {
	// ParentCtx the parent execution context the engine schedulers run under
	ParentCtx context.Context

	// Queues the scheduler queue of each engine, from the common config's
	// `tasking.queues.scheduler`
	Queues models.SchedulerQueuesConfig

	// Config the work config's `schedulers` block. Enable is not read: whether to build a
	// Scheduler at all is the caller's decision.
	Config models.WorkSchedulerConfig

	// TaskQueues the Task Engine work queues, and the tasks each one runs.
	//
	// It must list every task type, whatever this worker's runner supports. The scheduler sends
	// a task to the queue configured for its name, so a task left out is never dispatched.
	// Build it from the common config with DefineSchedulerTaskQueues.
	TaskQueues []taskingModel.TaskQueueConfig

	// InstanceIndex i, this scheduler instance's index, in [0, TotalInstances)
	InstanceIndex int

	// TotalInstances M, how many scheduler instances share the partitions. Every engine
	// scheduler uses the same M. It must not be more than any engine's N.
	TotalInstances int

	// TaskingPersistence the Task Engine's persistence client
	TaskingPersistence taskingDB.Client

	// Redis the REDIS client behind the Task Engine's IPC queues
	Redis goutilsRedis.Client

	// OnFatal called when an engine goroutine hits a fault it can't recover from. Optional:
	// nil keeps `tasking`'s default, which logs the fault and ends the process.
	OnFatal taskingModel.OnFatalCB

	// TaskSchedulerFactory optional; nil uses `tasking.NewTaskScheduler`
	TaskSchedulerFactory TaskSchedulerFactory
}

/*
NewScheduler define the engine schedulers for one scheduler instance.

It builds them, but starts nothing - see Start.

It checks the instance settings first. `0 <= i < M`, which `tasking` also checks. And `M <= N`,
which is cairn's own rule: `tasking` allows an instance past N, which owns no partition and does
nothing, and in cairn that is a deployment mistake.

	@param params NewSchedulerParams - the scheduler parameters
	@returns the new engine schedulers
*/
func NewScheduler(params NewSchedulerParams) (Scheduler, error) {
	logTags := log.Fields{
		"package":   "cairn",
		"module":    "work",
		"component": "scheduler",
		"instance":  params.InstanceIndex,
	}

	validate := validator.New()
	if err := models.RegisterWithValidator(validate); err != nil {
		return nil, goutils.NewRuntimeError(
			"failed to install custom validation macros", err, true,
		)
	}

	if params.ParentCtx == nil {
		return nil, goutils.NewValidationError("parent execution context is required", nil, true)
	}

	if params.TaskingPersistence == nil {
		return nil, goutils.NewValidationError(
			"Task Engine persistence client is required", nil, true,
		)
	}

	if params.Redis == nil {
		return nil, goutils.NewValidationError("REDIS client is required", nil, true)
	}

	// Only the count is checked here. `tasking` checks each queue when the scheduler is built.
	if len(params.TaskQueues) == 0 {
		return nil, goutils.NewValidationError(
			"at least one Task Engine work queue is required", nil, true,
		)
	}

	if err := validate.Struct(&params.Queues); err != nil {
		return nil, goutils.NewValidationError("scheduler queue config is not valid", err, true)
	}

	if err := validate.Struct(&params.Config); err != nil {
		return nil, goutils.NewValidationError("scheduler config is not valid", err, true)
	}

	if params.TotalInstances < 1 {
		return nil, goutils.NewValidationError(
			fmt.Sprintf("scheduler instance count %d is less than 1", params.TotalInstances),
			nil, true,
		)
	}

	if params.InstanceIndex < 0 || params.InstanceIndex >= params.TotalInstances {
		return nil, goutils.NewValidationError(
			fmt.Sprintf(
				"scheduler instance index %d is not in [0, %d)",
				params.InstanceIndex, params.TotalInstances,
			), nil, true,
		)
	}

	taskPartitions := params.Queues.Task.TotalPartitions
	if params.TotalInstances > taskPartitions {
		return nil, goutils.NewValidationError(
			fmt.Sprintf(
				"scheduler instance count %d is more than the Task Engine's %d partitions",
				params.TotalInstances, taskPartitions,
			), nil, true,
		)
	}

	schedulerFactory := params.TaskSchedulerFactory
	if schedulerFactory == nil {
		schedulerFactory = tasking.NewTaskScheduler
	}

	taskScheduler, err := schedulerFactory(
		params.ParentCtx,
		taskingModel.TaskSchedulerConfig{
			MaintenanceTimerIntSecs:  params.Config.MaintenanceIntSec,
			CancellationGraceIntSecs: params.Config.CancellationGraceIntSec,
			SchedulerQueue:           params.Queues.Task.Name,
			TaskQueues:               params.TaskQueues,
			TotalPartitions:          taskPartitions,
			TotalInstances:           params.TotalInstances,
		},
		params.InstanceIndex,
		params.TaskingPersistence,
		params.Redis,
		params.OnFatal,
	)
	if err != nil {
		return nil, models.NewWorkSchedulerError(
			"failed to define Task Engine scheduler", err, true,
		)
	}

	instance := &schedulerImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		taskScheduler: taskScheduler,
	}

	return instance, nil
}

/*
Start the engine schedulers

	@param ctx context.Context - execution context
*/
func (s *schedulerImpl) Start(ctx context.Context) error {
	if err := s.taskScheduler.Start(ctx); err != nil {
		return models.NewBootStrapError("failed to start Task Engine scheduler", err, true)
	}
	return nil
}

/*
Stop the engine schedulers

	@param ctx context.Context - execution context
*/
func (s *schedulerImpl) Stop(ctx context.Context) error {
	if err := s.taskScheduler.Stop(ctx); err != nil {
		return models.NewShutdownError("failed to stop Task Engine scheduler", err, true)
	}
	return nil
}

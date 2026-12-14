package work

import (
	"context"
	"errors"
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
TaskReceiverFactory defines the Task Engine receiver for one worker.

It is injected so a unit test can build a Runner without a live Redis or Postgres. It has the
same signature as `tasking.NewTaskWorkerReceiver`, which is the default when it is nil.

	@param parentCtx context.Context - the parent execution context of the receiver
	@param receiverConfig taskingModel.TaskReceiverConfig - task receiver config
	@param dbClient taskingDB.Client - Task Engine persistence client
	@param redisClient goutilsRedis.Client - REDIS client
	@param onFatalCB taskingModel.OnFatalCB - called when a queue goroutine hits a fault it can't
	    recover from; nil keeps the library's default, which logs and ends the process
	@returns the new task receiver
*/
type TaskReceiverFactory func(
	parentCtx context.Context,
	receiverConfig taskingModel.TaskReceiverConfig,
	dbClient taskingDB.Client,
	redisClient goutilsRedis.Client,
	onFatalCB taskingModel.OnFatalCB,
) (taskEngine.Receiver, error)

// Compile time proof that the seam still matches its default. A signature change in `tasking`
// fails here, next to the type to update.
var _ TaskReceiverFactory = tasking.NewTaskWorkerReceiver

/*
Runner the `tasking` Task Engine receiver this worker runs.

The receiver reads the work queues of the task types this worker supports, and runs each task on
that type's processor.
*/
type Runner interface {
	/*
		Start the receiver

			@param ctx context.Context - execution context
	*/
	Start(ctx context.Context) error

	/*
		Stop the receiver

			@param ctx context.Context - execution context
	*/
	Stop(ctx context.Context) error
}

// runnerImpl implements Runner
type runnerImpl struct {
	goutils.Component

	// taskReceiver the Task Engine receiver
	taskReceiver taskEngine.Receiver
}

// NewRunnerParams the parameters a Runner is built from.
type NewRunnerParams struct {
	// ParentCtx the parent execution context the receiver runs under
	ParentCtx context.Context

	// WorkerName the receiver's name, from `--worker-name`.
	//
	// It must be unique per worker, and stable across that worker's restarts. On start, the
	// receiver reclaims the executions its name held before a restart.
	WorkerName string

	// Queues the scheduler queue of each engine, from the common config's
	// `tasking.queues.scheduler`. The receiver sends its reports to the Task Engine scheduler's
	// partition queues, so it needs that queue's name and N.
	Queues models.SchedulerQueuesConfig

	// TaskQueues the Task Engine work queues this worker serves, and the tasks each one runs.
	//
	// It lists only the task types this worker's runner supports, each with its real processor.
	// DefineRunnerTaskQueues will build it from the common config and the work config. The
	// scheduler's list, from DefineSchedulerTaskQueues, is refused.
	TaskQueues []taskingModel.TaskQueueConfig

	// TaskingPersistence the Task Engine's persistence client
	TaskingPersistence taskingDB.Client

	// Redis the REDIS client behind the Task Engine's IPC queues
	Redis goutilsRedis.Client

	// OnFatal called when a receiver goroutine hits a fault it can't recover from. Optional:
	// nil keeps `tasking`'s default, which logs the fault and ends the process.
	OnFatal taskingModel.OnFatalCB

	// TaskReceiverFactory optional; nil uses `tasking.NewTaskWorkerReceiver`
	TaskReceiverFactory TaskReceiverFactory
}

/*
NewRunner define the Task Engine receiver for one worker.

It builds the receiver, but doesn't start it - see Start. The receiver's executors do start
their worker goroutines here, so once this returns a Runner, the caller must Stop it.

It refuses a work queue list holding a route-only processor. That list is the scheduler's, and
every task the receiver took from it would fail.

	@param params NewRunnerParams - the runner parameters
	@returns the new runner
*/
func NewRunner(params NewRunnerParams) (Runner, error) {
	logTags := log.Fields{
		"package":   "cairn",
		"module":    "work",
		"component": "runner",
		"instance":  params.WorkerName,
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

	if err := validate.Var(params.WorkerName, "required,valid_name"); err != nil {
		return nil, goutils.NewValidationError(
			fmt.Sprintf("worker name '%s' is not valid", params.WorkerName), err, true,
		)
	}

	// Only the count and the processors are checked here. `tasking` checks each queue when the
	// receiver is built.
	if len(params.TaskQueues) == 0 {
		return nil, goutils.NewValidationError(
			"at least one Task Engine work queue is required", nil, true,
		)
	}

	for _, queue := range params.TaskQueues {
		for _, task := range queue.SupportedTasks {
			if _, routeOnly := task.Processor.(routeOnlyProcessor); routeOnly {
				return nil, goutils.NewValidationError(
					fmt.Sprintf(
						"task '%s' on work queue '%s' has a route-only processor: "+
							"the list is the scheduler's, not the runner's",
						task.TaskName, queue.Name,
					), nil, true,
				)
			}
		}
	}

	if err := validate.Struct(&params.Queues); err != nil {
		return nil, goutils.NewValidationError("scheduler queue config is not valid", err, true)
	}

	receiverFactory := params.TaskReceiverFactory
	if receiverFactory == nil {
		receiverFactory = tasking.NewTaskWorkerReceiver
	}

	taskReceiver, err := receiverFactory(
		params.ParentCtx,
		taskingModel.TaskReceiverConfig{
			Name:            params.WorkerName,
			TaskQueues:      params.TaskQueues,
			SchedulerQueue:  params.Queues.Task.Name,
			TotalPartitions: params.Queues.Task.TotalPartitions,
		},
		params.TaskingPersistence,
		params.Redis,
		params.OnFatal,
	)
	if err != nil {
		return nil, models.NewWorkRunnerError(
			"failed to define Task Engine receiver", err, true,
		)
	}

	instance := &runnerImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		taskReceiver: taskReceiver,
	}

	return instance, nil
}

/*
Start the receiver

It runs the receiver's Initialize, then its Start. Initialize reclaims the executions this
worker name held before a restart, so it finishes before the receiver reads its queues.

If either step fails, Start stops the receiver before it returns. The executors' goroutines
started when the receiver was built, and the receiver's Start launches its queue goroutines
before the step that can fail. The caller doesn't call Stop after a failed Start.

	@param ctx context.Context - execution context
*/
func (r *runnerImpl) Start(ctx context.Context) error {
	if err := r.taskReceiver.Initialize(ctx, nil); err != nil {
		return r.stopAfterFailedStart(ctx, "failed to initialize Task Engine receiver", err)
	}

	if err := r.taskReceiver.Start(ctx); err != nil {
		return r.stopAfterFailedStart(ctx, "failed to start Task Engine receiver", err)
	}

	return nil
}

/*
stopAfterFailedStart stop the receiver after a failed Start, and build the error Start returns.

A failed stop is joined to the cause, which stays first because it explains why Start failed.

	@param ctx context.Context - execution context
	@param message string - what failed
	@param cause error - the failure
	@returns the error for Start to return
*/
func (r *runnerImpl) stopAfterFailedStart(
	ctx context.Context, message string, cause error,
) error {
	if stopErr := r.taskReceiver.Stop(ctx); stopErr != nil {
		cause = errors.Join(cause, stopErr)
	}
	return models.NewBootStrapError(message, cause, true)
}

/*
Stop the receiver

	@param ctx context.Context - execution context
*/
func (r *runnerImpl) Stop(ctx context.Context) error {
	if err := r.taskReceiver.Stop(ctx); err != nil {
		return models.NewShutdownError("failed to stop Task Engine receiver", err, true)
	}
	return nil
}

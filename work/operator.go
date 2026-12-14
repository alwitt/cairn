package work

import (
	"context"
	"errors"
	"fmt"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	goutilsRedis "github.com/alwitt/goutils/redis"
	taskingDB "github.com/alwitt/tasking/db"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/apex/log"
	"github.com/go-playground/validator/v10"
)

// ======================================================================================
// Factory seams

/*
TaskingPersistenceFactory defines the Task Engine's persistence client. It has the same signature
as NewTaskEnginePersistence, which is the default.

	@param config models.PostgresConfig - the Task Engine's SQL persistence config
	@returns the new Task Engine persistence client
*/
type TaskingPersistenceFactory func(config models.PostgresConfig) (taskingDB.Client, error)

/*
RedisClientFactory defines the REDIS client behind the Task Engine's IPC queues. It has the same
signature as `goutilsRedis.NewClient`, which is the default.

	@param ctx context.Context - execution context
	@param config goutilsRedis.ConnectionConfig - the REDIS connection config
	@returns the new REDIS client
*/
type RedisClientFactory func(
	ctx context.Context, config goutilsRedis.ConnectionConfig,
) (goutilsRedis.Client, error)

// SchedulerFactory defines the Work Scheduler. NewScheduler is the default.
type SchedulerFactory func(params NewSchedulerParams) (Scheduler, error)

// RunnerFactory defines the Work Runner. NewRunner is the default.
type RunnerFactory func(params NewRunnerParams) (Runner, error)

// PeriodicTriggerFactory defines the Periodic Trigger. NewPeriodicTrigger is the default.
type PeriodicTriggerFactory func(params NewPeriodicTriggerParams) (PeriodicTrigger, error)

// ClientFactory defines the Work Client. NewClient is the default.
type ClientFactory func(params NewClientParams) (Client, error)

// Compile time proof that each seam still matches its default. A signature change fails here,
// next to the type to update.
var (
	_ TaskingPersistenceFactory = NewTaskEnginePersistence
	_ RedisClientFactory        = goutilsRedis.NewClient
	_ SchedulerFactory          = NewScheduler
	_ RunnerFactory             = NewRunner
	_ PeriodicTriggerFactory    = NewPeriodicTrigger
	_ ClientFactory             = NewClient
)

/*
OperatorFactories what the Operator builds a worker's parts with.

They are injected so a unit test can build an Operator without Postgres, Redis or Docker. Each
nil field uses its default.
*/
type OperatorFactories struct {
	// TaskingPersistence optional; nil uses NewTaskEnginePersistence
	TaskingPersistence TaskingPersistenceFactory

	// Redis optional; nil uses `goutilsRedis.NewClient`
	Redis RedisClientFactory

	// Scheduler optional; nil uses NewScheduler
	Scheduler SchedulerFactory

	// Runner optional; nil uses NewRunner
	Runner RunnerFactory

	// Trigger optional; nil uses NewPeriodicTrigger
	Trigger PeriodicTriggerFactory

	// Client optional; nil uses NewClient
	Client ClientFactory

	// Processors the processor builder of each task type. Optional; nil uses each type's own
	// builder from its code definition.
	Processors map[models.TaskTypeENUM]ProcessorBuilder
}

// withDefaults a copy of the factories, with each nil field set to its default.
func (f OperatorFactories) withDefaults() OperatorFactories {
	if f.TaskingPersistence == nil {
		f.TaskingPersistence = NewTaskEnginePersistence
	}
	if f.Redis == nil {
		f.Redis = goutilsRedis.NewClient
	}
	if f.Scheduler == nil {
		f.Scheduler = NewScheduler
	}
	if f.Runner == nil {
		f.Runner = NewRunner
	}
	if f.Trigger == nil {
		f.Trigger = NewPeriodicTrigger
	}
	if f.Client == nil {
		f.Client = NewClient
	}
	if f.Processors == nil {
		f.Processors = map[models.TaskTypeENUM]ProcessorBuilder{}
		for taskType, definition := range taskTypes {
			if definition.buildProcessor != nil {
				f.Processors[taskType] = definition.buildProcessor
			}
		}
	}
	return f
}

// ======================================================================================
// Operator

/*
Operator runs one worker instance: the Work Scheduler, the Work Runner and the Periodic Trigger,
as the work config turns them on.

NewOperator builds the parts. Start and Stop run them for the life of the worker.
*/
type Operator interface {
	/*
		Start the worker's parts

			@param ctx context.Context - execution context
	*/
	Start(ctx context.Context) error

	/*
		Stop the worker's parts, and release the processors' parts

			@param ctx context.Context - execution context
	*/
	Stop(ctx context.Context) error
}

// operatorPart one part the Operator starts and stops.
type operatorPart struct {
	// name what the part is called in errors
	name string

	start func(ctx context.Context) error
	stop  func(ctx context.Context) error
}

// processorCleanup the cleanup of one task type's processor.
type processorCleanup struct {
	taskType models.TaskTypeENUM
	cleanup  func(ctx context.Context) error
}

// operatorImpl implements Operator
type operatorImpl struct {
	goutils.Component

	// parts the parts that are on, in start order: the Work Runner, the Work Scheduler, then the
	// Periodic Trigger
	parts []operatorPart

	// cleanups the cleanups of the processors the Operator built, in build order
	cleanups []processorCleanup
}

// NewOperatorParams the parameters an Operator is built from.
type NewOperatorParams struct {
	// ParentCtx the parent execution context every part runs under
	ParentCtx context.Context

	// Configs the common cairn config
	Configs models.ApplicationConfig

	// Work the work config: which parts this worker runs, and how
	Work models.WorkConfig

	// WorkerName the receiver's name, from `--worker-name`. Needed when the runner is on.
	WorkerName string

	// InstanceIndex i, this scheduler instance's index, from `--scheduler-instance`. Needed when
	// the scheduler is on.
	InstanceIndex int

	// TotalInstances M, how many scheduler instances share the partitions, from
	// `--scheduler-instances`. Needed when the scheduler is on.
	TotalInstances int

	// OnFatal called when an engine goroutine in the scheduler or the runner hits a fault it
	// can't recover from. Optional: nil keeps `tasking`'s default, which logs the fault and ends
	// the process.
	OnFatal taskingModel.OnFatalCB

	// Factories optional; see OperatorFactories
	Factories OperatorFactories
}

/*
NewOperator define the parts of one worker instance.

It checks the work config first, against the common config's queues. Then it builds the Task
Engine's DB client and the REDIS client, and the parts the work config turns on, in this order:

 1. Timers on: the Client, then the Periodic Trigger over it.
 2. Scheduler on: the Work Scheduler, with the scheduler's work queue list.
 3. Runner on: the task processors, then the Work Runner.

The runner comes last. Building it builds the processors, which connect to cairn's DB and
Docker, and its receiver starts goroutines. So a failed build has only the processors to clean
up, and it does. Nothing is started - see Start.

	@param params NewOperatorParams - the operator parameters
	@returns the new operator
*/
func NewOperator(params NewOperatorParams) (Operator, error) {
	logTags := log.Fields{
		"package":   "cairn",
		"module":    "work",
		"component": "operator",
		"instance":  params.Configs.AppName,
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

	queues := params.Configs.TaskEngine.Queues

	if err := params.Work.Validate(validate, queues); err != nil {
		return nil, err
	}

	// NewRunner checks the worker name too, but only after the processors are built. Checked
	// here, a bad name fails before anything connects to Postgres or Docker.
	if params.Work.Tasks.Enable {
		if err := validate.Var(params.WorkerName, "required,valid_name"); err != nil {
			return nil, goutils.NewValidationError(
				fmt.Sprintf("worker name '%s' is not valid", params.WorkerName), err, true,
			)
		}
	}

	factories := params.Factories.withDefaults()

	taskingPersistence, err := factories.TaskingPersistence(params.Configs.Persistence.SQL.TaskEngine)
	if err != nil {
		return nil, models.NewWorkOperatorError("failed to define Task Engine DB client", err, true)
	}

	redisClient, err := factories.Redis(
		params.ParentCtx, params.Configs.Persistence.Redis.ToStandard(),
	)
	if err != nil {
		return nil, models.NewWorkOperatorError("failed to define REDIS client", err, true)
	}

	instance := &operatorImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
	}

	var trigger PeriodicTrigger
	if params.Work.Timers.Enable {
		client, err := factories.Client(NewClientParams{
			ParentCtx:          params.ParentCtx,
			Name:               fmt.Sprintf("%s-periodic-trigger", params.Configs.AppName),
			Creator:            params.Configs.AppName,
			Queues:             queues,
			TaskingPersistence: taskingPersistence,
			Redis:              redisClient,
		})
		if err != nil {
			return nil, models.NewWorkOperatorError("failed to define work client", err, true)
		}

		trigger, err = factories.Trigger(NewPeriodicTriggerParams{
			ParentCtx: params.ParentCtx,
			Config:    params.Work.Timers,
			Client:    client,
		})
		if err != nil {
			return nil, models.NewWorkOperatorError("failed to define periodic trigger", err, true)
		}
	}

	var scheduler Scheduler
	if params.Work.Schedulers.Enable {
		taskQueues, err := DefineSchedulerTaskQueues(queues)
		if err != nil {
			return nil, models.NewWorkOperatorError(
				"failed to define the scheduler's work queues", err, true,
			)
		}

		scheduler, err = factories.Scheduler(NewSchedulerParams{
			ParentCtx:          params.ParentCtx,
			Queues:             queues.Scheduler,
			Config:             params.Work.Schedulers,
			TaskQueues:         taskQueues,
			InstanceIndex:      params.InstanceIndex,
			TotalInstances:     params.TotalInstances,
			TaskingPersistence: taskingPersistence,
			Redis:              redisClient,
			OnFatal:            params.OnFatal,
		})
		if err != nil {
			return nil, models.NewWorkOperatorError("failed to define work scheduler", err, true)
		}
	}

	var runner Runner
	if params.Work.Tasks.Enable {
		// Each builder is wrapped so the Operator keeps the cleanup of what it built.
		processors := map[models.TaskTypeENUM]TaskProcessorFactory{}
		for taskType, build := range factories.Processors {
			processors[taskType] = func() (taskingModel.TaskExecutionProcessor, error) {
				processor, cleanup, err := build(params.ParentCtx, params.Configs)
				if err != nil {
					return nil, err
				}
				if cleanup != nil {
					instance.cleanups = append(
						instance.cleanups, processorCleanup{taskType: taskType, cleanup: cleanup},
					)
				}
				return processor, nil
			}
		}

		taskQueues, err := DefineRunnerTaskQueues(queues, params.Work.Tasks, processors)
		if err != nil {
			return nil, instance.failedBuild(params.ParentCtx, models.NewWorkOperatorError(
				"failed to define the runner's work queues", err, true,
			))
		}

		runner, err = factories.Runner(NewRunnerParams{
			ParentCtx:          params.ParentCtx,
			WorkerName:         params.WorkerName,
			Queues:             queues.Scheduler,
			TaskQueues:         taskQueues,
			TaskingPersistence: taskingPersistence,
			Redis:              redisClient,
			OnFatal:            params.OnFatal,
		})
		if err != nil {
			return nil, instance.failedBuild(params.ParentCtx, models.NewWorkOperatorError(
				"failed to define work runner", err, true,
			))
		}
	}

	// The start order: the runner first, so crash recovery finishes before new work arrives.
	// The timers last, so the first submission has a scheduler to reach, when this worker runs
	// one.
	if runner != nil {
		instance.parts = append(instance.parts, operatorPart{
			name: "work runner", start: runner.Start, stop: runner.Stop,
		})
	}
	if scheduler != nil {
		instance.parts = append(instance.parts, operatorPart{
			name: "work scheduler", start: scheduler.Start, stop: scheduler.Stop,
		})
	}
	if trigger != nil {
		instance.parts = append(instance.parts, operatorPart{
			name: "periodic trigger", start: trigger.Start, stop: trigger.Stop,
		})
	}

	return instance, nil
}

/*
failedBuild run the processors' cleanups after a failed build, and build the error NewOperator
returns. Failed cleanups are joined to the cause, which stays first.

	@param ctx context.Context - execution context
	@param cause error - why the build failed
	@returns the error for NewOperator to return
*/
func (o *operatorImpl) failedBuild(ctx context.Context, cause error) error {
	return errors.Join(append([]error{cause}, o.runCleanups(ctx)...)...)
}

/*
runCleanups run every processor cleanup, in reverse build order, whatever the others report.

	@param ctx context.Context - execution context
	@returns the failures
*/
func (o *operatorImpl) runCleanups(ctx context.Context) []error {
	allErrors := []error{}
	for idx := len(o.cleanups) - 1; idx >= 0; idx-- {
		oneCleanup := o.cleanups[idx]
		if err := oneCleanup.cleanup(ctx); err != nil {
			allErrors = append(allErrors, models.NewWorkOperatorError(
				fmt.Sprintf("failed to clean up the processor of task type '%s'", oneCleanup.taskType),
				err, true,
			))
		}
	}
	return allErrors
}

/*
stopParts stop the given parts in reverse order, whatever the others report.

	@param ctx context.Context - execution context
	@param parts []operatorPart - the parts to stop, in start order
	@returns the failures
*/
func stopParts(ctx context.Context, parts []operatorPart) []error {
	allErrors := []error{}
	for idx := len(parts) - 1; idx >= 0; idx-- {
		part := parts[idx]
		if err := part.stop(ctx); err != nil {
			allErrors = append(allErrors, models.NewWorkOperatorError(
				fmt.Sprintf("failed to stop %s", part.name), err, true,
			))
		}
	}
	return allErrors
}

/*
Start the worker's parts: the Work Runner, then the Work Scheduler, then the Periodic Trigger.
Parts that are off are skipped.

If a part won't start, Start stops the parts that already started, in reverse, and runs the
processors' cleanups. The part that failed cleans up after itself. Every failure is returned. The
caller doesn't call Stop after a failed Start.

	@param ctx context.Context - execution context
*/
func (o *operatorImpl) Start(ctx context.Context) error {
	logTags := o.GetLogTagsForContext(ctx)

	for idx, part := range o.parts {
		err := part.start(ctx)
		if err == nil {
			continue
		}

		allErrors := []error{
			models.NewWorkOperatorError(fmt.Sprintf("failed to start %s", part.name), err, true),
		}
		allErrors = append(allErrors, stopParts(ctx, o.parts[:idx])...)
		allErrors = append(allErrors, o.runCleanups(ctx)...)
		return errors.Join(allErrors...)
	}

	started := make([]string, 0, len(o.parts))
	for _, part := range o.parts {
		started = append(started, part.name)
	}
	log.WithFields(logTags).WithField("parts", started).Info("Started worker")

	return nil
}

/*
Stop the worker's parts: the Periodic Trigger, then the Work Scheduler, then the Work Runner.
Then run the processors' cleanups.

Every step runs, whatever the others report. Every failure is returned.

	@param ctx context.Context - execution context
*/
func (o *operatorImpl) Stop(ctx context.Context) error {
	allErrors := stopParts(ctx, o.parts)
	allErrors = append(allErrors, o.runCleanups(ctx)...)
	return errors.Join(allErrors...)
}

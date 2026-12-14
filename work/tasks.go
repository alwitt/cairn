package work

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/apex/log"
	"github.com/go-playground/validator/v10"
)

// taskTypeDefinition the parts of a task type that are fixed in code.
type taskTypeDefinition struct {
	// taskName the `tasking` task name. The Task Engine routes on it, and a cleanup of chosen
	// task types filters on it.
	taskName string

	// bufferRequests how many execution requests of this type the receiver holds locally before
	// it stops reading the type's work queue
	bufferRequests int

	// timerSubmit how a periodic timer submits one task of this type. nil for a type no timer
	// can submit.
	timerSubmit timerSubmitFunc

	// buildProcessor how to build this type's processor from cairn's parts
	buildProcessor ProcessorBuilder
}

/*
ProcessorBuilder builds one task type's processor, and the parts it runs on.

The Operator calls it only when this worker's runner supports the type.

	@param ctx context.Context - parent execution context
	@param configs models.ApplicationConfig - the common cairn config
	@returns the processor, and the cleanup for its parts; the cleanup is nil when there is
	    nothing to release
*/
type ProcessorBuilder func(
	ctx context.Context, configs models.ApplicationConfig,
) (taskingModel.TaskExecutionProcessor, func(context.Context) error, error)

/*
buildMaintenanceProcessor build the maintenance operator, the processor of the `maintenance`
task type. See BuildMaintenanceOperator.

	@param ctx context.Context - parent execution context
	@param configs models.ApplicationConfig - the common cairn config
	@returns the maintenance operator, and the cleanup for its volume manager
*/
func buildMaintenanceProcessor(
	ctx context.Context, configs models.ApplicationConfig,
) (taskingModel.TaskExecutionProcessor, func(context.Context) error, error) {
	return BuildMaintenanceOperator(ctx, configs)
}

/*
timerSubmitFunc submits one task of a type, for a periodic timer.

	@param ctx context.Context - execution context
	@param client Client - the client to submit through
	@param deadline *time.Time - when the task must finish by
*/
type timerSubmitFunc func(ctx context.Context, client Client, deadline *time.Time) error

/*
submitMaintenanceForTimer submit one maintenance sweep for a periodic timer.

	@param ctx context.Context - execution context
	@param client Client - the client to submit through
	@param deadline *time.Time - when the sweep must finish by
*/
func submitMaintenanceForTimer(ctx context.Context, client Client, deadline *time.Time) error {
	_, err := client.RequestMaintenance(ctx, RequestSourceTimer, deadline)
	return err
}

/*
taskTypes the code definition of each task type. Every TaskTypeENUM value needs an entry.

The retry policy and the work queue are not here. They are in the common config, under
`tasking.queues.runner`.
*/
var taskTypes = map[models.TaskTypeENUM]taskTypeDefinition{
	// The buffer is small because each sweep is level-triggered: it works out what to do from
	// the state it finds. A backlog of sweep requests adds nothing.
	models.TaskTypeMaintenance: {
		taskName:       "perform-maintenance",
		bufferRequests: 2,
		timerSubmit:    submitMaintenanceForTimer,
		buildProcessor: buildMaintenanceProcessor,
	},
}

/*
routeOnlyProcessor the processor on a task definition that is only used to route tasks.

`tasking` requires a processor on every task definition, even in the scheduler config, which
never runs one. A scheduler-only worker should not build the maintenance operator just to fill
that field, so it gets this instead.

If it ever runs, something is wired wrong: a receiver was given the scheduler's queue list. It
logs the fault and fails the execution without a retry.
*/
type routeOnlyProcessor struct {
	// taskType the task type of the definition this processor sits on
	taskType models.TaskTypeENUM
}

/*
ProcessTaskExecution fail the execution: this processor only exists to route tasks.

	@param ctx context.Context - execution context
	@param taskEntry Task - task entry
	@param executeEntry TaskExecution - task execution instance
*/
func (p routeOnlyProcessor) ProcessTaskExecution(
	_ context.Context, taskEntry taskingModel.Task, executeEntry taskingModel.TaskExecution,
) error {
	msg := fmt.Sprintf(
		"task type '%s' has a route-only processor here, so task %s execution %s can't run",
		p.taskType, taskEntry.ID, executeEntry.ID,
	)
	log.
		WithFields(log.Fields{
			"package":   "cairn",
			"module":    "work",
			"component": "route-only-processor",
			"task-type": p.taskType,
		}).
		Error(msg)
	return taskingModel.NewNonRecoverableError(msg, nil, true)
}

/*
DefineSchedulerTaskQueues build the Task Engine work queue list that NewScheduler takes.

It is only for building the scheduler. The scheduler only routes tasks, so every task's processor
is a stub that fails if it runs. Don't give this list to a receiver or a task client.

There is one queue for each entry in `queues.Runner`, in task type order, so the same config
always gives the same list. Each queue has one task.

	@param queues models.TaskingQueuesConfig - the queues from the common config
	@returns the scheduler's Task Engine work queue list
*/
func DefineSchedulerTaskQueues(
	queues models.TaskingQueuesConfig,
) ([]taskingModel.TaskQueueConfig, error) {
	validate := validator.New()
	if err := models.RegisterWithValidator(validate); err != nil {
		return nil, goutils.NewRuntimeError(
			"failed to install custom validation macros", err, true,
		)
	}

	if err := validate.Struct(&queues); err != nil {
		return nil, goutils.NewValidationError("tasking queue config is not valid", err, true)
	}

	taskQueues := make([]taskingModel.TaskQueueConfig, 0, len(queues.Runner))
	for _, taskType := range slices.Sorted(maps.Keys(queues.Runner)) {
		definition, ok := taskTypes[taskType]
		if !ok {
			return nil, models.NewWorkSchedulerError(
				fmt.Sprintf("task type '%s' has no definition", taskType), nil, true,
			)
		}

		queue := queues.Runner[taskType]
		taskQueues = append(taskQueues, taskingModel.TaskQueueConfig{
			Name: queue.Name,
			// The scheduler doesn't read these, but `tasking` requires them to be 1 or more.
			Workers:        1,
			BufferRequests: 1,
			SupportedTasks: []taskingModel.TaskDefinition{
				{
					TaskName:  definition.taskName,
					Retry:     queue.Retry.TaskingRetryParam(),
					Processor: routeOnlyProcessor{taskType: taskType},
				},
			},
		})
	}

	return taskQueues, nil
}

/*
TaskProcessorFactory builds the processor of one task type.

DefineRunnerTaskQueues calls it only when this worker's runner supports the type. So a worker
builds only the processors it runs, and the parts they need.

	@returns the task type's processor
*/
type TaskProcessorFactory func() (taskingModel.TaskExecutionProcessor, error)

/*
DefineRunnerTaskQueues build the Task Engine work queue list that NewRunner takes.

There is one queue for each task type in `runner.Supported`, in the same order. Each queue has one
task. Its name and retry policy come from the common config, its worker count from the work
config, and its processor from the type's factory.

Every check runs before any factory is called, so a bad config builds nothing. Then each
supported type's factory is called once. A factory for a type the runner doesn't support is never
called.

`runner.Enable` is not read. The caller calls this only when the runner is on. If a factory fails
after an earlier one succeeded, the caller still cleans up what the earlier one built.

	@param queues models.TaskingQueuesConfig - the queues from the common config
	@param runner models.WorkRunnerConfig - the work config's `tasks` block
	@param processors map[models.TaskTypeENUM]TaskProcessorFactory - the processor factory of
	    each task type
	@returns the runner's Task Engine work queue list
*/
func DefineRunnerTaskQueues(
	queues models.TaskingQueuesConfig,
	runner models.WorkRunnerConfig,
	processors map[models.TaskTypeENUM]TaskProcessorFactory,
) ([]taskingModel.TaskQueueConfig, error) {
	validate := validator.New()
	if err := models.RegisterWithValidator(validate); err != nil {
		return nil, goutils.NewRuntimeError(
			"failed to install custom validation macros", err, true,
		)
	}

	if err := validate.Struct(&queues); err != nil {
		return nil, goutils.NewValidationError("tasking queue config is not valid", err, true)
	}

	if err := validate.Struct(&runner); err != nil {
		return nil, goutils.NewValidationError("work runner config is not valid", err, true)
	}

	if len(runner.Supported) == 0 {
		return nil, goutils.NewValidationError("the runner supports no task type", nil, true)
	}

	listed := map[models.TaskTypeENUM]bool{}
	for _, task := range runner.Supported {
		if listed[task.Type] {
			return nil, goutils.NewValidationError(
				fmt.Sprintf("task type '%s' is listed twice", task.Type), nil, true,
			)
		}
		listed[task.Type] = true

		if _, ok := queues.Runner[task.Type]; !ok {
			return nil, goutils.NewValidationError(
				fmt.Sprintf("task type '%s' has no work queue", task.Type), nil, true,
			)
		}

		if _, ok := taskTypes[task.Type]; !ok {
			return nil, models.NewWorkRunnerError(
				fmt.Sprintf("task type '%s' has no definition", task.Type), nil, true,
			)
		}

		if processors[task.Type] == nil {
			return nil, goutils.NewValidationError(
				fmt.Sprintf("task type '%s' has no processor factory", task.Type), nil, true,
			)
		}
	}

	taskQueues := make([]taskingModel.TaskQueueConfig, 0, len(runner.Supported))
	for _, task := range runner.Supported {
		processor, err := processors[task.Type]()
		if err != nil {
			return nil, models.NewWorkRunnerError(
				fmt.Sprintf("failed to build the processor of task type '%s'", task.Type), err, true,
			)
		}
		if processor == nil {
			return nil, models.NewWorkRunnerError(
				fmt.Sprintf("the factory of task type '%s' gave no processor", task.Type), nil, true,
			)
		}

		queue := queues.Runner[task.Type]
		definition := taskTypes[task.Type]
		taskQueues = append(taskQueues, taskingModel.TaskQueueConfig{
			Name:           queue.Name,
			Workers:        task.Workers,
			BufferRequests: definition.bufferRequests,
			SupportedTasks: []taskingModel.TaskDefinition{
				{
					TaskName:  definition.taskName,
					Retry:     queue.Retry.TaskingRetryParam(),
					Processor: processor,
				},
			},
		})
	}

	return taskQueues, nil
}

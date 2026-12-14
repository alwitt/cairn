package work

import (
	"context"
	"errors"
	"fmt"
	"time"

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
TaskClientFactory defines the Task Engine client that work is submitted through.

It is injected so a unit test can build a Client without a live Redis or Postgres. It has the
same signature as `tasking.NewTaskClient`, which is the default when it is nil.

	@param parentCtx context.Context - the parent execution context of the client
	@param clientName string - the client's name, which labels the IPC messages it sends
	@param taskCreator string - the creator bound to the tasks this client submits
	@param clientConfig taskingModel.TaskClientConfig - task client config
	@param dbClient taskingDB.Client - Task Engine persistence client
	@param redisClient goutilsRedis.Client - REDIS client
	@returns the new task client
*/
type TaskClientFactory func(
	parentCtx context.Context,
	clientName string,
	taskCreator string,
	clientConfig taskingModel.TaskClientConfig,
	dbClient taskingDB.Client,
	redisClient goutilsRedis.Client,
) (taskEngine.Client, error)

// Compile time proof that the seam still matches its default. A signature change in `tasking`
// fails here, next to the type to update.
var _ TaskClientFactory = tasking.NewTaskClient

// RequestSource what asked for a task. It is recorded in the task's metadata, for whoever later
// reads the task and wants to know why it ran.
type RequestSource string

const (
	// RequestSourceTimer a periodic timer asked for the task
	RequestSourceTimer RequestSource = "timer"
	// RequestSourceOnDemand a caller asked for the task outside any timer
	RequestSourceOnDemand RequestSource = "on-demand"
)

/*
taskRequestMetadata what is recorded on a task to say what asked for it.

A struct, not a map: `tasking` validates task metadata with go-playground, which refuses a map.
*/
type taskRequestMetadata struct {
	// Source what asked for the task
	Source RequestSource `json:"source" validate:"required"`
}

/*
terminalTaskStates the states a task is finished in.

`tasking` keeps its own list private. These four are what its delete accepts. CANCELLING is not
here: a task waiting to be cancelled has not stopped yet.
*/
var terminalTaskStates = []taskingModel.TaskStateENUM{
	taskingModel.TaskStateComplete,
	taskingModel.TaskStateFailed,
	taskingModel.TaskStateTimeout,
	taskingModel.TaskStateCancelled,
}

// terminalTaskCleanupBatch the most finished tasks one cleanup looks at. The first cleanup after
// a long outage reads a page, not the whole table. What it leaves, the next one picks up.
const terminalTaskCleanupBatch = 100

/*
Client submits work to the Task Engine, and deletes old finished tasks.

It is how cairn submits work: the periodic timers use it, and later the API server and
user-launched tasks will too.
*/
type Client interface {
	/*
		RequestMaintenance ask the Task Engine to run one maintenance sweep.

		A NON-NIL ERROR DOES NOT MEAN NO TASK EXISTS. The task is recorded, then sent to the
		scheduler. If the send fails, the task stays, and the scheduler's own sweep picks it up
		later. The task ID is returned either way. It is empty only when nothing was recorded.

			@param ctx context.Context - execution context
			@param source RequestSource - what asked for the sweep
			@param deadline *time.Time - when the sweep must finish by; nil for no deadline
			@returns the ID of the task
	*/
	RequestMaintenance(
		ctx context.Context, source RequestSource, deadline *time.Time,
	) (string, error)

	/*
		CleanupTerminalTasks delete this deployment's finished tasks that were last updated more
		than ageOut ago.

		Each delete stands alone, so one task that won't go doesn't stop the rest. Every failure
		is reported.

			@param ctx context.Context - execution context
			@param types []models.TaskTypeENUM - the task types to clean up; empty for every type
			@param ageOut time.Duration - how long a finished task is kept
			@param timestamp time.Time - the current time, which the age out counts back from
	*/
	CleanupTerminalTasks(
		ctx context.Context,
		types []models.TaskTypeENUM,
		ageOut time.Duration,
		timestamp time.Time,
	) error
}

// clientImpl implements Client
type clientImpl struct {
	goutils.Component

	// queues the common config's queues. Each task type's retry policy is read here.
	queues models.TaskingQueuesConfig

	// taskClient the Task Engine client
	taskClient taskEngine.Client
}

// NewClientParams the parameters a Client is built from.
type NewClientParams struct {
	// ParentCtx the parent execution context the Task Engine client runs under
	ParentCtx context.Context

	// Name the `tasking` client's name. It labels the IPC messages the client sends.
	Name string

	// Creator the creator every task this client submits is bound to: the app name.
	//
	// Every list and delete is scoped to it. So two deployments that share one Task Engine
	// database can't see or delete each other's tasks.
	Creator string

	// Queues the common config's `tasking.queues`. The client sends to the Task Engine
	// scheduler's partition queues, so it needs that queue's name and N. It also reads each task
	// type's retry policy here.
	Queues models.TaskingQueuesConfig

	// TaskingPersistence the Task Engine's persistence client
	TaskingPersistence taskingDB.Client

	// Redis the REDIS client behind the Task Engine's IPC queues
	Redis goutilsRedis.Client

	// TaskClientFactory optional; nil uses `tasking.NewTaskClient`
	TaskClientFactory TaskClientFactory
}

/*
NewClient define the client cairn submits work to the Task Engine through.

The `tasking` client gets no task queues. Those need a processor for each task, and the client
has none. Each submission states its own retry policy instead.

	@param params NewClientParams - the client parameters
	@returns the new client
*/
func NewClient(params NewClientParams) (Client, error) {
	logTags := log.Fields{
		"package":   "cairn",
		"module":    "work",
		"component": "client",
		"instance":  params.Name,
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

	if err := validate.Var(params.Name, "required,valid_name"); err != nil {
		return nil, goutils.NewValidationError(
			fmt.Sprintf("client name '%s' is not valid", params.Name), err, true,
		)
	}

	if err := validate.Var(params.Creator, "required,valid_name"); err != nil {
		return nil, goutils.NewValidationError(
			fmt.Sprintf("task creator '%s' is not valid", params.Creator), err, true,
		)
	}

	if err := validate.Struct(&params.Queues); err != nil {
		return nil, goutils.NewValidationError("tasking queue config is not valid", err, true)
	}

	clientFactory := params.TaskClientFactory
	if clientFactory == nil {
		clientFactory = tasking.NewTaskClient
	}

	taskClient, err := clientFactory(
		params.ParentCtx,
		params.Name,
		params.Creator,
		taskingModel.TaskClientConfig{
			SchedulerQueue:  params.Queues.Scheduler.Task.Name,
			TotalPartitions: params.Queues.Scheduler.Task.TotalPartitions,
		},
		params.TaskingPersistence,
		params.Redis,
	)
	if err != nil {
		return nil, models.NewWorkClientError("failed to define Task Engine client", err, true)
	}

	instance := &clientImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		queues:     params.Queues,
		taskClient: taskClient,
	}

	return instance, nil
}

/*
submitRetry convert a task type's retry policy from the common config to the shape a submission
carries.

The config has no factor, so it uses `tasking`'s default factor. That is what `tasking` does when
a client applies a policy it was given by task name.

	@param policy models.TaskEngineRetryParam - the task type's retry policy
	@returns the same policy, for a submission
*/
func submitRetry(policy models.TaskEngineRetryParam) taskingModel.TaskRetryParameters {
	converted := policy.TaskingRetryParam()
	return taskingModel.TaskRetryParameters{
		InitialDelaySec: converted.InitialDelaySec,
		MaxRetries:      converted.MaxRetries,
		MaxDelaySec:     converted.MaxDelaySec,
		Factor:          taskingModel.DefaultTaskRetryParameters().Factor,
	}
}

/*
RequestMaintenance ask the Task Engine to run one maintenance sweep. See the Client interface for
what a non-nil error does and doesn't say about whether a task exists.

No task parameters are sent. The operator takes the sweep's time when it runs, not from the task.

	@param ctx context.Context - execution context
	@param source RequestSource - what asked for the sweep
	@param deadline *time.Time - when the sweep must finish by; nil for no deadline
	@returns the ID of the task
*/
func (c *clientImpl) RequestMaintenance(
	ctx context.Context, source RequestSource, deadline *time.Time,
) (string, error) {
	if source == "" {
		return "", goutils.NewValidationError("request source is required", nil, true)
	}

	queue, ok := c.queues.Runner[models.TaskTypeMaintenance]
	if !ok {
		return "", models.NewWorkClientError(
			fmt.Sprintf(
				"task type '%s' has no work queue, so its tasks would never run",
				models.TaskTypeMaintenance,
			), nil, true,
		)
	}

	// Copies, so the submission holds nothing the caller can change.
	retry := submitRetry(queue.Retry)
	var taskDeadline *time.Time
	if deadline != nil {
		copied := *deadline
		taskDeadline = &copied
	}

	taskEntry, err := c.taskClient.DefineAndRunImmediateOneShotTask(
		ctx,
		taskEngine.DefineTaskParams{
			Name:     taskTypes[models.TaskTypeMaintenance].taskName,
			Metadata: taskRequestMetadata{Source: source},
			Deadline: taskDeadline,
			Retry:    &retry,
		},
		// No transaction to continue in; the client opens its own.
		nil,
	)
	if err != nil {
		return taskEntry.ID, models.NewWorkClientError(
			fmt.Sprintf("failed to submit %s maintenance request", source), err, true,
		)
	}

	return taskEntry.ID, nil
}

/*
CleanupTerminalTasks delete this deployment's finished tasks that were last updated more than
ageOut ago.

Every task leaves an entry behind, so without this the Task Engine's database grows for the life
of the deployment. The age out keeps each entry long enough for someone to read it first.

With types listed, only their tasks are looked at. With none, every finished task of this
client's creator is. The creator scope keeps other deployments' tasks, and `tasking`'s workflow
step tasks, out of reach either way.

	@param ctx context.Context - execution context
	@param types []models.TaskTypeENUM - the task types to clean up; empty for every type
	@param ageOut time.Duration - how long a finished task is kept
	@param timestamp time.Time - the current time, which the age out counts back from
*/
func (c *clientImpl) CleanupTerminalTasks(
	ctx context.Context,
	types []models.TaskTypeENUM,
	ageOut time.Duration,
	timestamp time.Time,
) error {
	logTags := c.GetLogTagsForContext(ctx)

	// An age out of 0 would delete every finished task at once.
	if ageOut <= 0 {
		return goutils.NewValidationError(
			fmt.Sprintf("task age out must be positive, got %s", ageOut), nil, true,
		)
	}

	// A zero time puts the cutoff in year one, so nothing would ever be deleted, and nothing
	// would say so.
	if timestamp.IsZero() {
		return goutils.NewValidationError("cleanup timestamp is required", nil, true)
	}

	var taskNames []string
	for _, taskType := range types {
		definition, ok := taskTypes[taskType]
		if !ok {
			return models.NewWorkClientError(
				fmt.Sprintf("task type '%s' has no definition", taskType), nil, true,
			)
		}
		taskNames = append(taskNames, definition.taskName)
	}

	cutOff := timestamp.Add(-ageOut)

	// Creators is left unset. The client fills in its own, so naming one here could only name
	// the wrong one.
	limit := terminalTaskCleanupBatch
	candidates, err := c.taskClient.ListTasks(ctx, taskingDB.TaskQueryFilter{
		CommonListEntryQueryFilter: taskingDB.CommonListEntryQueryFilter{Limit: &limit},
		TaskNames:                  taskNames,
		TaskStates:                 terminalTaskStates,
		UpdatedBefore:              &cutOff,
	}, nil)
	if err != nil {
		return models.NewWorkClientError("failed to list finished tasks", err, true)
	}

	deleted := 0
	allErrors := []error{}
	for _, oneTask := range candidates {
		// The query already filters on age. This keeps the rule here too: a task updated exactly
		// at the cutoff stays.
		if !oneTask.UpdatedAt.Before(cutOff) {
			continue
		}

		if err := c.taskClient.DeleteTask(ctx, oneTask.ID, nil); err != nil {
			allErrors = append(allErrors, models.NewWorkClientError(
				fmt.Sprintf("failed to delete finished task %s", oneTask.ID), err, true,
			))
			continue
		}
		deleted++
	}

	if deleted > 0 {
		log.
			WithFields(logTags).
			WithField("deleted", deleted).
			Debug("Cleaned up finished tasks")
	}

	return errors.Join(allErrors...)
}

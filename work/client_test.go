package work_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	mocktest "github.com/alwitt/cairn/mocks/test"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	mockgoutilsRedis "github.com/alwitt/goutils/mocks/redis"
	taskingDB "github.com/alwitt/tasking/db"
	mocktaskingDB "github.com/alwitt/tasking/mocks/db"
	mocktask "github.com/alwitt/tasking/mocks/task"
	taskingModel "github.com/alwitt/tasking/models"
	taskEngine "github.com/alwitt/tasking/task"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// Client test harness

const (
	// unitTestClientName the harness client name
	unitTestClientName = "unit-test-client"
	// unitTestTaskCreator the harness task creator
	unitTestTaskCreator = "unit-test-app"
)

// unitTestClientMocks the mocks a harness Client is built over.
type unitTestClientMocks struct {
	persistence *mocktaskingDB.Client
	redis       *mockgoutilsRedis.Client
	callbacks   *mocktest.UnitTestCallbackCollector
	taskClient  *mocktask.Client
}

// newUnitTestClientParams a complete, valid set of Client parameters over mocks. The factory goes
// through the callback collector.
//
// It arranges no factory call. A case that expects a build calls expectTaskClientBuild. In every
// other case, a call to the factory fails the test.
func newUnitTestClientParams(t *testing.T) (work.NewClientParams, *unitTestClientMocks) {
	mocks := &unitTestClientMocks{
		persistence: mocktaskingDB.NewClient(t),
		redis:       mockgoutilsRedis.NewClient(t),
		callbacks:   mocktest.NewUnitTestCallbackCollector(t),
		taskClient:  mocktask.NewClient(t),
	}

	params := work.NewClientParams{
		ParentCtx:          context.Background(),
		Name:               unitTestClientName,
		Creator:            unitTestTaskCreator,
		Queues:             unitTestTaskingQueues(),
		TaskingPersistence: mocks.persistence,
		Redis:              mocks.redis,
		TaskClientFactory:  mocks.callbacks.DefineTaskClient,
	}

	return params, mocks
}

/*
expectTaskClientBuild arrange one factory call, with the exact arguments the parameters should
produce. It returns the factory's mock client.

So every build also checks the wiring: a value in the wrong field doesn't match, and the call
fails the test. The config is matched whole, so a client given task queues fails it too.

	@param mocks *unitTestClientMocks - the harness mocks
	@param params work.NewClientParams - the parameters the Client is built from
	@returns the arranged call, for a case to add to
*/
func expectTaskClientBuild(
	mocks *unitTestClientMocks, params work.NewClientParams,
) *mocktest.UnitTestCallbackCollector_DefineTaskClient_Call {
	call := mocks.callbacks.EXPECT().
		DefineTaskClient(
			mock.Anything,
			params.Name,
			params.Creator,
			taskingModel.TaskClientConfig{
				SchedulerQueue:  params.Queues.Scheduler.Task.Name,
				TotalPartitions: params.Queues.Scheduler.Task.TotalPartitions,
			},
			mocks.persistence,
			mocks.redis,
		).
		Return(mocks.taskClient, nil)
	call.Once()

	return call
}

// newUnitTestClient build a Client over the harness parameters, and check it was accepted.
func newUnitTestClient(t *testing.T) (work.Client, *unitTestClientMocks) {
	assert := assert.New(t)

	params, mocks := newUnitTestClientParams(t)
	expectTaskClientBuild(mocks, params)

	client, err := work.NewClient(params)
	assert.Nil(err)
	assert.NotNil(client)

	return client, mocks
}

// arrangeUnitTestSubmit capture the submission a request is made as, and choose what the task
// client reports back. The task entry is returned whatever `result` is, since a client that fails
// at the send step still has a real task to name.
func arrangeUnitTestSubmit(
	mocks *unitTestClientMocks, taskID string, result error,
) *taskEngine.DefineTaskParams {
	captured := &taskEngine.DefineTaskParams{}

	mocks.taskClient.EXPECT().
		DefineAndRunImmediateOneShotTask(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(
			_ context.Context, params taskEngine.DefineTaskParams, _ taskingDB.Database,
		) (taskingModel.Task, error) {
			*captured = params
			return taskingModel.Task{ID: taskID}, result
		}).
		Once()

	return captured
}

/*
assertUnitTestSubmitMetadata check what a submission recorded about itself, the way the Task
Engine checks it.

The engine validates task metadata with go-playground, which refuses anything but a struct. The
field is an `any`, so nothing else checks this before the database layer does. The source is
checked in its serialized form, which is what the task entry carries.
*/
func assertUnitTestSubmitMetadata(
	t *testing.T, submitted *taskEngine.DefineTaskParams, source work.RequestSource,
) {
	assert := assert.New(t)

	assert.NotNil(submitted.Metadata)
	assert.Nil(
		validator.New().Struct(submitted.Metadata),
		"task metadata must be a struct the Task Engine's own validator accepts",
	)

	serialized, err := json.Marshal(submitted.Metadata)
	assert.Nil(err)
	assert.JSONEq(fmt.Sprintf(`{"source":"%s"}`, source), string(serialized))
}

// arrangeUnitTestListTerminal capture the query the cleanup looks for finished tasks with, and
// choose what it finds.
func arrangeUnitTestListTerminal(
	mocks *unitTestClientMocks, found []taskingModel.Task, result error,
) *taskingDB.TaskQueryFilter {
	captured := &taskingDB.TaskQueryFilter{}

	mocks.taskClient.EXPECT().
		ListTasks(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(
			_ context.Context, filters taskingDB.TaskQueryFilter, _ taskingDB.Database,
		) ([]taskingModel.Task, error) {
			*captured = filters
			return found, result
		}).
		Once()

	return captured
}

// unitTestTerminalTask a finished maintenance task last updated `age` before `now`.
func unitTestTerminalTask(now time.Time, age time.Duration) taskingModel.Task {
	return taskingModel.Task{
		ID:        uuid.NewString(),
		TaskName:  "perform-maintenance",
		TaskState: taskingModel.TaskStateComplete,
		UpdatedAt: now.Add(-age),
	}
}

// ======================================================================================
// Construction

/*
TestNewClient checks that a Client refuses parameters it can't work with.

A client with the wrong scheduler queue or N gives no error at runtime. It sends its tasks to
partition queues that nothing reads, and they never run.
*/
func TestNewClient(t *testing.T) {
	// Case 1: the normal path. The factory gets the scheduler queue, N, the name and the creator,
	// and no task queues.
	t.Run("builds over complete parameters", func(t *testing.T) {
		_, _ = newUnitTestClient(t)
	})

	// Case 2: each dependency is required.
	t.Run("rejects a missing dependency", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*work.NewClientParams){
			"parent context": func(p *work.NewClientParams) { p.ParentCtx = nil },
			"persistence":    func(p *work.NewClientParams) { p.TaskingPersistence = nil },
			"redis":          func(p *work.NewClientParams) { p.Redis = nil },
		} {
			params, _ := newUnitTestClientParams(t)
			corrupt(&params)

			client, err := work.NewClient(params)
			assert.Nil(client, "missing %s should give no client", name)
			assert.NotNil(err, "missing %s should be rejected", name)
		}
	})

	// Case 3: the name labels every IPC message, and the creator scopes every list and delete.
	t.Run("rejects an invalid name or creator", func(t *testing.T) {
		assert := assert.New(t)

		for _, invalid := range []string{"", "has spaces", "has/slash"} {
			params, _ := newUnitTestClientParams(t)
			params.Name = invalid
			client, err := work.NewClient(params)
			assert.Nil(client)
			assert.NotNil(err, "name %q should be rejected", invalid)

			params, _ = newUnitTestClientParams(t)
			params.Creator = invalid
			client, err = work.NewClient(params)
			assert.Nil(client)
			assert.NotNil(err, "creator %q should be rejected", invalid)
		}
	})

	// Case 4: a queue config `tasking` or cairn would refuse.
	t.Run("rejects an invalid queue config", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*models.TaskingQueuesConfig){
			"bad partition count": func(c *models.TaskingQueuesConfig) {
				c.Scheduler.Task.TotalPartitions = 3
			},
			"no scheduler queue name": func(c *models.TaskingQueuesConfig) {
				c.Scheduler.Task.Name = ""
			},
			"no work queues": func(c *models.TaskingQueuesConfig) {
				c.Runner = map[models.TaskTypeENUM]models.TaskEngineQueueParam{}
			},
		} {
			params, _ := newUnitTestClientParams(t)
			corrupt(&params.Queues)

			client, err := work.NewClient(params)
			assert.Nil(client, "%s should give no client", name)
			assert.NotNil(err, "%s should be rejected", name)
		}
	})

	// Case 5: an absent factory falls back to `tasking.NewTaskClient`. The real client gets one
	// Redis queue handle per partition.
	t.Run("accepts an absent factory", func(t *testing.T) {
		assert := assert.New(t)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		params, mocks := newUnitTestClientParams(t)
		params.ParentCtx = ctx
		params.TaskClientFactory = nil

		mocks.redis.EXPECT().
			GetQueueHandle(mock.Anything, mock.Anything).
			Return(mockgoutilsRedis.NewQueue(t), nil).
			Maybe()

		client, err := work.NewClient(params)
		assert.Nil(err)
		assert.NotNil(client)
	})

	// Case 6: a factory that fails stops the build. A Client holding a nil task client would
	// panic on its first call.
	t.Run("returns a factory failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("redis is unreachable")

		params, mocks := newUnitTestClientParams(t)
		expectTaskClientBuild(mocks, params).Return(nil, buildFailure)

		client, err := work.NewClient(params)
		assert.Nil(client)

		var clientErr models.WorkClientError
		assert.True(errors.As(err, &clientErr))
		assert.ErrorIs(err, buildFailure)
	})
}

// ======================================================================================
// RequestMaintenance

/*
TestClientRequestMaintenance checks one maintenance request.

The task name is what routes the task to the operator. The deadline keeps a request that waited
too long from running a sweep nobody needs any more.
*/
func TestClientRequestMaintenance(t *testing.T) {
	// Case 1: the submission itself.
	t.Run("submits the maintenance task", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)

		taskID := uuid.NewString()
		submitted := arrangeUnitTestSubmit(mocks, taskID, nil)

		deadline := time.Now().UTC().Add(time.Minute * 7)
		observedID, err := client.RequestMaintenance(
			context.Background(), work.RequestSourceTimer, &deadline,
		)
		assert.Nil(err)
		assert.Equal(taskID, observedID)

		// The name the runner's processor is registered under. The engine accepts any name, and
		// never routes one it doesn't know.
		assert.Equal("perform-maintenance", submitted.Name)

		// The caller's deadline, in a copy the caller can't change.
		assert.NotNil(submitted.Deadline)
		assert.True(deadline.Equal(*submitted.Deadline))
		assert.NotSame(&deadline, submitted.Deadline)

		// The common config's policy for maintenance. The factor is `tasking`'s, since the
		// config has none.
		maxDelaySec := 120
		assert.NotNil(submitted.Retry)
		assert.Equal(5, submitted.Retry.InitialDelaySec)
		assert.Equal(3, submitted.Retry.MaxRetries)
		assert.Equal(&maxDelaySec, submitted.Retry.MaxDelaySec)
		assert.GreaterOrEqual(submitted.Retry.Factor, float64(1))

		// The operator reads no parameters. It takes the sweep's time when it runs.
		assert.Nil(submitted.Parameters)

		assertUnitTestSubmitMetadata(t, submitted, work.RequestSourceTimer)
	})

	// Case 2: an on-demand caller may set no deadline.
	t.Run("passes no deadline when given none", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)
		submitted := arrangeUnitTestSubmit(mocks, uuid.NewString(), nil)

		_, err := client.RequestMaintenance(
			context.Background(), work.RequestSourceOnDemand, nil,
		)
		assert.Nil(err)
		assert.Nil(submitted.Deadline)
		assertUnitTestSubmitMetadata(t, submitted, work.RequestSourceOnDemand)
	})

	// Case 3: a failed send still names the task. The task is recorded before it is sent, so a
	// send failure leaves a real task behind.
	t.Run("names the task even when the submission fails", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)

		taskID := uuid.NewString()
		submitFailure := errors.New("scheduler queue is unreachable")
		arrangeUnitTestSubmit(mocks, taskID, submitFailure)

		observedID, err := client.RequestMaintenance(
			context.Background(), work.RequestSourceOnDemand, nil,
		)
		assert.Equal(taskID, observedID)

		var clientErr models.WorkClientError
		assert.True(errors.As(err, &clientErr))
		assert.ErrorIs(err, submitFailure)
	})

	// Case 4: a request must say what asked for it. No submission is arranged, so a call to the
	// task client fails the test.
	t.Run("rejects an empty source", func(t *testing.T) {
		assert := assert.New(t)

		client, _ := newUnitTestClient(t)

		observedID, err := client.RequestMaintenance(context.Background(), "", nil)
		assert.Empty(observedID)
		assert.NotNil(err)
	})
}

// ======================================================================================
// CleanupTerminalTasks

/*
TestClientCleanupTerminalTasks checks the cleanup of old finished tasks.

A filter that is too wide deletes tasks that are not this caller's to delete. One that is too
narrow lets the Task Engine's database grow with nothing saying so.
*/
func TestClientCleanupTerminalTasks(t *testing.T) {
	ageOut := time.Hour * 24

	// Case 1: the query for one listed type.
	t.Run("queries for the listed type's finished tasks", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)
		filter := arrangeUnitTestListTerminal(mocks, nil, nil)

		now := time.Now().UTC()
		assert.Nil(client.CleanupTerminalTasks(
			context.Background(), []models.TaskTypeENUM{models.TaskTypeMaintenance}, ageOut, now,
		))

		assert.Equal([]string{"perform-maintenance"}, filter.TaskNames)
		assert.ElementsMatch(
			[]taskingModel.TaskStateENUM{
				taskingModel.TaskStateComplete,
				taskingModel.TaskStateFailed,
				taskingModel.TaskStateTimeout,
				taskingModel.TaskStateCancelled,
			},
			filter.TaskStates,
			"only these four states may be deleted, and all four should be reached",
		)

		// Left to the client, which fills in its own creator.
		assert.Empty(filter.Creators)

		// Bounded, so the first cleanup after a long outage reads a page, not the table.
		assert.NotNil(filter.Limit)
		assert.Greater(*filter.Limit, 0)

		// The age out is in the query too.
		assert.NotNil(filter.UpdatedBefore)
		assert.True(now.Add(-ageOut).Equal(*filter.UpdatedBefore))
	})

	// Case 2: no types listed reaches every type.
	t.Run("queries for every type when none is listed", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)
		filter := arrangeUnitTestListTerminal(mocks, nil, nil)

		assert.Nil(client.CleanupTerminalTasks(context.Background(), nil, ageOut, time.Now().UTC()))

		assert.Empty(filter.TaskNames)
		assert.Len(filter.TaskStates, 4)
		assert.Empty(filter.Creators)
		assert.NotNil(filter.Limit)
		assert.NotNil(filter.UpdatedBefore)
	})

	// Case 3: the age out itself. The mock fails on a delete that isn't arranged, so leaving the
	// young task alone is checked by not arranging its delete.
	t.Run("deletes only what has aged out", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)

		now := time.Now().UTC()
		aged := unitTestTerminalTask(now, ageOut*2)
		pastTheEdge := unitTestTerminalTask(now, ageOut+time.Minute)
		atTheEdge := unitTestTerminalTask(now, ageOut)
		young := unitTestTerminalTask(now, ageOut/2)

		arrangeUnitTestListTerminal(
			mocks, []taskingModel.Task{aged, young, atTheEdge, pastTheEdge}, nil,
		)

		deleted := []string{}
		for _, expected := range []taskingModel.Task{aged, pastTheEdge} {
			mocks.taskClient.EXPECT().
				DeleteTask(mock.Anything, expected.ID, mock.Anything).
				RunAndReturn(func(_ context.Context, taskID string, _ taskingDB.Database) error {
					deleted = append(deleted, taskID)
					return nil
				}).
				Once()
		}

		assert.Nil(client.CleanupTerminalTasks(context.Background(), nil, ageOut, now))
		assert.ElementsMatch([]string{aged.ID, pastTheEdge.ID}, deleted)
	})

	// Case 4: a failed query ends the cleanup. No delete is arranged, so an attempt fails the
	// test.
	t.Run("deletes nothing when the query fails", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)

		listFailure := errors.New("task engine database is unreachable")
		arrangeUnitTestListTerminal(mocks, nil, listFailure)

		err := client.CleanupTerminalTasks(context.Background(), nil, ageOut, time.Now().UTC())

		var clientErr models.WorkClientError
		assert.True(errors.As(err, &clientErr))
		assert.ErrorIs(err, listFailure)
	})

	// Case 5: one task that won't go doesn't stop the rest. The failure is still reported, with
	// the task's ID.
	t.Run("carries on past a delete that fails", func(t *testing.T) {
		assert := assert.New(t)

		client, mocks := newUnitTestClient(t)

		now := time.Now().UTC()
		stuck := unitTestTerminalTask(now, ageOut*3)
		following := unitTestTerminalTask(now, ageOut*2)

		arrangeUnitTestListTerminal(mocks, []taskingModel.Task{stuck, following}, nil)

		deleteFailure := errors.New("entry is referenced elsewhere")
		mocks.taskClient.EXPECT().
			DeleteTask(mock.Anything, stuck.ID, mock.Anything).
			Return(deleteFailure).
			Once()
		mocks.taskClient.EXPECT().
			DeleteTask(mock.Anything, following.ID, mock.Anything).
			Return(nil).
			Once()

		err := client.CleanupTerminalTasks(context.Background(), nil, ageOut, now)
		assert.ErrorIs(err, deleteFailure)
		assert.Contains(err.Error(), stuck.ID)
	})

	// Case 6: inputs that would delete too much or nothing at all. No query is arranged, so a
	// call to the task client fails the test.
	t.Run("rejects bad input without calling the client", func(t *testing.T) {
		assert := assert.New(t)

		client, _ := newUnitTestClient(t)
		now := time.Now().UTC()

		for name, call := range map[string]func() error{
			"unknown type": func() error {
				return client.CleanupTerminalTasks(
					context.Background(), []models.TaskTypeENUM{"unknown"}, ageOut, now,
				)
			},
			"age out of 0": func() error {
				return client.CleanupTerminalTasks(context.Background(), nil, 0, now)
			},
			"negative age out": func() error {
				return client.CleanupTerminalTasks(context.Background(), nil, -ageOut, now)
			},
			"zero timestamp": func() error {
				return client.CleanupTerminalTasks(context.Background(), nil, ageOut, time.Time{})
			},
		} {
			assert.NotNil(call(), "%s should be rejected", name)
		}
	})
}

package work_test

import (
	"context"
	"errors"
	"testing"
	"time"

	mocktest "github.com/alwitt/cairn/mocks/test"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	mockgoutilsRedis "github.com/alwitt/goutils/mocks/redis"
	goutilsRedis "github.com/alwitt/goutils/redis"
	taskingCommon "github.com/alwitt/tasking/common"
	taskingDB "github.com/alwitt/tasking/db"
	mocktaskingDB "github.com/alwitt/tasking/mocks/db"
	mocktask "github.com/alwitt/tasking/mocks/task"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// Runner test harness

// unitTestWorkerName the harness receiver name
const unitTestWorkerName = "unit-test-worker"

// unitTestRunnerMocks the mocks a harness Runner is built over.
type unitTestRunnerMocks struct {
	persistence *mocktaskingDB.Client
	redis       *mockgoutilsRedis.Client
	callbacks   *mocktest.UnitTestCallbackCollector
	receiver    *mocktask.Receiver
}

// newUnitTestRunnerParams a complete, valid set of Runner parameters over mocks. The factory and
// the fatal callback both go through the callback collector.
//
// It arranges no factory call. A case that expects a build calls expectTaskReceiverBuild. In
// every other case, a call to the factory fails the test.
func newUnitTestRunnerParams(t *testing.T) (work.NewRunnerParams, *unitTestRunnerMocks) {
	mocks := &unitTestRunnerMocks{
		persistence: mocktaskingDB.NewClient(t),
		redis:       mockgoutilsRedis.NewClient(t),
		callbacks:   mocktest.NewUnitTestCallbackCollector(t),
		receiver:    mocktask.NewReceiver(t),
	}

	params := work.NewRunnerParams{
		ParentCtx:           context.Background(),
		WorkerName:          unitTestWorkerName,
		Queues:              unitTestSchedulerQueues(),
		TaskQueues:          unitTestTaskQueues(t),
		TaskingPersistence:  mocks.persistence,
		Redis:               mocks.redis,
		OnFatal:             mocks.callbacks.TaskingOnFatal,
		TaskReceiverFactory: mocks.callbacks.DefineTaskReceiver,
	}

	return params, mocks
}

/*
expectTaskReceiverBuild arrange one factory call, with the exact arguments the parameters should
produce. It returns the factory's mock receiver.

So every build also checks the wiring: a value in the wrong field doesn't match, and the call
fails the test. Funcs can't be compared, so for OnFatal it checks only that a callback is passed
when the parameters have one, and that none is passed when they don't.

	@param mocks *unitTestRunnerMocks - the harness mocks
	@param params work.NewRunnerParams - the parameters the Runner is built from
	@returns the arranged call, for a case to add to
*/
func expectTaskReceiverBuild(
	mocks *unitTestRunnerMocks, params work.NewRunnerParams,
) *mocktest.UnitTestCallbackCollector_DefineTaskReceiver_Call {
	// testify refuses a func as an expected argument, even a nil one, so both go through a
	// matcher.
	wantOnFatal := params.OnFatal != nil
	onFatal := mock.MatchedBy(func(cb taskingModel.OnFatalCB) bool {
		return (cb != nil) == wantOnFatal
	})

	call := mocks.callbacks.EXPECT().
		DefineTaskReceiver(
			mock.Anything,
			taskingModel.TaskReceiverConfig{
				Name:            params.WorkerName,
				TaskQueues:      params.TaskQueues,
				SchedulerQueue:  params.Queues.Task.Name,
				TotalPartitions: params.Queues.Task.TotalPartitions,
			},
			mocks.persistence,
			mocks.redis,
			onFatal,
		).
		Return(mocks.receiver, nil)
	call.Once()

	return call
}

// newUnitTestRunner build a Runner over the harness parameters, and check it was accepted.
func newUnitTestRunner(t *testing.T) (work.Runner, *unitTestRunnerMocks) {
	assert := assert.New(t)

	params, mocks := newUnitTestRunnerParams(t)
	expectTaskReceiverBuild(mocks, params)

	runner, err := work.NewRunner(params)
	assert.Nil(err)
	assert.NotNil(runner)

	return runner, mocks
}

// ======================================================================================
// Construction

/*
TestNewRunner checks that a Runner refuses parameters it can't work with.

A wrong value here gives no error at runtime. A receiver with the wrong N sends its reports to
queues nobody reads, and one with the scheduler's queue list fails every task it takes.
*/
func TestNewRunner(t *testing.T) {
	// Case 1: the normal path. The other cases change one thing from it.
	t.Run("builds over complete parameters", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestRunnerParams(t)
		expectTaskReceiverBuild(mocks, params)

		runner, err := work.NewRunner(params)
		assert.Nil(err)
		assert.NotNil(runner)
	})

	// Case 2: each dependency the Runner can't do without, dropped one at a time.
	t.Run("rejects a missing dependency", func(t *testing.T) {
		assert := assert.New(t)

		for name, drop := range map[string]func(*work.NewRunnerParams){
			"parent context": func(p *work.NewRunnerParams) { p.ParentCtx = nil },
			"persistence":    func(p *work.NewRunnerParams) { p.TaskingPersistence = nil },
			"redis":          func(p *work.NewRunnerParams) { p.Redis = nil },
		} {
			params, _ := newUnitTestRunnerParams(t)
			drop(&params)

			runner, err := work.NewRunner(params)
			assert.Nil(runner, "a runner missing its %s should not be built", name)
			assert.NotNil(err, "a missing %s should be rejected", name)
		}
	})

	// Case 3: the worker name is held to cairn's name rules.
	t.Run("rejects an invalid worker name", func(t *testing.T) {
		assert := assert.New(t)

		for _, broken := range []string{"", "has spaces", "has/slash"} {
			params, _ := newUnitTestRunnerParams(t)
			params.WorkerName = broken

			runner, err := work.NewRunner(params)
			assert.Nil(runner)
			assert.NotNil(err, "worker name '%s' should be rejected", broken)
		}
	})

	// Case 4: with no work queue, the receiver can run nothing.
	t.Run("rejects an empty work queue list", func(t *testing.T) {
		assert := assert.New(t)

		for name, queues := range map[string][]taskingModel.TaskQueueConfig{
			"nil list":   nil,
			"empty list": {},
		} {
			params, _ := newUnitTestRunnerParams(t)
			params.TaskQueues = queues

			runner, err := work.NewRunner(params)
			assert.Nil(runner, "a runner with a %s should not be built", name)
			assert.NotNil(err, "a %s should be rejected", name)
		}
	})

	// Case 5: the scheduler's list has only route-only processors. A receiver given it would
	// fail every task it takes, so the build refuses it.
	t.Run("rejects the scheduler's work queue list", func(t *testing.T) {
		assert := assert.New(t)

		schedulerQueues, err := work.DefineSchedulerTaskQueues(unitTestTaskingQueues())
		assert.Nil(err)

		params, _ := newUnitTestRunnerParams(t)
		params.TaskQueues = schedulerQueues

		runner, err := work.NewRunner(params)
		assert.Nil(runner)
		assert.NotNil(err)
	})

	// Case 6: the scheduler queue, and N. The receiver sends its reports there.
	t.Run("rejects an invalid scheduler queue config", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*models.SchedulerQueuesConfig){
			"empty name":        func(c *models.SchedulerQueuesConfig) { c.Task.Name = "" },
			"name charset":      func(c *models.SchedulerQueuesConfig) { c.Task.Name = "not a name" },
			"N unset":           func(c *models.SchedulerQueuesConfig) { c.Task.TotalPartitions = 0 },
			"N not power of 2":  func(c *models.SchedulerQueuesConfig) { c.Task.TotalPartitions = 3 },
			"N above the limit": func(c *models.SchedulerQueuesConfig) { c.Task.TotalPartitions = 8192 },
		} {
			params, _ := newUnitTestRunnerParams(t)
			corrupt(&params.Queues)

			runner, err := work.NewRunner(params)
			assert.Nil(runner, "a runner with %s should not be built", name)
			assert.NotNil(err, "%s should be rejected", name)
		}
	})

	// Case 7: the factory may be left out. That is the production path, so this case runs the
	// real `tasking.NewTaskWorkerReceiver`. It subscribes to the cancel signals once, and asks
	// REDIS for queue handles. `Maybe` for the handles, because how many it takes is `tasking`'s
	// business.
	//
	// The receiver's executors start their goroutines when it is built. The context ends at
	// cleanup, which ends them.
	t.Run("accepts an absent factory", func(t *testing.T) {
		assert := assert.New(t)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		params, mocks := newUnitTestRunnerParams(t)
		params.ParentCtx = ctx
		params.TaskReceiverFactory = nil

		mocks.redis.EXPECT().
			Subscribe(
				mock.Anything,
				unitTestWorkerName+"/cancel",
				[]string{taskingCommon.BuildCancelSignalTopicName(params.Queues.Task.Name)},
			).
			Return(nil, nil).
			Once()
		mocks.redis.EXPECT().
			GetQueueHandle(mock.Anything, mock.Anything).
			Return(mockgoutilsRedis.NewQueue(t), nil).
			Maybe()

		runner, err := work.NewRunner(params)
		assert.Nil(err)
		assert.NotNil(runner)
	})

	// Case 8: a factory that fails stops the build. A Runner holding a nil receiver would panic
	// on Start.
	t.Run("returns a factory failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("redis is unreachable")

		params, mocks := newUnitTestRunnerParams(t)
		expectTaskReceiverBuild(mocks, params).Return(nil, buildFailure)

		runner, err := work.NewRunner(params)
		assert.Nil(runner)
		assert.NotNil(err)
		assert.Contains(err.Error(), buildFailure.Error())

		var runnerErr models.WorkRunnerError
		assert.True(errors.As(err, &runnerErr))
	})
}

/*
TestNewRunnerWiring checks how the fatal callback reaches the Task Engine receiver.

The config and the clients are checked on every build, by expectTaskReceiverBuild.
*/
func TestNewRunnerWiring(t *testing.T) {
	// Case 1: a fatal fault in the engine reaches the caller's callback. The factory mock calls
	// the callback it was handed, and the collector expects that call.
	t.Run("routes a fatal fault to the caller", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestRunnerParams(t)

		fault := errors.New("database is gone")
		faultTime := time.Unix(1_700_000_000, 0).UTC()

		expectTaskReceiverBuild(mocks, params).Run(func(
			_ context.Context,
			_ taskingModel.TaskReceiverConfig,
			_ taskingDB.Client,
			_ goutilsRedis.Client,
			onFatal taskingModel.OnFatalCB,
		) {
			onFatal("unit-test-worker/receiver:unit-test-work-queue", fault, faultTime)
		})
		mocks.callbacks.EXPECT().
			TaskingOnFatal("unit-test-worker/receiver:unit-test-work-queue", fault, faultTime).
			Once()

		runner, err := work.NewRunner(params)
		assert.Nil(err)
		assert.NotNil(runner)
	})

	// Case 2: with no callback, none is passed on, so `tasking` uses its own default.
	t.Run("passes on an absent fatal callback", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestRunnerParams(t)
		params.OnFatal = nil
		expectTaskReceiverBuild(mocks, params)

		runner, err := work.NewRunner(params)
		assert.Nil(err)
		assert.NotNil(runner)
	})
}

// ======================================================================================
// Lifecycle

/*
TestRunnerStart checks the receiver's start up.

Initialize reclaims the executions this worker name held before a restart. It must finish before
the receiver reads its queues, or crash recovery and new work contend over the same executions.
*/
func TestRunnerStart(t *testing.T) {
	// Case 1: the normal path. A step counter checks the order, not only that both ran.
	t.Run("initializes the receiver, then starts it", func(t *testing.T) {
		assert := assert.New(t)

		runner, mocks := newUnitTestRunner(t)

		step := 0
		mocks.receiver.EXPECT().
			Initialize(mock.Anything, nil).
			RunAndReturn(func(context.Context, taskingDB.Database) error {
				step++
				assert.Equal(1, step, "Initialize must run first")
				return nil
			}).
			Once()
		mocks.receiver.EXPECT().
			Start(mock.Anything).
			RunAndReturn(func(context.Context) error {
				step++
				assert.Equal(2, step, "the receiver must start after it is initialized")
				return nil
			}).
			Once()

		assert.Nil(runner.Start(context.Background()))
		assert.Equal(2, step)
	})

	// Case 2: a failed Initialize stops the receiver, and its Start never runs. Start isn't
	// arranged, so reaching it fails the case.
	t.Run("stops the receiver after a failed initialize", func(t *testing.T) {
		assert := assert.New(t)

		runner, mocks := newUnitTestRunner(t)

		initFailure := errors.New("queue buffer is unreadable")
		mocks.receiver.EXPECT().Initialize(mock.Anything, nil).Return(initFailure).Once()
		mocks.receiver.EXPECT().Stop(mock.Anything).Return(nil).Once()

		err := runner.Start(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), initFailure.Error())

		var bootErr models.BootStrapError
		assert.True(errors.As(err, &bootErr))
	})

	// Case 3: a failed Start stops the receiver too. Its queue goroutines may already be running.
	t.Run("stops the receiver after a failed start", func(t *testing.T) {
		assert := assert.New(t)

		runner, mocks := newUnitTestRunner(t)

		startFailure := errors.New("cancel subscription did not start")
		mocks.receiver.EXPECT().Initialize(mock.Anything, nil).Return(nil).Once()
		mocks.receiver.EXPECT().Start(mock.Anything).Return(startFailure).Once()
		mocks.receiver.EXPECT().Stop(mock.Anything).Return(nil).Once()

		err := runner.Start(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), startFailure.Error())

		var bootErr models.BootStrapError
		assert.True(errors.As(err, &bootErr))
	})

	// Case 4: if that stop fails too, both failures are reported. The first says why Start
	// failed, the second that goroutines may be left running.
	t.Run("reports a failed stop along with the cause", func(t *testing.T) {
		assert := assert.New(t)

		runner, mocks := newUnitTestRunner(t)

		startFailure := errors.New("cancel subscription did not start")
		stopFailure := errors.New("receiver threads did not stop")
		mocks.receiver.EXPECT().Initialize(mock.Anything, nil).Return(nil).Once()
		mocks.receiver.EXPECT().Start(mock.Anything).Return(startFailure).Once()
		mocks.receiver.EXPECT().Stop(mock.Anything).Return(stopFailure).Once()

		err := runner.Start(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), startFailure.Error())
		assert.Contains(err.Error(), stopFailure.Error())

		var bootErr models.BootStrapError
		assert.True(errors.As(err, &bootErr))
	})
}

// TestRunnerStop checks that Stop stops the receiver.
func TestRunnerStop(t *testing.T) {
	// Case 1: the normal path.
	t.Run("stops the receiver", func(t *testing.T) {
		assert := assert.New(t)

		runner, mocks := newUnitTestRunner(t)

		mocks.receiver.EXPECT().Stop(mock.Anything).Return(nil).Once()

		assert.Nil(runner.Stop(context.Background()))
	})

	// Case 2: a failed stop is returned.
	t.Run("returns a failed stop", func(t *testing.T) {
		assert := assert.New(t)

		runner, mocks := newUnitTestRunner(t)

		stopFailure := errors.New("receiver threads did not stop")
		mocks.receiver.EXPECT().Stop(mock.Anything).Return(stopFailure).Once()

		err := runner.Stop(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), stopFailure.Error())

		var shutdownErr models.ShutdownError
		assert.True(errors.As(err, &shutdownErr))
	})
}

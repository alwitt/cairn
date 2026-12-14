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
	taskingDB "github.com/alwitt/tasking/db"
	mocktaskingDB "github.com/alwitt/tasking/mocks/db"
	mocktaskingModel "github.com/alwitt/tasking/mocks/models"
	mocktask "github.com/alwitt/tasking/mocks/task"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// Scheduler test harness

// The harness instance settings. i, M and N all differ, so a wiring check can't pass by mixing
// them up.
const (
	unitTestInstanceIndex  = 1
	unitTestTotalInstances = 2
	unitTestTaskPartitions = 8
)

// unitTestSchedulerQueues a valid scheduler queue config.
func unitTestSchedulerQueues() models.SchedulerQueuesConfig {
	return models.SchedulerQueuesConfig{
		Task: models.SchedulerQueueConfig{
			Name: "unit-test-task-scheduler-queue", TotalPartitions: unitTestTaskPartitions,
		},
	}
}

// unitTestWorkSchedulerConfig a valid work config `schedulers` block. The two intervals differ,
// so a wiring check can't pass by swapping them.
func unitTestWorkSchedulerConfig() models.WorkSchedulerConfig {
	return models.WorkSchedulerConfig{
		Enable: true, MaintenanceIntSec: 30, CancellationGraceIntSec: 90,
	}
}

// unitTestTaskQueues one valid Task Engine work queue, with one task.
func unitTestTaskQueues(t *testing.T) []taskingModel.TaskQueueConfig {
	return []taskingModel.TaskQueueConfig{
		{
			Name:           "unit-test-work-queue",
			Workers:        1,
			BufferRequests: 2,
			SupportedTasks: []taskingModel.TaskDefinition{
				{
					TaskName:  "unit-test-task",
					Retry:     taskingModel.RetryParam{InitialDelaySec: 1, MaxRetries: 0},
					Processor: mocktaskingModel.NewTaskExecutionProcessor(t),
				},
			},
		},
	}
}

// unitTestSchedulerMocks the mocks a harness Scheduler is built over.
type unitTestSchedulerMocks struct {
	persistence *mocktaskingDB.Client
	redis       *mockgoutilsRedis.Client
	callbacks   *mocktest.UnitTestCallbackCollector
	scheduler   *mocktask.Scheduler
}

// newUnitTestSchedulerParams a complete, valid set of Scheduler parameters over mocks. The
// factory and the fatal callback both go through the callback collector.
//
// It arranges no factory call. A case that expects a build calls expectTaskSchedulerBuild. In
// every other case, a call to the factory fails the test.
func newUnitTestSchedulerParams(t *testing.T) (work.NewSchedulerParams, *unitTestSchedulerMocks) {
	mocks := &unitTestSchedulerMocks{
		persistence: mocktaskingDB.NewClient(t),
		redis:       mockgoutilsRedis.NewClient(t),
		callbacks:   mocktest.NewUnitTestCallbackCollector(t),
		scheduler:   mocktask.NewScheduler(t),
	}

	params := work.NewSchedulerParams{
		ParentCtx:            context.Background(),
		Queues:               unitTestSchedulerQueues(),
		Config:               unitTestWorkSchedulerConfig(),
		TaskQueues:           unitTestTaskQueues(t),
		InstanceIndex:        unitTestInstanceIndex,
		TotalInstances:       unitTestTotalInstances,
		TaskingPersistence:   mocks.persistence,
		Redis:                mocks.redis,
		OnFatal:              mocks.callbacks.TaskingOnFatal,
		TaskSchedulerFactory: mocks.callbacks.DefineTaskScheduler,
	}

	return params, mocks
}

/*
expectTaskSchedulerBuild arrange one factory call, with the exact arguments the parameters should
produce. It returns the factory's mock scheduler.

So every build also checks the wiring: a value in the wrong field doesn't match, and the call
fails the test. Funcs can't be compared, so for OnFatal it checks only that a callback is passed
when the parameters have one, and that none is passed when they don't.

	@param mocks *unitTestSchedulerMocks - the harness mocks
	@param params work.NewSchedulerParams - the parameters the Scheduler is built from
	@returns the arranged call, for a case to add to
*/
func expectTaskSchedulerBuild(
	mocks *unitTestSchedulerMocks, params work.NewSchedulerParams,
) *mocktest.UnitTestCallbackCollector_DefineTaskScheduler_Call {
	// testify refuses a func as an expected argument, even a nil one, so both go through a
	// matcher.
	wantOnFatal := params.OnFatal != nil
	onFatal := mock.MatchedBy(func(cb taskingModel.OnFatalCB) bool {
		return (cb != nil) == wantOnFatal
	})

	call := mocks.callbacks.EXPECT().
		DefineTaskScheduler(
			mock.Anything,
			taskingModel.TaskSchedulerConfig{
				MaintenanceTimerIntSecs:  params.Config.MaintenanceIntSec,
				CancellationGraceIntSecs: params.Config.CancellationGraceIntSec,
				SchedulerQueue:           params.Queues.Task.Name,
				TaskQueues:               params.TaskQueues,
				TotalPartitions:          params.Queues.Task.TotalPartitions,
				TotalInstances:           params.TotalInstances,
			},
			params.InstanceIndex,
			mocks.persistence,
			mocks.redis,
			onFatal,
		).
		Return(mocks.scheduler, nil)
	call.Once()

	return call
}

// newUnitTestScheduler build a Scheduler over the harness parameters, and check it was accepted.
func newUnitTestScheduler(t *testing.T) (work.Scheduler, *unitTestSchedulerMocks) {
	assert := assert.New(t)

	params, mocks := newUnitTestSchedulerParams(t)
	expectTaskSchedulerBuild(mocks, params)

	scheduler, err := work.NewScheduler(params)
	assert.Nil(err)
	assert.NotNil(scheduler)

	return scheduler, mocks
}

// ======================================================================================
// Construction

/*
TestNewScheduler checks that a Scheduler refuses parameters it can't work with.

A bad instance setting is the one to watch. Two schedulers that both own a partition, or a
partition nobody owns, give no error at runtime: tasks just stall.
*/
func TestNewScheduler(t *testing.T) {
	// Case 1: the normal path. The other cases change one thing from it.
	t.Run("builds over complete parameters", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestSchedulerParams(t)
		expectTaskSchedulerBuild(mocks, params)

		scheduler, err := work.NewScheduler(params)
		assert.Nil(err)
		assert.NotNil(scheduler)
	})

	// Case 2: each dependency the Scheduler can't do without, dropped one at a time.
	t.Run("rejects a missing dependency", func(t *testing.T) {
		assert := assert.New(t)

		for name, drop := range map[string]func(*work.NewSchedulerParams){
			"parent context": func(p *work.NewSchedulerParams) { p.ParentCtx = nil },
			"persistence":    func(p *work.NewSchedulerParams) { p.TaskingPersistence = nil },
			"redis":          func(p *work.NewSchedulerParams) { p.Redis = nil },
		} {
			params, _ := newUnitTestSchedulerParams(t)
			drop(&params)

			scheduler, err := work.NewScheduler(params)
			assert.Nil(scheduler, "a scheduler missing its %s should not be built", name)
			assert.NotNil(err, "a missing %s should be rejected", name)
		}
	})

	// Case 3: with no work queue, the scheduler can dispatch nothing.
	t.Run("rejects an empty work queue list", func(t *testing.T) {
		assert := assert.New(t)

		for name, queues := range map[string][]taskingModel.TaskQueueConfig{
			"nil list":   nil,
			"empty list": {},
		} {
			params, _ := newUnitTestSchedulerParams(t)
			params.TaskQueues = queues

			scheduler, err := work.NewScheduler(params)
			assert.Nil(scheduler, "a scheduler with a %s should not be built", name)
			assert.NotNil(err, "a %s should be rejected", name)
		}
	})

	// Case 4: the scheduler queue, and N.
	t.Run("rejects an invalid scheduler queue config", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*models.SchedulerQueuesConfig){
			"empty name":        func(c *models.SchedulerQueuesConfig) { c.Task.Name = "" },
			"name charset":      func(c *models.SchedulerQueuesConfig) { c.Task.Name = "not a name" },
			"N unset":           func(c *models.SchedulerQueuesConfig) { c.Task.TotalPartitions = 0 },
			"N not power of 2":  func(c *models.SchedulerQueuesConfig) { c.Task.TotalPartitions = 3 },
			"N above the limit": func(c *models.SchedulerQueuesConfig) { c.Task.TotalPartitions = 8192 },
		} {
			params, _ := newUnitTestSchedulerParams(t)
			corrupt(&params.Queues)

			scheduler, err := work.NewScheduler(params)
			assert.Nil(scheduler, "a scheduler with %s should not be built", name)
			assert.NotNil(err, "%s should be rejected", name)
		}
	})

	// Case 5: `tasking` refuses intervals below 10 seconds. cairn rejects them first, against
	// the work config's own field names.
	t.Run("rejects an invalid scheduler config", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*models.WorkSchedulerConfig){
			"maintenance interval below floor": func(c *models.WorkSchedulerConfig) {
				c.MaintenanceIntSec = 9
			},
			"maintenance interval unset": func(c *models.WorkSchedulerConfig) {
				c.MaintenanceIntSec = 0
			},
			"cancellation grace below floor": func(c *models.WorkSchedulerConfig) {
				c.CancellationGraceIntSec = 9
			},
		} {
			params, _ := newUnitTestSchedulerParams(t)
			corrupt(&params.Config)

			scheduler, err := work.NewScheduler(params)
			assert.Nil(scheduler, "a scheduler with %s should not be built", name)
			assert.NotNil(err, "%s should be rejected", name)
		}
	})

	// Case 6: i and M. No factory call is arranged, so reaching the factory fails the case. Only
	// cairn's own checks can reject these.
	t.Run("rejects an instance setting out of range", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*work.NewSchedulerParams){
			"M unset":    func(p *work.NewSchedulerParams) { p.TotalInstances = 0 },
			"M negative": func(p *work.NewSchedulerParams) { p.TotalInstances = -1 },
			"i negative": func(p *work.NewSchedulerParams) { p.InstanceIndex = -1 },
			"i equal to M": func(p *work.NewSchedulerParams) {
				p.InstanceIndex = unitTestTotalInstances
			},
			"i above M": func(p *work.NewSchedulerParams) {
				p.InstanceIndex = unitTestTotalInstances + 1
			},
			"M above N": func(p *work.NewSchedulerParams) {
				p.InstanceIndex = 0
				p.TotalInstances = unitTestTaskPartitions + 1
			},
		} {
			params, _ := newUnitTestSchedulerParams(t)
			corrupt(&params)

			scheduler, err := work.NewScheduler(params)
			assert.Nil(scheduler, "a scheduler with %s should not be built", name)
			assert.NotNil(err, "%s should be rejected", name)
		}
	})

	// Case 7: the edges of the instance range are allowed.
	t.Run("accepts the edges of the instance range", func(t *testing.T) {
		assert := assert.New(t)

		type instanceSetting struct{ index, total, partitions int }
		for name, setting := range map[string]instanceSetting{
			"single instance":    {0, 1, unitTestTaskPartitions},
			"single partition":   {0, 1, 1},
			"first of M below N": {0, unitTestTotalInstances, unitTestTaskPartitions},
			"last of M below N": {
				unitTestTotalInstances - 1, unitTestTotalInstances, unitTestTaskPartitions,
			},
			"last of M equal to N": {
				unitTestTaskPartitions - 1, unitTestTaskPartitions, unitTestTaskPartitions,
			},
		} {
			params, mocks := newUnitTestSchedulerParams(t)
			params.InstanceIndex = setting.index
			params.TotalInstances = setting.total
			params.Queues.Task.TotalPartitions = setting.partitions
			expectTaskSchedulerBuild(mocks, params)

			scheduler, err := work.NewScheduler(params)
			assert.Nil(err, "%s should be accepted", name)
			assert.NotNil(scheduler, "a scheduler with %s should be built", name)
		}
	})

	// Case 8: the factory may be left out. That is the production path, so this case runs the
	// real `tasking.NewTaskScheduler`. It asks REDIS for queue handles. `Maybe`, because how
	// many it takes is `tasking`'s business.
	t.Run("accepts an absent factory", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestSchedulerParams(t)
		params.TaskSchedulerFactory = nil

		mocks.redis.EXPECT().
			GetQueueHandle(mock.Anything, mock.Anything).
			Return(mockgoutilsRedis.NewQueue(t), nil).
			Maybe()

		scheduler, err := work.NewScheduler(params)
		assert.Nil(err)
		assert.NotNil(scheduler)
	})

	// Case 9: a factory that fails stops the build. A Scheduler holding a nil engine scheduler
	// would panic on Start.
	t.Run("returns a factory failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("redis is unreachable")

		params, mocks := newUnitTestSchedulerParams(t)
		expectTaskSchedulerBuild(mocks, params).Return(nil, buildFailure)

		scheduler, err := work.NewScheduler(params)
		assert.Nil(scheduler)
		assert.NotNil(err)
		assert.Contains(err.Error(), buildFailure.Error())

		var schedulerErr models.WorkSchedulerError
		assert.True(errors.As(err, &schedulerErr))
	})
}

/*
TestNewSchedulerWiring checks how the fatal callback reaches the Task Engine scheduler.

The config, the index and the clients are checked on every build, by expectTaskSchedulerBuild.
A wrong value there gives no error at runtime. A scheduler with the wrong N reads queues nobody
sends to. One with the wrong index runs another instance's partitions.
*/
func TestNewSchedulerWiring(t *testing.T) {
	// Case 1: a fatal fault in the engine reaches the caller's callback. The factory mock calls
	// the callback it was handed, and the collector expects that call.
	t.Run("routes a fatal fault to the caller", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestSchedulerParams(t)

		fault := errors.New("database is gone")
		faultTime := time.Unix(1_700_000_000, 0).UTC()

		expectTaskSchedulerBuild(mocks, params).Run(func(
			_ context.Context,
			_ taskingModel.TaskSchedulerConfig,
			_ int,
			_ taskingDB.Client,
			_ goutilsRedis.Client,
			onFatal taskingModel.OnFatalCB,
		) {
			onFatal("task-scheduler-p1", fault, faultTime)
		})
		mocks.callbacks.EXPECT().TaskingOnFatal("task-scheduler-p1", fault, faultTime).Once()

		scheduler, err := work.NewScheduler(params)
		assert.Nil(err)
		assert.NotNil(scheduler)
	})

	// Case 2: with no callback, none is passed on, so `tasking` uses its own default.
	t.Run("passes on an absent fatal callback", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestSchedulerParams(t)
		params.OnFatal = nil
		expectTaskSchedulerBuild(mocks, params)

		scheduler, err := work.NewScheduler(params)
		assert.Nil(err)
		assert.NotNil(scheduler)
	})
}

// ======================================================================================
// Lifecycle

// TestSchedulerStart checks that Start starts the engine scheduler.
func TestSchedulerStart(t *testing.T) {
	// Case 1: the normal path.
	t.Run("starts the Task Engine scheduler", func(t *testing.T) {
		assert := assert.New(t)

		scheduler, mocks := newUnitTestScheduler(t)

		mocks.scheduler.EXPECT().Start(mock.Anything).Return(nil).Once()

		assert.Nil(scheduler.Start(context.Background()))
	})

	// Case 2: a failed start is returned. The caller stops the worker's startup on it.
	t.Run("returns a failed start", func(t *testing.T) {
		assert := assert.New(t)

		scheduler, mocks := newUnitTestScheduler(t)

		startFailure := errors.New("buffer recovery failed")
		mocks.scheduler.EXPECT().Start(mock.Anything).Return(startFailure).Once()

		err := scheduler.Start(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), startFailure.Error())

		var bootErr models.BootStrapError
		assert.True(errors.As(err, &bootErr))
	})
}

// TestSchedulerStop checks that Stop stops the engine scheduler.
func TestSchedulerStop(t *testing.T) {
	// Case 1: the normal path.
	t.Run("stops the Task Engine scheduler", func(t *testing.T) {
		assert := assert.New(t)

		scheduler, mocks := newUnitTestScheduler(t)

		mocks.scheduler.EXPECT().Stop(mock.Anything).Return(nil).Once()

		assert.Nil(scheduler.Stop(context.Background()))
	})

	// Case 2: a failed stop is returned.
	t.Run("returns a failed stop", func(t *testing.T) {
		assert := assert.New(t)

		scheduler, mocks := newUnitTestScheduler(t)

		stopFailure := errors.New("partition did not stop in time")
		mocks.scheduler.EXPECT().Stop(mock.Anything).Return(stopFailure).Once()

		err := scheduler.Stop(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), stopFailure.Error())

		var shutdownErr models.ShutdownError
		assert.True(errors.As(err, &shutdownErr))
	})
}

package work_test

import (
	"context"
	"errors"
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	mockgoutilsRedis "github.com/alwitt/goutils/mocks/redis"
	taskingCommon "github.com/alwitt/tasking/common"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// Task queue list test harness

// unitTestTaskingQueues a valid common config queue block, with a maintenance work queue. The
// retry values all differ, so a conversion check can't pass by mixing them up.
func unitTestTaskingQueues() models.TaskingQueuesConfig {
	maxDelaySec := 120
	return models.TaskingQueuesConfig{
		Scheduler: unitTestSchedulerQueues(),
		Runner: map[models.TaskTypeENUM]models.TaskEngineQueueParam{
			models.TaskTypeMaintenance: {
				Name: "unit-test-maintenance-queue",
				Retry: models.TaskEngineRetryParam{
					InitialDelaySec: 5, MaxRetries: 3, MaxDelaySec: &maxDelaySec,
				},
			},
		},
	}
}

// ======================================================================================
// DefineSchedulerTaskQueues

/*
TestDefineSchedulerTaskQueues checks the scheduler's work queue list, built from the common config.

The scheduler sends each task to the queue listed for its name. A type missing from the list, or
listed under the wrong queue, gives no error: its tasks are never run.
*/
func TestDefineSchedulerTaskQueues(t *testing.T) {
	// Case 1: every task type has a task name. A type without one can't be routed.
	t.Run("names every task type", func(t *testing.T) {
		assert := assert.New(t)

		queues := unitTestTaskingQueues()
		queues.Runner = map[models.TaskTypeENUM]models.TaskEngineQueueParam{}
		for _, taskType := range models.TaskTypeENUM("").Values() {
			queues.Runner[taskType] = models.TaskEngineQueueParam{
				Name:  "unit-test-" + string(taskType) + "-queue",
				Retry: models.TaskEngineRetryParam{InitialDelaySec: 1},
			}
		}

		taskQueues, err := work.DefineSchedulerTaskQueues(queues)
		assert.Nil(err)
		assert.Len(taskQueues, len(queues.Runner))

		// Task names must be unique across the list, or `tasking` rejects it.
		seen := map[string]bool{}
		for _, queue := range taskQueues {
			assert.Len(queue.SupportedTasks, 1)
			taskName := queue.SupportedTasks[0].TaskName
			assert.NotEmpty(taskName, "queue %s has no task name", queue.Name)
			assert.False(seen[taskName], "task name %s is used twice", taskName)
			seen[taskName] = true
		}
	})

	// Case 2: the maintenance queue, field by field.
	t.Run("builds the queue from the config", func(t *testing.T) {
		assert := assert.New(t)

		taskQueues, err := work.DefineSchedulerTaskQueues(unitTestTaskingQueues())
		assert.Nil(err)
		assert.Len(taskQueues, 1)

		queue := taskQueues[0]
		assert.Equal("unit-test-maintenance-queue", queue.Name)
		assert.Equal(1, queue.Workers)
		assert.Equal(1, queue.BufferRequests)

		assert.Len(queue.SupportedTasks, 1)
		task := queue.SupportedTasks[0]
		assert.Equal("perform-maintenance", task.TaskName)
		maxDelaySec := 120
		assert.Equal(
			taskingModel.RetryParam{InitialDelaySec: 5, MaxRetries: 3, MaxDelaySec: &maxDelaySec},
			task.Retry,
		)
		assert.NotNil(task.Processor)
	})

	// Case 3: a config `tasking` or cairn would refuse.
	t.Run("rejects an invalid config", func(t *testing.T) {
		assert := assert.New(t)

		zeroDelay := 0
		for name, corrupt := range map[string]func(*models.TaskingQueuesConfig){
			"no work queues": func(c *models.TaskingQueuesConfig) {
				c.Runner = map[models.TaskTypeENUM]models.TaskEngineQueueParam{}
			},
			"unknown type": func(c *models.TaskingQueuesConfig) {
				c.Runner["unknown"] = c.Runner[models.TaskTypeMaintenance]
			},
			"queue name chars": func(c *models.TaskingQueuesConfig) {
				queue := c.Runner[models.TaskTypeMaintenance]
				queue.Name = "not a name"
				c.Runner[models.TaskTypeMaintenance] = queue
			},
			"initial delay of 0": func(c *models.TaskingQueuesConfig) {
				queue := c.Runner[models.TaskTypeMaintenance]
				queue.Retry.InitialDelaySec = 0
				c.Runner[models.TaskTypeMaintenance] = queue
			},
			"retries below -1": func(c *models.TaskingQueuesConfig) {
				queue := c.Runner[models.TaskTypeMaintenance]
				queue.Retry.MaxRetries = -2
				c.Runner[models.TaskTypeMaintenance] = queue
			},
			"max delay of 0": func(c *models.TaskingQueuesConfig) {
				queue := c.Runner[models.TaskTypeMaintenance]
				queue.Retry.MaxDelaySec = &zeroDelay
				c.Runner[models.TaskTypeMaintenance] = queue
			},
			"bad partition count": func(c *models.TaskingQueuesConfig) {
				c.Scheduler.Task.TotalPartitions = 3
			},
		} {
			queues := unitTestTaskingQueues()
			corrupt(&queues)

			taskQueues, err := work.DefineSchedulerTaskQueues(queues)
			assert.Nil(taskQueues, "%s should give no list", name)
			assert.NotNil(err, "%s should be rejected", name)
		}
	})

	// Case 4: `tasking` accepts the list. This runs the real `tasking.NewTaskScheduler`, which
	// checks each queue and task definition, including that a processor is set.
	t.Run("builds a scheduler that tasking accepts", func(t *testing.T) {
		assert := assert.New(t)

		taskQueues, err := work.DefineSchedulerTaskQueues(unitTestTaskingQueues())
		assert.Nil(err)

		params, mocks := newUnitTestSchedulerParams(t)
		params.TaskQueues = taskQueues
		params.TaskSchedulerFactory = nil

		mocks.redis.EXPECT().
			GetQueueHandle(mock.Anything, mock.Anything).
			Return(mockgoutilsRedis.NewQueue(t), nil).
			Maybe()

		scheduler, err := work.NewScheduler(params)
		assert.Nil(err)
		assert.NotNil(scheduler)
	})
}

// TestRouteOnlyProcessor checks that the stub processor fails an execution if it ever runs.
func TestRouteOnlyProcessor(t *testing.T) {
	// Case 1: running it is a wiring fault, so it fails without a retry.
	t.Run("fails the execution without a retry", func(t *testing.T) {
		assert := assert.New(t)

		taskQueues, err := work.DefineSchedulerTaskQueues(unitTestTaskingQueues())
		assert.Nil(err)
		processor := taskQueues[0].SupportedTasks[0].Processor

		err = processor.ProcessTaskExecution(
			context.Background(),
			taskingModel.Task{ID: "unit-test-task"},
			taskingModel.TaskExecution{ID: "unit-test-execution"},
		)
		assert.NotNil(err)
		assert.Contains(err.Error(), string(models.TaskTypeMaintenance))

		var nonRecoverable taskingModel.NonRecoverableError
		assert.True(errors.As(err, &nonRecoverable))
	})
}

// ======================================================================================
// Runner task queue list test harness

// unitTestWorkRunnerConfig a valid work config `tasks` block that supports maintenance. Its worker
// count differs from maintenance's buffer length, so a check can't pass by mixing them up.
func unitTestWorkRunnerConfig() models.WorkRunnerConfig {
	return models.WorkRunnerConfig{
		Enable: true,
		Supported: []models.WorkTaskConfig{
			{Type: models.TaskTypeMaintenance, Workers: 3},
		},
	}
}

// unitTestProcessor a processor that does nothing. It has a field so that two of them are never
// the same pointer, which lets a check tell which factory's processor reached the list.
type unitTestProcessor struct {
	// taskType the task type whose factory built it
	taskType models.TaskTypeENUM
}

// ProcessTaskExecution do nothing
func (p *unitTestProcessor) ProcessTaskExecution(
	_ context.Context, _ taskingModel.Task, _ taskingModel.TaskExecution,
) error {
	return nil
}

// unitTestProcessorFactories a processor factory for each task type, and what each one built.
type unitTestProcessorFactories struct {
	// factories the map handed to DefineRunnerTaskQueues
	factories map[models.TaskTypeENUM]work.TaskProcessorFactory

	// built the processors each factory built, one per call
	built map[models.TaskTypeENUM][]*unitTestProcessor
}

/*
newUnitTestProcessorFactories a factory for each given task type. Each call builds a new
unitTestProcessor and records it.

	@param taskTypes ...models.TaskTypeENUM - the task types to give a factory
	@returns the factories
*/
func newUnitTestProcessorFactories(
	taskTypes ...models.TaskTypeENUM,
) *unitTestProcessorFactories {
	result := &unitTestProcessorFactories{
		factories: map[models.TaskTypeENUM]work.TaskProcessorFactory{},
		built:     map[models.TaskTypeENUM][]*unitTestProcessor{},
	}
	for _, taskType := range taskTypes {
		result.factories[taskType] = func() (taskingModel.TaskExecutionProcessor, error) {
			processor := &unitTestProcessor{taskType: taskType}
			result.built[taskType] = append(result.built[taskType], processor)
			return processor, nil
		}
	}
	return result
}

// calls how many times the factories were called, all together
func (f *unitTestProcessorFactories) calls() int {
	total := 0
	for _, processors := range f.built {
		total += len(processors)
	}
	return total
}

// ======================================================================================
// DefineRunnerTaskQueues

/*
TestDefineRunnerTaskQueues checks the runner's work queue list, built from the common config, the
work config, and the processor factories.

A factory may connect to a database, so it must run only for a type this worker runs, and only
once the config is known to be good.
*/
func TestDefineRunnerTaskQueues(t *testing.T) {
	// Case 1: the maintenance queue, field by field.
	t.Run("builds the queue from both configs", func(t *testing.T) {
		assert := assert.New(t)

		factories := newUnitTestProcessorFactories(models.TaskTypeMaintenance)

		taskQueues, err := work.DefineRunnerTaskQueues(
			unitTestTaskingQueues(), unitTestWorkRunnerConfig(), factories.factories,
		)
		assert.Nil(err)
		assert.Len(taskQueues, 1)

		queue := taskQueues[0]
		assert.Equal("unit-test-maintenance-queue", queue.Name)
		assert.Equal(3, queue.Workers)
		assert.Equal(2, queue.BufferRequests)

		assert.Len(queue.SupportedTasks, 1)
		task := queue.SupportedTasks[0]
		assert.Equal("perform-maintenance", task.TaskName)
		maxDelaySec := 120
		assert.Equal(
			taskingModel.RetryParam{InitialDelaySec: 5, MaxRetries: 3, MaxDelaySec: &maxDelaySec},
			task.Retry,
		)

		assert.Len(factories.built[models.TaskTypeMaintenance], 1)
		assert.Same(factories.built[models.TaskTypeMaintenance][0], task.Processor)
	})

	// Case 2: a worker builds only the processors it runs.
	t.Run("calls only the factories of supported types", func(t *testing.T) {
		assert := assert.New(t)

		const unsupported = models.TaskTypeENUM("unsupported")
		factories := newUnitTestProcessorFactories(models.TaskTypeMaintenance, unsupported)

		taskQueues, err := work.DefineRunnerTaskQueues(
			unitTestTaskingQueues(), unitTestWorkRunnerConfig(), factories.factories,
		)
		assert.Nil(err)
		assert.Len(taskQueues, 1)

		assert.Len(factories.built[models.TaskTypeMaintenance], 1)
		assert.Empty(factories.built[unsupported])
	})

	// Case 3: a config `tasking` or cairn would refuse. No factory runs.
	t.Run("rejects a bad config without building anything", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(
			*models.TaskingQueuesConfig, *models.WorkRunnerConfig, *unitTestProcessorFactories,
		){
			"no supported types": func(
				_ *models.TaskingQueuesConfig, r *models.WorkRunnerConfig, _ *unitTestProcessorFactories,
			) {
				r.Supported = nil
			},
			"unknown type": func(
				_ *models.TaskingQueuesConfig, r *models.WorkRunnerConfig, _ *unitTestProcessorFactories,
			) {
				r.Supported[0].Type = "unknown"
			},
			"no workers": func(
				_ *models.TaskingQueuesConfig, r *models.WorkRunnerConfig, _ *unitTestProcessorFactories,
			) {
				r.Supported[0].Workers = 0
			},
			"a type listed twice": func(
				_ *models.TaskingQueuesConfig, r *models.WorkRunnerConfig, _ *unitTestProcessorFactories,
			) {
				r.Supported = append(r.Supported, r.Supported[0])
			},
			"a type with no work queue": func(
				q *models.TaskingQueuesConfig, _ *models.WorkRunnerConfig, _ *unitTestProcessorFactories,
			) {
				delete(q.Runner, models.TaskTypeMaintenance)
			},
			"bad partition count": func(
				q *models.TaskingQueuesConfig, _ *models.WorkRunnerConfig, _ *unitTestProcessorFactories,
			) {
				q.Scheduler.Task.TotalPartitions = 3
			},
			"no factory": func(
				_ *models.TaskingQueuesConfig, _ *models.WorkRunnerConfig, f *unitTestProcessorFactories,
			) {
				delete(f.factories, models.TaskTypeMaintenance)
			},
			"a nil factory": func(
				_ *models.TaskingQueuesConfig, _ *models.WorkRunnerConfig, f *unitTestProcessorFactories,
			) {
				f.factories[models.TaskTypeMaintenance] = nil
			},
		} {
			queues := unitTestTaskingQueues()
			runner := unitTestWorkRunnerConfig()
			factories := newUnitTestProcessorFactories(models.TaskTypeMaintenance)
			corrupt(&queues, &runner, factories)

			taskQueues, err := work.DefineRunnerTaskQueues(queues, runner, factories.factories)
			assert.Nil(taskQueues, "%s should give no list", name)
			assert.NotNil(err, "%s should be rejected", name)
			assert.Zero(factories.calls(), "%s should build no processor", name)
		}
	})

	// Case 4: a factory that fails stops the build, and its error is kept.
	t.Run("returns a factory failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("postgres is unreachable")
		factories := map[models.TaskTypeENUM]work.TaskProcessorFactory{
			models.TaskTypeMaintenance: func() (taskingModel.TaskExecutionProcessor, error) {
				return nil, buildFailure
			},
		}

		taskQueues, err := work.DefineRunnerTaskQueues(
			unitTestTaskingQueues(), unitTestWorkRunnerConfig(), factories,
		)
		assert.Nil(taskQueues)
		assert.NotNil(err)

		var runnerErr models.WorkRunnerError
		assert.True(errors.As(err, &runnerErr))
		assert.ErrorIs(err, buildFailure)
		assert.Contains(err.Error(), string(models.TaskTypeMaintenance))
	})

	// Case 5: a factory that gives no processor. `tasking` would refuse the list later, with an
	// error that doesn't name the factory.
	t.Run("rejects a nil processor", func(t *testing.T) {
		assert := assert.New(t)

		factories := map[models.TaskTypeENUM]work.TaskProcessorFactory{
			models.TaskTypeMaintenance: func() (taskingModel.TaskExecutionProcessor, error) {
				return nil, nil
			},
		}

		taskQueues, err := work.DefineRunnerTaskQueues(
			unitTestTaskingQueues(), unitTestWorkRunnerConfig(), factories,
		)
		assert.Nil(taskQueues)

		var runnerErr models.WorkRunnerError
		assert.True(errors.As(err, &runnerErr))
	})

	// Case 6: every task type has a code definition. A type without one can't run.
	t.Run("defines every task type", func(t *testing.T) {
		assert := assert.New(t)

		allTypes := models.TaskTypeENUM("").Values()

		queues := unitTestTaskingQueues()
		queues.Runner = map[models.TaskTypeENUM]models.TaskEngineQueueParam{}
		runner := models.WorkRunnerConfig{Enable: true}
		for _, taskType := range allTypes {
			queues.Runner[taskType] = models.TaskEngineQueueParam{
				Name:  "unit-test-" + string(taskType) + "-queue",
				Retry: models.TaskEngineRetryParam{InitialDelaySec: 1},
			}
			runner.Supported = append(
				runner.Supported, models.WorkTaskConfig{Type: taskType, Workers: 1},
			)
		}
		factories := newUnitTestProcessorFactories(allTypes...)

		taskQueues, err := work.DefineRunnerTaskQueues(queues, runner, factories.factories)
		assert.Nil(err)
		assert.Len(taskQueues, len(allTypes))

		// Task names must be unique across the list, or `tasking` rejects it.
		seen := map[string]bool{}
		for _, queue := range taskQueues {
			assert.GreaterOrEqual(queue.BufferRequests, 1, "queue %s has no buffer", queue.Name)
			assert.Len(queue.SupportedTasks, 1)
			taskName := queue.SupportedTasks[0].TaskName
			assert.NotEmpty(taskName, "queue %s has no task name", queue.Name)
			assert.False(seen[taskName], "task name %s is used twice", taskName)
			seen[taskName] = true
		}
	})

	// Case 7: `tasking` and NewRunner accept the list. This runs the real
	// `tasking.NewTaskWorkerReceiver`, which checks each queue and task definition. The receiver's
	// executors start their goroutines when it is built, and the context ends them at cleanup.
	t.Run("builds a runner that tasking accepts", func(t *testing.T) {
		assert := assert.New(t)

		factories := newUnitTestProcessorFactories(models.TaskTypeMaintenance)
		taskQueues, err := work.DefineRunnerTaskQueues(
			unitTestTaskingQueues(), unitTestWorkRunnerConfig(), factories.factories,
		)
		assert.Nil(err)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		params, mocks := newUnitTestRunnerParams(t)
		params.ParentCtx = ctx
		params.TaskQueues = taskQueues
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
}

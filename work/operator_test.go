package work_test

import (
	"context"
	"errors"
	"testing"
	"time"

	mockwork "github.com/alwitt/cairn/mocks/work"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	mockgoutilsRedis "github.com/alwitt/goutils/mocks/redis"
	goutilsRedis "github.com/alwitt/goutils/redis"
	taskingDB "github.com/alwitt/tasking/db"
	mocktaskingDB "github.com/alwitt/tasking/mocks/db"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// Operator test harness

// unitTestOperatorWorkerName the harness `--worker-name`
const unitTestOperatorWorkerName = "unit-test-operator-worker"

// The names the harness records events under.
const (
	unitTestPartRunner    = "runner"
	unitTestPartScheduler = "scheduler"
	unitTestPartTrigger   = "trigger"
	unitTestPartCleanup   = "cleanup"
)

// unitTestOperatorConfigs a common config for the Operator. The Task Engine DB and REDIS settings
// are only passed to the factories, so a wiring check can find them.
func unitTestOperatorConfigs() models.ApplicationConfig {
	configs := unitTestMaintenanceAppConfig()
	configs.Persistence.SQL.TaskEngine = models.PostgresConfig{
		Host: "unit-test-tasking-db", Port: 5433, Database: "tasking", User: "tasking",
	}
	configs.Persistence.Redis = models.RedisConnectionConfig{
		Host: "unit-test-redis", Port: 6379, DBNumber: 2,
	}
	configs.TaskEngine.Queues = unitTestTaskingQueues()
	return configs
}

// unitTestOperatorWorkConfig a work config with all three parts on.
func unitTestOperatorWorkConfig() models.WorkConfig {
	return models.WorkConfig{
		Schedulers: unitTestWorkSchedulerConfig(),
		Timers:     unitTestWorkTriggerConfig(),
		Tasks:      unitTestWorkRunnerConfig(),
	}
}

// unitTestOperatorMocks the mocks a harness Operator is built over, and what each factory got.
type unitTestOperatorMocks struct {
	persistence *mocktaskingDB.Client
	redis       *mockgoutilsRedis.Client
	client      *mockwork.Client
	trigger     *mockwork.PeriodicTrigger
	scheduler   *mockwork.Scheduler
	runner      *mockwork.Runner
	processor   *unitTestProcessor

	// What each factory got. nil until the factory is called.
	persistenceConfig *models.PostgresConfig
	redisConfig       *goutilsRedis.ConnectionConfig
	clientParams      *work.NewClientParams
	triggerParams     *work.NewPeriodicTriggerParams
	schedulerParams   *work.NewSchedulerParams
	runnerParams      *work.NewRunnerParams

	// processorBuilds how many times the processor builder ran
	processorBuilds int

	// fatalReports the faults the harness fatal callback got, by reporter
	fatalReports []string

	// events the Start, Stop and cleanup calls, in order
	events []string
}

/*
newUnitTestOperatorParams a complete, valid set of Operator parameters over mocks, with all three
parts on.

Every factory records what it got and returns its mock. The processor builder returns the
harness processor, and a cleanup that records an event. No Start or Stop is arranged.
*/
func newUnitTestOperatorParams(t *testing.T) (work.NewOperatorParams, *unitTestOperatorMocks) {
	mocks := &unitTestOperatorMocks{
		persistence: mocktaskingDB.NewClient(t),
		redis:       mockgoutilsRedis.NewClient(t),
		client:      mockwork.NewClient(t),
		trigger:     mockwork.NewPeriodicTrigger(t),
		scheduler:   mockwork.NewScheduler(t),
		runner:      mockwork.NewRunner(t),
		processor:   &unitTestProcessor{taskType: models.TaskTypeMaintenance},
	}

	params := work.NewOperatorParams{
		ParentCtx:      context.Background(),
		Configs:        unitTestOperatorConfigs(),
		Work:           unitTestOperatorWorkConfig(),
		WorkerName:     unitTestOperatorWorkerName,
		InstanceIndex:  unitTestInstanceIndex,
		TotalInstances: unitTestTotalInstances,
		OnFatal: func(reporter string, _ error, _ time.Time) {
			mocks.fatalReports = append(mocks.fatalReports, reporter)
		},
		Factories: work.OperatorFactories{
			TaskingPersistence: func(config models.PostgresConfig) (taskingDB.Client, error) {
				mocks.persistenceConfig = &config
				return mocks.persistence, nil
			},
			Redis: func(
				_ context.Context, config goutilsRedis.ConnectionConfig,
			) (goutilsRedis.Client, error) {
				mocks.redisConfig = &config
				return mocks.redis, nil
			},
			Client: func(params work.NewClientParams) (work.Client, error) {
				mocks.clientParams = &params
				return mocks.client, nil
			},
			Trigger: func(params work.NewPeriodicTriggerParams) (work.PeriodicTrigger, error) {
				mocks.triggerParams = &params
				return mocks.trigger, nil
			},
			Scheduler: func(params work.NewSchedulerParams) (work.Scheduler, error) {
				mocks.schedulerParams = &params
				return mocks.scheduler, nil
			},
			Runner: func(params work.NewRunnerParams) (work.Runner, error) {
				mocks.runnerParams = &params
				return mocks.runner, nil
			},
			Processors: map[models.TaskTypeENUM]work.ProcessorBuilder{
				models.TaskTypeMaintenance: func(
					_ context.Context, _ models.ApplicationConfig,
				) (taskingModel.TaskExecutionProcessor, func(context.Context) error, error) {
					mocks.processorBuilds++
					return mocks.processor, func(context.Context) error {
						mocks.events = append(mocks.events, unitTestPartCleanup)
						return nil
					}, nil
				},
			},
		},
	}

	return params, mocks
}

// newUnitTestOperator build an Operator over the harness parameters, and check it was accepted.
func newUnitTestOperator(t *testing.T) (work.Operator, *unitTestOperatorMocks) {
	assert := assert.New(t)

	params, mocks := newUnitTestOperatorParams(t)
	operator, err := work.NewOperator(params)
	assert.Nil(err)
	assert.NotNil(operator)

	return operator, mocks
}

// expectStart arrange one Start call on a part. It records an event, and returns result.
func (m *unitTestOperatorMocks) expectStart(part string, result error) {
	record := func(context.Context) error {
		m.events = append(m.events, part+" start")
		return result
	}
	switch part {
	case unitTestPartRunner:
		m.runner.EXPECT().Start(mock.Anything).RunAndReturn(record).Once()
	case unitTestPartScheduler:
		m.scheduler.EXPECT().Start(mock.Anything).RunAndReturn(record).Once()
	case unitTestPartTrigger:
		m.trigger.EXPECT().Start(mock.Anything).RunAndReturn(record).Once()
	}
}

// expectStop arrange one Stop call on a part. It records an event, and returns result.
func (m *unitTestOperatorMocks) expectStop(part string, result error) {
	record := func(context.Context) error {
		m.events = append(m.events, part+" stop")
		return result
	}
	switch part {
	case unitTestPartRunner:
		m.runner.EXPECT().Stop(mock.Anything).RunAndReturn(record).Once()
	case unitTestPartScheduler:
		m.scheduler.EXPECT().Stop(mock.Anything).RunAndReturn(record).Once()
	case unitTestPartTrigger:
		m.trigger.EXPECT().Stop(mock.Anything).RunAndReturn(record).Once()
	}
}

// ======================================================================================
// Construction

// TestNewOperator checks what an Operator builds, how it wires the parts, and what it refuses.
func TestNewOperator(t *testing.T) {
	// Case 1: all three parts on. Each part gets the clients, the config and the flag values
	// meant for it.
	t.Run("builds and wires every part", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestOperatorParams(t)
		operator, err := work.NewOperator(params)
		assert.Nil(err)
		assert.NotNil(operator)

		// The two clients, from the common config.
		if assert.NotNil(mocks.persistenceConfig) {
			assert.Equal(params.Configs.Persistence.SQL.TaskEngine, *mocks.persistenceConfig)
		}
		if assert.NotNil(mocks.redisConfig) {
			assert.Equal(params.Configs.Persistence.Redis.ToStandard(), *mocks.redisConfig)
		}

		// The client the timers submit through, bound to this deployment.
		if assert.NotNil(mocks.clientParams) {
			assert.Equal(params.ParentCtx, mocks.clientParams.ParentCtx)
			assert.Equal("unit-test-periodic-trigger", mocks.clientParams.Name)
			assert.Equal(params.Configs.AppName, mocks.clientParams.Creator)
			assert.Equal(params.Configs.TaskEngine.Queues, mocks.clientParams.Queues)
			assert.Equal(mocks.persistence, mocks.clientParams.TaskingPersistence)
			assert.Equal(mocks.redis, mocks.clientParams.Redis)
		}

		// The trigger, over that client.
		if assert.NotNil(mocks.triggerParams) {
			assert.Equal(params.ParentCtx, mocks.triggerParams.ParentCtx)
			assert.Equal(params.Work.Timers, mocks.triggerParams.Config)
			assert.Equal(mocks.client, mocks.triggerParams.Client)
		}

		// The scheduler, with the route-only queue list.
		if assert.NotNil(mocks.schedulerParams) {
			wantQueues, err := work.DefineSchedulerTaskQueues(params.Configs.TaskEngine.Queues)
			assert.Nil(err)

			assert.Equal(params.ParentCtx, mocks.schedulerParams.ParentCtx)
			assert.Equal(params.Configs.TaskEngine.Queues.Scheduler, mocks.schedulerParams.Queues)
			assert.Equal(params.Work.Schedulers, mocks.schedulerParams.Config)
			assert.Equal(wantQueues, mocks.schedulerParams.TaskQueues)
			assert.Equal(unitTestInstanceIndex, mocks.schedulerParams.InstanceIndex)
			assert.Equal(unitTestTotalInstances, mocks.schedulerParams.TotalInstances)
			assert.Equal(mocks.persistence, mocks.schedulerParams.TaskingPersistence)
			assert.Equal(mocks.redis, mocks.schedulerParams.Redis)
		}

		// The runner, with the processor the builder built.
		assert.Equal(1, mocks.processorBuilds)
		if assert.NotNil(mocks.runnerParams) {
			assert.Equal(params.ParentCtx, mocks.runnerParams.ParentCtx)
			assert.Equal(unitTestOperatorWorkerName, mocks.runnerParams.WorkerName)
			assert.Equal(params.Configs.TaskEngine.Queues.Scheduler, mocks.runnerParams.Queues)
			assert.Equal(mocks.persistence, mocks.runnerParams.TaskingPersistence)
			assert.Equal(mocks.redis, mocks.runnerParams.Redis)
			if assert.Len(mocks.runnerParams.TaskQueues, 1) {
				queue := mocks.runnerParams.TaskQueues[0]
				assert.Equal("unit-test-maintenance-queue", queue.Name)
				assert.Equal(3, queue.Workers)
				if assert.Len(queue.SupportedTasks, 1) {
					assert.Same(mocks.processor, queue.SupportedTasks[0].Processor)
				}
			}
		}

		// The fatal callback reaches both engine parts.
		if assert.NotNil(mocks.schedulerParams) && assert.NotNil(mocks.runnerParams) {
			mocks.schedulerParams.OnFatal("scheduler-p1", errors.New("gone"), time.Now())
			mocks.runnerParams.OnFatal("receiver", errors.New("gone"), time.Now())
			assert.Equal([]string{"scheduler-p1", "receiver"}, mocks.fatalReports)
		}

		// Building starts nothing.
		assert.Empty(mocks.events)
	})

	// Case 2: a part that is off is not built, and nothing only it needs is built either.
	t.Run("builds only the parts that are on", func(t *testing.T) {
		assert := assert.New(t)

		for name, testCase := range map[string]struct {
			scheduler, timers, runner bool
		}{
			"scheduler only": {scheduler: true},
			"timers only":    {timers: true},
			"runner only":    {runner: true},
		} {
			params, mocks := newUnitTestOperatorParams(t)
			params.Work.Schedulers.Enable = testCase.scheduler
			params.Work.Timers.Enable = testCase.timers
			params.Work.Tasks.Enable = testCase.runner

			operator, err := work.NewOperator(params)
			assert.Nil(err, name)
			assert.NotNil(operator, name)

			assert.NotNil(mocks.persistenceConfig, "%s: the DB client is always built", name)
			assert.NotNil(mocks.redisConfig, "%s: the REDIS client is always built", name)
			assert.Equal(testCase.scheduler, mocks.schedulerParams != nil, "%s: scheduler", name)
			assert.Equal(testCase.timers, mocks.clientParams != nil, "%s: client", name)
			assert.Equal(testCase.timers, mocks.triggerParams != nil, "%s: trigger", name)
			assert.Equal(testCase.runner, mocks.runnerParams != nil, "%s: runner", name)
			assert.Equal(testCase.runner, mocks.processorBuilds == 1, "%s: processor", name)
		}
	})

	// Case 3: parameters the Operator can't work with. Each is refused before anything is
	// built.
	t.Run("rejects bad parameters before building anything", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*work.NewOperatorParams){
			"no parent context": func(p *work.NewOperatorParams) { p.ParentCtx = nil },
			"nothing on": func(p *work.NewOperatorParams) {
				p.Work.Schedulers.Enable = false
				p.Work.Timers.Enable = false
				p.Work.Tasks.Enable = false
			},
			"no work queues": func(p *work.NewOperatorParams) {
				p.Configs.TaskEngine.Queues.Runner = map[models.TaskTypeENUM]models.TaskEngineQueueParam{}
			},
			"no worker name": func(p *work.NewOperatorParams) { p.WorkerName = "" },
			"bad worker name": func(p *work.NewOperatorParams) {
				p.WorkerName = "not a name"
			},
		} {
			params, mocks := newUnitTestOperatorParams(t)
			corrupt(&params)

			operator, err := work.NewOperator(params)
			assert.Nil(operator, "%s should not be built", name)
			assert.NotNil(err, "%s should be rejected", name)
			assert.Nil(mocks.persistenceConfig, "%s: nothing should be built", name)
		}
	})

	// Case 4: the worker name is only needed by the runner.
	t.Run("needs no worker name with the runner off", func(t *testing.T) {
		assert := assert.New(t)

		params, _ := newUnitTestOperatorParams(t)
		params.Work.Tasks.Enable = false
		params.WorkerName = ""

		operator, err := work.NewOperator(params)
		assert.Nil(err)
		assert.NotNil(operator)
	})

	// Case 5: a client that can't be built stops the build there.
	t.Run("returns a client build failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("can't reach it")

		for name, breakFactory := range map[string]func(*work.OperatorFactories){
			"Task Engine DB": func(f *work.OperatorFactories) {
				f.TaskingPersistence = func(models.PostgresConfig) (taskingDB.Client, error) {
					return nil, buildFailure
				}
			},
			"REDIS": func(f *work.OperatorFactories) {
				f.Redis = func(
					context.Context, goutilsRedis.ConnectionConfig,
				) (goutilsRedis.Client, error) {
					return nil, buildFailure
				}
			},
		} {
			params, mocks := newUnitTestOperatorParams(t)
			breakFactory(&params.Factories)

			operator, err := work.NewOperator(params)
			assert.Nil(operator, name)
			if assert.NotNil(err, name) {
				assert.Contains(err.Error(), buildFailure.Error(), name)
				var operatorErr models.WorkOperatorError
				assert.True(errors.As(err, &operatorErr), name)
			}
			assert.Nil(mocks.clientParams, "%s: nothing after it should be built", name)
			assert.Nil(mocks.schedulerParams, "%s: nothing after it should be built", name)
			assert.Nil(mocks.runnerParams, "%s: nothing after it should be built", name)
		}
	})

	// Case 5b: a part that can't be built stops the build there. The parts are built in the
	// order work client, trigger, scheduler, then runner.
	t.Run("returns a part build failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("part refused its params")

		for name, testCase := range map[string]struct {
			breakFactory func(*work.OperatorFactories)
			message      string
		}{
			"work client": {
				breakFactory: func(f *work.OperatorFactories) {
					f.Client = func(work.NewClientParams) (work.Client, error) {
						return nil, buildFailure
					}
				},
				message: "failed to define work client",
			},
			"periodic trigger": {
				breakFactory: func(f *work.OperatorFactories) {
					f.Trigger = func(work.NewPeriodicTriggerParams) (work.PeriodicTrigger, error) {
						return nil, buildFailure
					}
				},
				message: "failed to define periodic trigger",
			},
			"scheduler": {
				breakFactory: func(f *work.OperatorFactories) {
					f.Scheduler = func(work.NewSchedulerParams) (work.Scheduler, error) {
						return nil, buildFailure
					}
				},
				message: "failed to define work scheduler",
			},
		} {
			params, mocks := newUnitTestOperatorParams(t)
			testCase.breakFactory(&params.Factories)

			operator, err := work.NewOperator(params)
			assert.Nil(operator, name)
			if assert.NotNil(err, name) {
				assert.Contains(err.Error(), testCase.message, name)
				assert.Contains(err.Error(), buildFailure.Error(), name)
				var operatorErr models.WorkOperatorError
				assert.True(errors.As(err, &operatorErr), name)
			}
			assert.Nil(mocks.runnerParams, "%s: the runner should not be built", name)
			assert.Empty(mocks.events, "%s: nothing should be started or cleaned up", name)
		}
	})

	// Case 6: when the runner can't be built, the processor built for it is cleaned up.
	t.Run("cleans up the processors when the runner build fails", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("receiver refused the queues")

		params, mocks := newUnitTestOperatorParams(t)
		params.Factories.Runner = func(work.NewRunnerParams) (work.Runner, error) {
			return nil, buildFailure
		}

		operator, err := work.NewOperator(params)
		assert.Nil(operator)
		if assert.NotNil(err) {
			assert.Contains(err.Error(), buildFailure.Error())
			var operatorErr models.WorkOperatorError
			assert.True(errors.As(err, &operatorErr))
		}
		assert.Equal([]string{unitTestPartCleanup}, mocks.events)
	})

	// Case 7: a processor that can't be built fails the build, with nothing to clean up.
	t.Run("returns a processor build failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("docker is gone")

		params, mocks := newUnitTestOperatorParams(t)
		params.Factories.Processors = map[models.TaskTypeENUM]work.ProcessorBuilder{
			models.TaskTypeMaintenance: func(
				context.Context, models.ApplicationConfig,
			) (taskingModel.TaskExecutionProcessor, func(context.Context) error, error) {
				return nil, nil, buildFailure
			},
		}

		operator, err := work.NewOperator(params)
		assert.Nil(operator)
		if assert.NotNil(err) {
			assert.Contains(err.Error(), buildFailure.Error())
		}
		assert.Nil(mocks.runnerParams)
		assert.Empty(mocks.events)
	})

	// Case 8: with no processor builders given, each task type's own builder is used. The real
	// maintenance builder fails at its DB step, before it connects (see
	// unitTestMaintenanceAppConfig). Reaching that step shows the default was used. A type with
	// no builder would fail earlier, with "no processor factory".
	t.Run("uses each task type's own processor builder", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestOperatorParams(t)
		params.Factories.Processors = nil

		params.Configs.TaskEngine.Queues.Runner = map[models.TaskTypeENUM]models.TaskEngineQueueParam{}
		params.Work.Tasks.Supported = nil
		for _, taskType := range models.TaskTypeENUM("").Values() {
			params.Configs.TaskEngine.Queues.Runner[taskType] = models.TaskEngineQueueParam{
				Name:  "unit-test-" + string(taskType) + "-queue",
				Retry: models.TaskEngineRetryParam{InitialDelaySec: 1},
			}
			params.Work.Tasks.Supported = append(
				params.Work.Tasks.Supported, models.WorkTaskConfig{Type: taskType, Workers: 1},
			)
		}

		operator, err := work.NewOperator(params)
		assert.Nil(operator)
		if assert.NotNil(err) {
			assert.NotContains(err.Error(), "no processor factory")
			assert.Contains(err.Error(), "DB persistence")
		}
		assert.Nil(mocks.runnerParams)
	})
}

// ======================================================================================
// Lifecycle

// TestOperatorStart checks the order the parts start in, and the unwind when one won't.
func TestOperatorStart(t *testing.T) {
	// Case 1: the runner first, so crash recovery finishes before new work arrives. The timers
	// last.
	t.Run("starts the runner, the scheduler, then the trigger", func(t *testing.T) {
		assert := assert.New(t)

		operator, mocks := newUnitTestOperator(t)
		mocks.expectStart(unitTestPartRunner, nil)
		mocks.expectStart(unitTestPartScheduler, nil)
		mocks.expectStart(unitTestPartTrigger, nil)

		assert.Nil(operator.Start(context.Background()))
		assert.Equal(
			[]string{"runner start", "scheduler start", "trigger start"}, mocks.events,
		)
	})

	// Case 2: a part that is off is not started. No Start is arranged on it, so a call fails the
	// case.
	t.Run("starts only the parts that are on", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestOperatorParams(t)
		params.Work.Schedulers.Enable = false
		operator, err := work.NewOperator(params)
		assert.Nil(err)

		mocks.expectStart(unitTestPartRunner, nil)
		mocks.expectStart(unitTestPartTrigger, nil)

		assert.Nil(operator.Start(context.Background()))
		assert.Equal([]string{"runner start", "trigger start"}, mocks.events)
	})

	// Case 3: the scheduler won't start. The runner, which started, is stopped. The trigger is
	// never started. The processor is cleaned up.
	t.Run("unwinds when the scheduler won't start", func(t *testing.T) {
		assert := assert.New(t)

		operator, mocks := newUnitTestOperator(t)

		startFailure := errors.New("partition queue is gone")
		mocks.expectStart(unitTestPartRunner, nil)
		mocks.expectStart(unitTestPartScheduler, startFailure)
		mocks.expectStop(unitTestPartRunner, nil)

		err := operator.Start(context.Background())
		if assert.NotNil(err) {
			assert.Contains(err.Error(), startFailure.Error())
			var operatorErr models.WorkOperatorError
			assert.True(errors.As(err, &operatorErr))
		}
		assert.Equal(
			[]string{"runner start", "scheduler start", "runner stop", unitTestPartCleanup},
			mocks.events,
		)
	})

	// Case 4: the trigger won't start. The scheduler and the runner are stopped, in reverse.
	t.Run("unwinds in reverse when the trigger won't start", func(t *testing.T) {
		assert := assert.New(t)

		operator, mocks := newUnitTestOperator(t)

		startFailure := errors.New("timer is already running")
		mocks.expectStart(unitTestPartRunner, nil)
		mocks.expectStart(unitTestPartScheduler, nil)
		mocks.expectStart(unitTestPartTrigger, startFailure)
		mocks.expectStop(unitTestPartScheduler, nil)
		mocks.expectStop(unitTestPartRunner, nil)

		err := operator.Start(context.Background())
		assert.NotNil(err)
		assert.Equal(
			[]string{
				"runner start", "scheduler start", "trigger start",
				"scheduler stop", "runner stop", unitTestPartCleanup,
			},
			mocks.events,
		)
	})

	// Case 5: the runner won't start. It stopped itself, so nothing is stopped. The processor
	// is still cleaned up.
	t.Run("cleans up when the runner won't start", func(t *testing.T) {
		assert := assert.New(t)

		operator, mocks := newUnitTestOperator(t)

		startFailure := errors.New("recovery failed")
		mocks.expectStart(unitTestPartRunner, startFailure)

		err := operator.Start(context.Background())
		if assert.NotNil(err) {
			assert.Contains(err.Error(), startFailure.Error())
		}
		assert.Equal([]string{"runner start", unitTestPartCleanup}, mocks.events)
	})
}

// TestOperatorStop checks the order the parts stop in, and that every step runs.
func TestOperatorStop(t *testing.T) {
	// Case 1: the reverse of Start, then the processor cleanups.
	t.Run("stops the trigger, the scheduler, the runner, then cleans up", func(t *testing.T) {
		assert := assert.New(t)

		operator, mocks := newUnitTestOperator(t)
		mocks.expectStop(unitTestPartTrigger, nil)
		mocks.expectStop(unitTestPartScheduler, nil)
		mocks.expectStop(unitTestPartRunner, nil)

		assert.Nil(operator.Stop(context.Background()))
		assert.Equal(
			[]string{"trigger stop", "scheduler stop", "runner stop", unitTestPartCleanup},
			mocks.events,
		)
	})

	// Case 2: a part that won't stop doesn't stop the rest. Every failure is reported.
	t.Run("runs every step when parts won't stop", func(t *testing.T) {
		assert := assert.New(t)

		operator, mocks := newUnitTestOperator(t)

		triggerFailure := errors.New("timer loop did not exit")
		runnerFailure := errors.New("executor did not exit")
		mocks.expectStop(unitTestPartTrigger, triggerFailure)
		mocks.expectStop(unitTestPartScheduler, nil)
		mocks.expectStop(unitTestPartRunner, runnerFailure)

		err := operator.Stop(context.Background())
		if assert.NotNil(err) {
			assert.Contains(err.Error(), triggerFailure.Error())
			assert.Contains(err.Error(), runnerFailure.Error())
			var operatorErr models.WorkOperatorError
			assert.True(errors.As(err, &operatorErr))
		}
		assert.Equal(
			[]string{"trigger stop", "scheduler stop", "runner stop", unitTestPartCleanup},
			mocks.events,
		)
	})

	// Case 3: a cleanup that fails is reported.
	t.Run("reports a failed cleanup", func(t *testing.T) {
		assert := assert.New(t)

		cleanupFailure := errors.New("volume manager did not stop")

		params, mocks := newUnitTestOperatorParams(t)
		params.Factories.Processors = map[models.TaskTypeENUM]work.ProcessorBuilder{
			models.TaskTypeMaintenance: func(
				context.Context, models.ApplicationConfig,
			) (taskingModel.TaskExecutionProcessor, func(context.Context) error, error) {
				return mocks.processor, func(context.Context) error { return cleanupFailure }, nil
			},
		}
		operator, err := work.NewOperator(params)
		assert.Nil(err)

		mocks.expectStop(unitTestPartTrigger, nil)
		mocks.expectStop(unitTestPartScheduler, nil)
		mocks.expectStop(unitTestPartRunner, nil)

		err = operator.Stop(context.Background())
		if assert.NotNil(err) {
			assert.Contains(err.Error(), cleanupFailure.Error())
			assert.Contains(err.Error(), "maintenance")
		}
	})
}

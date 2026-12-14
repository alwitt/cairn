package app

import (
	"context"
	"errors"
	"testing"
	"time"

	mockwork "github.com/alwitt/cairn/mocks/work"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	"github.com/alwitt/goutils"
	"github.com/stretchr/testify/assert"
)

// These live in the package itself, so a test can replace the Worker's Operator factory.

// unitTestCtxKey the key the harness tags its contexts with, so a check can tell them apart
type unitTestCtxKey struct{}

// unitTestWorkerFlags the harness worker's flags. i and M differ, so a swap is caught.
func unitTestWorkerFlags() WorkerFlags {
	return WorkerFlags{Name: "unit-test-worker", SchedulerInstance: 1, SchedulerInstances: 3}
}

// unitTestWorkerConfigs the harness common config. It is only passed to the Operator factory.
func unitTestWorkerConfigs() models.ApplicationConfig {
	return models.ApplicationConfig{AppName: "unit-test"}
}

// unitTestWorkerWorkConfig the harness work config. It is only passed to the Operator factory.
func unitTestWorkerWorkConfig() models.WorkConfig {
	return models.WorkConfig{
		Schedulers: models.WorkSchedulerConfig{
			Enable: true, MaintenanceIntSec: 30, CancellationGraceIntSec: 60,
		},
		Timers: models.WorkTriggerConfig{
			Enable: true, TaskCleanupIntSec: 300, TaskAgeOutSec: 3600,
		},
		Tasks: models.WorkRunnerConfig{
			Enable: true,
			Supported: []models.WorkTaskConfig{
				{Type: models.TaskTypeMaintenance, Workers: 1},
			},
		},
	}
}

// unitTestWorker a harness worker, and what its Operator factory got.
type unitTestWorker struct {
	// parentCtx the parent ctx the worker was built with
	parentCtx context.Context

	worker *workerImpl

	// operator what the factory returns
	operator *mockwork.Operator

	// built the params the factory got. nil until the factory is called.
	built *work.NewOperatorParams
}

/*
newUnitTestWorker build a harness worker. Its Operator factory records the params it got and
returns a mock Operator. With buildErr set, the factory fails with it instead.

	@param t *testing.T - the test
	@param buildErr error - what the factory fails with; nil to succeed
	@returns the harness worker
*/
func newUnitTestWorker(t *testing.T, buildErr error) *unitTestWorker {
	parentCtx := context.WithValue(context.Background(), unitTestCtxKey{}, "parent")

	worker := BuildNewWorker(
		parentCtx, unitTestWorkerConfigs(), unitTestWorkerWorkConfig(), unitTestWorkerFlags(),
	)

	harness := &unitTestWorker{
		parentCtx: parentCtx,
		worker:    worker.(*workerImpl),
		operator:  mockwork.NewOperator(t),
	}
	harness.worker.newOperator = func(params work.NewOperatorParams) (work.Operator, error) {
		harness.built = &params
		if buildErr != nil {
			return nil, buildErr
		}
		return harness.operator, nil
	}
	return harness
}

// unitTestStartCtx a ctx for Start, which differs from the harness parent ctx.
func unitTestStartCtx() context.Context {
	return context.WithValue(context.Background(), unitTestCtxKey{}, "start")
}

// assertBootStrapError check err is a BootStrapError with cause nested inside.
func assertBootStrapError(assert *assert.Assertions, err error, cause error) {
	var bootStrapErr models.BootStrapError
	assert.True(errors.As(err, &bootStrapErr), "expected BootStrapError, got %T: %v", err, err)
	assert.ErrorIs(err, cause)
}

// TestWorkerStart checks that Start builds the Operator from the worker's values, then starts
// it, and that a failed Start leaves nothing for Stop.
func TestWorkerStart(t *testing.T) {
	t.Run("builds the operator, then starts it", func(t *testing.T) {
		assert := assert.New(t)
		harness := newUnitTestWorker(t, nil)
		startCtx := unitTestStartCtx()

		harness.operator.EXPECT().Start(startCtx).Return(nil).Once()

		assert.Nil(harness.worker.Start(startCtx, make(chan error, 2)))

		if assert.NotNil(harness.built) {
			flags := unitTestWorkerFlags()
			assert.Equal(harness.parentCtx, harness.built.ParentCtx)
			assert.Equal(unitTestWorkerConfigs(), harness.built.Configs)
			assert.Equal(unitTestWorkerWorkConfig(), harness.built.Work)
			assert.Equal(flags.Name, harness.built.WorkerName)
			assert.Equal(flags.SchedulerInstance, harness.built.InstanceIndex)
			assert.Equal(flags.SchedulerInstances, harness.built.TotalInstances)
			assert.NotNil(harness.built.OnFatal)
			assert.Equal(work.OperatorFactories{}, harness.built.Factories)
		}
	})

	t.Run("a build failure starts nothing", func(t *testing.T) {
		assert := assert.New(t)
		cause := errors.New("unit test build failure")
		harness := newUnitTestWorker(t, cause)

		// The mock has no expectations: any call to it fails the test.
		err := harness.worker.Start(unitTestStartCtx(), make(chan error, 2))
		assertBootStrapError(assert, err, cause)

		assert.Nil(harness.worker.Stop(context.Background()))
	})

	t.Run("a start failure leaves nothing to stop", func(t *testing.T) {
		assert := assert.New(t)
		cause := errors.New("unit test start failure")
		harness := newUnitTestWorker(t, nil)
		startCtx := unitTestStartCtx()

		harness.operator.EXPECT().Start(startCtx).Return(cause).Once()

		err := harness.worker.Start(startCtx, make(chan error, 2))
		assertBootStrapError(assert, err, cause)

		// The Operator already unwound itself, so Stop doesn't call it.
		assert.Nil(harness.worker.Stop(context.Background()))
	})
}

// TestWorkerStop checks that Stop stops a running Operator, and only a running one.
func TestWorkerStop(t *testing.T) {
	t.Run("stops the operator", func(t *testing.T) {
		assert := assert.New(t)
		harness := newUnitTestWorker(t, nil)
		startCtx := unitTestStartCtx()
		stopCtx := context.WithValue(context.Background(), unitTestCtxKey{}, "stop")

		harness.operator.EXPECT().Start(startCtx).Return(nil).Once()
		harness.operator.EXPECT().Stop(stopCtx).Return(nil).Once()

		assert.Nil(harness.worker.Start(startCtx, make(chan error, 2)))
		assert.Nil(harness.worker.Stop(stopCtx))
	})

	t.Run("reports a failed stop", func(t *testing.T) {
		assert := assert.New(t)
		cause := errors.New("unit test stop failure")
		harness := newUnitTestWorker(t, nil)
		startCtx := unitTestStartCtx()
		stopCtx := context.WithValue(context.Background(), unitTestCtxKey{}, "stop")

		harness.operator.EXPECT().Start(startCtx).Return(nil).Once()
		harness.operator.EXPECT().Stop(stopCtx).Return(cause).Once()

		assert.Nil(harness.worker.Start(startCtx, make(chan error, 2)))

		err := harness.worker.Stop(stopCtx)
		var shutdownErr models.ShutdownError
		assert.True(errors.As(err, &shutdownErr), "expected ShutdownError, got %T: %v", err, err)
		assert.ErrorIs(err, cause)
	})

	t.Run("does nothing without start", func(t *testing.T) {
		assert := assert.New(t)
		harness := newUnitTestWorker(t, nil)

		assert.Nil(harness.worker.Stop(context.Background()))
		assert.Nil(harness.built)
	})
}

// TestWorkerReportsFatal checks that the fault callback the Operator gets posts to the fatal
// error channel, and never blocks on a full one.
func TestWorkerReportsFatal(t *testing.T) {
	assert := assert.New(t)
	harness := newUnitTestWorker(t, nil)
	startCtx := unitTestStartCtx()

	harness.operator.EXPECT().Start(startCtx).Return(nil).Once()

	fatalErrors := make(chan error, 1)
	assert.Nil(harness.worker.Start(startCtx, fatalErrors))
	if !assert.NotNil(harness.built) || !assert.NotNil(harness.built.OnFatal) {
		return
	}
	onFatal := harness.built.OnFatal

	// reportFault call onFatal, and fail the test if it doesn't return in time.
	reportFault := func(cause error) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			onFatal("unit-test-reporter", cause, time.Now())
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			assert.Fail("the fault callback blocked")
		}
	}

	// The first fault fills the channel.
	firstCause := errors.New("unit test first fault")
	reportFault(firstCause)

	// The second finds the channel full, and returns without posting.
	reportFault(errors.New("unit test second fault"))

	select {
	case posted := <-fatalErrors:
		var runtimeErr goutils.RuntimeError
		assert.True(
			errors.As(posted, &runtimeErr), "expected RuntimeError, got %T: %v", posted, posted,
		)
		assert.ErrorIs(posted, firstCause)
	default:
		assert.Fail("the first fault was not posted")
	}

	select {
	case posted := <-fatalErrors:
		assert.Fail("the second fault was posted", "%v", posted)
	default:
	}
}

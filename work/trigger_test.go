package work_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mocktest "github.com/alwitt/cairn/mocks/test"
	mockwork "github.com/alwitt/cairn/mocks/work"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	"github.com/alwitt/goutils"
	mockgoutils "github.com/alwitt/goutils/mocks/goutils"
	"github.com/apex/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// PeriodicTrigger test harness

// The harness timer settings. The two periods differ, so a case finds each timer by its period,
// and a swap between them fails.
const (
	unitTestMaintenancePeriod = time.Second * 60
	unitTestTaskCleanupInt    = time.Second * 300
	unitTestTaskAgeOut        = time.Second * 3600
)

// unitTestWorkTriggerConfig a valid work config `timers` block, with the maintenance timer active.
func unitTestWorkTriggerConfig() models.WorkTriggerConfig {
	return models.WorkTriggerConfig{
		Enable:            true,
		TaskCleanupIntSec: int(unitTestTaskCleanupInt.Seconds()),
		TaskAgeOutSec:     int(unitTestTaskAgeOut.Seconds()),
		Active: []models.WorkTimerConfig{
			{
				Type:         models.TaskTypeMaintenance,
				PeriodIntSec: int(unitTestMaintenancePeriod.Seconds()),
			},
		},
	}
}

// unitTestTriggerTimer one timer the harness factory built: what the factory was given, and what
// Start handed the timer.
type unitTestTriggerTimer struct {
	timer *mockgoutils.IntervalTimer

	// rootCtx, wg, logTags what the factory was given for this timer
	rootCtx context.Context
	wg      *sync.WaitGroup
	logTags log.Fields

	// interval, oneShot, handler what Start handed the timer. Only set once
	// arrangeUnitTestTimerStart has been called and Start has run.
	interval time.Duration
	oneShot  bool
	handler  goutils.TimeoutHandler
}

// unitTestTriggerMocks the mocks a harness PeriodicTrigger is built over.
type unitTestTriggerMocks struct {
	client    *mockwork.Client
	callbacks *mocktest.UnitTestCallbackCollector

	// timers every timer the factory built, in build order
	timers []*unitTestTriggerTimer
}

// newUnitTestTriggerParams a complete, valid set of PeriodicTrigger parameters over mocks.
//
// It arranges no factory call. A case that expects a build calls expectUnitTestTimerBuilds. In
// every other case, a call to the factory fails the test.
func newUnitTestTriggerParams(
	t *testing.T,
) (work.NewPeriodicTriggerParams, *unitTestTriggerMocks) {
	mocks := &unitTestTriggerMocks{
		client:    mockwork.NewClient(t),
		callbacks: mocktest.NewUnitTestCallbackCollector(t),
	}

	params := work.NewPeriodicTriggerParams{
		ParentCtx:            context.Background(),
		Config:               unitTestWorkTriggerConfig(),
		Client:               mocks.client,
		IntervalTimerFactory: mocks.callbacks.DefineIntervalTimer,
	}

	return params, mocks
}

/*
expectUnitTestTimerBuilds arrange count factory calls. Each returns a new mock timer, and records
it with what the factory was given.

	@param t *testing.T - the running test
	@param mocks *unitTestTriggerMocks - the harness mocks
	@param count int - how many timers the build should define
*/
func expectUnitTestTimerBuilds(t *testing.T, mocks *unitTestTriggerMocks, count int) {
	mocks.callbacks.EXPECT().
		DefineIntervalTimer(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(
			rootCtx context.Context, wg *sync.WaitGroup, logTags log.Fields,
		) (goutils.IntervalTimer, error) {
			timer := mockgoutils.NewIntervalTimer(t)
			mocks.timers = append(mocks.timers, &unitTestTriggerTimer{
				timer: timer, rootCtx: rootCtx, wg: wg, logTags: logTags,
			})
			return timer, nil
		}).
		Times(count)
}

// newUnitTestTrigger build a PeriodicTrigger over the harness parameters, and check it was
// accepted. It has two timers: the cleanup timer, then the maintenance timer.
func newUnitTestTrigger(t *testing.T) (work.PeriodicTrigger, *unitTestTriggerMocks) {
	assert := assert.New(t)

	params, mocks := newUnitTestTriggerParams(t)
	expectUnitTestTimerBuilds(t, mocks, 2)

	trigger, err := work.NewPeriodicTrigger(params)
	assert.Nil(err)
	assert.NotNil(trigger)

	return trigger, mocks
}

// arrangeUnitTestTimerStart capture what Start hands a timer, and choose what the timer reports
// back.
func arrangeUnitTestTimerStart(timer *unitTestTriggerTimer, result error) {
	timer.timer.EXPECT().
		Start(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(
			interval time.Duration, handler goutils.TimeoutHandler, oneShot bool,
		) error {
			timer.interval = interval
			timer.handler = handler
			timer.oneShot = oneShot
			return result
		}).
		Once()
}

// startUnitTestTrigger build a PeriodicTrigger, and start every timer.
func startUnitTestTrigger(t *testing.T) (work.PeriodicTrigger, *unitTestTriggerMocks) {
	assert := assert.New(t)

	trigger, mocks := newUnitTestTrigger(t)
	for _, timer := range mocks.timers {
		arrangeUnitTestTimerStart(timer, nil)
	}
	assert.Nil(trigger.Start(context.Background()))

	return trigger, mocks
}

// timerWithPeriod the one started timer that ticks every period. It fails the test if there
// isn't exactly one.
func (m *unitTestTriggerMocks) timerWithPeriod(
	t *testing.T, period time.Duration,
) *unitTestTriggerTimer {
	t.Helper()

	var found *unitTestTriggerTimer
	for _, timer := range m.timers {
		if timer.interval != period {
			continue
		}
		if found != nil {
			t.Fatalf("more than one timer ticks every %s", period)
		}
		found = timer
	}
	if found == nil {
		t.Fatalf("no timer ticks every %s", period)
	}

	return found
}

// ======================================================================================
// Construction

// TestNewPeriodicTrigger checks what timers a PeriodicTrigger builds, and the parameters it
// refuses.
func TestNewPeriodicTrigger(t *testing.T) {
	// Case 1: the normal path. The cleanup timer comes first, then one timer per active timer.
	// They share one context and one wait group, so Stop can end them all and wait for them.
	t.Run("builds the cleanup timer and one per active timer", func(t *testing.T) {
		assert := assert.New(t)

		_, mocks := newUnitTestTrigger(t)

		if assert.Len(mocks.timers, 2) {
			assert.Equal("task-cleanup-timer", mocks.timers[0].logTags["sub-component"])
			assert.Equal("maintenance-timer", mocks.timers[1].logTags["sub-component"])
			assert.Same(mocks.timers[0].wg, mocks.timers[1].wg)
			assert.Equal(mocks.timers[0].rootCtx, mocks.timers[1].rootCtx)
			assert.Nil(mocks.timers[0].rootCtx.Err())
		}
	})

	// Case 2: with no active timer, the cleanup timer still runs.
	t.Run("builds only the cleanup timer when none is active", func(t *testing.T) {
		assert := assert.New(t)

		params, mocks := newUnitTestTriggerParams(t)
		params.Config.Active = nil
		expectUnitTestTimerBuilds(t, mocks, 1)

		trigger, err := work.NewPeriodicTrigger(params)
		assert.Nil(err)
		assert.NotNil(trigger)
		if assert.Len(mocks.timers, 1) {
			assert.Equal("task-cleanup-timer", mocks.timers[0].logTags["sub-component"])
		}
	})

	// Case 3: each dependency the trigger can't do without, dropped one at a time.
	t.Run("rejects a missing dependency", func(t *testing.T) {
		assert := assert.New(t)

		for name, drop := range map[string]func(*work.NewPeriodicTriggerParams){
			"parent context": func(p *work.NewPeriodicTriggerParams) { p.ParentCtx = nil },
			"client":         func(p *work.NewPeriodicTriggerParams) { p.Client = nil },
		} {
			params, _ := newUnitTestTriggerParams(t)
			drop(&params)

			trigger, err := work.NewPeriodicTrigger(params)
			assert.Nil(trigger, "a trigger missing its %s should not be built", name)
			assert.NotNil(err, "a missing %s should be rejected", name)
		}
	})

	// Case 4: a config the timers can't run on. No factory call is arranged, so reaching the
	// factory fails the case.
	t.Run("rejects an invalid config", func(t *testing.T) {
		assert := assert.New(t)

		for name, corrupt := range map[string]func(*models.WorkTriggerConfig){
			"cleanup interval of 0": func(c *models.WorkTriggerConfig) { c.TaskCleanupIntSec = 0 },
			"age out of 0":          func(c *models.WorkTriggerConfig) { c.TaskAgeOutSec = 0 },
			"period of 0":           func(c *models.WorkTriggerConfig) { c.Active[0].PeriodIntSec = 0 },
			"unknown type":          func(c *models.WorkTriggerConfig) { c.Active[0].Type = "unknown" },
			"missing type":          func(c *models.WorkTriggerConfig) { c.Active[0].Type = "" },
		} {
			params, _ := newUnitTestTriggerParams(t)
			corrupt(&params.Config)

			trigger, err := work.NewPeriodicTrigger(params)
			assert.Nil(trigger, "a trigger with %s should not be built", name)
			assert.NotNil(err, "%s should be rejected", name)
		}
	})

	// Case 5: the factory may be left out. That is the production path, so this case runs the
	// real `goutils` timers. Their periods are far longer than the case, so none ticks.
	t.Run("accepts an absent factory", func(t *testing.T) {
		assert := assert.New(t)

		params, _ := newUnitTestTriggerParams(t)
		params.IntervalTimerFactory = nil

		trigger, err := work.NewPeriodicTrigger(params)
		assert.Nil(err)
		if assert.NotNil(trigger) {
			assert.Nil(trigger.Start(context.Background()))
			assert.Nil(trigger.Stop(context.Background()))
		}
	})

	// Case 6: a factory that fails stops the build, and ends the context the timers already
	// built run under.
	t.Run("returns a factory failure", func(t *testing.T) {
		assert := assert.New(t)

		buildFailure := errors.New("no timer for you")

		params, mocks := newUnitTestTriggerParams(t)
		var rootCtx context.Context
		builds := 0
		mocks.callbacks.EXPECT().
			DefineIntervalTimer(mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(
				ctx context.Context, _ *sync.WaitGroup, _ log.Fields,
			) (goutils.IntervalTimer, error) {
				rootCtx = ctx
				builds++
				if builds == 1 {
					return mockgoutils.NewIntervalTimer(t), nil
				}
				return nil, buildFailure
			}).
			Times(2)

		trigger, err := work.NewPeriodicTrigger(params)
		assert.Nil(trigger)
		assert.NotNil(err)
		assert.Contains(err.Error(), buildFailure.Error())

		var triggerErr models.WorkTriggerError
		assert.True(errors.As(err, &triggerErr))

		if assert.NotNil(rootCtx) {
			assert.NotNil(rootCtx.Err(), "a failed build must end the timers' context")
		}
	})
}

// ======================================================================================
// Lifecycle

// TestPeriodicTriggerStart checks that Start starts every timer, and what each tick does.
func TestPeriodicTriggerStart(t *testing.T) {
	// Case 1: every timer keeps ticking, at its own period. A one-shot timer would run once.
	t.Run("starts every timer at its period", func(t *testing.T) {
		assert := assert.New(t)

		_, mocks := startUnitTestTrigger(t)

		for _, period := range []time.Duration{unitTestTaskCleanupInt, unitTestMaintenancePeriod} {
			timer := mocks.timerWithPeriod(t, period)
			assert.False(timer.oneShot, "the %s timer must keep ticking", period)
			assert.NotNil(timer.handler)
		}
	})

	// Case 2: a maintenance tick submits one sweep, recorded as the timer's, with a deadline one
	// and a half periods after the tick.
	t.Run("submits maintenance on a maintenance tick", func(t *testing.T) {
		assert := assert.New(t)

		_, mocks := startUnitTestTrigger(t)

		var deadline *time.Time
		mocks.client.EXPECT().
			RequestMaintenance(mock.Anything, work.RequestSourceTimer, mock.Anything).
			RunAndReturn(func(
				_ context.Context, _ work.RequestSource, submitted *time.Time,
			) (string, error) {
				deadline = submitted
				return "unit-test-task", nil
			}).
			Once()

		before := time.Now().UTC()
		assert.Nil(mocks.timerWithPeriod(t, unitTestMaintenancePeriod).handler())
		after := time.Now().UTC()

		if assert.NotNil(deadline) {
			margin := unitTestMaintenancePeriod + unitTestMaintenancePeriod/2
			assert.False(deadline.Before(before.Add(margin)), "deadline %s is too early", deadline)
			assert.False(deadline.After(after.Add(margin)), "deadline %s is too late", deadline)
			assert.Equal(time.UTC, deadline.Location())
		}
	})

	// Case 3: a cleanup tick cleans up every task type, with the config's age out, counted back
	// from the time of the tick.
	t.Run("cleans up every type on a cleanup tick", func(t *testing.T) {
		assert := assert.New(t)

		_, mocks := startUnitTestTrigger(t)

		var timestamp time.Time
		mocks.client.EXPECT().
			CleanupTerminalTasks(
				mock.Anything, []models.TaskTypeENUM(nil), unitTestTaskAgeOut, mock.Anything,
			).
			RunAndReturn(func(
				_ context.Context, _ []models.TaskTypeENUM, _ time.Duration, now time.Time,
			) error {
				timestamp = now
				return nil
			}).
			Once()

		before := time.Now().UTC()
		assert.Nil(mocks.timerWithPeriod(t, unitTestTaskCleanupInt).handler())
		after := time.Now().UTC()

		assert.False(timestamp.Before(before), "timestamp %s is before the tick", timestamp)
		assert.False(timestamp.After(after), "timestamp %s is after the tick", timestamp)
		assert.Equal(time.UTC, timestamp.Location())
	})

	// Case 4: a failed tick goes back to the timer, which logs it and keeps ticking.
	t.Run("hands a failed tick back to the timer", func(t *testing.T) {
		assert := assert.New(t)

		_, mocks := startUnitTestTrigger(t)

		submitFailure := errors.New("scheduler queue is gone")
		mocks.client.EXPECT().
			RequestMaintenance(mock.Anything, mock.Anything, mock.Anything).
			Return("unit-test-task", submitFailure).
			Once()
		err := mocks.timerWithPeriod(t, unitTestMaintenancePeriod).handler()
		assert.True(errors.Is(err, submitFailure))

		cleanupFailure := errors.New("database is gone")
		mocks.client.EXPECT().
			CleanupTerminalTasks(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(cleanupFailure).
			Once()
		err = mocks.timerWithPeriod(t, unitTestTaskCleanupInt).handler()
		assert.True(errors.Is(err, cleanupFailure))
	})

	// Case 5: a timer that won't start fails Start, and the timer already started is stopped.
	// The failed timer gets no Stop: none is arranged, so a call fails the case.
	t.Run("stops the started timers when one won't start", func(t *testing.T) {
		assert := assert.New(t)

		trigger, mocks := newUnitTestTrigger(t)

		startFailure := errors.New("timer is already running")
		arrangeUnitTestTimerStart(mocks.timers[0], nil)
		arrangeUnitTestTimerStart(mocks.timers[1], startFailure)
		mocks.timers[0].timer.EXPECT().Stop().Return(nil).Once()

		err := trigger.Start(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), startFailure.Error())

		var triggerErr models.WorkTriggerError
		assert.True(errors.As(err, &triggerErr))
	})
}

// TestPeriodicTriggerStop checks that Stop ends every timer, and the work they started.
func TestPeriodicTriggerStop(t *testing.T) {
	// Case 1: the normal path. Every timer is stopped, and their context ends, which is what
	// ends a real timer's loop.
	t.Run("stops every timer", func(t *testing.T) {
		assert := assert.New(t)

		trigger, mocks := startUnitTestTrigger(t)
		for _, timer := range mocks.timers {
			timer.timer.EXPECT().Stop().Return(nil).Once()
		}

		assert.Nil(trigger.Stop(context.Background()))
		for _, timer := range mocks.timers {
			assert.NotNil(timer.rootCtx.Err())
		}
	})

	// Case 2: a timer that won't stop is reported, and the others are still stopped.
	t.Run("reports a timer that won't stop", func(t *testing.T) {
		assert := assert.New(t)

		trigger, mocks := startUnitTestTrigger(t)

		stopFailure := errors.New("timer loop did not exit")
		mocks.timers[0].timer.EXPECT().Stop().Return(stopFailure).Once()
		mocks.timers[1].timer.EXPECT().Stop().Return(nil).Once()

		err := trigger.Stop(context.Background())
		assert.NotNil(err)
		assert.Contains(err.Error(), stopFailure.Error())

		var triggerErr models.WorkTriggerError
		assert.True(errors.As(err, &triggerErr))
	})

	// Case 3: a tick's work runs under the timers' context. So a submission or a cleanup that
	// outlives the stop is cut short.
	t.Run("ends the work a tick started", func(t *testing.T) {
		assert := assert.New(t)

		trigger, mocks := startUnitTestTrigger(t)

		var submitCtx, cleanupCtx context.Context
		mocks.client.EXPECT().
			RequestMaintenance(mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(
				ctx context.Context, _ work.RequestSource, _ *time.Time,
			) (string, error) {
				submitCtx = ctx
				return "unit-test-task", nil
			}).
			Once()
		mocks.client.EXPECT().
			CleanupTerminalTasks(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(
				ctx context.Context, _ []models.TaskTypeENUM, _ time.Duration, _ time.Time,
			) error {
				cleanupCtx = ctx
				return nil
			}).
			Once()
		assert.Nil(mocks.timerWithPeriod(t, unitTestMaintenancePeriod).handler())
		assert.Nil(mocks.timerWithPeriod(t, unitTestTaskCleanupInt).handler())

		if !assert.NotNil(submitCtx) || !assert.NotNil(cleanupCtx) {
			return
		}
		assert.Nil(submitCtx.Err(), "a tick's context is live while the timers run")
		assert.Nil(cleanupCtx.Err(), "a tick's context is live while the timers run")

		for _, timer := range mocks.timers {
			timer.timer.EXPECT().Stop().Return(nil).Once()
		}
		assert.Nil(trigger.Stop(context.Background()))

		assert.NotNil(submitCtx.Err(), "stopping the timers must end a submission")
		assert.NotNil(cleanupCtx.Err(), "stopping the timers must end a cleanup")
	})

	// Case 4: Stop waits on the timers' shared wait group. Here a timer's goroutine ends a moment
	// after its Stop, and Stop must not return before it does.
	t.Run("waits for the timers to end", func(t *testing.T) {
		assert := assert.New(t)

		trigger, mocks := startUnitTestTrigger(t)

		var ended atomic.Bool
		running := mocks.timers[1].wg
		running.Add(1)

		mocks.timers[0].timer.EXPECT().Stop().Return(nil).Once()
		mocks.timers[1].timer.EXPECT().Stop().RunAndReturn(func() error {
			go func() {
				time.Sleep(time.Millisecond * 50)
				ended.Store(true)
				running.Done()
			}()
			return nil
		}).Once()

		assert.Nil(trigger.Stop(context.Background()))
		assert.True(ended.Load(), "Stop returned before the timer ended")
	})

	// Case 5: a timer goroutine that won't end is reported. The case's context is already done,
	// so the wait gives up at once.
	//
	// The timers come from a plain factory, not the callback mock. The wait leaves a goroutine
	// waiting on the wait group, and the mock would read the wait group when it checks its calls.
	t.Run("reports timers that don't end", func(t *testing.T) {
		assert := assert.New(t)

		params, _ := newUnitTestTriggerParams(t)
		var stuck *sync.WaitGroup
		params.IntervalTimerFactory = func(
			_ context.Context, wg *sync.WaitGroup, _ log.Fields,
		) (goutils.IntervalTimer, error) {
			stuck = wg
			timer := mockgoutils.NewIntervalTimer(t)
			timer.EXPECT().Start(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			timer.EXPECT().Stop().Return(nil).Once()
			return timer, nil
		}

		trigger, err := work.NewPeriodicTrigger(params)
		if !assert.Nil(err) || !assert.NotNil(stuck) {
			return
		}
		assert.Nil(trigger.Start(context.Background()))

		stuck.Add(1)
		defer stuck.Done()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err = trigger.Stop(ctx)
		assert.NotNil(err)

		var triggerErr models.WorkTriggerError
		assert.True(errors.As(err, &triggerErr))
	})
}

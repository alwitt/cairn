package work

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/go-playground/validator/v10"
)

/*
IntervalTimerFactory defines one timer the Periodic Trigger runs.

It is injected so a unit test can take hold of each timer's period and handler, and run a tick
when it chooses. It has the same signature as `goutils.GetIntervalTimerInstance`, which is the
default when it is nil.

	@param rootCtx context.Context - the context the timer derives each run's context from
	@param wg *sync.WaitGroup - the wait group that tracks the timer's goroutine
	@param logTags log.Fields - log metadata fields
	@returns the new interval timer
*/
type IntervalTimerFactory func(
	rootCtx context.Context, wg *sync.WaitGroup, logTags log.Fields,
) (goutils.IntervalTimer, error)

// Compile time proof that the seam still matches its default. A signature change in `goutils`
// fails here, next to the type to update.
var _ IntervalTimerFactory = goutils.GetIntervalTimerInstance

// triggerStopWait how long Stop waits for the timers' goroutines to end.
const triggerStopWait = time.Second * 5

/*
PeriodicTrigger runs the timers that submit periodic work, and the timer that cleans up finished
tasks.

There is one timer per active timer in the config. Each tick submits one task of its type through
the Client. The cleanup timer deletes finished tasks of every type once they are older than the
age out.
*/
type PeriodicTrigger interface {
	/*
		Start the timers

			@param ctx context.Context - execution context
	*/
	Start(ctx context.Context) error

	/*
		Stop the timers, and wait for them to end. They don't start again afterwards.

			@param ctx context.Context - execution context
	*/
	Stop(ctx context.Context) error
}

// managedTimer one timer the Periodic Trigger runs.
type managedTimer struct {
	// name what the timer is called in errors
	name string

	// period the time between ticks
	period time.Duration

	// timer the interval timer
	timer goutils.IntervalTimer

	// handler what each tick does
	handler goutils.TimeoutHandler
}

// periodicTriggerImpl implements PeriodicTrigger
type periodicTriggerImpl struct {
	goutils.Component

	// timers every timer, in the order they start: the cleanup timer, then the active timers in
	// config order
	timers []managedTimer

	// wg tracks the timers' goroutines, so Stop can wait for them
	wg *sync.WaitGroup

	// timerCtxCancel ends the context every timer and every tick runs under. Stop calls it, which
	// also cuts short a tick in flight.
	timerCtxCancel context.CancelFunc
}

// NewPeriodicTriggerParams the parameters a PeriodicTrigger is built from.
type NewPeriodicTriggerParams struct {
	// ParentCtx the parent execution context the timers run under
	ParentCtx context.Context

	// Config the work config's `timers` block. Enable is not read: whether to build a
	// PeriodicTrigger at all is the caller's decision.
	Config models.WorkTriggerConfig

	// Client the client every timer submits and cleans up through
	Client Client

	// IntervalTimerFactory optional; nil uses `goutils.GetIntervalTimerInstance`
	IntervalTimerFactory IntervalTimerFactory
}

/*
NewPeriodicTrigger define the timers that submit periodic work, and the cleanup timer.

It builds them, but starts nothing - see Start.

	@param params NewPeriodicTriggerParams - the trigger parameters
	@returns the new periodic trigger
*/
func NewPeriodicTrigger(params NewPeriodicTriggerParams) (PeriodicTrigger, error) {
	logTags := log.Fields{
		"package":   "cairn",
		"module":    "work",
		"component": "periodic-trigger",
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

	if params.Client == nil {
		return nil, goutils.NewValidationError("work client is required", nil, true)
	}

	if err := validate.Struct(&params.Config); err != nil {
		return nil, goutils.NewValidationError("timers config is not valid", err, true)
	}

	for _, active := range params.Config.Active {
		if definition, ok := taskTypes[active.Type]; !ok || definition.timerSubmit == nil {
			return nil, models.NewWorkTriggerError(
				fmt.Sprintf("task type '%s' can't be submitted by a timer", active.Type), nil, true,
			)
		}
	}

	timerFactory := params.IntervalTimerFactory
	if timerFactory == nil {
		timerFactory = goutils.GetIntervalTimerInstance
	}

	// Every timer, and every tick, runs under this one context. So Stop ends them all at once.
	timerCtx, timerCtxCancel := context.WithCancel(params.ParentCtx)

	// The same wait group goes to every timer, and Stop waits on it.
	timerWG := &sync.WaitGroup{}

	client := params.Client
	ageOut := params.Config.TaskAgeOut()

	timerSpecs := []managedTimer{
		{
			name:   "task-cleanup-timer",
			period: params.Config.TaskCleanupInt(),
			// No task types listed, so finished tasks of every type are cleaned up.
			handler: func() error {
				return client.CleanupTerminalTasks(timerCtx, nil, ageOut, time.Now().UTC())
			},
		},
	}
	for _, active := range params.Config.Active {
		period := active.Period()
		submit := taskTypes[active.Type].timerSubmit
		timerSpecs = append(timerSpecs, managedTimer{
			name:   fmt.Sprintf("%s-timer", active.Type),
			period: period,
			handler: func() error {
				deadline := timerDeadline(time.Now().UTC(), period)
				return submit(timerCtx, client, &deadline)
			},
		})
	}

	timers := make([]managedTimer, 0, len(timerSpecs))
	for _, spec := range timerSpecs {
		timer, err := timerFactory(timerCtx, timerWG, log.Fields{
			"package":       "cairn",
			"module":        "work",
			"component":     "periodic-trigger",
			"sub-component": spec.name,
		})
		if err != nil {
			timerCtxCancel()
			return nil, models.NewWorkTriggerError(
				fmt.Sprintf("failed to define %s", spec.name), err, true,
			)
		}
		spec.timer = timer
		timers = append(timers, spec)
	}

	instance := &periodicTriggerImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		timers:         timers,
		wg:             timerWG,
		timerCtxCancel: timerCtxCancel,
	}

	return instance, nil
}

/*
timerDeadline the time a task a timer submits now must finish by: one and a half periods away.

A task still waiting when the next one is due adds nothing, so the Task Engine times it out
instead of running it late. The extra half period lets a task that only ran long still finish.
So the period must be well above how long a task of the type takes.

	@param now time.Time - when the task is submitted
	@param period time.Duration - the timer's period
	@returns the deadline for the task
*/
func timerDeadline(now time.Time, period time.Duration) time.Time {
	return now.Add(period + period/2)
}

/*
Start the timers. Each one keeps ticking until Stop.

A tick's failure goes back to its timer, which logs it and keeps ticking. One lost tick costs one
task, and the next tick submits a fresh one.

If a timer won't start, Start stops the timers it already started, and returns every failure.

	@param ctx context.Context - execution context
*/
func (p *periodicTriggerImpl) Start(_ context.Context) error {
	for idx, oneTimer := range p.timers {
		err := oneTimer.timer.Start(oneTimer.period, oneTimer.handler, false)
		if err == nil {
			continue
		}

		allErrors := []error{
			models.NewWorkTriggerError(fmt.Sprintf("failed to start %s", oneTimer.name), err, true),
		}
		for _, started := range p.timers[:idx] {
			if stopErr := started.timer.Stop(); stopErr != nil {
				allErrors = append(allErrors, models.NewWorkTriggerError(
					fmt.Sprintf("failed to stop %s", started.name), stopErr, true,
				))
			}
		}
		return errors.Join(allErrors...)
	}

	return nil
}

/*
Stop the timers, and wait for them to end. They don't start again afterwards.

Every timer is stopped, whatever the others report. Then the timers' context is cancelled, which
cuts short a tick in flight. Every failure is returned.

	@param ctx context.Context - execution context
*/
func (p *periodicTriggerImpl) Stop(ctx context.Context) error {
	allErrors := []error{}
	for _, oneTimer := range p.timers {
		if err := oneTimer.timer.Stop(); err != nil {
			allErrors = append(allErrors, models.NewWorkTriggerError(
				fmt.Sprintf("failed to stop %s", oneTimer.name), err, true,
			))
		}
	}

	p.timerCtxCancel()

	if err := goutils.TimeBoundedWaitGroupWait(ctx, p.wg, triggerStopWait); err != nil {
		allErrors = append(allErrors, models.NewWorkTriggerError(
			"timers did not end in time", err, true,
		))
	}

	return errors.Join(allErrors...)
}

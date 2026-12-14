// Package app - application entry points
package app //revive:disable-line:var-naming

import (
	"context"
	"fmt"
	"time"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	"github.com/alwitt/goutils"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/apex/log"
)

// Worker a `cairn` worker instance. It runs the parts of background work its work config turns
// on: the Work Scheduler, the Periodic Trigger and the Work Runner.
type Worker interface {
	/*
		Start the worker and its parts

			@param ctx context.Context - execution context
			@param fatalErrors chan error - channel used to broadcast a fatal runtime
				failure back to the caller so it can trigger shutdown
	*/
	Start(ctx context.Context, fatalErrors chan error) error

	/*
		Stop shutdown the worker and its parts

			@param ctx context.Context - execution context
	*/
	Stop(ctx context.Context) error
}

// WorkerFlags this worker instance's own values, from its command line flags.
type WorkerFlags struct {
	// Name the receiver's name, from `--worker-name`. Needed when the runner is on.
	Name string

	// SchedulerInstance i, this scheduler instance's index, from `--scheduler-instance`. Needed
	// when the scheduler is on.
	SchedulerInstance int

	// SchedulerInstances M, how many scheduler instances share the partitions, from
	// `--scheduler-instances`. Needed when the scheduler is on.
	SchedulerInstances int
}

// operatorFactory defines the Work Operator. `work.NewOperator` is the default.
type operatorFactory func(params work.NewOperatorParams) (work.Operator, error)

// Compile time proof that the seam still matches its default.
var _ operatorFactory = work.NewOperator

// workerImpl implements Worker
type workerImpl struct {
	goutils.Component

	// parentCtx parent execution context for all running tasks
	parentCtx context.Context

	// configs the common cairn config
	configs models.ApplicationConfig

	// workConfig the work config: which parts this worker runs, and how
	workConfig models.WorkConfig

	// flags this worker instance's own values
	flags WorkerFlags

	// newOperator builds the Work Operator
	newOperator operatorFactory

	// operator the running Work Operator. Only a successful Start sets it.
	operator work.Operator
}

/*
BuildNewWorker build new cairn worker

It builds nothing. Start builds the Work Operator, because the Operator's fault callback posts to
the channel that only arrives with Start. The Operator checks the parent ctx, the work config
and the flags when it is built.

	@param parentCtx context.Context - parent execution context for all running tasks
	@param configs models.ApplicationConfig - the common cairn config
	@param workConfig models.WorkConfig - the work config
	@param flags WorkerFlags - this worker instance's own values
	@returns new worker
*/
func BuildNewWorker(
	parentCtx context.Context,
	configs models.ApplicationConfig,
	workConfig models.WorkConfig,
	flags WorkerFlags,
) Worker {
	return &workerImpl{
		Component: goutils.Component{
			LogTags: log.Fields{"module": "main", "component": "worker"},
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		parentCtx:   parentCtx,
		configs:     configs,
		workConfig:  workConfig,
		flags:       flags,
		newOperator: work.NewOperator,
	}
}

/*
Start the worker and its parts

It builds the Work Operator, then starts it. A failed build or a failed start cleans up after
itself, so the caller doesn't call Stop after a failed Start.

	@param ctx context.Context - execution context
	@param fatalErrors chan error - channel used to broadcast a fatal runtime
		failure back to the caller so it can trigger shutdown
*/
func (w *workerImpl) Start(ctx context.Context, fatalErrors chan error) error {
	operator, err := w.newOperator(work.NewOperatorParams{
		ParentCtx:      w.parentCtx,
		Configs:        w.configs,
		Work:           w.workConfig,
		WorkerName:     w.flags.Name,
		InstanceIndex:  w.flags.SchedulerInstance,
		TotalInstances: w.flags.SchedulerInstances,
		OnFatal:        w.reportTaskEngineFatal(fatalErrors),
	})
	if err != nil {
		return models.NewBootStrapError("Failed to prepare work operator", err, true)
	}

	if err := operator.Start(ctx); err != nil {
		return models.NewBootStrapError("Failed to start work operator", err, true)
	}

	w.operator = operator
	return nil
}

/*
reportTaskEngineFatal build the callback the Task Engine reports an unrecoverable fault through.

Without it, `tasking`'s default logs the fault and ends the process, which skips every part's
shutdown. This callback hands the fault to the caller instead, so the caller shuts down in order.

	@param fatalErrors chan error - the channel the fault is posted to
	@returns the fault callback
*/
func (w *workerImpl) reportTaskEngineFatal(fatalErrors chan error) taskingModel.OnFatalCB {
	logTags := w.GetLogTagsForContext(w.parentCtx)

	return func(reporter string, err error, timestamp time.Time) {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("reporter", reporter).
			WithField("timestamp", timestamp).
			Error("Task Engine reported an unrecoverable fault")

		/*
			Posted without blocking. The channel's buffer belongs to the caller, and an engine
			goroutine stuck on a full channel would never return. Dropping the post loses nothing:
			it only asks for shutdown, which whatever filled the channel already asked for. The
			fault itself is logged above.
		*/
		select {
		case fatalErrors <- goutils.NewRuntimeError(
			fmt.Sprintf("Task Engine component '%s' hit an unrecoverable fault", reporter), err, true,
		):
		default:
		}
	}
}

/*
Stop shutdown the worker and its parts

Without a running Work Operator, because Start was never called or failed, it does nothing.

	@param ctx context.Context - execution context
*/
func (w *workerImpl) Stop(ctx context.Context) error {
	if w.operator == nil {
		return nil
	}

	if err := w.operator.Stop(ctx); err != nil {
		return models.NewShutdownError("Failed to stop work operator", err, true)
	}

	return nil
}

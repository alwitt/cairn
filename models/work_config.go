package models

import (
	"fmt"
	"time"

	"github.com/alwitt/goutils"
	"github.com/go-playground/validator/v10"
	"github.com/spf13/viper"
)

// ======================================================================================
// Task Types

/*
TaskTypeENUM a kind of background work cairn runs on the Task Engine.

The type ties the two config files together: it keys the work queue in the common config's
`tasking.queues.runner`, and names the active timers and supported tasks in the work config.

Values must be lowercase. Viper lowercases config keys, and these values are used as keys.
*/
type TaskTypeENUM string

const (
	// TaskTypeMaintenance one maintenance sweep
	TaskTypeMaintenance TaskTypeENUM = "maintenance"
)

// Values return all valid TaskTypeENUM values
func (TaskTypeENUM) Values() []TaskTypeENUM {
	return []TaskTypeENUM{
		TaskTypeMaintenance,
	}
}

// ======================================================================================
// Work Config

// WorkSchedulerConfig the Cairn Work Scheduler: the `tasking` scheduler partitions this worker
// owns.
type WorkSchedulerConfig struct {
	// Enable whether this worker runs the Work Scheduler
	Enable bool `mapstructure:"enable" json:"enable"`

	// MaintenanceIntSec number of seconds between each partition's own maintenance sweep. This is
	// `tasking`'s backstop for timed out and stalled executions, not cairn's maintenance task.
	// `tasking` refuses less than 10.
	MaintenanceIntSec int `mapstructure:"maintenanceIntSec" json:"maintenanceIntSec" validate:"required,gte=10"`

	// CancellationGraceIntSec how long an execution may sit CANCELLING, in seconds, before the
	// scheduler settles it CANCELLED. `tasking` refuses less than 10.
	CancellationGraceIntSec int `mapstructure:"cancellationGraceIntSec" json:"cancellationGraceIntSec" validate:"required,gte=10"`
}

/*
WorkTimerConfig one periodic timer, which submits a task of its type every period.

Each timer must run on exactly one worker. Two would submit each period's task twice.
*/
type WorkTimerConfig struct {
	// Type the task type the timer submits
	Type TaskTypeENUM `mapstructure:"type" json:"type" validate:"required,task_type"`

	// PeriodIntSec number of seconds between submissions
	PeriodIntSec int `mapstructure:"periodIntSec" json:"periodIntSec" validate:"required,gt=0"`
}

// Period convert PeriodIntSec to time.Duration
func (c WorkTimerConfig) Period() time.Duration {
	return time.Second * time.Duration(c.PeriodIntSec)
}

/*
WorkTriggerConfig the Cairn Periodic Trigger: the timers that submit periodic work, and the timer
that cleans up finished tasks.

The cleanup timer deletes finished tasks of every type once they are older than TaskAgeOutSec.
*/
type WorkTriggerConfig struct {
	// Enable whether this worker runs the Periodic Trigger
	Enable bool `mapstructure:"enable" json:"enable"`

	// TaskCleanupIntSec number of seconds between cleanups of finished tasks
	TaskCleanupIntSec int `mapstructure:"taskCleanupIntSec" json:"taskCleanupIntSec" validate:"required,gt=0"`

	// TaskAgeOutSec number of seconds a finished task is kept before it is deleted from the Task
	// Engine's database. The same for every task type.
	TaskAgeOutSec int `mapstructure:"taskAgeOutSec" json:"taskAgeOutSec" validate:"required,gt=0"`

	// Active the timers that submit periodic work, one per task type
	Active []WorkTimerConfig `mapstructure:"active" json:"active" validate:"omitempty,dive"`
}

// TaskCleanupInt convert TaskCleanupIntSec to time.Duration
func (c WorkTriggerConfig) TaskCleanupInt() time.Duration {
	return time.Second * time.Duration(c.TaskCleanupIntSec)
}

// TaskAgeOut convert TaskAgeOutSec to time.Duration
func (c WorkTriggerConfig) TaskAgeOut() time.Duration {
	return time.Second * time.Duration(c.TaskAgeOutSec)
}

// WorkTaskConfig one task type the Work Runner runs.
type WorkTaskConfig struct {
	// Type the task type
	Type TaskTypeENUM `mapstructure:"type" json:"type" validate:"required,task_type"`

	// Workers how many tasks of this type the worker runs at once
	Workers int `mapstructure:"workers" json:"workers" validate:"required,gte=1"`
}

// WorkRunnerConfig the Cairn Work Runner: the `tasking` receiver, and the task types it runs.
type WorkRunnerConfig struct {
	// Enable whether this worker runs the Work Runner
	Enable bool `mapstructure:"enable" json:"enable"`

	// Supported the task types this worker runs
	Supported []WorkTaskConfig `mapstructure:"supported" json:"supported" validate:"omitempty,dive"`
}

/*
Supports whether the Work Runner is on and runs the task type.

	@param taskType TaskTypeENUM - the task type
	@returns true when the runner is on and lists the type in `supported`
*/
func (c WorkRunnerConfig) Supports(taskType TaskTypeENUM) bool {
	if !c.Enable {
		return false
	}
	for _, oneTask := range c.Supported {
		if oneTask.Type == taskType {
			return true
		}
	}
	return false
}

/*
WorkConfig the work config file: what one worker runs, and how.

It is read with its own viper instance, separate from the common cairn config. The queues it
relies on are in the common config, in TaskEngineConfig.Queues, because every process needs them.
*/
type WorkConfig struct {
	// Schedulers the Cairn Work Scheduler
	Schedulers WorkSchedulerConfig `mapstructure:"schedulers" json:"schedulers" validate:"required"`

	// Timers the Cairn Periodic Trigger
	Timers WorkTriggerConfig `mapstructure:"timers" json:"timers" validate:"required"`

	// Tasks the Cairn Work Runner
	Tasks WorkRunnerConfig `mapstructure:"tasks" json:"tasks" validate:"required"`
}

/*
Validate check the work config, on its own and against the queues in the common config.

The validator checks the fields first. Then come the rules that span fields. At least one of the
Work Scheduler, the Periodic Trigger and the Work Runner is on. No task type has two timers. With
the Work Runner on, it supports at least one task type, and none twice. Every task type the file
names has a work queue in the common config.

The Periodic Trigger may be on with no active timers. Then it only cleans up finished tasks.

	@param validate *validator.Validate - a validator set up with RegisterWithValidator
	@param queues TaskingQueuesConfig - the queues from the common config
	@returns nil if the config is valid
*/
func (c WorkConfig) Validate(validate *validator.Validate, queues TaskingQueuesConfig) error {
	if err := validate.Struct(&c); err != nil {
		return goutils.NewValidationError("work config is not valid", err, true)
	}

	if !c.Schedulers.Enable && !c.Timers.Enable && !c.Tasks.Enable {
		return goutils.NewValidationError(
			"work config turns on none of the scheduler, the timers and the runner", nil, true,
		)
	}

	timed := map[TaskTypeENUM]bool{}
	for _, timer := range c.Timers.Active {
		if timed[timer.Type] {
			return goutils.NewValidationError(
				fmt.Sprintf("task type '%s' is listed twice in timers.active", timer.Type), nil, true,
			)
		}
		timed[timer.Type] = true
	}

	if c.Tasks.Enable && len(c.Tasks.Supported) == 0 {
		return goutils.NewValidationError(
			"the runner is on, but supports no task type", nil, true,
		)
	}

	supported := map[TaskTypeENUM]bool{}
	for _, task := range c.Tasks.Supported {
		if supported[task.Type] {
			return goutils.NewValidationError(
				fmt.Sprintf("task type '%s' is listed twice in tasks.supported", task.Type), nil, true,
			)
		}
		supported[task.Type] = true
	}

	namedTypes := []TaskTypeENUM{}
	for _, timer := range c.Timers.Active {
		namedTypes = append(namedTypes, timer.Type)
	}
	for _, task := range c.Tasks.Supported {
		namedTypes = append(namedTypes, task.Type)
	}
	for _, taskType := range namedTypes {
		if _, ok := queues.Runner[taskType]; !ok {
			return goutils.NewValidationError(
				fmt.Sprintf(
					"task type '%s' has no work queue in the common config's tasking.queues.runner",
					taskType,
				), nil, true,
			)
		}
	}

	return nil
}

/*
InstallDefaultWorkConfigValues set up the work config defaults on a viper instance.

It takes the instance as a parameter, rather than using viper's global one, because the common
cairn config uses the global instance and the two files must not mix.

The Work Scheduler, the Periodic Trigger and the Work Runner are off by default, so a worker runs
only what its file turns on. A timer must run on exactly one worker, so none is active unless a
file lists it.

	@param v *viper.Viper - the viper instance the work config is read with
*/
func InstallDefaultWorkConfigValues(v *viper.Viper) {
	// Default Work Scheduler config
	v.SetDefault("schedulers.enable", false)
	// The engine's own backstop sweep. Frequent enough that a timed out execution is noticed
	// promptly.
	v.SetDefault("schedulers.maintenanceIntSec", 30)
	v.SetDefault("schedulers.cancellationGraceIntSec", 60)

	// Default Periodic Trigger config. The active timers have no default: a file states which
	// timers run.
	v.SetDefault("timers.enable", false)
	v.SetDefault("timers.taskCleanupIntSec", 300)
	// A day of task history, which is long enough for an operator to look into yesterday's tasks.
	v.SetDefault("timers.taskAgeOutSec", 86400)

	// Default Work Runner config. The supported task types have no default: a runner states
	// what it runs.
	v.SetDefault("tasks.enable", false)
}

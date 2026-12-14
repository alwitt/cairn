package models_test

import (
	"strings"
	"testing"
	"time"

	"github.com/alwitt/cairn/models"
	"github.com/go-playground/validator/v10"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
)

// unitTestWorkConfigExample the example work config file from TODO.md: a worker that runs all
// three blocks and the maintenance timer.
const unitTestWorkConfigExample = `
schedulers:
  enable: true
  maintenanceIntSec: 30
  cancellationGraceIntSec: 60

timers:
  enable: true
  taskCleanupIntSec: 300
  taskAgeOutSec: 86400
  active:
    - type: maintenance
      periodIntSec: 60

tasks:
  enable: true
  supported:
    - type: maintenance
      workers: 1
`

// unitTestQueues the common config's queues, with a work queue for every task type.
func unitTestQueues() models.TaskingQueuesConfig {
	return models.TaskingQueuesConfig{
		Scheduler: models.SchedulerQueuesConfig{
			Task: models.SchedulerQueueConfig{Name: "unit-test-scheduler", TotalPartitions: 8},
		},
		Runner: map[models.TaskTypeENUM]models.TaskEngineQueueParam{
			models.TaskTypeMaintenance: {
				Name:  "unit-test-maintenance-queue",
				Retry: models.TaskEngineRetryParam{InitialDelaySec: 1},
			},
		},
	}
}

/*
readUnitTestWorkConfig read a YAML work config over the defaults, the way a worker reads its file.

	@param t *testing.T - the running test
	@param content string - the YAML content of the file
	@returns the work config
*/
func readUnitTestWorkConfig(t *testing.T, content string) models.WorkConfig {
	t.Helper()
	assert := assert.New(t)

	v := viper.New()
	models.InstallDefaultWorkConfigValues(v)
	v.SetConfigType("yaml")
	assert.Nil(v.ReadConfig(strings.NewReader(content)))

	var config models.WorkConfig
	assert.Nil(v.Unmarshal(&config))

	return config
}

// TestWorkConfig validates reading and checking the work config file.
func TestWorkConfig(t *testing.T) {
	validate := validator.New()
	assert.Nil(t, models.RegisterWithValidator(validate))

	// Case 1: the example file parses, every value lands, and the result is valid.
	t.Run("reads the example file", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestWorkConfig(t, unitTestWorkConfigExample)
		assert.Nil(config.Validate(validate, unitTestQueues()))

		assert.True(config.Schedulers.Enable)
		assert.Equal(30, config.Schedulers.MaintenanceIntSec)
		assert.Equal(60, config.Schedulers.CancellationGraceIntSec)

		assert.True(config.Timers.Enable)
		assert.Equal(time.Minute*5, config.Timers.TaskCleanupInt())
		assert.Equal(time.Hour*24, config.Timers.TaskAgeOut())
		assert.Equal(
			[]models.WorkTimerConfig{{Type: models.TaskTypeMaintenance, PeriodIntSec: 60}},
			config.Timers.Active,
		)
		assert.Equal(time.Minute, config.Timers.Active[0].Period())

		assert.True(config.Tasks.Enable)
		assert.Equal(
			[]models.WorkTaskConfig{{Type: models.TaskTypeMaintenance, Workers: 1}},
			config.Tasks.Supported,
		)
	})

	// Case 2: the defaults turn nothing on, so a file has to. Turning on any one block is
	// enough, the timers included: they don't need a scheduler in the same worker.
	t.Run("needs a file to turn something on", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestWorkConfig(t, "")
		err := config.Validate(validate, unitTestQueues())
		assert.NotNil(err)
		assert.Contains(err.Error(), "turns on none of")

		config = readUnitTestWorkConfig(t, "schedulers:\n  enable: true\n")
		assert.Nil(config.Validate(validate, unitTestQueues()))
		assert.False(config.Timers.Enable)

		// With no active timer, only the cleanup timer runs, on the defaults.
		config = readUnitTestWorkConfig(t, "timers:\n  enable: true\n")
		assert.Nil(config.Validate(validate, unitTestQueues()))
		assert.False(config.Schedulers.Enable)
		assert.Equal(300, config.Timers.TaskCleanupIntSec)
		assert.Equal(86400, config.Timers.TaskAgeOutSec)
		assert.Empty(config.Timers.Active)
	})

	// Case 3: each rule fails on its own. The expected text names the rule, so a case cannot
	// pass because a different rule fired.
	t.Run("rejects a broken file", func(t *testing.T) {
		assert := assert.New(t)

		for name, broken := range map[string]struct {
			content string
			wantErr string
		}{
			"a timer type listed twice": {
				content: "timers: {enable: true, active: " +
					"[{type: maintenance, periodIntSec: 60}, {type: maintenance, periodIntSec: 90}]}\n",
				wantErr: "listed twice in timers.active",
			},
			"runner on with no supported types": {
				content: "tasks: {enable: true}\n",
				wantErr: "supports no task type",
			},
			"a supported type listed twice": {
				content: "tasks: {enable: true, supported: " +
					"[{type: maintenance, workers: 1}, {type: maintenance, workers: 2}]}\n",
				wantErr: "listed twice in tasks.supported",
			},
			"an unknown timer type": {
				content: "timers: {enable: true, active: [{type: unknown, periodIntSec: 60}]}\n",
				wantErr: "work config is not valid",
			},
			"an unknown supported type": {
				content: "tasks: {enable: true, supported: [{type: unknown, workers: 1}]}\n",
				wantErr: "work config is not valid",
			},
			"a timer period of 0": {
				content: "timers: {enable: true, active: [{type: maintenance, periodIntSec: 0}]}\n",
				wantErr: "work config is not valid",
			},
			"a cleanup interval of 0": {
				content: "timers: {enable: true, taskCleanupIntSec: 0}\n",
				wantErr: "work config is not valid",
			},
			"a task age out of 0": {
				content: "timers: {enable: true, taskAgeOutSec: 0}\n",
				wantErr: "work config is not valid",
			},
			"a partition sweep below 10 seconds": {
				content: "schedulers: {enable: true, maintenanceIntSec: 9}\n",
				wantErr: "work config is not valid",
			},
			"zero workers": {
				content: "tasks: {enable: true, supported: [{type: maintenance, workers: 0}]}\n",
				wantErr: "work config is not valid",
			},
		} {
			config := readUnitTestWorkConfig(t, broken.content)
			err := config.Validate(validate, unitTestQueues())
			if assert.NotNil(err, "%s should be rejected", name) {
				assert.Contains(err.Error(), broken.wantErr, name)
			}
		}
	})

	// Case 4: every type the file names needs a work queue in the common config, or the
	// scheduler has nowhere to send it. A type named only by a timer counts too.
	t.Run("rejects a type with no work queue", func(t *testing.T) {
		assert := assert.New(t)

		noQueues := unitTestQueues()
		noQueues.Runner = map[models.TaskTypeENUM]models.TaskEngineQueueParam{}

		for name, content := range map[string]string{
			"the example file": unitTestWorkConfigExample,
			"a timers-only file": "timers: {enable: true, " +
				"active: [{type: maintenance, periodIntSec: 60}]}\n",
		} {
			config := readUnitTestWorkConfig(t, content)
			assert.Nil(config.Validate(validate, unitTestQueues()), "%s should be valid", name)

			err := config.Validate(validate, noQueues)
			if assert.NotNil(err, "%s should be rejected without a work queue", name) {
				assert.Contains(err.Error(), "has no work queue", name)
			}
		}
	})

	// Case 5: the work config defaults go on the instance they are given, and never reach the
	// global viper the common config uses.
	t.Run("leaves the global viper alone", func(t *testing.T) {
		assert := assert.New(t)

		viper.Reset()
		t.Cleanup(viper.Reset)

		v := viper.New()
		models.InstallDefaultWorkConfigValues(v)

		assert.True(v.IsSet("schedulers.maintenanceIntSec"))
		assert.False(viper.IsSet("schedulers.maintenanceIntSec"))
	})
}

// TestWorkRunnerSupports checks that the runner supports a task type only when it is on and lists
// the type.
func TestWorkRunnerSupports(t *testing.T) {
	assert := assert.New(t)

	supported := []models.WorkTaskConfig{{Type: models.TaskTypeMaintenance, Workers: 1}}

	assert.True(
		models.WorkRunnerConfig{Enable: true, Supported: supported}.
			Supports(models.TaskTypeMaintenance),
		"an on runner that lists the type supports it",
	)
	assert.False(
		models.WorkRunnerConfig{Enable: false, Supported: supported}.
			Supports(models.TaskTypeMaintenance),
		"an off runner supports nothing",
	)
	assert.False(
		models.WorkRunnerConfig{Enable: true}.Supports(models.TaskTypeMaintenance),
		"an on runner doesn't support a type it doesn't list",
	)
}

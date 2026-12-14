// Package main - application entry point
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alwitt/cairn/app"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	apexJSON "github.com/apex/log/handlers/json"
	"github.com/go-playground/validator/v10"
	"github.com/spf13/viper"
	"github.com/urfave/cli/v2"
)

// serverArgs the arguments the API server sub-command is run with
type serverArgs struct {
	ConfigFile string `validate:"required,file"`

	// SQLPassword cairn's database user password
	SQLPassword string `validate:"required"`

	// S3Creds the object store credentials. Both keys are `validate:"required"`.
	S3Creds goutils.S3Credentials
}

// workerArgs the arguments the worker sub-command is run with
type workerArgs struct {
	ConfigFile string `validate:"required,file"`

	// WorkConfigFile the work config file: which parts this worker runs, and how
	WorkConfigFile string `validate:"required,file"`

	// TaskingSQLPassword the Task Engine database's user password.
	//
	// Its own credential rather than a reuse of the application's: the Task Engine's schema is a
	// separate database (see models.SQLPersistenceConfig.TaskEngine), which a deployment is free
	// to place on a different server under a different user.
	TaskingSQLPassword string `validate:"required"`

	// SQLPassword cairn's database user password. Needed only when the runner supports
	// `maintenance`; runWorker checks it after it reads the work config.
	SQLPassword string

	// S3Creds the object store credentials. Needed only when the runner supports `maintenance`;
	// runWorker checks them after it reads the work config.
	S3Creds goutils.S3Credentials `validate:"-"`

	// WorkerName the receiver's name. The Work Operator checks it when the runner is on.
	WorkerName string

	// SchedulerInstance i, this scheduler instance's index
	SchedulerInstance int

	// SchedulerInstances M, how many scheduler instances share the partitions
	SchedulerInstances int
}

type cliArgs struct {
	JSONLog  bool
	LogLevel string `validate:"required,oneof=debug info warn error"`
	Hostname string
}

/*
runnable the lifecycle every application entry point exposes.

Both `app.Server` and `app.Worker` satisfy it as written, which is what lets one startup and
shutdown routine serve either of them.
*/
type runnable interface {
	// Start the component, broadcasting a fatal runtime failure back on fatalErrors
	Start(ctx context.Context, fatalErrors chan error) error

	// Stop shutdown the component
	Stop(ctx context.Context) error
}

var cmdArgs cliArgs

var svrArgs serverArgs

var wkrArgs workerArgs

var logTags log.Fields

// @title cairn
// @version v0.1.0
// @description Artifacts Management For Agent Environments
// @host localhost:44123
// @BasePath /
// @query.collection.format multi
func main() {
	hostname, err := os.Hostname()
	if err != nil {
		log.WithError(err).Fatal("Unable to read hostname")
	}
	cmdArgs.Hostname = hostname
	logTags = log.Fields{
		"package":   "cairn",
		"module":    "main",
		"component": "main",
		"instance":  hostname,
	}

	app := &cli.App{
		Version:     "v0.1.0",
		Usage:       "application entrypoint",
		Description: "Artifacts Management For Agent Environments",
		Flags: []cli.Flag{
			// LOGGING
			&cli.BoolFlag{
				Name:        "json-log",
				Usage:       "Whether to log in JSON format",
				Aliases:     []string{"j"},
				EnvVars:     []string{"LOG_AS_JSON"},
				Value:       false,
				DefaultText: "false",
				Destination: &cmdArgs.JSONLog,
				Required:    false,
			},
			&cli.StringFlag{
				Name:        "log-level",
				Usage:       "Logging level: [debug info warn error]",
				Aliases:     []string{"l"},
				EnvVars:     []string{"LOG_LEVEL"},
				Value:       "warn",
				DefaultText: "warn",
				Destination: &cmdArgs.LogLevel,
				Required:    false,
			},
		},
		Commands: []*cli.Command{
			{
				Name:        "server",
				Aliases:     []string{"svr"},
				Usage:       "Run application server",
				Description: "Start the REST API server",
				Flags: append(
					[]cli.Flag{
						// Config file
						configFileFlag(&svrArgs.ConfigFile),
					},
					credentialFlags(&svrArgs.SQLPassword, &svrArgs.S3Creds, true)...,
				),
				Action: runApplicationServer,
			},
			{
				Name:    "worker",
				Aliases: []string{"wkr"},
				Usage:   "Run a background work worker",
				Description: "Start a worker. Its work config file decides which parts it runs: " +
					"the Work Scheduler, the Periodic Trigger and the Work Runner. Workers can run " +
					"side by side, but each active timer and each scheduler index must run on " +
					"exactly one worker. --sql-pw, --s3-access-key and --s3-secret-key are needed " +
					"only when the runner supports maintenance",
				Flags: append(
					[]cli.Flag{
						// Config files
						configFileFlag(&wkrArgs.ConfigFile),
						&cli.StringFlag{
							Name:        "work-config-file",
							Usage:       "Work config file",
							Aliases:     []string{"w"},
							EnvVars:     []string{"CAIRN_WORK_CONFIG_FILE"},
							Destination: &wkrArgs.WorkConfigFile,
							Required:    true,
						},
						// Task Engine SQL Persistence
						&cli.StringFlag{
							Name:        "tasking-sql-pw",
							Usage:       "Task Engine SQL DB User Password",
							EnvVars:     []string{"CAIRN_TASKING_SQL_PASSWORD"},
							Destination: &wkrArgs.TaskingSQLPassword,
							Required:    true,
						},
						// Worker instance
						&cli.StringFlag{
							Name: "worker-name",
							Usage: "The Task Engine receiver's name. Unique per worker, and the " +
								"same across that worker's restarts. Needed when the runner is on",
							EnvVars:     []string{"CAIRN_WORKER_NAME"},
							Destination: &wkrArgs.WorkerName,
							Required:    false,
						},
						&cli.IntFlag{
							Name:        "scheduler-instance",
							Usage:       "This scheduler instance's index i, in [0, M)",
							EnvVars:     []string{"CAIRN_SCHEDULER_INSTANCE"},
							Value:       0,
							DefaultText: "0",
							Destination: &wkrArgs.SchedulerInstance,
							Required:    false,
						},
						&cli.IntFlag{
							Name:        "scheduler-instances",
							Usage:       "M, how many scheduler instances share the partitions",
							EnvVars:     []string{"CAIRN_SCHEDULER_INSTANCES"},
							Value:       1,
							DefaultText: "1",
							Destination: &wkrArgs.SchedulerInstances,
							Required:    false,
						},
					},
					credentialFlags(&wkrArgs.SQLPassword, &wkrArgs.S3Creds, false)...,
				),
				Action: runWorker,
			},
		},
	}

	err = app.Run(os.Args)
	if err != nil {
		deepestErrorsWithStack := goutils.AllDeepestErrorsWithTrace(err)
		logEntry := log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags))
		if deepestErrorsWithStack != nil {
			logEntry.Fatalf(
				"Program encountered error:\n%s", goutils.PrintErrorsWithTrace(deepestErrorsWithStack),
			)
		} else {
			logEntry.Fatal("Program encountered error")
		}
	}
}

/*
configFileFlag define the server config file flag.

Shared by every sub-command rather than restated by each, so the flag name, alias, and environment
variable an operator reaches the config through cannot come to differ between them.

	@param dest *string - where the flag's value is stored
	@returns the config file flag
*/
func configFileFlag(dest *string) cli.Flag {
	return &cli.StringFlag{
		Name:        "config-file",
		Usage:       "Server config file",
		Aliases:     []string{"c"},
		EnvVars:     []string{"CAIRN_CONFIG_FILE"},
		Destination: dest,
		Required:    true,
	}
}

/*
credentialFlags define the flags for cairn's DB password and the object store keys.

Shared by every sub-command that takes them, as configFileFlag is, so the names and environment
variables can't come to differ between them.

	@param sqlPassword *string - where cairn's DB password is stored
	@param s3Creds *goutils.S3Credentials - where the object store keys are stored
	@param required bool - whether urfave/cli requires the flags
	@returns the credential flags
*/
func credentialFlags(
	sqlPassword *string, s3Creds *goutils.S3Credentials, required bool,
) []cli.Flag {
	return []cli.Flag{
		// SQL Persistence
		&cli.StringFlag{
			Name:        "sql-pw",
			Usage:       "SQL DB User Password",
			EnvVars:     []string{"CAIRN_APP_SQL_PASSWORD"},
			Destination: sqlPassword,
			Required:    required,
		},
		// Object Store
		&cli.StringFlag{
			Name:        "s3-access-key",
			Usage:       "Object Store Access Key",
			EnvVars:     []string{"CAIRN_S3_ACCESS_KEY"},
			Destination: &s3Creds.AccessKey,
			Required:    required,
		},
		&cli.StringFlag{
			Name:        "s3-secret-key",
			Usage:       "Object Store Secret Key",
			EnvVars:     []string{"CAIRN_S3_SECRET_KEY"},
			Destination: &s3Creds.SecretAccessKey,
			Required:    required,
		},
	}
}

// setupLogging helper function to prepare the app logging
func setupLogging() {
	if cmdArgs.JSONLog {
		log.SetHandler(apexJSON.New(os.Stderr))
	}
	switch cmdArgs.LogLevel {
	case "debug":
		log.SetLevel(log.DebugLevel)
	case "info":
		log.SetLevel(log.InfoLevel)
	case "warn":
		log.SetLevel(log.WarnLevel)
	case "error":
		log.SetLevel(log.ErrorLevel)
	default:
		log.SetLevel(log.ErrorLevel)
	}
}

/*
prepareRuntime process the arguments every sub-command is run with, and prepare the process.

The general arguments are validated before logging is configured, so an unusable `--log-level` is
reported rather than acted on.

	@returns the validator the remainder of the startup is checked with
*/
func prepareRuntime() (*validator.Validate, error) {
	validate := validator.New()

	// Validate general config
	if err := validate.Struct(&cmdArgs); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			Error("Invalid application args")
		return nil, err
	}

	setupLogging()

	if err := models.RegisterWithValidator(validate); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			Error("Failed to register config validators")
		return nil, err
	}

	return validate, nil
}

/*
configCredentials the credentials an entry point installs onto the common config.

Each is optional. A nil field is left unset, for an entry point that doesn't use that database or
the object store.
*/
type configCredentials struct {
	// SQLPassword cairn's database user password
	SQLPassword *string

	// TaskingSQLPassword the Task Engine database's user password
	TaskingSQLPassword *string

	// S3 the object store credentials
	S3 *goutils.S3Credentials
}

/*
loadApplicationConfig read the server config file, install the credentials onto it, and validate
the result.

	@param validate *validator.Validate - the validator to check the config with
	@param configFile string - the server config file to read
	@param creds configCredentials - the credentials to install. A nil field is left unset.
	@returns the application config
*/
func loadApplicationConfig(
	validate *validator.Validate, configFile string, creds configCredentials,
) (models.ApplicationConfig, error) {
	var configs models.ApplicationConfig

	// Process the config file
	models.InstallDefaultServerConfigValues()
	viper.SetConfigFile(configFile)
	if err := viper.ReadInConfig(); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("file", configFile).
			Error("Failed to read server config file")
		return configs, err
	}
	if err := viper.Unmarshal(&configs); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("file", configFile).
			Error("Server config content not valid")
		return configs, err
	}

	// Install credentials - SQL
	if creds.SQLPassword != nil {
		configs.Persistence.SQL.Application.Password = creds.SQLPassword
	}
	if creds.TaskingSQLPassword != nil {
		configs.Persistence.SQL.TaskEngine.Password = creds.TaskingSQLPassword
	}
	// Install credentials - Object Store
	if creds.S3 != nil {
		configs.Artifact.ObjectStore.Creds = *creds.S3
	}

	if err := validate.Struct(&configs); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("file", configFile).
			Error("Server config failed validation")
		return configs, err
	}

	return configs, nil
}

/*
loadWorkConfig read the work config file, and check it against the queues in the common config.

It reads the file with its own viper instance. The common config uses viper's global instance,
and the two must not mix.

	@param validate *validator.Validate - the validator to check the config with
	@param workConfigFile string - the work config file to read
	@param queues models.TaskingQueuesConfig - the queues from the common config
	@returns the work config
*/
func loadWorkConfig(
	validate *validator.Validate, workConfigFile string, queues models.TaskingQueuesConfig,
) (models.WorkConfig, error) {
	var workConfig models.WorkConfig

	workViper := viper.New()
	models.InstallDefaultWorkConfigValues(workViper)
	workViper.SetConfigFile(workConfigFile)
	if err := workViper.ReadInConfig(); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("file", workConfigFile).
			Error("Failed to read work config file")
		return workConfig, err
	}
	if err := workViper.Unmarshal(&workConfig); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("file", workConfigFile).
			Error("Work config content not valid")
		return workConfig, err
	}

	if err := workConfig.Validate(validate, queues); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("file", workConfigFile).
			Error("Work config failed validation")
		return workConfig, err
	}

	return workConfig, nil
}

/*
runUntilShutdown start an application entry point and run it until it is asked to stop.

Termination comes from one of two places: a shutdown signal, or a fatal runtime failure the
component reported for itself. Either way the component is stopped before returning.

	@param runtimeCtx context.Context - the process's execution context
	@param name string - the entry point's name, recorded on anything logged here
	@param component runnable - the entry point to run
	@param fatalBufferLen int - how many fatal failures the component can report without blocking
	    on the send. Sized by the caller, which is what knows how many independent things inside
	    the component could fail at once.
*/
func runUntilShutdown(
	runtimeCtx context.Context, name string, component runnable, fatalBufferLen int,
) error {
	entryTags := goutils.UpdateCodePositionInTags(logTags)
	entryTags["entrypoint"] = name

	fatalErrors := make(chan error, fatalBufferLen)
	if err := component.Start(runtimeCtx, fatalErrors); err != nil {
		log.WithError(err).WithFields(entryTags).Error("Initialization failed")
		return err
	}

	// ------------------------------------------------------------------------------------
	// Wait for termination: either a shutdown signal (runCtx cancelled) or a fatal
	// runtime failure reported by the component.

	// Derive a context that is cancelled on SIGINT (Ctrl+C) or SIGTERM (the signal
	// orchestrators such as Docker / Kubernetes / systemd send for graceful shutdown).
	runCtx, stop := signal.NotifyContext(runtimeCtx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case <-runCtx.Done():
	case err := <-fatalErrors:
		log.WithError(err).WithFields(entryTags).Error("Runtime failure; initiating shutdown")
	}

	// Restore default signal handling so a second SIGINT/SIGTERM force-quits the process
	// instead of being swallowed while shutdown is in progress.
	stop()

	// Stop the component using a fresh, short-lived context: runCtx is already cancelled,
	// which would otherwise blow through the shutdown timeouts immediately.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second*30)
	defer stopCancel()
	if err := component.Stop(stopCtx); err != nil {
		log.WithError(err).WithFields(entryTags).Error("Shutdown failed")
		return err
	}

	return nil
}

// runApplicationServer run the cairn application server
func runApplicationServer(ctx *cli.Context) error {
	validate, err := prepareRuntime()
	if err != nil {
		return err
	}

	// Process server config
	if err := validate.Struct(&svrArgs); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			Error("Invalid server args")
		return err
	}

	// The server opens no Task Engine database, so it is not asked for that credential.
	configs, err := loadApplicationConfig(validate, svrArgs.ConfigFile, configCredentials{
		SQLPassword: &svrArgs.SQLPassword,
		S3:          &svrArgs.S3Creds,
	})
	if err != nil {
		return err
	}

	// ------------------------------------------------------------------------------------
	// Build and start server

	server, err := app.BuildNewServer(ctx.Context, configs)
	if err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			Error("Server construction failed")
		return err
	}

	// Buffered so a failing server goroutine never blocks on the send; sized for both
	// the API and metrics servers in case they fail concurrently.
	return runUntilShutdown(ctx.Context, "server", server, 2)
}

/*
checkMaintenanceCredentials check the credentials the maintenance processor needs: cairn's DB
password and the object store keys.

Only a worker whose runner supports `maintenance` needs them. That depends on the work config, so
urfave/cli can't mark the flags required.

	@param validate *validator.Validate - the validator to check the keys with
	@returns nil when they are all set
*/
func checkMaintenanceCredentials(validate *validator.Validate) error {
	if wkrArgs.SQLPassword == "" {
		return models.NewBootStrapError(
			"--sql-pw is required when the runner supports maintenance", nil, true,
		)
	}
	if err := validate.Struct(&wkrArgs.S3Creds); err != nil {
		return models.NewBootStrapError(
			"--s3-access-key and --s3-secret-key are required when the runner supports maintenance",
			err, true,
		)
	}
	return nil
}

/*
runWorker run a cairn worker.

Its work config file decides which parts it runs: the Work Scheduler, the Periodic Trigger and the
Work Runner. Workers can run side by side, but each active timer and each scheduler index must run
on exactly one worker. Each worker name must be unique, and the same across that worker's
restarts.
*/
func runWorker(ctx *cli.Context) error {
	validate, err := prepareRuntime()
	if err != nil {
		return err
	}

	// Process worker config
	if err := validate.Struct(&wkrArgs); err != nil {
		log.
			WithError(err).
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			Error("Invalid worker args")
		return err
	}

	configs, err := loadApplicationConfig(validate, wkrArgs.ConfigFile, configCredentials{
		SQLPassword:        &wkrArgs.SQLPassword,
		TaskingSQLPassword: &wkrArgs.TaskingSQLPassword,
		S3:                 &wkrArgs.S3Creds,
	})
	if err != nil {
		return err
	}

	workConfig, err := loadWorkConfig(validate, wkrArgs.WorkConfigFile, configs.TaskEngine.Queues)
	if err != nil {
		return err
	}

	if workConfig.Tasks.Supports(models.TaskTypeMaintenance) {
		if err := checkMaintenanceCredentials(validate); err != nil {
			log.
				WithError(err).
				WithFields(goutils.UpdateCodePositionInTags(logTags)).
				Error("Invalid worker args")
			return err
		}
	}

	// ------------------------------------------------------------------------------------
	// Build and start worker

	worker := app.BuildNewWorker(ctx.Context, configs, workConfig, app.WorkerFlags{
		Name:               wkrArgs.WorkerName,
		SchedulerInstance:  wkrArgs.SchedulerInstance,
		SchedulerInstances: wkrArgs.SchedulerInstances,
	})

	// Buffered so a failing Task Engine goroutine never blocks on the send; sized for the
	// scheduler group and the receiver, each of which reports at most one fault.
	return runUntilShutdown(ctx.Context, "worker", worker, 2)
}

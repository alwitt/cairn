package work

import (
	"context"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/maintenance"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/alwitt/goutils/runtime"
	"gorm.io/gorm/logger"
)

/*
BuildMaintenanceOperator build the maintenance operator, which is the processor of the
`maintenance` task type.

It builds the operator's own parts: cairn's DB client, the object store client manager and the
volume manager. It builds no Task Engine persistence and no Redis client; the operator doesn't
use them.

The volume manager is started last, so a failure before it leaves nothing to clean up. The
returned cleanup releases it. The caller calls the cleanup when the worker stops.

	@param parentCtx context.Context - parent execution context
	@param configs models.ApplicationConfig - the common cairn config
	@returns the new maintenance operator, and the cleanup for its volume manager
*/
func BuildMaintenanceOperator(
	parentCtx context.Context, configs models.ApplicationConfig,
) (maintenance.Operator, func(context.Context) error, error) {
	// Neither of these does any I/O.
	s3Manager, err := buildS3ClientManager(configs.Artifact.ObjectStore)
	if err != nil {
		return nil, nil, err
	}

	volume, err := buildVolumeManager(parentCtx, configs.Workspace.VolumeType)
	if err != nil {
		return nil, nil, err
	}

	// This connects to Postgres.
	persistence, err := buildPersistenceClient(configs.Persistence.SQL.Application)
	if err != nil {
		return nil, nil, err
	}

	maintenanceMgr, err := maintenance.NewManager(
		configs.AppName,
		persistence,
		s3Manager,
		configs.Artifact.Storage,
		configs.Maintenance,
		volume,
	)
	if err != nil {
		return nil, nil, models.NewWorkSetupError(
			"Failed to prepare maintenance manager", err, true,
		)
	}

	operator, err := maintenance.NewOperator(configs.AppName, maintenanceMgr)
	if err != nil {
		return nil, nil, models.NewWorkSetupError(
			"Failed to prepare maintenance operator", err, true,
		)
	}

	// The manager reads volumes only during a sweep, so starting the volume manager after the
	// manager is built is in time.
	if err := volume.Start(parentCtx); err != nil {
		return nil, nil, models.NewWorkSetupError(
			"Failed to start maintenance persistent volume manager", err, true,
		)
	}

	cleanup := func(ctx context.Context) error {
		if err := volume.Cleanup(ctx); err != nil {
			return models.NewWorkCleanupError(
				"Failed to stop maintenance volume manager", err, true,
			)
		}
		return nil
	}

	return operator, cleanup, nil
}

/*
buildPersistenceClient define a SQL persistence client against one Postgres database.

	@param config models.PostgresConfig - the SQL persistence config
	@returns the new persistence client
*/
func buildPersistenceClient(config models.PostgresConfig) (db.Client, error) {
	dialector, err := db.GetPostgresDialector(config)
	if err != nil {
		return nil, models.NewWorkSetupError("Failed to parse DB persistence parameters", err, true)
	}

	// `debugLog` turns on the ORM's logs for this database.
	logLevel := logger.Error
	if config.DebugLog {
		logLevel = logger.Info
	}

	client, err := db.NewConnection(dialector, logLevel)
	if err != nil {
		return nil, models.NewWorkSetupError("Failed to prepare DB persistence client", err, true)
	}

	return client, nil
}

/*
buildS3ClientManager define the object store client manager.

The manager replaces its client once the client is older than the configured TTL. That is how a
rotated credential is picked up without a restart.

	@param config models.ObjectStoreConfig - the object store config, credentials included
	@returns the new object store client manager
*/
func buildS3ClientManager(config models.ObjectStoreConfig) (goutils.S3ClientManager, error) {
	// The config doesn't check the credentials, and neither does goutils.
	if config.Creds.AccessKey == "" || config.Creds.SecretAccessKey == "" {
		return nil, models.NewWorkSetupError("Object store credentials are required", nil, true)
	}

	s3Manager, err := goutils.NewS3ClientManager(config.ToStandard(), config.ClientTTL())
	if err != nil {
		return nil, models.NewWorkSetupError("Failed to prepare S3 client manager", err, true)
	}

	return s3Manager, nil
}

/*
buildVolumeManager define the manager of the persistent volumes behind workspaces.

It is returned unstarted. The caller starts it, and calls its Cleanup.

	@param parentCtx context.Context - parent execution context
	@param volumeType models.WorkspaceVolumeTypeENUM - which volume management driver to build
	@returns the new volume manager
*/
func buildVolumeManager(
	parentCtx context.Context, volumeType models.WorkspaceVolumeTypeENUM,
) (runtime.VolumeManager, error) {
	switch volumeType {
	case models.WorkspaceVolumeTypeDocker:
		volume, err := runtime.NewDockerVolumeManager(parentCtx)
		if err != nil {
			return nil, models.NewWorkSetupError("Failed to prepare docker volume manager", err, true)
		}
		return volume, nil

	default:
		return nil, models.NewWorkSetupError(
			"Unsupported persistence volume type '"+string(volumeType)+"'", nil, true,
		)
	}
}

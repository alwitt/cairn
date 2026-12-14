package work

import (
	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/tasking"
	taskingDB "github.com/alwitt/tasking/db"
	"gorm.io/gorm/logger"
)

/*
NewTaskEnginePersistence define the persistence client the `tasking` Task Engine runs on.

The dialector comes from cairn's own `db.GetPostgresDialector`, the same function cairn's DB
client is built from. So both connection strings are built the same way.

	@param config models.PostgresConfig - the Task Engine's SQL persistence config
	@returns the new Task Engine persistence client
*/
func NewTaskEnginePersistence(config models.PostgresConfig) (taskingDB.Client, error) {
	dialector, err := db.GetPostgresDialector(config)
	if err != nil {
		return nil, models.NewWorkSetupError(
			"Failed to parse Task Engine DB persistence parameters", err, true,
		)
	}

	// `debugLog` turns on the ORM's logs for this database.
	logLevel := logger.Error
	if config.DebugLog {
		logLevel = logger.Info
	}

	client, err := tasking.NewPersistenceClient(dialector, logLevel)
	if err != nil {
		return nil, models.NewWorkSetupError(
			"Failed to prepare Task Engine DB persistence client", err, true,
		)
	}

	return client, nil
}

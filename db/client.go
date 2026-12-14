// Package db - database controllers for system persistence
package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

/*
GetSqliteDialector define Sqlite GORM dialector

	@param dbFile string - Sqlite DB file
	@return GORM sqlite dialector
*/
func GetSqliteDialector(dbFile string) gorm.Dialector {
	return sqlite.Open(fmt.Sprintf("%s?_foreign_keys=on", dbFile))
}

/*
quoteDSNValue quote one value for a Postgres key/value connection string.

A bare value ends at the first space, and a quote starts a quoted value. So a password with a
space or a quote in it would break the connection string. Inside single quotes, only `\` and `'`
need escaping.

	@param value string - the value to quote
	@returns the quoted value
*/
func quoteDSNValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `\'`)
	return "'" + value + "'"
}

/*
GetPostgresDialector define Postgres driver dialector

Each string value in the connection string is quoted, so it reaches the driver as it is.

	@param config models.PostgresConfig - connection config
	@returns GORM Postgres dialector
*/
func GetPostgresDialector(config models.PostgresConfig) (gorm.Dialector, error) {
	/*
		Configuration has be affected by

		* Whether to use password
		* Whether to use SSL
	*/
	configParams := []string{
		fmt.Sprintf("host=%s", quoteDSNValue(config.Host)),
		fmt.Sprintf("port=%d", config.Port),
		fmt.Sprintf("dbname=%s", quoteDSNValue(config.Database)),
		fmt.Sprintf("user=%s", quoteDSNValue(config.User)),
	}
	// When password is specified
	if config.Password != nil {
		configParams = append(
			configParams, fmt.Sprintf("password=%s", quoteDSNValue(*config.Password)),
		)
	}
	// When using SSL
	if config.SSL.Enabled {
		if config.SSL.CAFile == nil {
			return nil, goutils.NewConsistencyError(
				"can't connect to Postgres with SSL without specific CA cert", nil, true,
			)
		}
		configParams = append(configParams, []string{
			"sslmode=verify-full",
			fmt.Sprintf("sslrootcert=%s", quoteDSNValue(*config.SSL.CAFile)),
		}...)
	}
	// Build the complete dialectic string
	return postgres.Open(strings.Join(configParams, " ")), nil
}

// Client manages connections and transactions with a DB
type Client interface {
	/*
		RunSQLInTransaction execute SQL calls within a transaction

			@param ctx context.Context - execution context
			@param coreLogic func(ctx context.Context, tx *gorm.DB) error - the callback to execute
	*/
	RunSQLInTransaction(
		ctx context.Context, coreLogic func(ctx context.Context, tx *gorm.DB) error,
	) error

	/*
		RunSQLInTransaction utilize a `Database` instance in a transaction

			@param ctx context.Context - execution context
			@param coreLogic func(ctx context.Context, dbClient Database) error - the callback to execute
	*/
	UseDatabaseInTransaction(
		ctx context.Context, coreLogic func(ctx context.Context, dbClient Database) error,
	) error
}

// clientImpl implements Client
type clientImpl struct {
	goutils.Component
	db *gorm.DB
}

/*
NewConnection define a new SQL client

	@param dbDialector gorm.Dialector - GORM dialector
	@param dbLogLevel logger.LogLevel - SQL log level
	@return new client
*/
func NewConnection(dbDialector gorm.Dialector, dbLogLevel logger.LogLevel) (Client, error) {
	logTags := log.Fields{"package": "cairn", "module": "db", "component": "sql-client"}

	db, err := gorm.Open(dbDialector, &gorm.Config{
		Logger:                 logger.Default.LogMode(dbLogLevel),
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, goutils.NewRuntimeError("failed to connect with DB", err, true)
	}

	instance := &clientImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		db: db,
	}

	return instance, nil
}

/*
RunSQLInTransaction execute SQL calls within a transaction

	@param ctx context.Context - execution context
	@param coreLogic func(ctx context.Context, tx *gorm.DB) error - the callback to execute
*/
func (c *clientImpl) RunSQLInTransaction(
	ctx context.Context, coreLogic func(ctx context.Context, tx *gorm.DB) error,
) error {
	return c.db.Transaction(func(tx *gorm.DB) error {
		return coreLogic(ctx, tx)
	})
}

/*
RunSQLInTransaction utilize a `Database` instance in a transaction

	@param ctx context.Context - execution context
	@param coreLogic func(ctx context.Context, dbClient Database) error - the callback to execute
*/
func (c *clientImpl) UseDatabaseInTransaction(
	ctx context.Context, coreLogic func(ctx context.Context, dbClient Database) error,
) error {
	return c.RunSQLInTransaction(ctx, func(ctx context.Context, tx *gorm.DB) error {
		dbClient, err := newDatabase(ctx, tx)
		if err != nil {
			return goutils.NewRuntimeError("failed to define `Database` instance", err, true)
		}
		return coreLogic(ctx, dbClient)
	})
}

/*
ActiveSessionWrapper helper function for deciding whether to start a new transition
or use an existing one.

	@param ctx context.Context - execution context
	@param activeDBClient Database - existing database transaction
	@param persistence Client - persistence client
	@param coreLogic func(ctx context.Context, dbClient Database) error - the callback to execute
*/
func ActiveSessionWrapper(
	ctx context.Context,
	activeDBClient Database,
	persistence Client,
	coreLogic func(ctx context.Context, dbClient Database) error,
) error {
	if activeDBClient == nil {
		return persistence.UseDatabaseInTransaction(ctx, coreLogic)
	}
	return coreLogic(ctx, activeDBClient)
}

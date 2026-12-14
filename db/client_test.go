package db_test

import (
	"testing"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
)

func TestGetPostgresDialector(t *testing.T) {
	// readDSN build the dialector and return its connection string. Neither step connects.
	readDSN := func(t *testing.T, config models.PostgresConfig) string {
		dialector, err := db.GetPostgresDialector(config)
		require.NoError(t, err)
		pgDialector, ok := dialector.(*postgres.Dialector)
		require.True(t, ok)
		return pgDialector.DSN
	}

	t.Run("values with spaces and quotes reach the driver as they are", func(t *testing.T) {
		assert := assert.New(t)

		password := `pa ss'w\or"d`
		dsn := readDSN(t, models.PostgresConfig{
			Host:     "db.example.internal",
			Port:     9432,
			Database: "cai rn",
			User:     "o'neil",
			Password: &password,
		})

		parsed, err := pgconn.ParseConfig(dsn)
		require.NoError(t, err)
		assert.Equal("db.example.internal", parsed.Host)
		assert.EqualValues(9432, parsed.Port)
		assert.Equal("cai rn", parsed.Database)
		assert.Equal("o'neil", parsed.User)
		assert.Equal(password, parsed.Password)
	})

	t.Run("no password", func(t *testing.T) {
		assert := assert.New(t)

		// Keep a local password file or PGPASSWORD from filling in a password
		t.Setenv("PGPASSFILE", t.TempDir()+"/none")
		t.Setenv("PGPASSWORD", "")

		dsn := readDSN(t, models.PostgresConfig{
			Host: "localhost", Port: 5432, Database: "cairn", User: "cairn",
		})
		assert.NotContains(dsn, "password=")

		parsed, err := pgconn.ParseConfig(dsn)
		require.NoError(t, err)
		assert.Empty(parsed.Password)
	})

	t.Run("SSL with a CA file", func(t *testing.T) {
		assert := assert.New(t)

		// Parsing this DSN would read the CA file, so the test checks the string instead
		caFile := "/etc/cairn/pg certs/ca.pem"
		dsn := readDSN(t, models.PostgresConfig{
			Host:     "localhost",
			Port:     5432,
			Database: "cairn",
			User:     "cairn",
			SSL:      models.PostgresSSLConfig{Enabled: true, CAFile: &caFile},
		})
		assert.Contains(dsn, "sslmode=verify-full")
		assert.Contains(dsn, "sslrootcert='/etc/cairn/pg certs/ca.pem'")
	})

	t.Run("SSL needs a CA file", func(t *testing.T) {
		_, err := db.GetPostgresDialector(models.PostgresConfig{
			Host:     "localhost",
			Port:     5432,
			Database: "cairn",
			User:     "cairn",
			SSL:      models.PostgresSSLConfig{Enabled: true},
		})
		assert.Error(t, err)
	})
}

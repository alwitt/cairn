package work_test

import (
	"errors"
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	"github.com/stretchr/testify/assert"
)

// TestNewTaskEnginePersistence checks a config that fails before any connection. The success path
// connects to Postgres, so no unit test covers it.
func TestNewTaskEnginePersistence(t *testing.T) {
	// Case 1: SSL on with no CA file can't be turned into a connection string.
	t.Run("rejects SSL with no CA file", func(t *testing.T) {
		assert := assert.New(t)

		client, err := work.NewTaskEnginePersistence(models.PostgresConfig{
			Host:     "unit-test-db",
			Port:     5432,
			Database: "tasking",
			User:     "cairn",
			SSL:      models.PostgresSSLConfig{Enabled: true},
		})
		assert.Nil(client)

		var setupErr models.WorkSetupError
		assert.True(errors.As(err, &setupErr))
	})
}

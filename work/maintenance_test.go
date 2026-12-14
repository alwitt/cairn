package work_test

import (
	"context"
	"errors"
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/cairn/work"
	"github.com/alwitt/goutils"
	"github.com/stretchr/testify/assert"
)

/*
unitTestMaintenanceAppConfig a common config with what BuildMaintenanceOperator reads.

SSL is on with no CA file, so the DB step always fails before it connects. A case that breaks an
earlier step checks that it fails there instead.
*/
func unitTestMaintenanceAppConfig() models.ApplicationConfig {
	return models.ApplicationConfig{
		AppName: "unit-test",
		Persistence: models.PersistenceConfig{
			SQL: models.SQLPersistenceConfig{
				Application: models.PostgresConfig{
					Host:     "unit-test-db",
					Port:     5432,
					Database: "cairn",
					User:     "cairn",
					SSL:      models.PostgresSSLConfig{Enabled: true},
				},
			},
		},
		Workspace: models.WorkspaceManagerConfig{VolumeType: models.WorkspaceVolumeTypeDocker},
		Artifact: models.ArtifactManagerConfig{
			ObjectStore: models.ObjectStoreConfig{
				ClientTTLSec:   3600,
				ServerEndpoint: "unit-test-s3:9000",
				Creds: goutils.S3Credentials{
					AccessKey: "unit-test-access-key", SecretAccessKey: "unit-test-secret-key",
				},
			},
		},
	}
}

/*
TestBuildMaintenanceOperator checks the failures that come before any connection.

The success path connects to Postgres, so no unit test covers it. The cases also check the order:
the steps with no I/O come first.
*/
func TestBuildMaintenanceOperator(t *testing.T) {
	for name, testCase := range map[string]struct {
		corrupt func(*models.ApplicationConfig)
		failsAt string
	}{
		"no object store access key": {
			corrupt: func(c *models.ApplicationConfig) { c.Artifact.ObjectStore.Creds.AccessKey = "" },
			failsAt: "Object store credentials are required",
		},
		"no object store secret key": {
			corrupt: func(c *models.ApplicationConfig) {
				c.Artifact.ObjectStore.Creds.SecretAccessKey = ""
			},
			failsAt: "Object store credentials are required",
		},
		"object store TTL of 0": {
			corrupt: func(c *models.ApplicationConfig) { c.Artifact.ObjectStore.ClientTTLSec = 0 },
			failsAt: "S3 client manager",
		},
		"unknown volume type": {
			corrupt: func(c *models.ApplicationConfig) { c.Workspace.VolumeType = "unknown" },
			failsAt: "Unsupported persistence volume type",
		},
		"SSL with no CA file": {
			corrupt: func(*models.ApplicationConfig) {},
			failsAt: "DB persistence parameters",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			configs := unitTestMaintenanceAppConfig()
			testCase.corrupt(&configs)

			operator, cleanup, err := work.BuildMaintenanceOperator(context.Background(), configs)
			assert.Nil(operator)
			assert.Nil(cleanup)
			assert.NotNil(err)

			var setupErr models.WorkSetupError
			assert.True(errors.As(err, &setupErr))
			assert.Contains(err.Error(), testCase.failsAt)
		})
	}
}

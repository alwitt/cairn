package app

import (
	"context"
	"errors"
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/stretchr/testify/assert"
)

// unitTestObjectStoreConfig an object store config that builds a client manager. Building one
// does no I/O.
func unitTestObjectStoreConfig() models.ObjectStoreConfig {
	return models.ObjectStoreConfig{
		ClientTTLSec:   3600,
		ServerEndpoint: "unit-test-s3:9000",
		Creds: goutils.S3Credentials{
			AccessKey: "unit-test-access-key", SecretAccessKey: "unit-test-secret-key",
		},
	}
}

// assertBootStrapErrorText verify an error is a BootStrapError with the given text in it
func assertBootStrapErrorText(assert *assert.Assertions, err error, text string) {
	if assert.NotNil(err) {
		var bootErr models.BootStrapError
		assert.True(errors.As(err, &bootErr), "expected BootStrapError, got %T", err)
		assert.Contains(err.Error(), text)
	}
}

func TestBuildS3ClientManager(t *testing.T) {
	for name, testCase := range map[string]struct {
		corrupt func(*models.ObjectStoreConfig)
		failsAt string
	}{
		"no access key": {
			corrupt: func(c *models.ObjectStoreConfig) { c.Creds.AccessKey = "" },
			failsAt: "Object store credentials are required",
		},
		"no secret key": {
			corrupt: func(c *models.ObjectStoreConfig) { c.Creds.SecretAccessKey = "" },
			failsAt: "Object store credentials are required",
		},
		"client TTL of 0": {
			corrupt: func(c *models.ObjectStoreConfig) { c.ClientTTLSec = 0 },
			failsAt: "S3 client manager",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			config := unitTestObjectStoreConfig()
			testCase.corrupt(&config)

			manager, err := buildS3ClientManager(config)
			assert.Nil(manager)
			assertBootStrapErrorText(assert, err, testCase.failsAt)
		})
	}

	t.Run("a good config", func(t *testing.T) {
		manager, err := buildS3ClientManager(unitTestObjectStoreConfig())
		assert.Nil(t, err)
		assert.NotNil(t, manager)
	})
}

func TestBuildVolumeManagerUnknownType(t *testing.T) {
	assert := assert.New(t)

	volume, err := buildVolumeManager(context.Background(), "unknown")
	assert.Nil(volume)
	assertBootStrapErrorText(assert, err, "Unsupported persistence volume type 'unknown'")
}

func TestBuildPersistenceClientSSLNeedsCAFile(t *testing.T) {
	assert := assert.New(t)

	// The dialector step fails, so nothing is dialed
	client, err := buildPersistenceClient(models.PostgresConfig{
		Host:     "unit-test-db",
		Port:     5432,
		Database: "cairn",
		User:     "cairn",
		SSL:      models.PostgresSSLConfig{Enabled: true},
	})
	assert.Nil(client)
	assertBootStrapErrorText(assert, err, "Failed to parse DB persistence parameters")
}

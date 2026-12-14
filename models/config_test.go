package models_test

import (
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/go-playground/validator/v10"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
)

/*
installUnitTestDeploymentConfigValues supply the settings that InstallDefaultServerConfigValues
deliberately leaves out - the ones that name a specific deployment's object store.

Standing in for them here is what lets the defaults be checked against the validator: without
them a default config is legitimately invalid, and the test could not tell that apart from a
default that is actually wrong.
*/
func installUnitTestDeploymentConfigValues() {
	viper.Set("artifact.s3.endpoint", "127.0.0.1:9000")
	viper.Set("artifact.store.bucket", "unit-test-bucket")
}

/*
installUnitTestCredentials stand in for the credentials the entry point installs onto the config
after reading it.

They are not config file keys - `ObjectStoreConfig.Creds` carries no `mapstructure` tag - so no
amount of viper setting reaches them. They are assigned the same way `main` assigns them.

	@param config *models.ApplicationConfig - the config to install onto
*/
func installUnitTestCredentials(config *models.ApplicationConfig) {
	password := "unit-test-password"
	config.Persistence.SQL.Application.Password = &password
	config.Artifact.ObjectStore.Creds = goutils.S3Credentials{
		AccessKey: "unit-test-access-key", SecretAccessKey: "unit-test-secret-key",
	}
}

/*
readUnitTestDefaultConfig install the defaults, fill in the deployment specific settings, and
read the result back as an ApplicationConfig.

	@param t *testing.T - the running test
	@returns the application config the defaults produce
*/
func readUnitTestDefaultConfig(t *testing.T) models.ApplicationConfig {
	t.Helper()
	assert := assert.New(t)

	// Viper's registry is global, so the test owns it for its duration and hands it back clean.
	viper.Reset()
	t.Cleanup(viper.Reset)

	models.InstallDefaultServerConfigValues()
	installUnitTestDeploymentConfigValues()

	var config models.ApplicationConfig
	assert.Nil(viper.Unmarshal(&config))
	installUnitTestCredentials(&config)

	return config
}

/*
TestInstallDefaultServerConfigValues validates that the defaults actually reach the config
structure and describe a usable deployment.

The keys are hand written dotted strings while the destinations are `mapstructure` tags, and
nothing connects the two at compile time - a misspelled key is not an error, it is a default
that silently never applies. Unmarshalling and validating is the only thing that catches that.
*/
func TestInstallDefaultServerConfigValues(t *testing.T) {
	// Case 1: the defaults plus the settings only a deployment can supply produce a config the
	// application's own validator accepts. This is the assertion that covers every key at once:
	// a default that never landed leaves its field at the zero value, and every field that
	// matters carries `required`.
	t.Run("produces a valid application config", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestDefaultConfig(t)

		validate := validator.New()
		assert.Nil(models.RegisterWithValidator(validate))
		assert.Nil(validate.Struct(&config))
	})

	// Case 2: the values that are derived from one another rather than chosen independently.
	// Asserting the relationships rather than the literals is what keeps a retuned sidecar
	// timeout from quietly outliving the write timeout or its own presigned URLs.
	t.Run("keeps the transfer timeouts consistent", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestDefaultConfig(t)

		sidecarTimeout := config.Artifact.Sidecar.TimeoutSecs

		// A volume based upload runs two sidecars back to back before the response is written.
		assert.Greater(config.API.Server.Timeouts.WriteTimeout, sidecarTimeout*2)
		// A presigned URL has to outlive the transfer it was minted for.
		assert.Greater(config.Artifact.Storage.UploadPutURLTTLSecs, sidecarTimeout)
		assert.Greater(config.Artifact.Storage.DownloadGetURLMaxTTLSecs, sidecarTimeout)
		// The maintenance grace window has to outlast an upload that is still in flight, or a
		// sweep flags the staging object of a transfer that is still running.
		assert.Greater(
			config.Maintenance.OrphanedObjectAgeOutSec, config.API.Server.Timeouts.WriteTimeout,
		)
		// A text artifact is still an artifact, so its cap can never exceed the object cap.
		assert.LessOrEqual(
			config.Artifact.Storage.MaxTextSizeBytes, config.Artifact.Storage.MaxObjectSizeBytes,
		)
		// So is an image artifact.
		assert.LessOrEqual(
			config.Artifact.Storage.MaxImageSizeBytes, config.Artifact.Storage.MaxObjectSizeBytes,
		)
	})

	// Case 2b: the text tool defaults land, and a text edit gets at least one retry.
	t.Run("installs the text tool defaults", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestDefaultConfig(t)

		assert.Equal(int64(1024*1024), config.Artifact.Storage.MaxTextSizeBytes)
		assert.Equal(3, config.Artifact.Storage.TextMaxAttempts)
	})

	// Case 2c: the image tool default lands. Base64 encoded it must stay under 5 MB, the
	// strictest per-image limit among the model platforms an agent is likely to run on.
	t.Run("installs the image tool default", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestDefaultConfig(t)

		assert.Equal(int64(3*1024*1024), config.Artifact.Storage.MaxImageSizeBytes)
		assert.Less((config.Artifact.Storage.MaxImageSizeBytes+2)/3*4, int64(5_000_000))
	})

	// Case 3: the two settings whose default is a security posture rather than a tuning choice.
	// Both are bools, so a default that failed to land reads as the opposite posture without
	// anything else looking wrong.
	t.Run("defaults to the guarded posture", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestDefaultConfig(t)

		// The MCP endpoint is off, but its rebinding guard is on for whoever turns it on.
		assert.False(config.API.APIs.MCP.Enable)
		assert.True(config.API.APIs.MCP.EnableDNSRebindGuard)
		assert.True(config.Artifact.ObjectStore.UseTLS)
	})

	// Case 4: a config file overrides a default rather than being merged around it. Worth
	// pinning because the defaults now cover nearly every key, so an override that did not take
	// would leave a plausible looking value in place instead of an empty one.
	t.Run("yields to an explicit setting", func(t *testing.T) {
		assert := assert.New(t)

		viper.Reset()
		t.Cleanup(viper.Reset)

		models.InstallDefaultServerConfigValues()
		installUnitTestDeploymentConfigValues()
		viper.Set("api.apis.mcp.enable", true)
		viper.Set("api.service.appPort", 12345)

		var config models.ApplicationConfig
		assert.Nil(viper.Unmarshal(&config))
		installUnitTestCredentials(&config)

		assert.True(config.API.APIs.MCP.Enable)
		assert.EqualValues(12345, config.API.Server.Port)
		// The sibling default under the same overridden parent is still there.
		assert.True(config.API.APIs.MCP.EnableDNSRebindGuard)
	})

	// Case 5: the `tasking` queue defaults land, including a work queue for maintenance.
	t.Run("installs the queue defaults", func(t *testing.T) {
		assert := assert.New(t)

		config := readUnitTestDefaultConfig(t)
		queues := config.TaskEngine.Queues

		assert.Equal("cairn-task-scheduler", queues.Scheduler.Task.Name)
		assert.Equal(8, queues.Scheduler.Task.TotalPartitions)
		assert.Equal(
			models.TaskEngineQueueParam{
				Name:  "cairn-maintenance-tasks",
				Retry: models.TaskEngineRetryParam{InitialDelaySec: 1, MaxRetries: 0},
			},
			queues.Runner[models.TaskTypeMaintenance],
		)
	})
}

/*
TestTaskingQueuesConfig validates the checks on the `tasking` queue settings.

Every process must agree on these, so a bad value is caught when the common config loads rather
than when a message goes to a queue nothing reads.
*/
func TestTaskingQueuesConfig(t *testing.T) {
	validate := validator.New()
	assert.Nil(t, models.RegisterWithValidator(validate))

	// Case 1: N is a power of two in [1, 4096].
	t.Run("checks the partition count", func(t *testing.T) {
		assert := assert.New(t)

		for _, good := range []int{1, 4096} {
			config := readUnitTestDefaultConfig(t)
			config.TaskEngine.Queues.Scheduler.Task.TotalPartitions = good
			assert.Nil(validate.Struct(&config), "N = %d should be accepted", good)
		}

		for _, bad := range []int{0, 3, 8192} {
			config := readUnitTestDefaultConfig(t)
			config.TaskEngine.Queues.Scheduler.Task.TotalPartitions = bad
			assert.NotNil(validate.Struct(&config), "N = %d should be rejected", bad)
		}
	})

	// Case 2: the work queues are keyed by known task types, and named in the usual charset.
	t.Run("checks the work queues", func(t *testing.T) {
		assert := assert.New(t)

		goodRetry := models.TaskEngineRetryParam{InitialDelaySec: 1}
		for name, runner := range map[string]map[models.TaskTypeENUM]models.TaskEngineQueueParam{
			"no queues": {},
			"unknown type": {
				"unknown": {Name: "unit-test-queue", Retry: goodRetry},
			},
			"no queue name": {
				models.TaskTypeMaintenance: {Retry: goodRetry},
			},
			"queue name chars": {
				models.TaskTypeMaintenance: {Name: "not a name", Retry: goodRetry},
			},
		} {
			config := readUnitTestDefaultConfig(t)
			config.TaskEngine.Queues.Runner = runner
			assert.NotNil(validate.Struct(&config), "%s should be rejected", name)
		}
	})

	// Case 3: each work queue's retry policy. 0 retries and no limit (-1) are both allowed.
	t.Run("checks the retry policies", func(t *testing.T) {
		assert := assert.New(t)

		maxDelay := 60
		for name, retry := range map[string]models.TaskEngineRetryParam{
			"no retries":       {InitialDelaySec: 1, MaxRetries: 0},
			"no retry limit":   {InitialDelaySec: 1, MaxRetries: -1},
			"with a max delay": {InitialDelaySec: 1, MaxRetries: 3, MaxDelaySec: &maxDelay},
		} {
			config := readUnitTestDefaultConfig(t)
			config.TaskEngine.Queues.Runner[models.TaskTypeMaintenance] = models.TaskEngineQueueParam{
				Name: "unit-test-queue", Retry: retry,
			}
			assert.Nil(validate.Struct(&config), "%s should be accepted", name)
		}

		zeroDelay := 0
		for name, retry := range map[string]models.TaskEngineRetryParam{
			"no retry policy":       {},
			"initial delay of 0":    {InitialDelaySec: 0, MaxRetries: 1},
			"retries below -1":      {InitialDelaySec: 1, MaxRetries: -2},
			"max delay of 0":        {InitialDelaySec: 1, MaxRetries: 1, MaxDelaySec: &zeroDelay},
			"negative initial wait": {InitialDelaySec: -1, MaxRetries: 1},
		} {
			config := readUnitTestDefaultConfig(t)
			config.TaskEngine.Queues.Runner[models.TaskTypeMaintenance] = models.TaskEngineQueueParam{
				Name: "unit-test-queue", Retry: retry,
			}
			assert.NotNil(validate.Struct(&config), "%s should be rejected", name)
		}
	})
}

// TestTaskEngineRetryParam checks the conversion of a retry policy to `tasking`'s type.
func TestTaskEngineRetryParam(t *testing.T) {
	// Case 1: each field lands in the field of the same meaning. The values all differ, so the
	// case can't pass by mixing them up.
	t.Run("converts every field", func(t *testing.T) {
		assert := assert.New(t)

		maxDelaySec := 120
		retry := models.TaskEngineRetryParam{
			InitialDelaySec: 5, MaxRetries: 3, MaxDelaySec: &maxDelaySec,
		}

		converted := retry.TaskingRetryParam()
		assert.Equal(5, converted.InitialDelaySec)
		assert.Equal(3, converted.MaxRetries)
		assert.NotNil(converted.MaxDelaySec)
		assert.Equal(120, *converted.MaxDelaySec)
	})

	// Case 2: the result doesn't share the max delay with the config.
	t.Run("copies the max delay", func(t *testing.T) {
		assert := assert.New(t)

		maxDelaySec := 120
		retry := models.TaskEngineRetryParam{
			InitialDelaySec: 5, MaxRetries: 3, MaxDelaySec: &maxDelaySec,
		}

		converted := retry.TaskingRetryParam()
		maxDelaySec = 999

		assert.NotNil(converted.MaxDelaySec)
		assert.Equal(120, *converted.MaxDelaySec)
	})

	// Case 3: no max delay stays unset.
	t.Run("leaves an unset max delay unset", func(t *testing.T) {
		assert := assert.New(t)

		retry := models.TaskEngineRetryParam{InitialDelaySec: 1, MaxRetries: 0}

		assert.Nil(retry.TaskingRetryParam().MaxDelaySec)
	})
}

func TestArtifactKeyConfigPrefixes(t *testing.T) {
	assert := assert.New(t)

	// Case 0: no base prefix
	{
		keys := models.ArtifactKeyConfig{StagingPrefix: "staging", StorePrefix: "store"}
		assert.Equal("staging", keys.StagingKeyPrefix())
		assert.Equal("staging/ws-0", keys.WorkspaceStagingKeyPrefix("ws-0"))
		assert.Equal("store", keys.StoreKeyPrefix())
	}

	// Case 1: a base prefix goes in front of every key prefix
	{
		base := "cairn/dev"
		keys := models.ArtifactKeyConfig{
			BasePrefix: &base, StagingPrefix: "staging", StorePrefix: "store",
		}
		assert.Equal("cairn/dev/staging", keys.StagingKeyPrefix())
		assert.Equal("cairn/dev/staging/ws-0", keys.WorkspaceStagingKeyPrefix("ws-0"))
		assert.Equal("cairn/dev/store", keys.StoreKeyPrefix())
	}
}

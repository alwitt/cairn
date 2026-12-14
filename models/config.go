package models

import (
	"context"
	"path/filepath"
	"time"

	"github.com/alwitt/goutils"
	goutilsRedis "github.com/alwitt/goutils/redis"
	"github.com/alwitt/goutils/runtime"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/spf13/viper"
)

// ======================================================================================
// HTTP

// HTTPServerTimeoutConfig defines the timeout settings for HTTP server
type HTTPServerTimeoutConfig struct {
	// ReadTimeout is the maximum duration for reading the entire
	// request, including the body in seconds. A zero or negative
	// value means there will be no timeout.
	ReadTimeout int `mapstructure:"read" json:"read" validate:"gte=0"`
	// WriteTimeout is the maximum duration before timing out
	// writes of the response in seconds. A zero or negative value
	// means there will be no timeout.
	WriteTimeout int `mapstructure:"write" json:"write" validate:"gte=0"`
	// IdleTimeout is the maximum amount of time to wait for the
	// next request when keep-alives are enabled in seconds. If
	// IdleTimeout is zero, the value of ReadTimeout is used. If
	// both are zero, there is no timeout.
	IdleTimeout int `mapstructure:"idle" json:"idle" validate:"gte=0"`
}

// HTTPServerConfig defines the HTTP server parameters
type HTTPServerConfig struct {
	// ListenOn is the interface the HTTP server will listen on
	ListenOn string `mapstructure:"listenOn" json:"listenOn" validate:"required,ip"`
	// Port is the port the HTTP server will listen on
	Port uint16 `mapstructure:"appPort" json:"appPort" validate:"required,gt=0,lt=65536"`
	// Timeouts sets the HTTP timeout settings
	Timeouts HTTPServerTimeoutConfig `mapstructure:"timeoutSecs" json:"timeoutSecs" validate:"required"`
}

// HTTPRequestLogging defines HTTP request logging parameters
type HTTPRequestLogging struct {
	// LogLevel output request logs at this level
	LogLevel goutils.HTTPRequestLogLevel `mapstructure:"logLevel" json:"logLevel" validate:"oneof=warn info debug"`
	// HealthLogLevel output health check logs at this level
	HealthLogLevel goutils.HTTPRequestLogLevel `mapstructure:"healthLogLevel" json:"healthLogLevel" validate:"oneof=warn info debug"`
	// RequestIDHeader is the HTTP header containing the API request ID
	RequestIDHeader string `mapstructure:"requestIDHeader" json:"requestIDHeader"`
	// DoNotLogHeaders is the list of headers to not include in logging metadata
	DoNotLogHeaders []string `mapstructure:"skipHeaders" json:"skipHeaders"`
	// LogRequestPayload whether to log request payload
	LogRequestPayload bool `mapstructure:"logRequestPayload" json:"logRequestPayload"`
}

// EndpointConfig defines API endpoint config
type EndpointConfig struct {
	// PathPrefix is the end-point path prefix for the APIs
	PathPrefix string `mapstructure:"pathPrefix" json:"pathPrefix" validate:"required"`
}

// MCPAPIConfig defines the agent facing MCP endpoint's settings
type MCPAPIConfig struct {
	// Enable whether to serve the MCP endpoint. The REST surface is unaffected either way, so
	// this turns the agent facing door off without taking the operator's away.
	Enable bool `mapstructure:"enable" json:"enable"`

	// EnableDNSRebindGuard whether to keep the MCP SDK's DNS rebinding protection, which
	// refuses a request that arrives over a loopback connection carrying a `Host` header that
	// is not itself a loopback address.
	//
	// It keys off the server's own connection address rather than its listen address, so a
	// same host reverse proxy dialing `127.0.0.1` trips it even when this service listens on
	// `0.0.0.0`. Such a deployment either reaches the service over a non-loopback address or
	// turns the guard off, having already placed ingress with the proxy (see DESIGN §2.6).
	EnableDNSRebindGuard bool `mapstructure:"enableDNSRebindGuard" json:"enableDNSRebindGuard"`
}

// APIConfig defines API settings for a submodule
type APIConfig struct {
	// Endpoint sets API endpoint related parameters
	Endpoint EndpointConfig `mapstructure:"endPoint" json:"endPoint" validate:"required"`
	// RequestLogging sets API request logging parameters
	RequestLogging HTTPRequestLogging `mapstructure:"requestLogging" json:"requestLogging" validate:"required"`
	// MCP sets the MCP endpoint's parameters
	//
	// Deliberately not `required`: that means "not the zero value", and an MCPAPIConfig with
	// both flags false is the zero value - which is the ordinary MCP disabled case, not an
	// invalid one.
	MCP MCPAPIConfig `mapstructure:"mcp" json:"mcp"`
}

// APIServerConfig defines HTTP API / server parameters
type APIServerConfig struct {
	// Server defines HTTP server parameters
	Server HTTPServerConfig `mapstructure:"service" json:"service" validate:"required"`
	// APIs defines API settings for a submodule
	APIs APIConfig `mapstructure:"apis" json:"apis" validate:"required"`
}

// ======================================================================================
// Metrics

// MetricsFeatureConfig metrics framework features config
type MetricsFeatureConfig struct {
	// EnableAppMetrics whether to enable Golang application metrics
	EnableAppMetrics bool `mapstructure:"enableAppMetrics" json:"enableAppMetrics"`
	// EnableHTTPMetrics whether to enable HTTP request tracking metrics
	EnableHTTPMetrics bool `mapstructure:"enableHTTPMetrics" json:"enableHTTPMetrics"`
}

// MetricsConfig application metrics config
type MetricsConfig struct {
	// Server defines HTTP server parameters
	Server HTTPServerConfig `mapstructure:"service" json:"service" validate:"required"`
	// MetricsEndpoint path to host the Prometheus metrics endpoint
	MetricsEndpoint string `mapstructure:"metricsEndpoint" json:"metricsEndpoint" validate:"required"`
	// MaxRequests max number of metrics requests in parallel to support
	MaxRequests int `mapstructure:"maxRequests" json:"maxRequests" validate:"gte=1"`
	// Features metrics framework features to enable
	Features MetricsFeatureConfig `mapstructure:"features" json:"features" validate:"required"`
}

// ===============================================================================
// Persistence Configuration Structures - SQL

// PostgresSSLConfig Postgres connection SSL config
type PostgresSSLConfig struct {
	// Enabled whether to enable SSL when connecting to Postgres
	Enabled bool `mapstructure:"enabled" json:"enabled"`
	// CAFile the CA cert file to challenge remote with
	CAFile *string `mapstructure:"caFile" json:"caFile,omitempty" validate:"omitempty,file"`
}

// PostgresConfig Postgres connection config
type PostgresConfig struct {
	// DebugLog whether to output ORM layer debug logs
	DebugLog bool `mapstructure:"debugLog" json:"debugLog"`
	// Host Postgres server host
	Host string `mapstructure:"host" json:"host" validate:"required"`
	// Port Postgres server port
	Port uint16 `mapstructure:"port" json:"port" validate:"lte=65535,gte=0"`
	// Database the specific database to use
	Database string `mapstructure:"db" json:"db" validate:"required"`
	// User the user to connect with
	User string `mapstructure:"user" json:"user" validate:"required"`
	// Password the user password
	Password *string `json:"-" validate:"-"`
	// SSL the connection SSL settings
	SSL PostgresSSLConfig `mapstructure:"ssl" json:"ssl" validate:"required"`
}

// SQLPersistenceConfig system SQL persistence config
type SQLPersistenceConfig struct {
	// Application SQL persistence config
	Application PostgresConfig `mapstructure:"app" json:"app" validate:"required"`

	// TaskEngine the `tasking` Task Engine's SQL persistence config.
	//
	// Its own entry rather than a reuse of the application's: the engine's schema is defined and
	// migrated by `tasking`, not by this repo's `migrations`, so the two have separate migration
	// histories and nothing here should assume they can be applied together. Pointing both at the
	// same server, or even the same database, remains a deployment's choice - what this makes
	// possible is separating them without a code change.
	TaskEngine PostgresConfig `mapstructure:"tasking" json:"tasking" validate:"required"`
}

// ===============================================================================
// Persistence Configuration Structures - REDIS

// RedisConnectionConfig connection parameter to Redis server
type RedisConnectionConfig struct {
	// Host of the server
	Host string `mapstructure:"host" json:"host" validate:"required"`
	// Port of the server
	Port uint16 `mapstructure:"port" json:"port"`
	// DBNumber number of the REDIS database
	DBNumber uint32 `mapstructure:"dbNumber" json:"dbNumber" validate:"lte=15"`
}

// ToStandard convert to goutilsRedis.ConnectionConfig
func (c RedisConnectionConfig) ToStandard() goutilsRedis.ConnectionConfig {
	return goutilsRedis.ConnectionConfig{
		Host: c.Host, Port: c.Port, DBNumber: c.DBNumber,
	}
}

// ===============================================================================
// Persistence Configuration Structures - Aggregate

// PersistenceConfig application persistence config
type PersistenceConfig struct {
	// SQL persistence config
	SQL SQLPersistenceConfig `mapstructure:"sql" json:"sql" validate:"required"`

	// Redis connection config.
	Redis RedisConnectionConfig `mapstructure:"redis" json:"redis" validate:"required"`
}

// ======================================================================================
// Workspace Config

// WorkspaceManagerConfig workspace manager config
type WorkspaceManagerConfig struct {
	// VolumeType workspace persistence volume type. This controls the volume management driver
	// implementation used.
	VolumeType WorkspaceVolumeTypeENUM `mapstructure:"volumeType" json:"volumeType" validate:"required,workspace_volume_type"`
}

// ======================================================================================
// Artifact Config

// ObjectStoreConfig object store config
type ObjectStoreConfig struct {
	// ClientTTLSec S3 client TTL. This is provided to the S3 client manager to periodically
	// refresh the S3 client in use.
	ClientTTLSec int `mapstructure:"clientTTL" json:"clientTTL" validate:"required,gte=60"`
	// ServerEndpoint S3 server endpoint
	ServerEndpoint string `mapstructure:"endpoint" json:"endpoint" validate:"required"`
	// Region optional S3 region. When set, it is used as the client region (which,
	// among other things, is the region newly created buckets are placed in). When
	// nil, the region is left for the server / minio to resolve automatically.
	Region *string `mapstructure:"region,omitempty" json:"region,omitempty" validate:"omitempty"`
	// UseTLS whether to TLS when connecting
	UseTLS bool `mapstructure:"useTLS" json:"useTLS"`
	// Creds object store credentials. Not checked with the config: a worker that doesn't run
	// maintenance has none. They are checked where the object store client is built.
	Creds goutils.S3Credentials `validate:"-"`
}

// ClientTTL convert `ClientTTLSec` to time.Duration
func (c ObjectStoreConfig) ClientTTL() time.Duration {
	return time.Second * time.Duration(c.ClientTTLSec)
}

// ToStandard convert to goutils.S3Config
func (c ObjectStoreConfig) ToStandard() goutils.S3Config {
	return goutils.S3Config{
		ServerEndpoint: c.ServerEndpoint,
		UseTLS:         c.UseTLS,
		Region:         c.Region,
		Creds:          c.Creds,
	}
}

// ArtifactKeyConfig artifact object key configs
type ArtifactKeyConfig struct {
	// BasePrefix optional prefix to append to all object keys
	BasePrefix *string `mapstructure:"base,omitempty" json:"base,omitempty" validate:"-"`
	// StagingPrefix prefix to append to a workspace's staging object keys
	StagingPrefix string `mapstructure:"staging" json:"staging" validate:"required"`
	// StorePrefix prefix for the storage object keys. These keys carry no workspace ID, because a
	// storage object can be shared by artifacts in different workspaces.
	StorePrefix string `mapstructure:"store" json:"store" validate:"required"`
}

// StagingKeyPrefix helper function to construct the artifact staging object key prefix
// common to all workspaces
func (c ArtifactKeyConfig) StagingKeyPrefix() string {
	pieces := []string{}
	if c.BasePrefix != nil {
		pieces = append(pieces, *c.BasePrefix)
	}
	pieces = append(pieces, c.StagingPrefix)
	return filepath.Join(pieces...)
}

// WorkspaceStagingKeyPrefix helper function to construct the artifact staging object key prefix
// for a particular workspace
func (c ArtifactKeyConfig) WorkspaceStagingKeyPrefix(workspaceID string) string {
	pieces := []string{}
	if c.BasePrefix != nil {
		pieces = append(pieces, *c.BasePrefix)
	}
	pieces = append(pieces, c.StagingPrefix)
	pieces = append(pieces, workspaceID)
	return filepath.Join(pieces...)
}

// StoreKeyPrefix helper function to construct the artifact storage object key prefix. Every
// storage object key sits directly under it.
func (c ArtifactKeyConfig) StoreKeyPrefix() string {
	pieces := []string{}
	if c.BasePrefix != nil {
		pieces = append(pieces, *c.BasePrefix)
	}
	pieces = append(pieces, c.StorePrefix)
	return filepath.Join(pieces...)
}

// ArtifactStorageConfig artifact storage config
type ArtifactStorageConfig struct {
	// Bucket to store all artifact and staging objects in
	Bucket string `mapstructure:"bucket" json:"bucket" validate:"required"`

	// UploadPutURLTTLSecs number of seconds a artifact staging PUT URL is valid for
	UploadPutURLTTLSecs int `mapstructure:"putUrlTTLSecs" json:"putUrlTTLSecs" validate:"required,gte=5"`

	// DownloadGetURLMaxTTLSecs the ceiling, in seconds, on how long an artifact download GET
	// URL is valid for. A caller may request a shorter lifetime, never a longer one; asking
	// for nothing in particular takes this value.
	DownloadGetURLMaxTTLSecs int `mapstructure:"getUrlMaxTTLSecs" json:"getUrlMaxTTLSecs" validate:"required,gte=5"`

	// MaxObjectSizeBytes the single-PUT size cap for an artifact's backing object.
	// Multipart upload is out of scope for the first cut, so an object larger than this is
	// an error rather than something to engineer around (see DESIGN §5.2).
	MaxObjectSizeBytes int64 `mapstructure:"maxObjectSize" json:"maxObjectSize" validate:"required,gt=0"`

	// MaxTextSizeBytes the size cap for any artifact the text tools read, create, or edit. Far
	// below MaxObjectSizeBytes, because text content travels inside the MCP request and the
	// service holds the whole file in memory to edit it (see DESIGN §6.6).
	MaxTextSizeBytes int64 `mapstructure:"maxTextSize" json:"maxTextSize" validate:"required,gt=0,ltefield=MaxObjectSizeBytes"`

	// MaxImageSizeBytes the size cap for any image the image tool reads. An image cannot be read
	// in parts the way text can, so an image over it cannot be read through the tool at all.
	// Each deployment sets it from what its agents' model platforms accept (see DESIGN §6.6).
	MaxImageSizeBytes int64 `mapstructure:"maxImageSize" json:"maxImageSize" validate:"required,gt=0,ltefield=MaxObjectSizeBytes"`

	// TextMaxAttempts how many times a text edit, a text read, or an image read starts over when
	// the artifact changes underneath it. 1 means it never starts over (see DESIGN §7.5.2).
	TextMaxAttempts int `mapstructure:"textMaxAttempts" json:"textMaxAttempts" validate:"required,gte=1"`

	// Prefix object key prefix config
	Prefix ArtifactKeyConfig `mapstructure:"prefix" json:"prefix" validate:"required"`
}

// UploadPutURLTTL convert UploadPutUrlTTLSec to time.Duration
func (c ArtifactStorageConfig) UploadPutURLTTL() time.Duration {
	return time.Second * time.Duration(c.UploadPutURLTTLSecs)
}

// DownloadGetURLMaxTTL convert DownloadGetURLMaxTTLSec to time.Duration
func (c ArtifactStorageConfig) DownloadGetURLMaxTTL() time.Duration {
	return time.Second * time.Duration(c.DownloadGetURLMaxTTLSecs)
}

// ArtifactSidecarExtraEnvVar extra ENV variable to add to a sidecar
type ArtifactSidecarExtraEnvVar struct {
	// Name ENV variable name
	Name string `mapstructure:"name" json:"name" validate:"required"`
	// Value ENV variable value
	Value string `mapstructure:"value" json:"value" validate:"required"`
}

// ArtifactSidecarExtraHost extra host-to-IP mapping to inject into the container's /etc/hosts
type ArtifactSidecarExtraHost struct {
	// Host hostname to map to the IP address
	Host string `mapstructure:"host" json:"host" validate:"required"`
	// Address the IP address the hostname resolved to
	Address string `mapstructure:"address" json:"address" validate:"required,ip"`
}

// DefaultSidecarNetworkMode the network mode a transfer sidecar runs with when the config
// does not name one.
//
// Deliberately not the container runtime's own default: that is `none` (see goutils
// `runtime.DefaultDockerNetworkMode`), which suits the stat sidecar but would leave a
// transfer sidecar unable to reach the object store at all.
const DefaultSidecarNetworkMode = "bridge"

// ArtifactSidecarConfig artifact operations sidecar config
type ArtifactSidecarConfig struct {
	// Image the sidecar container image artifact operations run
	Image string `mapstructure:"image" json:"image" validate:"required"`

	// TimeoutSecs wall-clock timeout for a single sidecar run
	TimeoutSecs int `mapstructure:"timeoutSecs" json:"timeoutSecs" validate:"required,gt=0"`

	// NetworkMode the container network a transfer sidecar reaches the object store on.
	// Defaults to DefaultSidecarNetworkMode when unset. The stat sidecar ignores this and
	// always runs with no network at all (see DESIGN §5.1).
	NetworkMode string `mapstructure:"networkMode,omitempty" json:"networkMode,omitempty"`

	// ExtraEnvs extra ENV variables to launch the sidecar containers with
	ExtraEnvs []ArtifactSidecarExtraEnvVar `mapstructure:"envs,omitempty" json:"envs,omitempty" validate:"omitempty,dive"`

	// ExtraHosts extra host-to-IP mapping to inject into sidecar containers
	ExtaHosts []ArtifactSidecarExtraHost `mapstructure:"hosts,omitempty" json:"hosts,omitempty" validate:"omitempty,dive"`
}

// TransferNetworkMode resolve the network mode a transfer sidecar runs with, defaulting when
// the config does not name one.
func (c ArtifactSidecarConfig) TransferNetworkMode() string {
	if c.NetworkMode == "" {
		return DefaultSidecarNetworkMode
	}
	return c.NetworkMode
}

// SidecarTimeout convert TimeoutSecs to time.Duration
func (c ArtifactSidecarConfig) SidecarTimeout() time.Duration {
	return time.Second * time.Duration(c.TimeoutSecs)
}

// The identity every cairn sidecar runs as. A workspace volume's mount root is root-owned
// (see DESIGN §4.2), so a sidecar running as the container runtime's `nobody` default could
// not write to it at all. Shared by the artifact sidecars and the workspace volume
// preparation sidecar alike, which is why they live here rather than beside either caller.
const (
	// SidecarRunAsUser the user every cairn sidecar's process runs as
	SidecarRunAsUser = "root"
	// SidecarRunAsGroup the group every cairn sidecar's process runs as
	SidecarRunAsGroup = "root"
)

/*
SystemCallDockerRuntimeFactory defines a docker container runtime to run a sidecar with.

Injected rather than calling `runtime.NewDockerSystemCallRuntime` directly, so a unit test can
drive the sidecar lifecycle without a docker daemon. It lives here rather than beside either
caller because both the artifact operator and the workspace manager launch sidecars, and
neither package should have to import the other for the seam alone.

	@param ctx context.Context - execution context
	@param name string - container name
	@param command runtime.ContainerCommand - the container entrypoint and arguments
	@param params runtime.DockerRuntimeParams - the container runtime parameters
	@param clearANSIFromOutput bool - whether to strip ANSI escapes from the captured output
	@returns the new container runtime
*/
type SystemCallDockerRuntimeFactory func(
	ctx context.Context,
	name string,
	command runtime.ContainerCommand,
	params runtime.DockerRuntimeParams,
	clearANSIFromOutput bool,
) (runtime.SystemCallRuntime, error)

// ArtifactManagerConfig artifact manager config
type ArtifactManagerConfig struct {
	// ObjectStore object store config
	ObjectStore ObjectStoreConfig `mapstructure:"s3" json:"s3" validate:"required"`

	// Storage artifact storage config
	Storage ArtifactStorageConfig `mapstructure:"store" json:"store" validate:"required"`

	// Sidecar artifact operations sidecar config
	Sidecar ArtifactSidecarConfig `mapstructure:"sidecar" json:"sidecar" validate:"required"`
}

// ======================================================================================
// Task Engine Config

// SchedulerQueueConfig one engine scheduler's IPC queue.
type SchedulerQueueConfig struct {
	// Name the base queue name. Partition p reads the queue `<Name>-p<p>`.
	Name string `mapstructure:"name" json:"name" validate:"required,valid_name"`

	// TotalPartitions N, how many partitions the scheduler's slots are divided among. It must be
	// a power of two in [1, 4096].
	TotalPartitions int `mapstructure:"totalPartitions" json:"totalPartitions" validate:"required,partition_count"`
}

/*
TaskEngineRetryParam the retry policy of one task type.

The keys match `tasking`'s RetryParam. The delay grows with each retry, from InitialDelaySec up to
MaxDelaySec.
*/
type TaskEngineRetryParam struct {
	// InitialDelaySec number of seconds before the first retry
	InitialDelaySec int `mapstructure:"initDelaySec" json:"initDelaySec" validate:"required,gte=1"`

	// MaxRetries how many times a failed task is retried. 0 means never, and -1 means no limit.
	MaxRetries int `mapstructure:"maxRetries" json:"maxRetries" validate:"gte=-1"`

	// MaxDelaySec the longest delay between retries, in seconds. Optional.
	MaxDelaySec *int `mapstructure:"maxDelaySec,omitempty" json:"maxDelaySec,omitempty" validate:"omitempty,gte=1"`
}

/*
TaskingRetryParam convert the retry policy to `tasking`'s type.

MaxDelaySec is copied to a new value, so the `tasking` config doesn't share memory with cairn's.

	@returns the same policy, as `tasking`'s type
*/
func (p TaskEngineRetryParam) TaskingRetryParam() taskingModel.RetryParam {
	converted := taskingModel.RetryParam{
		InitialDelaySec: p.InitialDelaySec,
		MaxRetries:      p.MaxRetries,
	}
	if p.MaxDelaySec != nil {
		maxDelaySec := *p.MaxDelaySec
		converted.MaxDelaySec = &maxDelaySec
	}
	return converted
}

// TaskEngineQueueParam the Task Engine work queue of one task type, and the type's retry policy.
type TaskEngineQueueParam struct {
	// Name the work queue name
	Name string `mapstructure:"name" json:"name" validate:"required,valid_name"`

	// Retry the retry policy of the task type
	Retry TaskEngineRetryParam `mapstructure:"retry" json:"retry" validate:"required"`
}

// SchedulerQueuesConfig the IPC queue of each engine scheduler.
type SchedulerQueuesConfig struct {
	// Task the Task Engine scheduler's queue
	Task SchedulerQueueConfig `mapstructure:"task" json:"task" validate:"required"`
}

/*
TaskingQueuesConfig the `tasking` queues of the deployment.

Every process that uses the Task Engine must use the same queues and the same N: workers, and the
API server once it submits work. A process with a different N sends messages to partition queues
that nothing reads.
*/
type TaskingQueuesConfig struct {
	// Scheduler the queue of each engine scheduler
	Scheduler SchedulerQueuesConfig `mapstructure:"scheduler" json:"scheduler" validate:"required"`

	// Runner the Task Engine work queue and retry policy of each task type, keyed by task type.
	//
	// Every scheduler routes every type listed here, so a type missing from this map is never
	// dispatched. A task client uses the retry policy when a submission names none.
	Runner map[TaskTypeENUM]TaskEngineQueueParam `mapstructure:"runner" json:"runner" validate:"required,gt=0,dive,keys,task_type,endkeys"`
}

/*
TaskEngineConfig `tasking` Task Engine config: the queues every process that uses the engine must
agree on.

The other engine settings belong to one worker. They are in the work config, or on the worker's
flags.
*/
type TaskEngineConfig struct {
	// Queues the `tasking` queues every process that uses the Task Engine must agree on
	Queues TaskingQueuesConfig `mapstructure:"queues" json:"queues" validate:"required"`
}

// ======================================================================================
// Maintenance Config

// MaintenanceConfig maintenance system config. How often a sweep runs, and how long its finished
// tasks are kept, are in the work config.
type MaintenanceConfig struct {
	// OrphanedObjectAgeOutSec number of seconds after which an orphaned object will be deleted from
	// the object store
	OrphanedObjectAgeOutSec int `mapstructure:"objAgeOutSec" json:"objAgeOutSec" validate:"required,gt=0"`

	// UnreferencedStorageObjectAgeOutSec number of seconds after which a storage object no
	// artifact version uses is deleted, its entry and then its bytes.
	//
	// The age counts from when the storage object was written, not from when its last version
	// went: an entry never changes after it is written, so there is no later time to count from.
	UnreferencedStorageObjectAgeOutSec int `mapstructure:"unreferencedObjAgeOutSec" json:"unreferencedObjAgeOutSec" validate:"required,gt=0"`
}

// OrphanedObjectAgeOut convert OrphanedObjectAgeOutSec to time.Duration
func (c MaintenanceConfig) OrphanedObjectAgeOut() time.Duration {
	return time.Second * time.Duration(c.OrphanedObjectAgeOutSec)
}

// UnreferencedStorageObjectAgeOut convert UnreferencedStorageObjectAgeOutSec to time.Duration
func (c MaintenanceConfig) UnreferencedStorageObjectAgeOut() time.Duration {
	return time.Second * time.Duration(c.UnreferencedStorageObjectAgeOutSec)
}

// ======================================================================================
// Application Config

// ApplicationConfig application config
type ApplicationConfig struct {
	// AppName application name which is used to construct workspace persistent volume manages
	AppName string `mapstructure:"appName" json:"appName" validate:"required,valid_name"`

	// Persistence system persistence config
	Persistence PersistenceConfig `mapstructure:"persistence" json:"persistence" validate:"required"`

	// Metrics metrics framework configuration
	Metrics MetricsConfig `mapstructure:"metrics" json:"metrics" validate:"required"`

	// API server config
	API APIServerConfig `mapstructure:"api" json:"api" validate:"required"`

	// Workspace manager configuration
	Workspace WorkspaceManagerConfig `mapstructure:"workspace" json:"workspace" validate:"required"`

	// Artifact artifact configuration
	Artifact ArtifactManagerConfig `mapstructure:"artifact" json:"artifact" validate:"required"`

	// TaskEngine `tasking` Task Engine configuration
	TaskEngine TaskEngineConfig `mapstructure:"tasking" json:"tasking" validate:"required"`

	// Maintenance maintenance system configuration
	Maintenance MaintenanceConfig `mapstructure:"maintenance" json:"maintenance" validate:"required"`
}

// ======================================================================================
// Default Configuration Setter

/*
The defaults describe one coherent single-host development deployment: a loopback Postgres, the
sidecar image this repo's own `sidecar/Makefile` builds, and every tunable set to a value that
works before anything is tuned.

What is deliberately left undefaulted is what names a specific deployment's resources - the
object store endpoint and the bucket. There is no value for those that is right anywhere but
where it was written, and a wrong-but-present default is worse than an absent one:
`validate:"required"` reports the missing field by name at startup, whereas a default silently
points the service at something that was never meant to hold artifacts.

Credentials are not addressed here at all: neither the object store's nor the database's is a
config file key (see ObjectStoreConfig.Creds, which carries no `mapstructure` tag). They are
supplied on the command line or through the environment and installed onto the config after it
is read, so there is nothing here for a default to reach.
*/

// defaultSidecarTimeoutSecs the wall-clock ceiling on a single transfer sidecar run.
//
// Named because three defaults are derived from it rather than chosen independently: the API's
// write timeout has to outlast the sidecars a request launches, and a presigned URL has to
// outlive the transfer it was minted for. Retuning the sidecar timeout in a config file without
// revisiting those two leaves them inconsistent, so the relationship is at least written down
// here for the shipped values.
const defaultSidecarTimeoutSecs = 300

// defaultPresignedURLMarginSecs how much longer than a sidecar's own run a presigned URL lives,
// covering container startup (DESIGN §5.2). Mirrors `getURLTTLMargin` on the download path.
const defaultPresignedURLMarginSecs = 60

// InstallDefaultServerConfigValues setup default server configs
func InstallDefaultServerConfigValues() {
	// Default application config
	viper.SetDefault("appName", "cairn")

	// Default persistence config
	viper.SetDefault("persistence.sql.app.debugLog", false)
	viper.SetDefault("persistence.sql.app.host", "127.0.0.1")
	viper.SetDefault("persistence.sql.app.port", 5432)
	viper.SetDefault("persistence.sql.app.db", "cairn")
	viper.SetDefault("persistence.sql.app.user", "cairn")
	// Off to match the loopback host above, where there is no network to protect. A deployment
	// that moves the database off the host is the one that turns this on. The password is not a
	// config key at all - it is supplied out of band and handed to GetPostgresDialector.
	viper.SetDefault("persistence.sql.app.ssl.enabled", false)

	// Default Task Engine persistence config. Same server as the application's by default, a
	// different database - which is the arrangement the two separate migration histories want,
	// while still being one Postgres to stand up for development.
	viper.SetDefault("persistence.sql.tasking.debugLog", false)
	viper.SetDefault("persistence.sql.tasking.host", "127.0.0.1")
	viper.SetDefault("persistence.sql.tasking.port", 5432)
	viper.SetDefault("persistence.sql.tasking.db", "tasking")
	viper.SetDefault("persistence.sql.tasking.user", "cairn")
	viper.SetDefault("persistence.sql.tasking.ssl.enabled", false)

	// Default Redis config
	viper.SetDefault("persistence.redis.host", "127.0.0.1")
	viper.SetDefault("persistence.redis.port", 6379)
	viper.SetDefault("persistence.redis.dbNumber", 0)

	// Default metrics config
	viper.SetDefault("metrics.metricsEndpoint", "/metrics")
	viper.SetDefault("metrics.maxRequests", 4)
	// Default metrics features config
	viper.SetDefault("metrics.features.enableAppMetrics", false)
	viper.SetDefault("metrics.features.enableHTTPMetrics", true)
	// Default metrics HTTP server config
	viper.SetDefault("metrics.service.listenOn", "0.0.0.0")
	viper.SetDefault("metrics.service.appPort", 3001)
	viper.SetDefault("metrics.service.timeoutSecs.read", 60)
	viper.SetDefault("metrics.service.timeoutSecs.write", 60)
	viper.SetDefault("metrics.service.timeoutSecs.idle", 60)

	// Default API HTTP server config
	viper.SetDefault("api.service.listenOn", "0.0.0.0")
	viper.SetDefault("api.service.appPort", 44123)
	viper.SetDefault("api.service.timeoutSecs.read", 60)
	// The slowest request the API serves is a volume based upload: two sidecar runs back to back
	// - stat then transfer (DESIGN §6.4) - plus the object store copy. A shorter write timeout
	// would cut the caller off from a transfer that is still running and will still complete,
	// leaving the artifact recorded but the caller told nothing.
	viper.SetDefault(
		"api.service.timeoutSecs.write", (defaultSidecarTimeoutSecs*2)+defaultPresignedURLMarginSecs,
	)
	viper.SetDefault("api.service.timeoutSecs.idle", 60)

	// Default API config
	viper.SetDefault("api.apis.endPoint.pathPrefix", "/")
	viper.SetDefault("api.apis.requestLogging.logLevel", "warn")
	viper.SetDefault("api.apis.requestLogging.healthLogLevel", "debug")
	viper.SetDefault("api.apis.requestLogging.requestIDHeader", "X-Request-ID")
	viper.SetDefault("api.apis.requestLogging.skipHeaders", []string{
		"WWW-Authenticate", "Authorization", "Proxy-Authenticate", "Proxy-Authorization",
	})
	viper.SetDefault("api.apis.requestLogging.logRequestPayload", false)

	// Default MCP API config
	viper.SetDefault("api.apis.mcp.enable", false)
	// On, so that a deployment opts out of the SDK's own protection deliberately rather than by
	// never naming the key. The one deployment that has to opt out - a same host reverse proxy
	// dialing loopback - is also the one whose operator knows they placed ingress with the proxy
	// (see MCPAPIConfig.EnableDNSRebindGuard and DESIGN §2.6).
	viper.SetDefault("api.apis.mcp.enableDNSRebindGuard", true)

	// Default workspace config
	viper.SetDefault("workspace.volumeType", string(WorkspaceVolumeTypeDocker))

	// Default artifact object store config
	//
	// How long a client is used before the manager replaces it. An hour is short enough that a
	// rotated credential is picked up on a timescale an operator would call prompt, and long
	// enough that the rebuild is never on a request's path in practice.
	viper.SetDefault("artifact.s3.clientTTL", 3600)
	// The transport defaults to the secure setting. The endpoint has no default, so an operator
	// is editing this block regardless and can say so if their object store is plaintext.
	// Getting this wrong fails to connect rather than quietly sending credentials in the clear.
	viper.SetDefault("artifact.s3.useTLS", true)

	// Default artifact storage config
	//
	// The PUT URL only has to outlive the transfer it was minted for (DESIGN §5.2). The GET
	// URL's ceiling is longer because it also bounds the link the REST API hands an operator,
	// who may not follow it immediately; the download sidecar asks for far less than the
	// ceiling and is not bound by it.
	viper.SetDefault(
		"artifact.store.putUrlTTLSecs", defaultSidecarTimeoutSecs+defaultPresignedURLMarginSecs,
	)
	viper.SetDefault("artifact.store.getUrlMaxTTLSecs", 900)
	// 1 GiB. Multipart upload is out of scope, so this is a single PUT and the cap has to stay
	// well under the object store's own single PUT limit - and low enough that an object of
	// this size still transfers inside a sidecar run.
	viper.SetDefault("artifact.store.maxObjectSize", 1024*1024*1024)
	// 1 MiB. A text file of this size is already far more than an agent can usefully read or
	// edit in one tool call, and the whole of it sits in memory while an edit is applied.
	viper.SetDefault("artifact.store.maxTextSize", 1024*1024)
	// 3 MiB. The image travels base64 encoded inside the tool result, at 4/3 of its size, so
	// this is about 4 MiB on the wire: under the per-image limit of every model platform an
	// agent is likely to run on, the strictest being 5 MB.
	viper.SetDefault("artifact.store.maxImageSize", 3*1024*1024)
	// A conflict only arises when another writer commits inside the few calls one edit takes,
	// so a handful of attempts rides out ordinary contention without masking a hot artifact.
	viper.SetDefault("artifact.store.textMaxAttempts", 3)
	viper.SetDefault("artifact.store.prefix.staging", "staging")
	viper.SetDefault("artifact.store.prefix.store", "store")

	// Default artifact sidecar config
	viper.SetDefault("artifact.sidecar.image", "alwitt/cairn-sidecar:latest")
	viper.SetDefault("artifact.sidecar.timeoutSecs", defaultSidecarTimeoutSecs)
	viper.SetDefault("artifact.sidecar.networkMode", DefaultSidecarNetworkMode)

	// Default Task Engine config
	//
	// Eight partitions lets up to eight scheduler instances share the work, and costs a single
	// instance only eight goroutines and eight Redis readers.
	viper.SetDefault("tasking.queues.scheduler.task.name", "cairn-task-scheduler")
	viper.SetDefault("tasking.queues.scheduler.task.totalPartitions", 8)
	viper.SetDefault("tasking.queues.runner.maintenance.name", "cairn-maintenance-tasks")
	// A failed sweep is not retried. Each sweep is level-triggered, so the next period's sweep
	// does the same work from fresh state.
	viper.SetDefault("tasking.queues.runner.maintenance.retry.initDelaySec", 1)
	viper.SetDefault("tasking.queues.runner.maintenance.retry.maxRetries", 0)

	// Default maintenance config
	//
	// The grace window has to comfortably exceed the longest in-flight upload, or a sweep would
	// flag the staging object of a transfer that is still running (DESIGN §8.2.1).
	viper.SetDefault("maintenance.objAgeOutSec", 3600)
	// A day. Content written today and dropped today, by a delete or a version limit, stays
	// until tomorrow's sweeps.
	viper.SetDefault("maintenance.unreferencedObjAgeOutSec", 86400)
}

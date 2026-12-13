// Package db - database controllers for system persistence
package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/go-playground/validator/v10"
	"gorm.io/gorm"
)

// CommonListEntryQueryFilter common query filter when listing data entries
type CommonListEntryQueryFilter struct {
	Limit  *int `validate:"omitempty,gt=0"`
	Offset *int `validate:"omitempty,gte=0"`
}

// SystemEventQueryFilter audit event query filter conditions
type SystemEventQueryFilter struct {
	CommonListEntryQueryFilter
	// EventTypes the specific event types to query for
	EventTypes []models.SystemEventTypeENUM `validate:"omitempty,dive,system_event_type"`
	// EventsAfter filter for events at or after this timestamp
	EventsAfter *time.Time
	// EventsBefore filter for events at or before this timestamp
	EventsBefore *time.Time
}

// WorkspaceQueryFilter query filter conditions to list workspaces
type WorkspaceQueryFilter struct {
	CommonListEntryQueryFilter
	// TargetIDs the specific workspace ID set to query for
	TargetIDs []string
	// TargetNames the specific workspace names to query for
	TargetNames []string
	// VolumeStates the specific persistent volume states to query for
	VolumeStates []models.WorkspaceVolumeStateENUM `validate:"omitempty,dive,volume_state"`
}

// ArtifactQueryFilter query filter conditions to list artifacts
type ArtifactQueryFilter struct {
	CommonListEntryQueryFilter
	// WorkspaceID fetch artifacts belonging to this parent workspace
	WorkspaceID *string
	// TargetIDs the specific artifact ID set to query for
	TargetIDs []string
	// TargetNames the specific artifact names to query for
	TargetNames []string
	// HeadObjectState list artifacts by whether their HEAD version has its storage object.
	// `MISSING` lists those whose HEAD bytes were lost and its storage object entry deleted;
	// an operator uses it to find lost content. `PRESENT` lists those whose HEAD has its
	// object. Unset or `ANY` lists both.
	HeadObjectState models.HeadObjectStateENUM `validate:"omitempty,head_object_state"`
}

// StorageObjectQueryFilter query filter conditions to list storage objects
type StorageObjectQueryFilter struct {
	CommonListEntryQueryFilter
	// TargetIDs the specific storage object ID set to query for
	TargetIDs []string
	// Checksums the specific object checksums to query for. Each must be a base64 SHA-256, so
	// a checksum mangled on the way in is refused rather than quietly matching nothing.
	Checksums []string `validate:"omitempty,dive,sha256_b64"`
	// ObjectKeys the specific object keys to query for
	ObjectKeys []string
	// ObjectKeyPrefix only list storage objects whose key starts with this prefix. The match is
	// a plain, case-sensitive string compare. The storage reconciliation uses it to read the
	// entries under the key prefix it sweeps.
	ObjectKeyPrefix *string
	// UnusedOnly only list storage objects no artifact version points at. The object reaper
	// uses it to find entries it may delete.
	UnusedOnly bool
}

// ArtifactVersionQueryFilter query filter conditions to list artifact versions
type ArtifactVersionQueryFilter struct {
	CommonListEntryQueryFilter
	// ArtifactID fetch versions belonging to this parent artifact
	ArtifactID *string
	// TargetIDs the specific artifact version ID set to query for
	TargetIDs []string
	// ObjectIDs fetch versions pointing at these storage objects
	ObjectIDs []string
	// Checksums fetch versions whose storage object has one of these checksums. A version whose
	// bytes were lost has no object, so it never matches. Each must be a base64 SHA-256, so a
	// checksum mangled on the way in is refused rather than quietly matching nothing.
	Checksums []string `validate:"omitempty,dive,sha256_b64"`
	// ObjectState list versions by whether they have their storage object. `MISSING` lists
	// those whose bytes were lost and whose storage object entry was deleted. `PRESENT` lists
	// those that have their object. Unset or `ANY` lists both.
	ObjectState models.HeadObjectStateENUM `validate:"omitempty,head_object_state"`
}

// NewWorkspaceParameter new workspace parameters
type NewWorkspaceParameter struct {
	// Name of the workspace, unique across the deployment
	Name string
	// Description an optional description for the workspace
	Description *string
	// AppName the per-deployment application name which namespaces this deployment's volumes.
	// The workspace's persistent volume name is derived from it (see DESIGN §2.1).
	AppName string
	// VolumeMetadata optional provisioning parameters for the workspace's persistent volume.
	// Nil takes the deployment's default provisioning parameters.
	VolumeMetadata *models.WorkspaceVolumeMetadata
}

// NewArtifactParameter new artifact parameters
type NewArtifactParameter struct {
	// WorkspaceID ID of the parent workspace
	WorkspaceID string
	// Name of the artifact, unique within the parent workspace
	Name string
	// Description an optional description for the artifact
	Description *string
	// ObjectID ID of the storage object holding the first version's bytes
	ObjectID string
	// MaxVersions the most versions the artifact keeps; nil keeps every version. When set, it
	// must be at least 1.
	MaxVersions *int
}

// NewStorageObjectParameter new storage object parameters
type NewStorageObjectParameter struct {
	// ObjectKey the complete object key of the object in the object store
	ObjectKey string
	// Size size of the object in bytes
	Size int64
	// MIMEType server-sniffed content type of the object
	MIMEType string
	// Checksum SHA-256 of the object's bytes, base64 encoded
	Checksum string
}

// NewArtifactVersionParameter new artifact version parameters
type NewArtifactVersionParameter struct {
	// ArtifactID ID of the parent artifact
	ArtifactID string
	// ObjectID ID of the storage object holding the version's bytes
	ObjectID string
}

// Database the database handle to interacting with the data base.
//
// All methods must be invoked within a transaction. A `Database` instance can only be
// obtained via `Client.UseDatabaseInTransaction`, which runs the caller's logic inside a
// transaction; there is no way to construct one outside of that scope. Consequently each
// method may assume it is already running in a transaction, and multi-statement operations
// (e.g. a state change plus its audit event) are committed or rolled back atomically.
type Database interface {
	// Ready check whether the DB connection is working
	Ready() error

	// ------------------------------------------------------------------------------------
	// Audit

	/*
		ListSystemEvents list captured system events

			@param ctx context.Context - execution context
			@param filters SystemEventQueryFilter - entry listing filter
			@return list of system events
	*/
	ListSystemEvents(
		ctx context.Context, filters SystemEventQueryFilter,
	) ([]models.SystemEventAudit, error)

	// ------------------------------------------------------------------------------------
	// Workspace

	/*
		DefineNewWorkspace define a new workspace.

		The workspace's persistent volume name is derived here as
		`<app name>-<workspace ID>` and persisted, so no client ever guesses or re-derives it
		(see DESIGN §2.1). Deriving it from the immutable ID rather than the name keeps it
		stable across a workspace rename.

		The new workspace starts with no persistent volume (`VolumeState = NONE`); the volume
		is provisioned separately by the operator (see DESIGN §4.2). Any volume metadata given
		here is recorded for that later provisioning to read.

			@param ctx context.Context - execution context
			@param params NewWorkspaceParameter - new workspace parameters
			@returns the new workspace entry
	*/
	DefineNewWorkspace(
		ctx context.Context, params NewWorkspaceParameter,
	) (models.Workspace, error)

	/*
		GetWorkspace fetch a workspace by ID

			@param ctx context.Context - execution context
			@param workspaceID string - workspace ID
			@returns the workspace entry
	*/
	GetWorkspace(ctx context.Context, workspaceID string) (models.Workspace, error)

	/*
		GetWorkspaceByName fetch a workspace by name.

		Workspace names are globally unique, so this resolves a name to exactly one entry. It
		backs the MCP layer's name -> ID resolution (see DESIGN §3).

			@param ctx context.Context - execution context
			@param name string - workspace name
			@returns the workspace entry
	*/
	GetWorkspaceByName(ctx context.Context, name string) (models.Workspace, error)

	/*
		ListWorkspaces list workspaces

			@param ctx context.Context - execution context
			@param filters WorkspaceQueryFilter - query filtering conditions
			@returns list of workspaces
	*/
	ListWorkspaces(
		ctx context.Context, filters WorkspaceQueryFilter,
	) ([]models.Workspace, error)

	/*
		UpdateWorkspaceName change a workspace's name.

		A pure DB update with no volume guard: the volume name is derived from the immutable
		workspace ID, so a rename never affects the volume, even a live mounted one (see
		DESIGN §7.1).

			@param ctx context.Context - execution context
			@param workspaceID string - workspace ID
			@param newName string - the new workspace name
	*/
	UpdateWorkspaceName(ctx context.Context, workspaceID string, newName string) error

	/*
		UpdateWorkspaceDescription change a workspace's description

			@param ctx context.Context - execution context
			@param workspaceID string - workspace ID
			@param newDescription *string - the new description, nil to clear it
	*/
	UpdateWorkspaceDescription(
		ctx context.Context, workspaceID string, newDescription *string,
	) error

	/*
		UpdateWorkspaceVolumeMeta change a workspace's persistent volume provisioning metadata.

		Refused unless the workspace has no volume (`VolumeState = NONE`). The metadata is only
		ever read when the volume is provisioned (see DESIGN §4.2), so editing it while a volume
		is live would leave the record describing provisioning parameters the existing volume was
		never created with - and nothing re-provisions to reconcile the two.

			@param ctx context.Context - execution context
			@param workspaceID string - workspace ID
			@param newMetadata *models.WorkspaceVolumeMetadata - the new volume metadata, nil to
			    clear it and take the deployment's default provisioning parameters
	*/
	UpdateWorkspaceVolumeMeta(
		ctx context.Context, workspaceID string, newMetadata *models.WorkspaceVolumeMetadata,
	) error

	/*
		MarkWorkspaceVolumeReady record that the workspace's persistent volume exists and is
		mountable.

		Written only AFTER Docker has actually created the volume (see DESIGN §4.2), and by
		the volume-state reconciliation when it adopts a volume that exists in Docker but is
		recorded as `NONE` (see DESIGN §8.2.2).

			@param ctx context.Context - execution context
			@param workspaceID string - workspace ID
	*/
	MarkWorkspaceVolumeReady(ctx context.Context, workspaceID string) error

	/*
		MarkWorkspaceVolumeNone record that the workspace has no persistent volume.

		Written only AFTER Docker has actually removed the volume (see DESIGN §4.2), and by
		the volume-state reconciliation when a volume recorded as `READY` has vanished from
		Docker (see DESIGN §8.2.2).

			@param ctx context.Context - execution context
			@param workspaceID string - workspace ID
	*/
	MarkWorkspaceVolumeNone(ctx context.Context, workspaceID string) error

	/*
		DeleteWorkspace delete a workspace entry, cascading to its artifact rows.

		Refused unless the workspace's persistent volume is already gone
		(`VolumeState = NONE`) — deleting the row otherwise would orphan the Docker volume,
		since the volume name is ID-derived and reconciliation could never adopt it without a
		row (see DESIGN §4.3).

		No object-store interaction: the objects the deleted artifact rows referenced are left
		in the store and reclaimed later by the object-reaping GC (see DESIGN §4.1, §8.2.1).

			@param ctx context.Context - execution context
			@param workspaceID string - workspace ID
	*/
	DeleteWorkspace(ctx context.Context, workspaceID string) error

	// ------------------------------------------------------------------------------------
	// Artifact

	/*
		DefineNewArtifact record a new artifact, with its first version on an existing storage
		object.

		The artifact, its first version, and HEAD pointing at that version are written
		together, at revision 1. The storage object must exist; a missing one is a
		`NotFoundError`. Name uniqueness within the parent workspace is enforced by the DB
		constraint.

			@param ctx context.Context - execution context
			@param params NewArtifactParameter - new artifact parameters
			@returns the new artifact entry
	*/
	DefineNewArtifact(ctx context.Context, params NewArtifactParameter) (models.Artifact, error)

	/*
		GetArtifactWithHead fetch an artifact by ID, with its HEAD version and the storage
		object holding the HEAD's bytes, in one query

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
			@returns the artifact with its HEAD
	*/
	GetArtifactWithHead(ctx context.Context, artifactID string) (models.ArtifactWithHead, error)

	/*
		GetArtifactByNameWithHead fetch an artifact by name within a workspace, with its HEAD
		version and the storage object holding the HEAD's bytes, in one query

			@param ctx context.Context - execution context
			@param workspaceID string - ID of the parent workspace
			@param name string - artifact name
			@returns the artifact with its HEAD
	*/
	GetArtifactByNameWithHead(
		ctx context.Context, workspaceID string, name string,
	) (models.ArtifactWithHead, error)

	/*
		ListArtifactsWithHead list artifacts, each with its HEAD version and the storage object
		holding the HEAD's bytes, in one query. It takes the same filters as `ListArtifacts`.

			@param ctx context.Context - execution context
			@param filters ArtifactQueryFilter - query filtering conditions
			@returns list of artifacts with their HEADs
	*/
	ListArtifactsWithHead(
		ctx context.Context, filters ArtifactQueryFilter,
	) ([]models.ArtifactWithHead, error)

	/*
		GetArtifact fetch an artifact by ID

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
			@returns the artifact entry
	*/
	GetArtifact(ctx context.Context, artifactID string) (models.Artifact, error)

	/*
		GetArtifactByName fetch an artifact by name within a workspace.

		Artifact names are unique per workspace, so this resolves a
		(workspace, name) pair to exactly one entry. It backs the MCP layer's name -> ID
		resolution (see DESIGN §3).

			@param ctx context.Context - execution context
			@param workspaceID string - ID of the parent workspace
			@param name string - artifact name
			@returns the artifact entry
	*/
	GetArtifactByName(
		ctx context.Context, workspaceID string, name string,
	) (models.Artifact, error)

	/*
		ListArtifacts list artifacts

			@param ctx context.Context - execution context
			@param filters ArtifactQueryFilter - query filtering conditions
			@returns list of artifacts
	*/
	ListArtifacts(ctx context.Context, filters ArtifactQueryFilter) ([]models.Artifact, error)

	/*
		ListWorkspaceArtifacts list the artifacts belonging to a particular workspace

			@param ctx context.Context - execution context
			@param workspaceID string - ID of the parent workspace
			@param filters ArtifactQueryFilter - query filtering conditions
			@returns list of artifacts
	*/
	ListWorkspaceArtifacts(
		ctx context.Context, workspaceID string, filters ArtifactQueryFilter,
	) ([]models.Artifact, error)

	/*
		UpdateArtifactName change an artifact's name.

		A pure DB update: the backing object key carries a random suffix rather than the name,
		so a rename never touches the object store (see DESIGN §2.2). Uniqueness within the
		parent workspace is enforced by the DB constraint.

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
			@param newName string - the new artifact name
	*/
	UpdateArtifactName(ctx context.Context, artifactID string, newName string) error

	/*
		UpdateArtifactDescription change an artifact's description

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
			@param newDescription *string - the new description, nil to clear it
	*/
	UpdateArtifactDescription(
		ctx context.Context, artifactID string, newDescription *string,
	) error

	/*
		UpdateArtifactObject add a new version of an artifact, on an existing storage object,
		and move HEAD to it.

		The previous versions are kept, up to the artifact's version limit. Every call adds a
		version, even when the object is the one HEAD already points at.

		HEAD moves and the revision goes up by one in a single update. The increment is
		computed in SQL rather than from the entry read beforehand: two unguarded writers that
		both read revision N would otherwise both write N+1, and one revision would name two
		different versions (see DESIGN §7.5.2).

		With an expected revision, the update is a compare-and-swap. The revision check is part
		of the update's own WHERE clause rather than a separate read before it, so there is no
		window between the compare and the write. An entry that has moved past the expected
		revision is left untouched, and an `ArtifactRevisionConflictError` is returned. Like any
		error from this package, it means the transaction must roll back, which also removes the
		new version. Without an expected revision, the update is last-writer-wins.

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
			@param objectID string - ID of the storage object holding the new version's bytes
			@param expectedRevision *int64 - if set, only update the entry while it is still at
			    this revision
	*/
	UpdateArtifactObject(
		ctx context.Context, artifactID string, objectID string, expectedRevision *int64,
	) error

	/*
		MoveArtifactHead move an artifact's HEAD to one of its existing versions.

		The version must belong to the artifact; another artifact's version is a
		`NotFoundError`. A version whose bytes were lost is refused with a `ConsistencyError`.
		Every move, including one to the version already at HEAD, raises the revision by one,
		with the same compare-and-swap as `UpdateArtifactObject`.

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
			@param versionID string - ID of the version to make HEAD
			@param expectedRevision *int64 - if set, only move HEAD while the entry is still at
			    this revision
	*/
	MoveArtifactHead(
		ctx context.Context, artifactID string, versionID string, expectedRevision *int64,
	) error

	/*
		UpdateArtifactVersionLimit change the most versions an artifact keeps.

		The limit is enforced at once: if the artifact holds more versions than it allows, the
		oldest are pruned in the same transaction. The HEAD version is never pruned.

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
			@param maxVersions *int - the most versions the artifact keeps; nil keeps every
			    version. When set, it must be at least 1.
	*/
	UpdateArtifactVersionLimit(ctx context.Context, artifactID string, maxVersions *int) error

	/*
		DeleteArtifact delete an artifact entry, and with it all its versions.

		Idempotent — deleting an absent entry is a no-op. No object-store interaction: the
		storage objects the versions pointed at stay, for the object reaper (see DESIGN §4.1,
		§8.2.1).

			@param ctx context.Context - execution context
			@param artifactID string - artifact ID
	*/
	DeleteArtifact(ctx context.Context, artifactID string) error

	// ------------------------------------------------------------------------------------
	// Storage Object

	/*
		DefineNewStorageObject record an object already copied to its final key.

		Called only after the copy, so the entry never points at an object that is not there
		yet (see DESIGN §2.3, §6.1).

		The checksum is the de-dup key. If an entry with the same checksum already exists, no
		entry is added and a `StorageObjectExistsError` is returned. The refused insert leaves
		the transaction usable, so the caller can call `GetStorageObjectByChecksum` in the same
		transaction and use the existing entry instead.

			@param ctx context.Context - execution context
			@param params NewStorageObjectParameter - new storage object parameters
			@returns the new storage object entry
	*/
	DefineNewStorageObject(
		ctx context.Context, params NewStorageObjectParameter,
	) (models.StorageObject, error)

	/*
		GetStorageObject fetch a storage object by ID

			@param ctx context.Context - execution context
			@param objectID string - storage object ID
			@returns the storage object entry
	*/
	GetStorageObject(ctx context.Context, objectID string) (models.StorageObject, error)

	/*
		GetStorageObjectByChecksum fetch a storage object by the checksum of its bytes.

		Checksums are unique, so this finds at most one entry. A `NotFoundError` means cairn
		does not hold this content yet.

			@param ctx context.Context - execution context
			@param checksum string - SHA-256 of the object's bytes, base64 encoded
			@returns the storage object entry
	*/
	GetStorageObjectByChecksum(
		ctx context.Context, checksum string,
	) (models.StorageObject, error)

	/*
		ListStorageObjects list storage objects

			@param ctx context.Context - execution context
			@param filters StorageObjectQueryFilter - query filtering conditions
			@returns list of storage objects
	*/
	ListStorageObjects(
		ctx context.Context, filters StorageObjectQueryFilter,
	) ([]models.StorageObject, error)

	/*
		DeleteStorageObject delete a storage object entry no artifact version uses.

		The routine delete the object reaper uses. Refused with a `StorageObjectInUseError`
		while an artifact version points at the object: deleting the entry would set the
		version's object to NULL, which is only right when the bytes are gone (use
		`DeleteMissingStorageObject` for that).

		Idempotent: deleting an absent entry does nothing. Only the entry is deleted; the
		object store is not touched.

			@param ctx context.Context - execution context
			@param objectID string - storage object ID
	*/
	DeleteStorageObject(ctx context.Context, objectID string) error

	/*
		DeleteMissingStorageObject delete the entry of a storage object whose bytes are gone.

		Unlike `DeleteStorageObject`, it deletes the entry even while artifact versions point
		at it. Those versions stay, with their object set to NULL, as the record of the lost
		content. The audit event lists them, and is its own type so data loss stands apart
		from routine cleanup.

		Idempotent: deleting an absent entry does nothing. The object store is not touched.

			@param ctx context.Context - execution context
			@param objectID string - storage object ID
			@returns whether the entry was removed. False when it was already gone.
	*/
	DeleteMissingStorageObject(ctx context.Context, objectID string) (bool, error)

	// ------------------------------------------------------------------------------------
	// Artifact Version

	/*
		DefineNewArtifactVersion record a new version of an artifact, on an existing storage
		object.

		Both the artifact and the storage object must exist; a missing one is a
		`NotFoundError`. Defining a version does not make it the artifact's HEAD. If the
		artifact has a version limit, its oldest versions past the limit are pruned in the same
		transaction; the HEAD version is never pruned.

			@param ctx context.Context - execution context
			@param params NewArtifactVersionParameter - new artifact version parameters
			@returns the new artifact version entry
	*/
	DefineNewArtifactVersion(
		ctx context.Context, params NewArtifactVersionParameter,
	) (models.ArtifactVersion, error)

	/*
		GetArtifactVersion fetch an artifact version by ID

			@param ctx context.Context - execution context
			@param versionID string - artifact version ID
			@returns the artifact version entry
	*/
	GetArtifactVersion(ctx context.Context, versionID string) (models.ArtifactVersion, error)

	/*
		GetArtifactVersionWithObject fetch an artifact version by ID, with the storage object
		holding its bytes, in one query

			@param ctx context.Context - execution context
			@param versionID string - artifact version ID
			@returns the artifact version with its storage object
	*/
	GetArtifactVersionWithObject(
		ctx context.Context, versionID string,
	) (models.ArtifactVersionWithObject, error)

	/*
		ListArtifactVersions list artifact versions, oldest first

			@param ctx context.Context - execution context
			@param filters ArtifactVersionQueryFilter - query filtering conditions
			@returns list of artifact versions
	*/
	ListArtifactVersions(
		ctx context.Context, filters ArtifactVersionQueryFilter,
	) ([]models.ArtifactVersion, error)

	/*
		ListArtifactVersionsWithObject list artifact versions, oldest first, each with the
		storage object holding its bytes, in one query. It takes the same filters as
		`ListArtifactVersions`.

			@param ctx context.Context - execution context
			@param filters ArtifactVersionQueryFilter - query filtering conditions
			@returns list of artifact versions with their storage objects
	*/
	ListArtifactVersionsWithObject(
		ctx context.Context, filters ArtifactVersionQueryFilter,
	) ([]models.ArtifactVersionWithObject, error)

	/*
		ListVersionsOfArtifact list the versions of one artifact, oldest first

			@param ctx context.Context - execution context
			@param artifactID string - ID of the parent artifact
			@param filters ArtifactVersionQueryFilter - query filtering conditions
			@returns list of artifact versions
	*/
	ListVersionsOfArtifact(
		ctx context.Context, artifactID string, filters ArtifactVersionQueryFilter,
	) ([]models.ArtifactVersion, error)
}

// databaseImpl implements Database
type databaseImpl struct {
	goutils.Component
	db        *gorm.DB
	validator *validator.Validate
}

// newDatabase define a new database client
func newDatabase(_ context.Context, sqlClient *gorm.DB) (Database, error) {
	logTags := log.Fields{"package": "cairn", "module": "db", "component": "db-client"}

	instance := &databaseImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		db:        sqlClient,
		validator: validator.New(),
	}

	if err := models.RegisterWithValidator(instance.validator); err != nil {
		return nil, goutils.NewRuntimeError("failed to install custom validation macros", err, true)
	}

	return instance, nil
}

func (c *databaseImpl) Ready() error {
	return c.db.Find(&[]WorkspaceEntry{}).Limit(1).Error
}

// notFoundOrError translates the error returned by a single-entry fetch into a
// goutils.NotFoundError when GORM reports that the record does not exist. Any other
// error is returned unchanged, and a nil error stays nil.
func notFoundOrError(err error, entity, id string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return goutils.NewNotFoundError(
			fmt.Sprintf("%s '%s' does not exist", entity, id), err, true,
		)
	}
	return goutils.NewSQLError(fmt.Sprintf("failed to fetch %s '%s'", entity, id), err, true)
}

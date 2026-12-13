// Package db - database controllers for system persistence
package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/oklog/ulid/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ======================================================================================
// Artifact

/*
DefineNewArtifact record a new artifact, with its first version on an existing storage object.

The artifact, its first version, and HEAD pointing at that version are written together, at
revision 1. The storage object must exist; a missing one is a `NotFoundError`. Name uniqueness
within the parent workspace is enforced by the DB constraint.

	@param ctx context.Context - execution context
	@param params NewArtifactParameter - new artifact parameters
	@returns the new artifact entry
*/
func (c *databaseImpl) DefineNewArtifact(
	ctx context.Context, params NewArtifactParameter,
) (models.Artifact, error) {
	if params.ObjectID == "" {
		return models.Artifact{}, goutils.NewValidationError(
			fmt.Sprintf(
				"new artifact '%s' of workspace %s has no storage object",
				params.Name, params.WorkspaceID,
			),
			nil,
			true,
		)
	}

	object, err := c.getStorageObjectDBEntry(params.ObjectID)
	if err != nil {
		return models.Artifact{}, err
	}

	// The first version's ID is chosen up front, so the entry validates as it will be once
	// committed: with a HEAD.
	versionID := ulid.Make().String()
	newEntry := ArtifactEntry{
		Artifact: models.Artifact{
			ID:               ulid.Make().String(),
			WorkspaceID:      params.WorkspaceID,
			Name:             params.Name,
			Description:      params.Description,
			CurrentVersionID: versionID,
			Revision:         1,
			MaxVersions:      params.MaxVersions,
		},
	}

	if err := c.validator.Struct(&newEntry); err != nil {
		return models.Artifact{}, goutils.NewValidationError(
			fmt.Sprintf(
				"new artifact '%s' of workspace %s entry is not valid",
				params.Name, params.WorkspaceID,
			), err, true,
		)
	}

	// The artifact row and its first version point at each other, and each foreign key is
	// checked as its row is written. So the artifact goes in first with no HEAD, then the
	// version, then HEAD is set.
	//
	// The insert leaves current_version_id NULL. The HEAD foreign key uses the default
	// MATCH SIMPLE rule, which accepts a NULL, so it doesn't block this insert.
	if tmp := c.db.Omit("current_version_id").Create(&newEntry); tmp.Error != nil {
		return models.Artifact{}, goutils.NewSQLError(
			fmt.Sprintf(
				"new artifact '%s' of workspace %s insert failed", params.Name, params.WorkspaceID,
			), tmp.Error, true,
		)
	}

	version, err := c.insertArtifactVersionDBEntry(versionID, newEntry.ID, object.ID)
	if err != nil {
		return models.Artifact{}, err
	}

	tmp := c.db.
		Model(&ArtifactEntry{}).
		Where("id = ?", newEntry.ID).
		UpdateColumn("current_version_id", versionID)
	if tmp.Error != nil {
		return models.Artifact{}, goutils.NewSQLError(
			fmt.Sprintf("failed to set new artifact %s HEAD version", newEntry.ID), tmp.Error, true,
		)
	}

	// Record new artifact event
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeNewArtifact,
		&models.SystemEventNewArtifact{
			WorkspaceID:  newEntry.WorkspaceID,
			ArtifactID:   newEntry.ID,
			ArtifactName: newEntry.Name,
			ObjectKey:    object.ObjectKey,
			MIMEType:     object.MIMEType,
			Size:         object.Size,
			VersionID:    version.ID,
			ObjectID:     object.ID,
		},
	); err != nil {
		return models.Artifact{}, goutils.NewSQLError(
			fmt.Sprintf(
				"failed to record new artifact '%s' of workspace %s system event",
				params.Name, params.WorkspaceID,
			), err, true,
		)
	}

	if err := c.recordNewArtifactVersionEvent(ctx, newEntry.Artifact, version); err != nil {
		return models.Artifact{}, err
	}

	// Every new version goes through the version limit. With one version and a limit of at
	// least 1, nothing is pruned here.
	if _, err := c.enforceArtifactVersionLimit(ctx, newEntry.ID); err != nil {
		return models.Artifact{}, err
	}

	return newEntry.Artifact, nil
}

// getArtifactDBEntry helper function to fetch one artifact
func (c *databaseImpl) getArtifactDBEntry(artifactID string) (ArtifactEntry, error) {
	var entry ArtifactEntry
	tmp := c.db.Model(&ArtifactEntry{}).Where("id = ?", artifactID).First(&entry)
	return entry, notFoundOrError(tmp.Error, "artifact", artifactID)
}

/*
lockArtifactDBEntry helper function to fetch one artifact, and lock its row until the
transaction ends.

The methods that move HEAD, change the version limit, or prune versions use it. While the lock
is held, no other transaction can move HEAD or change the limit, so the values read here stay
current until this transaction commits. The lock lasts only for the DB transaction, never across
object store calls.

SQLite has no row locks; the GORM driver drops the clause. It runs one writer at a time, so
there is no gap to close.
*/
func (c *databaseImpl) lockArtifactDBEntry(artifactID string) (ArtifactEntry, error) {
	var entry ArtifactEntry
	tmp := c.db.
		Model(&ArtifactEntry{}).
		Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where("id = ?", artifactID).
		First(&entry)
	return entry, notFoundOrError(tmp.Error, "artifact", artifactID)
}

/*
GetArtifact fetch an artifact by ID

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@returns the artifact entry
*/
func (c *databaseImpl) GetArtifact(
	_ context.Context, artifactID string,
) (models.Artifact, error) {
	entry, err := c.getArtifactDBEntry(artifactID)
	return entry.Artifact, err
}

/*
GetArtifactByName fetch an artifact by name within a workspace.

Artifact names are unique per workspace, so this resolves a (workspace, name) pair to exactly
one entry. It backs the MCP layer's name -> ID resolution (see DESIGN §3).

	@param ctx context.Context - execution context
	@param workspaceID string - ID of the parent workspace
	@param name string - artifact name
	@returns the artifact entry
*/
func (c *databaseImpl) GetArtifactByName(
	_ context.Context, workspaceID string, name string,
) (models.Artifact, error) {
	var entry ArtifactEntry
	tmp := c.db.
		Model(&ArtifactEntry{}).
		Where("workspace_id = ? and name = ?", workspaceID, name).
		First(&entry)
	return entry.Artifact, notFoundOrError(
		tmp.Error, "artifact", fmt.Sprintf("%s/%s", workspaceID, name),
	)
}

/*
artifactIDQuery build the query selecting the IDs of the artifacts matching a filter:
`SELECT artifacts.id FROM artifacts WHERE ...`.

It is the core of the artifact listings. The filter's limit and offset pick one page of the
matching artifacts, oldest first. A caller uses it as a subquery, `id IN (?)`, and reads the
columns it needs, from `artifacts` alone or joined with other tables. `IN` does not keep the
subquery's order, so the caller orders its own result again.

Columns are named with their table, so the query stays valid if a filter joins another table.

	@param filters ArtifactQueryFilter - query filtering conditions
	@returns the ID query
*/
func (c *databaseImpl) artifactIDQuery(filters ArtifactQueryFilter) (*gorm.DB, error) {
	if err := c.validator.Struct(&filters); err != nil {
		return nil, goutils.NewValidationError("artifact query filter is not valid", err, true)
	}

	query := c.db.Model(&ArtifactEntry{}).Select("artifacts.id")

	if filters.WorkspaceID != nil {
		query = query.Where("artifacts.workspace_id = ?", *filters.WorkspaceID)
	}

	if len(filters.TargetIDs) > 0 {
		query = query.Where("artifacts.id in ?", filters.TargetIDs)
	}

	if len(filters.TargetNames) > 0 {
		query = query.Where("artifacts.name in ?", filters.TargetNames)
	}

	// Unset and `ANY` add no condition
	switch filters.HeadObjectState {
	case models.HeadObjectStateMissing:
		query = query.Where(
			"EXISTS (SELECT 1 FROM artifact_versions" +
				" WHERE artifact_versions.id = artifacts.current_version_id" +
				" AND artifact_versions.object_id IS NULL)",
		)
	case models.HeadObjectStatePresent:
		query = query.Where(
			"EXISTS (SELECT 1 FROM artifact_versions" +
				" WHERE artifact_versions.id = artifacts.current_version_id" +
				" AND artifact_versions.object_id IS NOT NULL)",
		)
	}

	if filters.Limit != nil {
		query = query.Limit(*filters.Limit)
	}
	if filters.Offset != nil {
		query = query.Offset(*filters.Offset)
	}

	// The order decides which artifacts fall inside the page set by limit and offset. The ID
	// is a ULID, so it is itself creation-ordered — a stable tie breaker for entries sharing a
	// `created_at` timestamp.
	query = query.Order("artifacts.created_at").Order("artifacts.id")

	return query, nil
}

/*
ListArtifacts list artifacts

	@param ctx context.Context - execution context
	@param filters ArtifactQueryFilter - query filtering conditions
	@returns list of artifacts
*/
func (c *databaseImpl) ListArtifacts(
	_ context.Context, filters ArtifactQueryFilter,
) ([]models.Artifact, error) {
	idQuery, err := c.artifactIDQuery(filters)
	if err != nil {
		return nil, err
	}

	var entries []ArtifactEntry
	tmp := c.db.
		Model(&ArtifactEntry{}).
		Where("id IN (?)", idQuery).
		Order("created_at").
		Order("id").
		Find(&entries)
	if tmp.Error != nil {
		return nil, goutils.NewSQLError("failed to list artifacts", tmp.Error, true)
	}

	result := []models.Artifact{}
	for _, entry := range entries {
		result = append(result, entry.Artifact)
	}

	return result, nil
}

/*
ListWorkspaceArtifacts list the artifacts belonging to a particular workspace

	@param ctx context.Context - execution context
	@param workspaceID string - ID of the parent workspace
	@param filters ArtifactQueryFilter - query filtering conditions
	@returns list of artifacts
*/
func (c *databaseImpl) ListWorkspaceArtifacts(
	ctx context.Context, workspaceID string, filters ArtifactQueryFilter,
) ([]models.Artifact, error) {
	filters.WorkspaceID = &workspaceID
	return c.ListArtifacts(ctx, filters)
}

/*
artifactWithHeadQuery helper function to start a read of artifacts joined with their HEAD
version and the HEAD's storage object, in one query.

Both joins are GORM association joins: "CurrentVersion" and "CurrentVersion.Object" name
fields of `ArtifactEntry`, not SQL. GORM builds each join's ON condition from the fields'
`foreignKey` tags, and names each joined table after its field: `CurrentVersion` and
`CurrentVersion__Object`. Each joined column is selected as `<table alias>__<column>`, which
is how GORM later scans it back into `entry.CurrentVersion` and `entry.CurrentVersion.Object`.

Both are LEFT JOINs. An artifact whose HEAD lost its bytes has a HEAD with a NULL object ID.
The object join finds no row for it, and the artifact is still returned, with NULL object
columns.

Callers add the WHERE and ORDER BY, and convert each entry with `artifactWithHeadFromEntry`.

	@returns the query to add conditions to
*/
func (c *databaseImpl) artifactWithHeadQuery() *gorm.DB {
	return c.db.
		Model(&ArtifactEntry{}).
		Joins("CurrentVersion").
		Joins("CurrentVersion.Object")
}

/*
artifactWithHeadFromEntry helper function to convert an artifact entry read by
`artifactWithHeadQuery` into the combined model.

GORM fills the joined fields differently, by field type:

  - `CurrentVersion` is a pointer. GORM creates it on the first non-NULL value of its
    columns, so it is nil only if the HEAD join found no row. A committed artifact always has
    a HEAD, so the nil check is only a guard.
  - `CurrentVersion.Object` is a value field, so it is never nil. When the object join finds
    no row, its fields keep their zero values.

So whether the HEAD has an object is read from the version's `ObjectID`, which is NULL
exactly when the object was deleted. `HeadObject` is then nil.

	@param entry ArtifactEntry - artifact entry read by `artifactWithHeadQuery`
	@returns the artifact with its HEAD
*/
func artifactWithHeadFromEntry(entry ArtifactEntry) models.ArtifactWithHead {
	result := models.ArtifactWithHead{Artifact: entry.Artifact}
	if entry.CurrentVersion != nil {
		result.Head = entry.CurrentVersion.ArtifactVersion
		// A HEAD version with no object lost its bytes, and has no storage object to report.
		if entry.CurrentVersion.ObjectID != nil {
			object := entry.CurrentVersion.Object.StorageObject
			result.HeadObject = &object
		}
	}
	return result
}

/*
GetArtifactWithHead fetch an artifact by ID, with its HEAD version and the storage object holding
the HEAD's bytes, in one query

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@returns the artifact with its HEAD
*/
func (c *databaseImpl) GetArtifactWithHead(
	_ context.Context, artifactID string,
) (models.ArtifactWithHead, error) {
	var entry ArtifactEntry
	tmp := c.artifactWithHeadQuery().Where("artifacts.id = ?", artifactID).First(&entry)
	if err := notFoundOrError(tmp.Error, "artifact", artifactID); err != nil {
		return models.ArtifactWithHead{}, err
	}
	return artifactWithHeadFromEntry(entry), nil
}

/*
GetArtifactByNameWithHead fetch an artifact by name within a workspace, with its HEAD version and
the storage object holding the HEAD's bytes, in one query

	@param ctx context.Context - execution context
	@param workspaceID string - ID of the parent workspace
	@param name string - artifact name
	@returns the artifact with its HEAD
*/
func (c *databaseImpl) GetArtifactByNameWithHead(
	_ context.Context, workspaceID string, name string,
) (models.ArtifactWithHead, error) {
	var entry ArtifactEntry
	tmp := c.artifactWithHeadQuery().
		Where("artifacts.workspace_id = ? AND artifacts.name = ?", workspaceID, name).
		First(&entry)
	if err := notFoundOrError(
		tmp.Error, "artifact", fmt.Sprintf("%s/%s", workspaceID, name),
	); err != nil {
		return models.ArtifactWithHead{}, err
	}
	return artifactWithHeadFromEntry(entry), nil
}

/*
ListArtifactsWithHead list artifacts, each with its HEAD version and the storage object holding
the HEAD's bytes, in one query. It takes the same filters as `ListArtifacts`.

	@param ctx context.Context - execution context
	@param filters ArtifactQueryFilter - query filtering conditions
	@returns list of artifacts with their HEADs
*/
func (c *databaseImpl) ListArtifactsWithHead(
	_ context.Context, filters ArtifactQueryFilter,
) ([]models.ArtifactWithHead, error) {
	idQuery, err := c.artifactIDQuery(filters)
	if err != nil {
		return nil, err
	}

	var entries []ArtifactEntry
	tmp := c.artifactWithHeadQuery().
		Where("artifacts.id IN (?)", idQuery).
		Order("artifacts.created_at").
		Order("artifacts.id").
		Find(&entries)
	if tmp.Error != nil {
		return nil, goutils.NewSQLError("failed to list artifacts with their HEADs", tmp.Error, true)
	}

	result := []models.ArtifactWithHead{}
	for _, entry := range entries {
		result = append(result, artifactWithHeadFromEntry(entry))
	}

	return result, nil
}

/*
UpdateArtifactName change an artifact's name.

A pure DB update: the backing object key carries a random suffix rather than the name, so a
rename never touches the object store (see DESIGN §2.2). Uniqueness within the parent
workspace is enforced by the DB constraint.

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@param newName string - the new artifact name
*/
func (c *databaseImpl) UpdateArtifactName(
	ctx context.Context, artifactID string, newName string,
) error {
	entry, err := c.getArtifactDBEntry(artifactID)
	if err != nil {
		return err
	}

	// Capture the outgoing name for the audit record before overwriting it
	oldName := entry.Name

	entry.Name = newName
	if err := c.validator.Struct(&entry); err != nil {
		return goutils.NewValidationError(
			fmt.Sprintf("artifact %s new name '%s' is not valid", artifactID, newName), err, true,
		)
	}

	tmp := c.db.Model(&ArtifactEntry{}).Where("id = ?", entry.ID).UpdateColumn("name", newName)
	if tmp.Error != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to update artifact %s name", artifactID), tmp.Error, true,
		)
	}

	// Record artifact rename event
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeRenameArtifact,
		&models.SystemEventRenameArtifact{
			WorkspaceID:     entry.WorkspaceID,
			ArtifactID:      entry.ID,
			OldArtifactName: oldName,
			NewArtifactName: newName,
		},
	); err != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to record artifact %s rename system event", artifactID), err, true,
		)
	}

	return nil
}

/*
UpdateArtifactDescription change an artifact's description

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@param newDescription *string - the new description, nil to clear it
*/
func (c *databaseImpl) UpdateArtifactDescription(
	_ context.Context, artifactID string, newDescription *string,
) error {
	entry, err := c.getArtifactDBEntry(artifactID)
	if err != nil {
		return err
	}

	tmp := c.db.
		Model(&ArtifactEntry{}).
		Where("id = ?", entry.ID).
		UpdateColumn("description", newDescription)
	if tmp.Error != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to update artifact %s description", artifactID), tmp.Error, true,
		)
	}

	return nil
}

// checkExpectedRevision helper function to reject an expected revision no artifact can be at
func checkExpectedRevision(artifactID string, expectedRevision *int64) error {
	if expectedRevision != nil && *expectedRevision < 1 {
		return goutils.NewValidationError(
			fmt.Sprintf(
				"artifact %s expected revision %d is not valid; revisions start at 1",
				artifactID, *expectedRevision,
			), nil, true,
		)
	}
	return nil
}

// newArtifactRevisionConflictError helper function to build the error for an artifact which
// is no longer at the revision the caller expected
func newArtifactRevisionConflictError(
	artifactID string, currentRevision int64, expectedRevision int64,
) error {
	return models.NewArtifactRevisionConflictError(
		fmt.Sprintf(
			"artifact %s is at revision %d, not the expected revision %d",
			artifactID, currentRevision, expectedRevision,
		),
		goutils.NewConsistencyError(
			fmt.Sprintf("artifact %s content changed after revision %d", artifactID, expectedRevision),
			nil,
			false,
		),
		true,
	)
}

/*
setArtifactHead helper function to point an artifact's HEAD at a version and raise its revision
by one, in one update.

The increment is computed in SQL rather than from an entry read beforehand (see DESIGN §7.5.2).
With an expected revision, the revision check is part of the update's own WHERE clause, so the
update is a compare-and-swap.

	@param artifactID string - artifact ID
	@param versionID string - ID of the version to make HEAD
	@param expectedRevision *int64 - if set, only update the entry while it is still at this
	    revision
	@returns whether the update matched the entry
*/
func (c *databaseImpl) setArtifactHead(
	artifactID string, versionID string, expectedRevision *int64,
) (bool, error) {
	query := c.db.Model(&ArtifactEntry{}).Where("id = ?", artifactID)
	if expectedRevision != nil {
		query = query.Where("revision = ?", *expectedRevision)
	}
	tmp := query.Updates(map[string]any{
		"current_version_id": versionID,
		"revision":           gorm.Expr("revision + 1"),
	})
	if tmp.Error != nil {
		return false, goutils.NewSQLError(
			fmt.Sprintf("failed to move artifact %s HEAD to version %s", artifactID, versionID),
			tmp.Error,
			true,
		)
	}
	return tmp.RowsAffected > 0, nil
}

// artifactHeadNotMovedError helper function to explain why a HEAD move matched no entry: the
// entry was deleted, or, for a guarded move, it has moved past the expected revision
func (c *databaseImpl) artifactHeadNotMovedError(
	artifactID string, expectedRevision *int64,
) error {
	current, err := c.getArtifactDBEntry(artifactID)
	if err != nil {
		return err
	}
	if expectedRevision == nil {
		return goutils.NewConsistencyError(
			fmt.Sprintf("artifact %s HEAD move matched no entry", artifactID), nil, true,
		)
	}
	return newArtifactRevisionConflictError(artifactID, current.Revision, *expectedRevision)
}

// recordMoveArtifactHeadEvent helper function to record an artifact's HEAD moving from the
// version in the entry read before the move, to a new version
func (c *databaseImpl) recordMoveArtifactHeadEvent(
	ctx context.Context, before ArtifactEntry, newVersionID string,
) error {
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeMoveArtifactHead,
		&models.SystemEventMoveArtifactHead{
			WorkspaceID:  before.WorkspaceID,
			ArtifactID:   before.ID,
			ArtifactName: before.Name,
			OldVersionID: before.CurrentVersionID,
			NewVersionID: newVersionID,
			OldRevision:  before.Revision,
			NewRevision:  before.Revision + 1,
		},
	); err != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to record artifact %s HEAD move system event", before.ID),
			err,
			true,
		)
	}
	return nil
}

/*
UpdateArtifactObject add a new version of an artifact, on an existing storage object, and move
HEAD to it.

The previous versions are kept, up to the artifact's version limit. Every call adds a version,
even when the object is the one HEAD already points at.

HEAD moves and the revision goes up by one in a single update. The increment is computed in SQL
rather than from the entry read beforehand: two unguarded writers that both read revision N
would otherwise both write N+1, and one revision would name two different versions (see DESIGN
§7.5.2).

With an expected revision, the update is a compare-and-swap. The revision check is part of the
update's own WHERE clause rather than a separate read before it, so there is no window between
the compare and the write. An entry that has moved past the expected revision is left
untouched, and an `ArtifactRevisionConflictError` is returned. Like any error from this package,
it means the transaction must roll back, which also removes the new version. Without an
expected revision, the update is last-writer-wins.

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@param objectID string - ID of the storage object holding the new version's bytes
	@param expectedRevision *int64 - if set, only update the entry while it is still at this
	    revision
*/
func (c *databaseImpl) UpdateArtifactObject(
	ctx context.Context, artifactID string, objectID string, expectedRevision *int64,
) error {
	if err := checkExpectedRevision(artifactID, expectedRevision); err != nil {
		return err
	}
	if objectID == "" {
		return goutils.NewValidationError(
			fmt.Sprintf("new version of artifact %s has no storage object", artifactID), nil, true,
		)
	}

	// The lock keeps HEAD and the revision as read here until this transaction ends, so the
	// audit event names the HEAD this update replaces.
	entry, err := c.lockArtifactDBEntry(artifactID)
	if err != nil {
		return err
	}

	// A guarded update that is already behind fails before it writes anything
	if expectedRevision != nil && entry.Revision != *expectedRevision {
		return newArtifactRevisionConflictError(artifactID, entry.Revision, *expectedRevision)
	}

	object, err := c.getStorageObjectDBEntry(objectID)
	if err != nil {
		return err
	}

	version, err := c.insertArtifactVersionDBEntry(ulid.Make().String(), entry.ID, object.ID)
	if err != nil {
		return err
	}

	matched, err := c.setArtifactHead(entry.ID, version.ID, expectedRevision)
	if err != nil {
		return err
	}
	if !matched {
		// The transaction rolls back on this error, which removes the new version
		return c.artifactHeadNotMovedError(artifactID, expectedRevision)
	}

	if err := c.recordNewArtifactVersionEvent(ctx, entry.Artifact, version); err != nil {
		return err
	}
	if err := c.recordMoveArtifactHeadEvent(ctx, entry, version.ID); err != nil {
		return err
	}

	if _, err := c.enforceArtifactVersionLimit(ctx, entry.ID); err != nil {
		return err
	}

	return nil
}

/*
MoveArtifactHead move an artifact's HEAD to one of its existing versions.

The version must belong to the artifact; another artifact's version is a `NotFoundError`. A
version whose bytes were lost is refused with a `ConsistencyError`. Every move, including one to
the version already at HEAD, raises the revision by one, with the same compare-and-swap as
`UpdateArtifactObject`.

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@param versionID string - ID of the version to make HEAD
	@param expectedRevision *int64 - if set, only move HEAD while the entry is still at this
	    revision
*/
func (c *databaseImpl) MoveArtifactHead(
	ctx context.Context, artifactID string, versionID string, expectedRevision *int64,
) error {
	if err := checkExpectedRevision(artifactID, expectedRevision); err != nil {
		return err
	}

	// The lock keeps HEAD and the revision as read here until this transaction ends, and stops
	// a prune from removing the target version first: pruning takes the same lock.
	entry, err := c.lockArtifactDBEntry(artifactID)
	if err != nil {
		return err
	}

	version, err := c.getArtifactVersionDBEntry(versionID)
	if err == nil && version.ArtifactID != entry.ID {
		// Another artifact's version is, for this artifact, a version that does not exist
		err = goutils.NewNotFoundError(
			fmt.Sprintf("artifact %s has no version '%s'", artifactID, versionID), nil, true,
		)
	}
	if err != nil {
		return err
	}

	if version.ObjectID == nil {
		return goutils.NewConsistencyError(
			fmt.Sprintf(
				"version %s of artifact %s lost its bytes; HEAD can't move to it",
				versionID, artifactID,
			),
			nil,
			true,
		)
	}

	if expectedRevision != nil && entry.Revision != *expectedRevision {
		return newArtifactRevisionConflictError(artifactID, entry.Revision, *expectedRevision)
	}

	matched, err := c.setArtifactHead(entry.ID, version.ID, expectedRevision)
	if err != nil {
		return err
	}
	if !matched {
		return c.artifactHeadNotMovedError(artifactID, expectedRevision)
	}

	return c.recordMoveArtifactHeadEvent(ctx, entry, version.ID)
}

/*
UpdateArtifactVersionLimit change the most versions an artifact keeps.

The limit is enforced at once: if the artifact holds more versions than it allows, the oldest
are pruned in the same transaction. The HEAD version is never pruned. Setting the limit the
artifact already has changes nothing and records no limit event.

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@param maxVersions *int - the most versions the artifact keeps; nil keeps every version.
	    When set, it must be at least 1.
*/
func (c *databaseImpl) UpdateArtifactVersionLimit(
	ctx context.Context, artifactID string, maxVersions *int,
) error {
	// The lock keeps the limit as read here until this transaction ends, so the audit event
	// names the limit this update replaces.
	entry, err := c.lockArtifactDBEntry(artifactID)
	if err != nil {
		return err
	}

	oldMaxVersions := entry.MaxVersions
	limitChanged := !entry.SameVersionLimit(maxVersions)
	entry.MaxVersions = maxVersions

	if err := c.validator.Struct(&entry); err != nil {
		return goutils.NewValidationError(
			fmt.Sprintf("new version limit for artifact %s is not valid", artifactID), err, true,
		)
	}

	if limitChanged {
		tmp := c.db.
			Model(&ArtifactEntry{}).
			Where("id = ?", entry.ID).
			Updates(map[string]any{"max_versions": maxVersions})
		if tmp.Error != nil {
			return goutils.NewSQLError(
				fmt.Sprintf("failed to update artifact %s version limit", artifactID),
				tmp.Error,
				true,
			)
		}

		// Record artifact version limit change event
		if _, err := c.defineNewSystemEvent(
			ctx,
			models.SystemEventTypeUpdateArtifactVersionLimit,
			&models.SystemEventUpdateArtifactVersionLimit{
				WorkspaceID:    entry.WorkspaceID,
				ArtifactID:     entry.ID,
				ArtifactName:   entry.Name,
				OldMaxVersions: oldMaxVersions,
				NewMaxVersions: maxVersions,
			},
		); err != nil {
			return goutils.NewSQLError(
				fmt.Sprintf(
					"failed to record artifact %s version limit change system event", artifactID,
				),
				err,
				true,
			)
		}
	}

	if _, err := c.enforceArtifactVersionLimit(ctx, entry.ID); err != nil {
		return err
	}

	return nil
}

/*
DeleteArtifact delete an artifact entry, and with it all its versions.

Idempotent — deleting an absent entry is a no-op. No object-store interaction: the storage
objects the versions pointed at stay, for the object reaper (see DESIGN §4.1, §8.2.1).

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
*/
func (c *databaseImpl) DeleteArtifact(ctx context.Context, artifactID string) error {
	// Read the entry before removing it, both to keep the delete a no-op when it is already
	// gone and to capture its details while they still exist.
	entry, err := c.getArtifactDBEntry(artifactID)
	if err != nil {
		var notFound goutils.NotFoundError
		if errors.As(err, &notFound) {
			// Nothing was deleted, so there is nothing to record.
			return nil
		}
		return err
	}

	// The versions go with the artifact by cascade, so list them for the audit record first
	versionIDs, err := c.listArtifactVersionIDs(entry.ID)
	if err != nil {
		return err
	}

	tmp := c.db.Where("id = ?", entry.ID).Delete(&ArtifactEntry{})
	if tmp.Error != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to delete artifact %s", artifactID), tmp.Error, true,
		)
	}

	// Record delete artifact event. The audit entry is independent of the artifact it
	// describes, so it outlives the deleted row.
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeDeleteArtifact,
		&models.SystemEventDeleteArtifact{
			WorkspaceID:  entry.WorkspaceID,
			ArtifactID:   entry.ID,
			ArtifactName: entry.Name,
			VersionIDs:   versionIDs,
		},
	); err != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to record delete artifact %s system event", artifactID), err, true,
		)
	}

	return nil
}

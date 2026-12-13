// Package db - database controllers for system persistence
package db

import (
	"context"
	"fmt"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/oklog/ulid/v2"
	"gorm.io/gorm"
)

// ======================================================================================
// Artifact Version

/*
insertArtifactVersionDBEntry helper function to insert one artifact version row, on an existing
storage object. It records no audit event and does not touch the artifact's HEAD: each caller
does what its own operation needs.

	@param versionID string - ID of the new version
	@param artifactID string - ID of the parent artifact
	@param objectID string - ID of the storage object holding the version's bytes
	@returns the new artifact version entry
*/
func (c *databaseImpl) insertArtifactVersionDBEntry(
	versionID string, artifactID string, objectID string,
) (models.ArtifactVersion, error) {
	newEntry := ArtifactVersionEntry{
		ArtifactVersion: models.ArtifactVersion{
			ID:         versionID,
			ArtifactID: artifactID,
			ObjectID:   &objectID,
		},
	}

	if err := c.validator.Struct(&newEntry); err != nil {
		return models.ArtifactVersion{}, goutils.NewValidationError(
			fmt.Sprintf("new version of artifact %s entry is not valid", artifactID), err, true,
		)
	}

	if tmp := c.db.Create(&newEntry); tmp.Error != nil {
		return models.ArtifactVersion{}, goutils.NewSQLError(
			fmt.Sprintf("new version of artifact %s insert failed", artifactID), tmp.Error, true,
		)
	}

	return newEntry.ArtifactVersion, nil
}

// recordNewArtifactVersionEvent helper function to record a new artifact version
func (c *databaseImpl) recordNewArtifactVersionEvent(
	ctx context.Context, artifact models.Artifact, version models.ArtifactVersion,
) error {
	objectID := ""
	if version.ObjectID != nil {
		objectID = *version.ObjectID
	}
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeNewArtifactVersion,
		&models.SystemEventNewArtifactVersion{
			WorkspaceID:  artifact.WorkspaceID,
			ArtifactID:   artifact.ID,
			ArtifactName: artifact.Name,
			VersionID:    version.ID,
			ObjectID:     objectID,
		},
	); err != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to record new version of artifact %s system event", artifact.ID),
			err,
			true,
		)
	}
	return nil
}

/*
DefineNewArtifactVersion record a new version of an artifact, on an existing storage object.

Both the artifact and the storage object must exist; a missing one is a `NotFoundError`.
Defining a version does not make it the artifact's HEAD. If the artifact has a version limit,
its oldest versions past the limit are pruned in the same transaction; the HEAD version is never
pruned.

	@param ctx context.Context - execution context
	@param params NewArtifactVersionParameter - new artifact version parameters
	@returns the new artifact version entry
*/
func (c *databaseImpl) DefineNewArtifactVersion(
	ctx context.Context, params NewArtifactVersionParameter,
) (models.ArtifactVersion, error) {
	// The model allows no object, for a version whose bytes were lost. A new version always
	// starts with one.
	if params.ObjectID == "" {
		return models.ArtifactVersion{}, goutils.NewValidationError(
			fmt.Sprintf("new version of artifact %s has no storage object", params.ArtifactID),
			nil,
			true,
		)
	}

	// Read both parents first. A missing one is then a `NotFoundError`, not a foreign key
	// failure, which on Postgres would also abort the transaction. The artifact read also
	// gives the details the audit event needs.
	artifact, err := c.getArtifactDBEntry(params.ArtifactID)
	if err != nil {
		return models.ArtifactVersion{}, err
	}
	if _, err := c.getStorageObjectDBEntry(params.ObjectID); err != nil {
		return models.ArtifactVersion{}, err
	}

	version, err := c.insertArtifactVersionDBEntry(
		ulid.Make().String(), params.ArtifactID, params.ObjectID,
	)
	if err != nil {
		return models.ArtifactVersion{}, err
	}

	if err := c.recordNewArtifactVersionEvent(ctx, artifact.Artifact, version); err != nil {
		return models.ArtifactVersion{}, err
	}

	if _, err := c.enforceArtifactVersionLimit(ctx, artifact.ID); err != nil {
		return models.ArtifactVersion{}, err
	}

	return version, nil
}

// getArtifactVersionDBEntry helper function to fetch one artifact version
func (c *databaseImpl) getArtifactVersionDBEntry(
	versionID string,
) (models.ArtifactVersion, error) {
	var entry ArtifactVersionEntry
	tmp := c.db.Model(&ArtifactVersionEntry{}).Where("id = ?", versionID).First(&entry)
	return entry.ArtifactVersion, notFoundOrError(tmp.Error, "artifact version", versionID)
}

/*
GetArtifactVersion fetch an artifact version by ID

	@param ctx context.Context - execution context
	@param versionID string - artifact version ID
	@returns the artifact version entry
*/
func (c *databaseImpl) GetArtifactVersion(
	_ context.Context, versionID string,
) (models.ArtifactVersion, error) {
	return c.getArtifactVersionDBEntry(versionID)
}

/*
artifactVersionWithObjectQuery helper function to start a read of artifact versions joined with
the storage object holding their bytes, in one query.

The join is a GORM association join: "Object" names a field of `ArtifactVersionEntry`, not SQL.
GORM builds the ON condition from the field's `foreignKey` tag, names the joined table `Object`,
and selects each joined column as `Object__<column>`, which is how it scans the columns back
into `entry.Object`.

It is a LEFT JOIN. A version whose bytes were lost has a NULL object ID. The join finds no row
for it, and the version is still returned, with NULL object columns.

Callers add the WHERE and ORDER BY, naming each column with its table, and convert each entry
with `artifactVersionWithObjectFromEntry`.

	@returns the query to add conditions to
*/
func (c *databaseImpl) artifactVersionWithObjectQuery() *gorm.DB {
	return c.db.Model(&ArtifactVersionEntry{}).Joins("Object")
}

/*
artifactVersionWithObjectFromEntry helper function to convert an artifact version entry read by
`artifactVersionWithObjectQuery` into the combined model.

`Object` is a value field, so GORM never leaves it nil. When the join finds no row, its fields
keep their zero values. So whether the version has an object is read from its `ObjectID`, which
is NULL exactly when the object was deleted. `Object` is then nil.

	@param entry ArtifactVersionEntry - artifact version entry read by
	    `artifactVersionWithObjectQuery`
	@returns the artifact version with its storage object
*/
func artifactVersionWithObjectFromEntry(
	entry ArtifactVersionEntry,
) models.ArtifactVersionWithObject {
	result := models.ArtifactVersionWithObject{ArtifactVersion: entry.ArtifactVersion}
	// A version with no object lost its bytes, and has no storage object to report.
	if entry.ObjectID != nil {
		object := entry.Object.StorageObject
		result.Object = &object
	}
	return result
}

/*
GetArtifactVersionWithObject fetch an artifact version by ID, with the storage object holding its
bytes, in one query

	@param ctx context.Context - execution context
	@param versionID string - artifact version ID
	@returns the artifact version with its storage object
*/
func (c *databaseImpl) GetArtifactVersionWithObject(
	_ context.Context, versionID string,
) (models.ArtifactVersionWithObject, error) {
	var entry ArtifactVersionEntry
	tmp := c.artifactVersionWithObjectQuery().
		Where("artifact_versions.id = ?", versionID).
		First(&entry)
	if err := notFoundOrError(tmp.Error, "artifact version", versionID); err != nil {
		return models.ArtifactVersionWithObject{}, err
	}
	return artifactVersionWithObjectFromEntry(entry), nil
}

/*
artifactVersionIDQuery build the query selecting the IDs of the artifact versions matching a
filter: `SELECT artifact_versions.id FROM artifact_versions WHERE ...`.

It is the core of the artifact version listings. The filter's limit and offset pick one page of
the matching versions, oldest first. A caller uses it as a subquery, `id IN (?)`, and reads the
columns it needs, from `artifact_versions` alone or joined with other tables. `IN` does not keep
the subquery's order, so the caller orders its own result again.

Columns are named with their table, so the query stays valid if a filter joins another table.

	@param filters ArtifactVersionQueryFilter - query filtering conditions
	@returns the ID query
*/
func (c *databaseImpl) artifactVersionIDQuery(
	filters ArtifactVersionQueryFilter,
) (*gorm.DB, error) {
	if err := c.validator.Struct(&filters); err != nil {
		return nil, goutils.NewValidationError(
			"artifact version query filter is not valid", err, true,
		)
	}

	query := c.db.Model(&ArtifactVersionEntry{}).Select("artifact_versions.id")

	if filters.ArtifactID != nil {
		query = query.Where("artifact_versions.artifact_id = ?", *filters.ArtifactID)
	}

	if len(filters.TargetIDs) > 0 {
		query = query.Where("artifact_versions.id in ?", filters.TargetIDs)
	}

	if len(filters.ObjectIDs) > 0 {
		query = query.Where("artifact_versions.object_id in ?", filters.ObjectIDs)
	}

	// A subquery rather than a join, so the query still selects from `artifact_versions` alone.
	// A version with no object has a NULL object ID, which `IN` never matches.
	if len(filters.Checksums) > 0 {
		query = query.Where(
			"artifact_versions.object_id IN (?)",
			c.db.
				Model(&StorageObjectEntry{}).
				Select("storage_objects.id").
				Where("storage_objects.checksum IN ?", filters.Checksums),
		)
	}

	// Unset and `ANY` add no condition
	switch filters.ObjectState {
	case models.HeadObjectStateMissing:
		query = query.Where("artifact_versions.object_id IS NULL")
	case models.HeadObjectStatePresent:
		query = query.Where("artifact_versions.object_id IS NOT NULL")
	}

	if filters.Limit != nil {
		query = query.Limit(*filters.Limit)
	}
	if filters.Offset != nil {
		query = query.Offset(*filters.Offset)
	}

	// The order decides which versions fall inside the page set by limit and offset. The ID is
	// a ULID, so it is itself creation-ordered - a stable tie breaker for entries sharing a
	// `created_at` timestamp.
	query = query.Order("artifact_versions.created_at").Order("artifact_versions.id")

	return query, nil
}

/*
ListArtifactVersions list artifact versions, oldest first

	@param ctx context.Context - execution context
	@param filters ArtifactVersionQueryFilter - query filtering conditions
	@returns list of artifact versions
*/
func (c *databaseImpl) ListArtifactVersions(
	_ context.Context, filters ArtifactVersionQueryFilter,
) ([]models.ArtifactVersion, error) {
	idQuery, err := c.artifactVersionIDQuery(filters)
	if err != nil {
		return nil, err
	}

	var entries []ArtifactVersionEntry
	tmp := c.db.
		Model(&ArtifactVersionEntry{}).
		Where("id IN (?)", idQuery).
		Order("created_at").
		Order("id").
		Find(&entries)
	if tmp.Error != nil {
		return nil, goutils.NewSQLError("failed to list artifact versions", tmp.Error, true)
	}

	result := []models.ArtifactVersion{}
	for _, entry := range entries {
		result = append(result, entry.ArtifactVersion)
	}

	return result, nil
}

/*
ListArtifactVersionsWithObject list artifact versions, oldest first, each with the storage object
holding its bytes, in one query. It takes the same filters as `ListArtifactVersions`.

	@param ctx context.Context - execution context
	@param filters ArtifactVersionQueryFilter - query filtering conditions
	@returns list of artifact versions with their storage objects
*/
func (c *databaseImpl) ListArtifactVersionsWithObject(
	_ context.Context, filters ArtifactVersionQueryFilter,
) ([]models.ArtifactVersionWithObject, error) {
	idQuery, err := c.artifactVersionIDQuery(filters)
	if err != nil {
		return nil, err
	}

	var entries []ArtifactVersionEntry
	tmp := c.artifactVersionWithObjectQuery().
		Where("artifact_versions.id IN (?)", idQuery).
		Order("artifact_versions.created_at").
		Order("artifact_versions.id").
		Find(&entries)
	if tmp.Error != nil {
		return nil, goutils.NewSQLError(
			"failed to list artifact versions with their storage objects", tmp.Error, true,
		)
	}

	result := []models.ArtifactVersionWithObject{}
	for _, entry := range entries {
		result = append(result, artifactVersionWithObjectFromEntry(entry))
	}

	return result, nil
}

/*
ListVersionsOfArtifact list the versions of one artifact, oldest first

	@param ctx context.Context - execution context
	@param artifactID string - ID of the parent artifact
	@param filters ArtifactVersionQueryFilter - query filtering conditions
	@returns list of artifact versions
*/
func (c *databaseImpl) ListVersionsOfArtifact(
	ctx context.Context, artifactID string, filters ArtifactVersionQueryFilter,
) ([]models.ArtifactVersion, error) {
	filters.ArtifactID = &artifactID
	return c.ListArtifactVersions(ctx, filters)
}

// listArtifactVersionIDs helper function to list the IDs of an artifact's versions, oldest
// first
func (c *databaseImpl) listArtifactVersionIDs(artifactID string) ([]string, error) {
	idQuery, err := c.artifactVersionIDQuery(ArtifactVersionQueryFilter{ArtifactID: &artifactID})
	if err != nil {
		return nil, err
	}

	versionIDs := []string{}
	if tmp := idQuery.Pluck("artifact_versions.id", &versionIDs); tmp.Error != nil {
		return nil, goutils.NewSQLError(
			fmt.Sprintf("failed to list versions of artifact %s", artifactID), tmp.Error, true,
		)
	}

	return versionIDs, nil
}

// pruneVersionBatchSize the most artifact versions one prune statement deletes.
//
// An artifact that gains a limit after a long unbounded history can have far more versions to
// prune than a single statement can bind as parameters.
const pruneVersionBatchSize = 500

/*
enforceArtifactVersionLimit prune the oldest versions of an artifact past its version limit.

The limit and HEAD are read from the stored artifact, locked until the transaction ends, so
neither can change during the prune. HEAD counts toward the limit but is never pruned, even
when it is the oldest version. Versions are aged out oldest first. The storage objects of the
pruned versions are not touched; they stay for the object reaper.

Every prune records one audit event listing each version it removed.

	@param ctx context.Context - execution context
	@param artifactID string - artifact ID
	@returns the IDs of the pruned versions, oldest first
*/
func (c *databaseImpl) enforceArtifactVersionLimit(
	ctx context.Context, artifactID string,
) ([]string, error) {
	entry, err := c.lockArtifactDBEntry(artifactID)
	if err != nil {
		return nil, err
	}

	if entry.MaxVersions == nil {
		return nil, nil
	}
	maxVersions := *entry.MaxVersions

	versionIDs, err := c.listArtifactVersionIDs(entry.ID)
	if err != nil {
		return nil, err
	}

	if len(versionIDs) <= maxVersions {
		return nil, nil
	}

	candidates := make([]string, 0, len(versionIDs))
	for _, versionID := range versionIDs {
		if versionID != entry.CurrentVersionID {
			candidates = append(candidates, versionID)
		}
	}
	// The limit is at least 1 and HEAD is always one of the versions, so there are always
	// enough candidates.
	pruned := candidates[:len(versionIDs)-maxVersions]

	for start := 0; start < len(pruned); start += pruneVersionBatchSize {
		batch := pruned[start:min(start+pruneVersionBatchSize, len(pruned))]
		tmp := c.db.
			Where("artifact_id = ? AND id IN ?", entry.ID, batch).
			Delete(&ArtifactVersionEntry{})
		if tmp.Error != nil {
			return nil, goutils.NewSQLError(
				fmt.Sprintf("failed to prune versions of artifact %s", artifactID), tmp.Error, true,
			)
		}
	}

	// Record prune artifact versions event
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypePruneArtifactVersions,
		&models.SystemEventPruneArtifactVersions{
			WorkspaceID:  entry.WorkspaceID,
			ArtifactID:   entry.ID,
			ArtifactName: entry.Name,
			VersionIDs:   pruned,
		},
	); err != nil {
		return nil, goutils.NewSQLError(
			fmt.Sprintf("failed to record artifact %s version prune system event", artifactID),
			err,
			true,
		)
	}

	return pruned, nil
}

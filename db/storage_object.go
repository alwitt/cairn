// Package db - database controllers for system persistence
package db

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/oklog/ulid/v2"
	"gorm.io/gorm/clause"
)

// ======================================================================================
// Storage Object

/*
DefineNewStorageObject record an object already copied to its final key.

Called only after the copy, so the entry never points at an object that is not there yet (see
DESIGN §2.3, §6.1).

The checksum is the de-dup key. If an entry with the same checksum already exists, no entry is
added and a `StorageObjectExistsError` is returned. The refused insert leaves the transaction
usable, so the caller can call `GetStorageObjectByChecksum` in the same transaction and use the
existing entry instead.

	@param ctx context.Context - execution context
	@param params NewStorageObjectParameter - new storage object parameters
	@returns the new storage object entry
*/
func (c *databaseImpl) DefineNewStorageObject(
	ctx context.Context, params NewStorageObjectParameter,
) (models.StorageObject, error) {
	newEntry := StorageObjectEntry{
		StorageObject: models.StorageObject{
			ID:        ulid.Make().String(),
			ObjectKey: params.ObjectKey,
			Size:      params.Size,
			MIMEType:  params.MIMEType,
			Checksum:  params.Checksum,
		},
	}

	if err := c.validator.Struct(&newEntry); err != nil {
		return models.StorageObject{}, goutils.NewValidationError(
			fmt.Sprintf("new storage object '%s' entry is not valid", params.ObjectKey), err, true,
		)
	}

	// A plain insert that broke the unique checksum would fail the statement, and on Postgres a
	// failed statement aborts the whole transaction. `ON CONFLICT DO NOTHING` skips the insert
	// instead, which keeps the transaction usable for the caller's lookup of the existing entry.
	// Only a checksum clash is skipped; a clash on any other unique column still fails.
	tmp := c.db.
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "checksum"}}, DoNothing: true}).
		Create(&newEntry)
	if tmp.Error != nil {
		return models.StorageObject{}, goutils.NewSQLError(
			fmt.Sprintf("new storage object '%s' insert failed", params.ObjectKey), tmp.Error, true,
		)
	}
	if tmp.RowsAffected == 0 {
		return models.StorageObject{}, models.NewStorageObjectExistsError(
			fmt.Sprintf(
				"a storage object with checksum '%s' already exists; '%s' was not recorded",
				params.Checksum, params.ObjectKey,
			),
			goutils.NewConsistencyError(
				fmt.Sprintf("storage object checksum '%s' is not unique", params.Checksum),
				nil,
				false,
			),
			true,
		)
	}

	// Record new storage object event
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeNewStorageObject,
		&models.SystemEventNewStorageObject{
			ObjectID:  newEntry.ID,
			ObjectKey: newEntry.ObjectKey,
			Checksum:  newEntry.Checksum,
			MIMEType:  newEntry.MIMEType,
			Size:      newEntry.Size,
		},
	); err != nil {
		return models.StorageObject{}, goutils.NewSQLError(
			fmt.Sprintf(
				"failed to record new storage object '%s' system event", params.ObjectKey,
			), err, true,
		)
	}

	return newEntry.StorageObject, nil
}

// getStorageObjectDBEntry helper function to fetch one storage object
func (c *databaseImpl) getStorageObjectDBEntry(objectID string) (StorageObjectEntry, error) {
	var entry StorageObjectEntry
	tmp := c.db.Model(&StorageObjectEntry{}).Where("id = ?", objectID).First(&entry)
	return entry, notFoundOrError(tmp.Error, "storage object", objectID)
}

/*
lockStorageObjectDBEntry helper function to fetch one storage object, and lock its row until the
transaction ends.

The deletes use it before they look for the artifact versions pointing at the object. On
Postgres, a version insert holds a lock on the object row (for its foreign key check) until it
commits. This read waits for that insert to finish, and a later statement in this transaction
then sees the new version. A version insert that starts after this read waits for this
transaction instead. So no version can start using the object between the check and the delete.

SQLite has no row locks; the GORM driver drops the clause. It runs one writer at a time, so
there is no gap to close.
*/
func (c *databaseImpl) lockStorageObjectDBEntry(objectID string) (StorageObjectEntry, error) {
	var entry StorageObjectEntry
	tmp := c.db.
		Model(&StorageObjectEntry{}).
		Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where("id = ?", objectID).
		First(&entry)
	return entry, notFoundOrError(tmp.Error, "storage object", objectID)
}

// deleteStorageObjectDBEntry helper function to delete one storage object row. The foreign key
// sets the object of any artifact version pointing at it to NULL.
func (c *databaseImpl) deleteStorageObjectDBEntry(objectID string) error {
	tmp := c.db.Where("id = ?", objectID).Delete(&StorageObjectEntry{})
	if tmp.Error != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to delete storage object %s", objectID), tmp.Error, true,
		)
	}
	return nil
}

/*
GetStorageObject fetch a storage object by ID

	@param ctx context.Context - execution context
	@param objectID string - storage object ID
	@returns the storage object entry
*/
func (c *databaseImpl) GetStorageObject(
	_ context.Context, objectID string,
) (models.StorageObject, error) {
	entry, err := c.getStorageObjectDBEntry(objectID)
	return entry.StorageObject, err
}

/*
GetStorageObjectByChecksum fetch a storage object by the checksum of its bytes.

Checksums are unique, so this finds at most one entry. A `NotFoundError` means cairn does not
hold this content yet.

	@param ctx context.Context - execution context
	@param checksum string - SHA-256 of the object's bytes, base64 encoded
	@returns the storage object entry
*/
func (c *databaseImpl) GetStorageObjectByChecksum(
	_ context.Context, checksum string,
) (models.StorageObject, error) {
	var entry StorageObjectEntry
	tmp := c.db.Model(&StorageObjectEntry{}).Where("checksum = ?", checksum).First(&entry)
	return entry.StorageObject, notFoundOrError(
		tmp.Error, "storage object", fmt.Sprintf("checksum:%s", checksum),
	)
}

/*
ListStorageObjects list storage objects

	@param ctx context.Context - execution context
	@param filters StorageObjectQueryFilter - query filtering conditions
	@returns list of storage objects
*/
func (c *databaseImpl) ListStorageObjects(
	_ context.Context, filters StorageObjectQueryFilter,
) ([]models.StorageObject, error) {
	if err := c.validator.Struct(&filters); err != nil {
		return nil, goutils.NewValidationError(
			"storage object query filter is not valid", err, true,
		)
	}

	query := c.db.Model(&StorageObjectEntry{})

	if len(filters.TargetIDs) > 0 {
		query = query.Where("id in ?", filters.TargetIDs)
	}

	if len(filters.Checksums) > 0 {
		query = query.Where("checksum in ?", filters.Checksums)
	}

	if len(filters.ObjectKeys) > 0 {
		query = query.Where("object_key in ?", filters.ObjectKeys)
	}

	if filters.ObjectKeyPrefix != nil {
		// A plain string compare, not LIKE. A configured prefix may hold `_` or `%`, which LIKE
		// reads as wildcards, and SQLite's LIKE ignores case while Postgres's does not. `substr`
		// counts characters on both, so the length is the prefix's character count, not its
		// byte count.
		prefix := *filters.ObjectKeyPrefix
		query = query.Where("substr(object_key, 1, ?) = ?", utf8.RuneCountInString(prefix), prefix)
	}

	if filters.UnusedOnly {
		query = query.Where(
			"NOT EXISTS (SELECT 1 FROM artifact_versions" +
				" WHERE artifact_versions.object_id = storage_objects.id)",
		)
	}

	if filters.Limit != nil {
		query = query.Limit(*filters.Limit)
	}
	if filters.Offset != nil {
		query = query.Offset(*filters.Offset)
	}

	// The ID is a ULID, so it is itself creation-ordered - a stable tie breaker for entries
	// sharing a `created_at` timestamp.
	query = query.Order("created_at").Order("id")

	var entries []StorageObjectEntry
	if tmp := query.Find(&entries); tmp.Error != nil {
		return nil, goutils.NewSQLError("failed to list storage objects", tmp.Error, true)
	}

	result := []models.StorageObject{}
	for _, entry := range entries {
		result = append(result, entry.StorageObject)
	}

	return result, nil
}

/*
DeleteStorageObject delete a storage object entry no artifact version uses.

The routine delete the object reaper uses. Refused with a `StorageObjectInUseError` while an
artifact version points at the object: deleting the entry would set the version's object to
NULL, which is only right when the bytes are gone (use `DeleteMissingStorageObject` for that).

Idempotent: deleting an absent entry does nothing. Only the entry is deleted; the object store
is not touched.

	@param ctx context.Context - execution context
	@param objectID string - storage object ID
*/
func (c *databaseImpl) DeleteStorageObject(ctx context.Context, objectID string) error {
	// Read and lock the entry before removing it: to keep the delete a no-op when it is
	// already gone, to capture its details for the audit record, and to make the check below
	// see every version that uses it.
	entry, err := c.lockStorageObjectDBEntry(objectID)
	if err != nil {
		var notFound goutils.NotFoundError
		if errors.As(err, &notFound) {
			// Nothing was deleted, so there is nothing to record.
			return nil
		}
		return err
	}

	var versionCount int64
	tmp := c.db.Model(&ArtifactVersionEntry{}).Where("object_id = ?", entry.ID).Count(&versionCount)
	if tmp.Error != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to count the artifact versions using storage object %s", objectID),
			tmp.Error,
			true,
		)
	}
	if versionCount > 0 {
		return models.NewStorageObjectInUseError(
			fmt.Sprintf(
				"storage object %s is used by %d artifact version(s); it was not deleted",
				objectID, versionCount,
			),
			goutils.NewConsistencyError(
				fmt.Sprintf("storage object %s is still in use", objectID), nil, false,
			),
			true,
		)
	}

	if err := c.deleteStorageObjectDBEntry(entry.ID); err != nil {
		return err
	}

	// Record delete storage object event. The audit entry is independent of the entry it
	// describes, so it outlives the deleted row.
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeDeleteStorageObject,
		&models.SystemEventDeleteStorageObject{
			ObjectID:  entry.ID,
			ObjectKey: entry.ObjectKey,
			Checksum:  entry.Checksum,
		},
	); err != nil {
		return goutils.NewSQLError(
			fmt.Sprintf("failed to record delete storage object %s system event", objectID),
			err,
			true,
		)
	}

	return nil
}

/*
DeleteMissingStorageObject delete the entry of a storage object whose bytes are gone.

Unlike `DeleteStorageObject`, it deletes the entry even while artifact versions point at it.
Those versions stay, with their object set to NULL, as the record of the lost content. The audit
event lists them, and is its own type so data loss stands apart from routine cleanup.

Idempotent: deleting an absent entry does nothing. The object store is not touched.

	@param ctx context.Context - execution context
	@param objectID string - storage object ID
	@returns whether the entry was removed. False when it was already gone.
*/
func (c *databaseImpl) DeleteMissingStorageObject(
	ctx context.Context, objectID string,
) (bool, error) {
	// Read and lock the entry before removing it: to keep the delete a no-op when it is
	// already gone, to capture its details for the audit record, and to make the version list
	// below complete.
	entry, err := c.lockStorageObjectDBEntry(objectID)
	if err != nil {
		var notFound goutils.NotFoundError
		if errors.As(err, &notFound) {
			// Nothing was deleted, so there is nothing to record.
			return false, nil
		}
		return false, err
	}

	// Collect the versions the loss empties before the delete sets their object to NULL;
	// afterwards nothing links them to this object.
	versionIDs := []string{}
	tmp := c.db.
		Model(&ArtifactVersionEntry{}).
		Where("object_id = ?", entry.ID).
		Order("created_at").
		Order("id").
		Pluck("id", &versionIDs)
	if tmp.Error != nil {
		return false, goutils.NewSQLError(
			fmt.Sprintf("failed to list the artifact versions using storage object %s", objectID),
			tmp.Error,
			true,
		)
	}

	if err := c.deleteStorageObjectDBEntry(entry.ID); err != nil {
		return false, err
	}

	// Record delete missing storage object event
	if _, err := c.defineNewSystemEvent(
		ctx,
		models.SystemEventTypeDeleteMissingStorageObject,
		&models.SystemEventDeleteMissingStorageObject{
			ObjectID:   entry.ID,
			ObjectKey:  entry.ObjectKey,
			Checksum:   entry.Checksum,
			VersionIDs: versionIDs,
		},
	); err != nil {
		return false, goutils.NewSQLError(
			fmt.Sprintf(
				"failed to record delete missing storage object %s system event", objectID,
			),
			err,
			true,
		)
	}

	return true, nil
}

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
)

// ======================================================================================
// Object Store Reconciliation
//
// The DB is authoritative for what exists; the object store is reconciled toward it (see DESIGN
// §2.2.1, §8.2.1). Neither artifact nor workspace deletion touches the store, so this is the
// only place in the system an object is ever deleted.

// objectListPageSize the number of object keys read per listing call.
//
// S3 pages listings natively at this size, so asking for it costs one server round trip per
// page and keeps the working set the sweep holds bounded regardless of how large the bucket is.
const objectListPageSize = 1000

/*
listObjectPage read one page of object under a prefix.

	@param ctx context.Context - execution context
	@param prefix string - the object key prefix to confine the listing to
	@param startAfter *string - the last key of the previous page, nil for the first page
	@returns the page of objects
*/
func (m *managerImpl) listObjectPage(
	ctx context.Context, prefix string, startAfter *string,
) ([]goutils.S3ObjectStat, error) {
	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return nil, err
	}

	pageSize := objectListPageSize
	objects, err := s3Client.ListObjects(
		ctx, m.storeConfig.Bucket, &prefix, startAfter, &pageSize,
	)
	if err != nil {
		return nil, goutils.NewObjectStoreError(
			fmt.Sprintf("failed to list s3://%s/%s", m.storeConfig.Bucket, prefix), err, true,
		)
	}

	return objects, nil
}

/*
orphanCutoff the instant an object or entry must predate to be considered orphaned rather than
in flight.

Derived once per sweep from the timestamp handed in, rather than per decision from the wall
clock. A full-bucket pass takes as long as it takes, and a cutoff recomputed as it went would
judge the last page against a stricter line than the first - so whether an object survived would
depend on where in the listing it happened to fall.

	@param timestamp time.Time - the current timestamp
	@returns the grace window's trailing edge
*/
func (m *managerImpl) orphanCutoff(timestamp time.Time) time.Time {
	return timestamp.Add(-m.maintenanceConfig.OrphanedObjectAgeOut())
}

/*
objectAgedOut report whether an object has sat unassociated long enough to be reclaimed.

The age comes from the listing that produced the object, so there is no round trip here and no
way for the question to fail - which is what lets a whole sweep cost one call per page.

	@param cutoff time.Time - the grace window's trailing edge, from orphanCutoff
	@param object goutils.S3ObjectStat - the object to age, as the listing reported it
	@returns whether the object is old enough to reclaim
*/
func objectAgedOut(cutoff time.Time, object goutils.S3ObjectStat) bool {
	return object.LastModified.Before(cutoff)
}

/*
deleteObjects reclaim a batch of object keys.

Per-key failures are reported rather than returned as one error: a bulk delete is partially
successful by nature, and the keys that did go are gone whatever happened to the rest. The
object store treats deleting an absent key as a success, so a key another actor removed first
does not surface here at all.

	@param ctx context.Context - execution context
	@param objectKeys []string - the objects to reclaim
	@returns the number reclaimed
*/
func (m *managerImpl) deleteObjects(
	ctx context.Context, objectKeys []string,
) (int, []error) {
	if len(objectKeys) == 0 {
		return 0, nil
	}

	logTags := m.GetLogTagsForContext(ctx)

	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return 0, []error{err}
	}

	perKey, err := s3Client.DeleteObjects(ctx, m.storeConfig.Bucket, objectKeys)

	var failures []error
	for objectKey, keyErr := range perKey {
		log.
			WithError(keyErr).
			WithFields(logTags).
			WithField("object_key", objectKey).
			Error("Failed to reclaim unassociated object")
		failures = append(failures, goutils.NewObjectStoreError(
			fmt.Sprintf("failed to delete s3://%s/%s", m.storeConfig.Bucket, objectKey),
			keyErr,
			true,
		))
	}

	if err != nil {
		// The per-key map is not exhaustive when the bulk delete itself failed, so nothing more
		// can be said about the keys it does not mention. Report none of the batch as reclaimed.
		return 0, append(failures, goutils.NewObjectStoreError(
			fmt.Sprintf("failed to bulk delete from s3://%s", m.storeConfig.Bucket), err, true,
		))
	}

	return len(objectKeys) - len(perKey), failures
}

/*
DeleteOrphanedStagingObjects reclaim the staging objects left behind by uploads that aborted
before their best-effort cleanup (see DESIGN §8.2.1 item 1).

A staging key never maps to an artifact entry by construction (see DESIGN §8.1), so there is
nothing to join against - every staging object is unassociated, and age alone decides whether
it is still in flight or abandoned. Nothing here reads the persistence layer.

The grace window must therefore outlast a WHOLE upload rather than just the copy -> insert gap
the storage sweep contends with: a staging object is live from the moment its PUT URL is minted
until registration copies it away. Configure `objAgeOutSec` above `putUrlTTL` plus the time
registration takes, or a slow upload is reclaimed out from under itself. The two settings are
independent and nothing checks the relationship between them.

The sweep always covers the whole staging prefix, so every workspace's staging objects.

	@param ctx context.Context - execution context
	@param timestamp time.Time - the current timestamp, which the grace window is measured back
	    from
	@returns what the sweep observed and reclaimed
*/
func (m *managerImpl) DeleteOrphanedStagingObjects(
	ctx context.Context, timestamp time.Time,
) (StagingReapReport, error) {
	logTags := m.GetLogTagsForContext(ctx)

	var report StagingReapReport

	cutoff := m.orphanCutoff(timestamp)
	prefix := sweepPrefix(m.storeConfig.Prefix.StagingKeyPrefix())

	var failures []error
	var startAfter *string
	for {
		objects, err := m.listObjectPage(ctx, prefix, startAfter)
		if err != nil {
			return report, models.NewMaintenanceError(
				"failed to reclaim orphaned staging objects", err, true,
			)
		}
		if len(objects) == 0 {
			break
		}

		report.Examined += len(objects)

		var reclaim []string
		for _, object := range objects {
			if !objectAgedOut(cutoff, object) {
				report.Retained++
				continue
			}
			reclaim = append(reclaim, object.Key)
		}

		deleted, deleteFailures := m.deleteObjects(ctx, reclaim)
		report.Deleted += deleted
		report.Retained += len(reclaim) - deleted
		failures = append(failures, deleteFailures...)

		if len(objects) < objectListPageSize {
			break
		}
		startAfter = &objects[len(objects)-1].Key
	}

	log.
		WithFields(logTags).
		WithField("examined", report.Examined).
		WithField("deleted", report.Deleted).
		Debug("Swept staging objects")

	if len(failures) > 0 {
		return report, models.NewMaintenanceError(
			fmt.Sprintf(
				"failed to reclaim %d of the %d staging objects examined",
				len(failures), report.Examined,
			), errors.Join(failures...), true,
		)
	}

	return report, nil
}

/*
DeleteUnreferencedStorageObjects remove the storage objects no artifact version uses, once they
have aged out (see DESIGN §8.2.1 item 4).

A storage object stays after the versions that used it are pruned or deleted with their
artifact. This removes it: its entry first, then its bytes. It always covers the whole store
prefix, and never lists the store: the entries name the keys to delete.

The age counts from when the entry was written, not from when its last version went. An entry
never changes after it is written, so there is no later time to count from.

The entry goes first, and the order is load-bearing:
  - The routine delete locks the entry and is refused while a version uses the object, so no
    version can start using it between the check and the delete. Once the entry is gone, the
    foreign key refuses any new version on it.
  - A new upload of the same content then finds no entry and copies to a new random key; a key
    is never reused. So the bytes at the old key belong to no one and can go.
  - If deleting the bytes fails, they are left with no entry, and `ReconcileStorageObjects`
    reclaims them as an unclaimed object.
  - Deleting the bytes first would be wrong: if the entry delete were then refused, a version
    would point at bytes that are gone.

A write that found the entry by its checksum just before the delete fails when it adds its
version. Its caller sees the error, and a retry copies to a new key.

	@param ctx context.Context - execution context
	@param timestamp time.Time - the current timestamp, which the grace window is measured back
	    from
	@returns what the sweep observed and removed
*/
func (m *managerImpl) DeleteUnreferencedStorageObjects(
	ctx context.Context, timestamp time.Time,
) (UnreferencedObjectReapReport, error) {
	logTags := m.GetLogTagsForContext(ctx)

	var report UnreferencedObjectReapReport

	cutoff := timestamp.Add(-m.maintenanceConfig.UnreferencedStorageObjectAgeOut())
	prefix := sweepPrefix(m.storeConfig.Prefix.StoreKeyPrefix())

	entries, err := m.readStorageObjectEntries(
		ctx, db.StorageObjectQueryFilter{ObjectKeyPrefix: &prefix, UnusedOnly: true},
	)
	if err != nil {
		return report, models.NewMaintenanceError(
			"failed to reclaim unreferenced storage objects", err, true,
		)
	}

	report.Examined = len(entries)

	var agedOut []models.StorageObject
	for _, entry := range entries {
		if !entry.CreatedAt.Before(cutoff) {
			report.Retained++
			continue
		}
		agedOut = append(agedOut, entry)
	}

	// In batches, so one bulk delete of the bytes never names more keys than a listing page
	// holds.
	var failures []error
	for batch := range slices.Chunk(agedOut, objectListPageSize) {
		var removedKeys []string
		for _, entry := range batch {
			removed, err := m.deleteUnreferencedStorageObject(ctx, entry)
			if err != nil {
				failures = append(failures, err)
			}
			if !removed {
				report.Retained++
				continue
			}
			removedKeys = append(removedKeys, entry.ObjectKey)
		}

		report.Deleted += len(removedKeys)

		_, deleteFailures := m.deleteObjects(ctx, removedKeys)
		failures = append(failures, deleteFailures...)
	}

	log.
		WithFields(logTags).
		WithField("examined", report.Examined).
		WithField("deleted", report.Deleted).
		Debug("Swept unreferenced storage objects")

	if len(failures) > 0 {
		return report, models.NewMaintenanceError(
			fmt.Sprintf(
				"failed to reclaim %d of the %d unreferenced storage objects examined",
				len(failures), report.Examined,
			), errors.Join(failures...), true,
		)
	}

	return report, nil
}

/*
deleteUnreferencedStorageObject delete the entry of one storage object no artifact version uses.

Its own transaction, so one entry's failure can't roll back another's, and so the delete stays
atomic with the audit event persistence records alongside it.

	@param ctx context.Context - execution context
	@param entry models.StorageObject - the storage object to delete
	@returns whether the entry is gone. False, with no error, when a version started using the
	    object after the sweep read it.
*/
func (m *managerImpl) deleteUnreferencedStorageObject(
	ctx context.Context, entry models.StorageObject,
) (bool, error) {
	logTags := m.GetLogTagsForContext(ctx)

	inUse := false
	if err := m.persistence.UseDatabaseInTransaction(
		ctx, func(dbCtx context.Context, dbClient db.Database) error {
			err := dbClient.DeleteStorageObject(dbCtx, entry.ID)
			if err == nil {
				return nil
			}
			var inUseErr models.StorageObjectInUseError
			if errors.As(err, &inUseErr) {
				// Nothing was changed, so there is nothing to roll back.
				inUse = true
				return nil
			}
			return goutils.NewPersistenceError(
				fmt.Sprintf("failed to delete unreferenced storage object %s", entry.ID), err, true,
			)
		},
	); err != nil {
		log.
			WithError(err).
			WithFields(logTags).
			WithField("object", entry.ID).
			WithField("object_key", entry.ObjectKey).
			Error("Failed to delete unreferenced storage object")
		return false, err
	}

	if inUse {
		log.
			WithFields(logTags).
			WithField("object", entry.ID).
			WithField("object_key", entry.ObjectKey).
			Debug("Kept storage object a new version started using")
		return false, nil
	}

	log.
		WithFields(logTags).
		WithField("object", entry.ID).
		WithField("object_key", entry.ObjectKey).
		Debug("Deleted unreferenced storage object")
	return true, nil
}

/*
ReconcileStorageObjects settle the storage object entries against the objects in the store, in
both directions (see DESIGN §8.2.1 items 2 and 3).

With the staging and unreferenced object sweeps, this is the only place an object is deleted.
Deleting an artifact or a workspace is a plain row delete that leaves every object untouched
(see DESIGN §4.1).

Both directions fall out of one pass over the entries, which is why they are not separate calls
- asking the same question twice would scan the store twice to learn the same thing.

It always covers the whole store prefix. A storage object can be shared by artifacts in
different workspaces, so its key carries no workspace ID, and there is no smaller unit to
reconcile.

	@param ctx context.Context - execution context
	@param timestamp time.Time - the current timestamp, which the grace window is measured back
	    from
	@returns what the reconciliation observed, reclaimed, and found missing
*/
func (m *managerImpl) ReconcileStorageObjects(
	ctx context.Context, timestamp time.Time,
) (StorageReconcileReport, error) {
	logTags := m.GetLogTagsForContext(ctx)

	var report StorageReconcileReport

	// One cutoff for both directions. The reclamations and the missing-object removals are two
	// readings of the same grace window (see DESIGN §8.2.1 item 3), so they must not be able to
	// disagree about where it falls.
	cutoff := m.orphanCutoff(timestamp)

	prefix := sweepPrefix(m.storeConfig.Prefix.StoreKeyPrefix())

	// Read the entries BEFORE listing the store, and the ordering is load-bearing. An entry is
	// only ever inserted AFTER its object copy completes (see DESIGN §6.1), so an entry read
	// here is guaranteed to have had its object already, and the later listing will find it.
	// Listing first inverts that: a registration completing between the two reads leaves an
	// entry pointing at an object the listing never returned, and the sweep would delete the
	// entry of a perfectly healthy object as missing.
	//
	// Only the entries under the listed prefix are read, and that filter matters too: the
	// listing never shows an object outside the prefix, so an entry whose key is outside it
	// would be taken for lost content and removed.
	entries, err := m.readStorageObjectEntries(
		ctx, db.StorageObjectQueryFilter{ObjectKeyPrefix: &prefix},
	)
	if err != nil {
		return report, models.NewMaintenanceError(
			"failed to reconcile storage objects", err, true,
		)
	}

	// The entries the store has not shown yet, by key. An object is claimed when an entry names
	// its key, whether or not a version uses it. Whatever is left after the listing is missing.
	unobserved := make(map[string]models.StorageObject, len(entries))

	for _, entry := range entries {
		unobserved[entry.ObjectKey] = entry
	}

	var failures []error
	var startAfter *string
	for {
		objects, err := m.listObjectPage(ctx, prefix, startAfter)
		if err != nil {
			return report, models.NewMaintenanceError(
				"failed to reconcile storage objects", err, true,
			)
		}
		if len(objects) == 0 {
			break
		}

		report.Examined += len(objects)

		var reclaim []string
		for _, object := range objects {
			if _, claimed := unobserved[object.Key]; claimed {
				// Claimed, so the entry naming it has now been seen backed. Each page starts
				// after the last key of the one before, so the listing shows a key only once,
				// and removing it here leaves nothing more to ask of it.
				delete(unobserved, object.Key)
				continue
			}

			// The join happening here, as the deletion is decided, IS the re-validation DESIGN
			// §8.3.1 asks for: a key goes only because it is STILL unclaimed on this pass.
			if !objectAgedOut(cutoff, object) {
				report.Retained++
				continue
			}
			reclaim = append(reclaim, object.Key)
		}

		deleted, deleteFailures := m.deleteObjects(ctx, reclaim)
		report.Deleted += deleted
		report.Retained += len(reclaim) - deleted
		failures = append(failures, deleteFailures...)

		if len(objects) < objectListPageSize {
			break
		}
		startAfter = &objects[len(objects)-1].Key
	}

	missing, removeFailures := m.removeMissingStorageObjects(ctx, cutoff, unobserved)
	report.MissingObjects = missing
	failures = append(failures, removeFailures...)

	log.
		WithFields(logTags).
		WithField("examined", report.Examined).
		WithField("deleted", report.Deleted).
		WithField("missing", len(report.MissingObjects)).
		Debug("Reconciled storage objects")

	if len(failures) > 0 {
		return report, models.NewMaintenanceError(
			fmt.Sprintf(
				"failed to fully reconcile the %d storage objects examined", report.Examined,
			), errors.Join(failures...), true,
		)
	}

	return report, nil
}

/*
readStorageObjectEntries read the storage object entries a sweep works from.

	@param ctx context.Context - execution context
	@param filters db.StorageObjectQueryFilter - which entries to read
	@returns the storage object entries the filter matches
*/
func (m *managerImpl) readStorageObjectEntries(
	ctx context.Context, filters db.StorageObjectQueryFilter,
) ([]models.StorageObject, error) {
	var entries []models.StorageObject

	if err := m.persistence.UseDatabaseInTransaction(
		ctx, func(dbCtx context.Context, dbClient db.Database) error {
			var err error
			entries, err = dbClient.ListStorageObjects(dbCtx, filters)
			if err != nil {
				return goutils.NewPersistenceError("failed to list storage objects", err, true)
			}
			return nil
		},
	); err != nil {
		return nil, err
	}

	return entries, nil
}

/*
removeMissingStorageObjects remove the storage object entries the store had no object for.

An entry is only ever inserted after its object copy completes, so an object the store does not
have can only mean it vanished afterward - a data-loss signal rather than routine garbage. The
entry is removed with `DeleteMissingStorageObject`: the versions that used it stay, with no
object, as the record of the lost content, and that delete records its own audit event (see
DESIGN §2.2.1).

Each removal is its own transaction so one entry's failure can't roll back another's, and so
the delete stays atomic with the audit event persistence records alongside it.

Held to the same grace window the deletions use, per DESIGN §8.2.1 item 3. An entry written
moments ago is still in flux - its object may be landing as this runs - and the removal is an
incident report, not a retryable correction. Only a settled entry makes a claim worth
publishing.

An entry can already be gone when its removal runs: another maintenance run at the same time
deleted it on purpose, or removed it as missing first. Nothing is removed then, and the entry is
not reported. So content cleaned up on purpose is never reported as lost, and a loss is reported
once.

	@param ctx context.Context - execution context
	@param cutoff time.Time - the grace window's trailing edge, the same one the reclamations
	    were gated on
	@param unobserved map[string]models.StorageObject - the entries the store never showed
	@returns the IDs of the entries removed
*/
func (m *managerImpl) removeMissingStorageObjects(
	ctx context.Context, cutoff time.Time, unobserved map[string]models.StorageObject,
) ([]string, []error) {
	logTags := m.GetLogTagsForContext(ctx)

	var removed []string
	var failures []error

	for _, entry := range unobserved {
		if !entry.CreatedAt.Before(cutoff) {
			continue
		}

		removedEntry := false
		if err := m.persistence.UseDatabaseInTransaction(
			ctx, func(dbCtx context.Context, dbClient db.Database) error {
				var err error
				removedEntry, err = dbClient.DeleteMissingStorageObject(dbCtx, entry.ID)
				if err != nil {
					return goutils.NewPersistenceError(
						fmt.Sprintf("failed to remove missing storage object %s", entry.ID), err, true,
					)
				}
				return nil
			},
		); err != nil {
			log.
				WithError(err).
				WithFields(logTags).
				WithField("object", entry.ID).
				WithField("object_key", entry.ObjectKey).
				Error("Failed to remove storage object whose bytes are gone")
			failures = append(failures, err)
			continue
		}

		if !removedEntry {
			log.
				WithFields(logTags).
				WithField("object", entry.ID).
				WithField("object_key", entry.ObjectKey).
				Debug("Skipped storage object whose entry is already gone")
			continue
		}

		log.
			WithFields(logTags).
			WithField("object", entry.ID).
			WithField("object_key", entry.ObjectKey).
			Warn("Removed storage object whose bytes are gone")
		removed = append(removed, entry.ID)
	}

	return removed, failures
}

// sweepPrefix close a key prefix onto a path segment boundary.
//
// The prefix helpers join path segments and so return no trailing separator, which as a listing
// filter is a plain string match: `<base>/staging` would also select `<base>/staging-archive/…`
// and hand a neighbouring prefix's objects to a sweep that deletes what it finds. The same
// closing is what makes the staging key ownership check in the artifact manager sound.
func sweepPrefix(prefix string) string {
	return prefix + "/"
}

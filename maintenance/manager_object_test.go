package maintenance_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// unitTestListPageSize the page size the sweeps ask the object store for. Asserted as a literal
// rather than read from the package, so the value reaching the object store is pinned
// independently of the constant that produces it.
const unitTestListPageSize = 1000

// firstPage the `startAfter` a first listing carries - there is no previous page to resume from.
var firstPage *string

// agedOut an age comfortably past the harness grace window of one hour.
const agedOut = 2 * time.Hour

// stillFresh an age comfortably inside the harness grace window.
const stillFresh = 5 * time.Minute

// unitTestSweepTime the instant every sweep in this file is run at, and the one every age below
// is measured back from.
//
// Fixed rather than read from the clock, which is the property the sweeps now take a timestamp
// for: an object's fate must not depend on how long the pass that examined it had been running.
// Held far enough in the past that nothing here can be mistaken for a time yet to come.
var unitTestSweepTime = time.Date(2026, time.March, 14, 9, 26, 53, 0, time.UTC)

// listedObject an object as the store's listing reports it - a key, and how long ago it was
// last written.
type listedObject struct {
	key string
	age time.Duration
}

// aged describe an object the listing reports as last written this long ago.
func aged(key string, age time.Duration) listedObject {
	return listedObject{key: key, age: age}
}

// expectObjectPage arrange one listing page, matching the prefix and resume key exactly.
//
// The listing carries each object's age, which is the whole point of the shape: nowhere in
// these tests is `GetObjectStat` ever arranged, so a sweep that fell back to a per-object stat
// to age anything would fail every case in this file.
func expectObjectPage(
	mocks unitTestMocks, prefix string, startAfter *string, objects ...listedObject,
) {
	pageSize := unitTestListPageSize

	page := make([]goutils.S3ObjectStat, 0, len(objects))
	for _, object := range objects {
		page = append(page, goutils.S3ObjectStat{
			Key: object.key,
			// A listing reports neither MIMEType nor CheckSum, so they are deliberately left
			// zero here - a sweep must not come to depend on either.
			LastModified: unitTestSweepTime.Add(-object.age),
		})
	}

	mocks.objects.EXPECT().
		ListObjects(mock.Anything, unitTestBucket, &prefix, startAfter, &pageSize).
		Return(page, nil).
		Once()
}

// expectObjectDelete arrange a successful bulk reclamation of exactly these keys.
func expectObjectDelete(mocks unitTestMocks, keys ...string) {
	mocks.objects.EXPECT().
		DeleteObjects(mock.Anything, unitTestBucket, keys).
		Return(map[string]error{}, nil).
		Once()
}

// expectStorageObjectListing arrange the storage object read the storage reconciliation opens
// with, matching the key prefix exactly.
func expectStorageObjectListing(
	mocks unitTestMocks, prefix string, entries []models.StorageObject,
) {
	mocks.database.EXPECT().
		ListStorageObjects(mock.Anything, db.StorageObjectQueryFilter{ObjectKeyPrefix: &prefix}).
		Return(entries, nil).
		Once()
}

// sampleStorageObject build a storage object entry of the shape persistence returns, written the
// given duration ago. An entry never changes after it is written, so both timestamps are the
// same.
func sampleStorageObject(objectKey string, writtenAgo time.Duration) models.StorageObject {
	writtenAt := unitTestSweepTime.Add(-writtenAgo)
	return models.StorageObject{
		ID:        ulid.Make().String(),
		ObjectKey: objectKey,
		Size:      128,
		MIMEType:  "text/plain",
		Checksum:  ulid.Make().String(),
		CreatedAt: writtenAt,
		UpdatedAt: writtenAt,
	}
}

/*
TestDeleteOrphanedStagingObjects validates the staging sweep of DESIGN §8.2.1 item 1 - the
reclamation of objects left behind by uploads that aborted before their own cleanup.

A staging key never maps to an artifact entry, so age is the only thing separating an upload
still in flight from one abandoned. The sweep is correspondingly narrow: object store only.
*/
func TestDeleteOrphanedStagingObjects(t *testing.T) {
	log.SetLevel(log.DebugLevel)
	utCtx := context.Background()

	// Case 1: the grace window decides, one object at a time, off the age the listing already
	// reported. The young object is what the window exists for - it may be an upload
	// mid-flight, and reclaiming it would destroy live data rather than garbage.
	t.Run("reclaims the aged and retains the fresh", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		expectObjectPage(
			mocks, "staging/", firstPage,
			aged("staging/ws/old", agedOut),
			aged("staging/ws/new", stillFresh),
		)
		expectObjectDelete(mocks, "staging/ws/old")

		report, err := manager.DeleteOrphanedStagingObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(2, report.Examined)
		assert.Equal(1, report.Deleted)
		assert.Equal(1, report.Retained)
	})

	// Case 2: persistence is never consulted. Neither the transaction client nor the database
	// has a single expectation arranged, so any read at all fails the case.
	//
	// This is the whole reason staging and storage are separate methods: a staging key is
	// unassociated by construction, so there is no join to perform and no artifact dump to pay
	// for. A sweep that queried anyway would be doing work that can only ever return nothing.
	t.Run("never consults persistence", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		expectObjectPage(mocks, "staging/", firstPage, aged("staging/ws/old", agedOut))
		expectObjectDelete(mocks, "staging/ws/old")

		_, err := manager.DeleteOrphanedStagingObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
	})

	// Case 3: the prefix is closed onto a path segment boundary. Listing on the bare `staging`
	// would also select `staging-archive/...`, and this sweep deletes what it finds - a missing
	// separator would hand a neighbouring prefix's objects to a reaper.
	t.Run("lists on a separator-closed prefix", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		expectObjectPage(mocks, "staging/", firstPage)

		report, err := manager.DeleteOrphanedStagingObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(0, report.Examined)
	})

	// Case 4: a full page means there may be more, so the sweep resumes from its last key. A
	// sweep that stopped at one page would silently leave everything past the first 1000 keys
	// to accumulate forever.
	//
	// Everything on both pages is fresh, so nothing is reclaimed and the paging is what the
	// case is left measuring. A full page costs exactly one object store call - no per-object
	// traffic is arranged, so any would fail the case.
	t.Run("resumes paging after a full page", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		fullPage := make([]listedObject, unitTestListPageSize)
		for i := range fullPage {
			fullPage[i] = aged(fmt.Sprintf("staging/ws/%04d", i), stillFresh)
		}
		lastKey := fullPage[len(fullPage)-1].key

		expectObjectPage(mocks, "staging/", firstPage, fullPage...)
		expectObjectPage(mocks, "staging/", &lastKey, aged("staging/ws/tail", stillFresh))

		report, err := manager.DeleteOrphanedStagingObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(unitTestListPageSize+1, report.Examined)
		assert.Equal(0, report.Deleted)
		assert.Equal(unitTestListPageSize+1, report.Retained)
	})

	// Case 5: a failed listing aborts rather than reporting an empty sweep. The listing is now
	// the sole source of both what exists and how old it is, so losing it leaves the sweep with
	// nothing to reason about at all.
	t.Run("aborts when the listing fails", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		listFailure := fmt.Errorf("object store is unreachable")

		mocks.objects.EXPECT().
			ListObjects(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil, listFailure).
			Once()

		report, err := manager.DeleteOrphanedStagingObjects(utCtx, unitTestSweepTime)
		assert.NotNil(err)
		assert.ErrorIs(err, listFailure)
		assert.Equal(0, report.Examined)
	})

	// Case 6: a per-key reclamation failure is surfaced without stopping the batch. The keys
	// that did go are gone whatever happened to the rest, and the next sweep re-derives the one
	// that stayed.
	t.Run("surfaces a per-key reclamation failure", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		deleteFailure := fmt.Errorf("access denied")

		expectObjectPage(
			mocks, "staging/", firstPage,
			aged("staging/ws/a", agedOut),
			aged("staging/ws/b", agedOut),
		)
		mocks.objects.EXPECT().
			DeleteObjects(mock.Anything, unitTestBucket, []string{"staging/ws/a", "staging/ws/b"}).
			Return(map[string]error{"staging/ws/b": deleteFailure}, nil).
			Once()

		report, err := manager.DeleteOrphanedStagingObjects(utCtx, unitTestSweepTime)
		assert.NotNil(err)
		assert.ErrorIs(err, deleteFailure)
		assert.Equal(1, report.Deleted)
		assert.Equal(1, report.Retained)
	})
}

// pastUnreferencedWindow an age past the harness unreferenced object window of four hours.
const pastUnreferencedWindow = 5 * time.Hour

// insideUnreferencedWindow an age inside the harness unreferenced object window, but past the
// one-hour orphan window - so a sweep judging by the wrong window would remove it.
const insideUnreferencedWindow = 2 * time.Hour

// expectUnreferencedListing arrange the read the unreferenced object sweep opens with: the
// entries under the store prefix that no version uses.
func expectUnreferencedListing(mocks unitTestMocks, entries []models.StorageObject) {
	prefix := "store/"
	mocks.database.EXPECT().
		ListStorageObjects(
			mock.Anything, db.StorageObjectQueryFilter{ObjectKeyPrefix: &prefix, UnusedOnly: true},
		).
		Return(entries, nil).
		Once()
}

// expectStorageObjectDelete arrange the routine delete of one storage object entry, returning
// the given outcome.
func expectStorageObjectDelete(mocks unitTestMocks, objectID string, err error) {
	mocks.database.EXPECT().
		DeleteStorageObject(mock.Anything, objectID).
		Return(err).
		Once()
}

/*
TestDeleteUnreferencedStorageObjects validates the sweep of DESIGN §8.2.1 item 4 - the removal of
storage objects no artifact version uses, once they have aged out.

The entry goes before the bytes. Once the entry is gone no version can point at the object, so
its bytes belong to no one; the other order could leave a version pointing at deleted bytes.
*/
func TestDeleteUnreferencedStorageObjects(t *testing.T) {
	log.SetLevel(log.DebugLevel)
	utCtx := context.Background()

	// Case 1: an aged entry is removed, entry then bytes. The store is never listed -
	// `ListObjects` is not arranged - since the entries already name the keys to delete.
	t.Run("removes an aged entry, then its bytes", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/unused", pastUnreferencedWindow)

		var order []string
		expectTransactions(mocks)
		expectUnreferencedListing(mocks, []models.StorageObject{entry})
		mocks.database.EXPECT().
			DeleteStorageObject(mock.Anything, entry.ID).
			RunAndReturn(func(context.Context, string) error {
				order = append(order, "entry")
				return nil
			}).
			Once()
		mocks.objects.EXPECT().
			DeleteObjects(mock.Anything, unitTestBucket, []string{entry.ObjectKey}).
			RunAndReturn(func(context.Context, string, []string) (map[string]error, error) {
				order = append(order, "bytes")
				return map[string]error{}, nil
			}).
			Once()

		report, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal([]string{"entry", "bytes"}, order)
		assert.Equal(1, report.Examined)
		assert.Equal(1, report.Deleted)
		assert.Equal(0, report.Retained)
	})

	// Case 2: the sweep judges by its own window. The entry is past the orphan window but inside
	// the unreferenced one, so it stays. No delete is arranged, so one would fail the case.
	t.Run("keeps an entry inside its own window", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/recent", insideUnreferencedWindow)

		expectTransactions(mocks)
		expectUnreferencedListing(mocks, []models.StorageObject{entry})

		report, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(1, report.Examined)
		assert.Equal(0, report.Deleted)
		assert.Equal(1, report.Retained)
	})

	// Case 3: a new version started using the object after the sweep read it, so the routine
	// delete refuses. That is the delete doing its job, not a failure: the entry and its bytes
	// stay, and no error is returned. `DeleteObjects` is not arranged.
	t.Run("keeps an entry a new version started using", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/reused", pastUnreferencedWindow)

		expectTransactions(mocks)
		expectUnreferencedListing(mocks, []models.StorageObject{entry})
		expectStorageObjectDelete(
			mocks, entry.ID, models.NewStorageObjectInUseError("in use", nil, true),
		)

		report, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(0, report.Deleted)
		assert.Equal(1, report.Retained)
	})

	// Case 4: a failed entry delete keeps that object's bytes, and does not hold back the next
	// entry. The database failure is surfaced, so the operator can halt on it.
	t.Run("keeps the bytes of an entry it failed to delete", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		doomed := sampleStorageObject("store/unused-a", pastUnreferencedWindow)
		healthy := sampleStorageObject("store/unused-b", pastUnreferencedWindow)

		expectTransactions(mocks)
		expectUnreferencedListing(mocks, []models.StorageObject{doomed, healthy})
		expectStorageObjectDelete(
			mocks, doomed.ID, goutils.NewSQLError("database is locked", nil, true),
		)
		expectStorageObjectDelete(mocks, healthy.ID, nil)
		expectObjectDelete(mocks, healthy.ObjectKey)

		report, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.NotNil(err)
		var sqlErr goutils.SQLError
		assert.ErrorAs(err, &sqlErr)
		assert.Equal(2, report.Examined)
		assert.Equal(1, report.Deleted)
		assert.Equal(1, report.Retained)
	})

	// Case 5: a failed bytes delete is surfaced, but the entry is already gone, so it still
	// counts as deleted. The bytes are left with no entry, for the reconciliation to reclaim.
	t.Run("surfaces a failed bytes delete", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/unused", pastUnreferencedWindow)
		deleteFailure := fmt.Errorf("access denied")

		expectTransactions(mocks)
		expectUnreferencedListing(mocks, []models.StorageObject{entry})
		expectStorageObjectDelete(mocks, entry.ID, nil)
		mocks.objects.EXPECT().
			DeleteObjects(mock.Anything, unitTestBucket, []string{entry.ObjectKey}).
			Return(map[string]error{entry.ObjectKey: deleteFailure}, nil).
			Once()

		report, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.NotNil(err)
		assert.ErrorIs(err, deleteFailure)
		assert.Equal(1, report.Deleted)
		assert.Equal(0, report.Retained)
	})

	// Case 6: a failed read stops the sweep before anything is deleted.
	t.Run("aborts when the entry read fails", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		dbFailure := fmt.Errorf("database is unreachable")

		expectTransactions(mocks)
		mocks.database.EXPECT().
			ListStorageObjects(mock.Anything, mock.Anything).
			Return(nil, dbFailure).
			Once()

		report, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.NotNil(err)
		assert.ErrorIs(err, dbFailure)
		assert.Equal(0, report.Examined)
	})

	// Case 7: each entry delete is its own transaction, so one failing can't roll back
	// another's.
	t.Run("deletes each entry in its own transaction", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		first := sampleStorageObject("store/unused-a", pastUnreferencedWindow)
		second := sampleStorageObject("store/unused-b", pastUnreferencedWindow)

		transactions := expectTransactions(mocks)
		expectUnreferencedListing(mocks, []models.StorageObject{first, second})
		expectStorageObjectDelete(mocks, first.ID, nil)
		expectStorageObjectDelete(mocks, second.ID, nil)
		expectObjectDelete(mocks, first.ObjectKey, second.ObjectKey)

		_, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)

		// One for the read, plus one per entry.
		assert.Equal(3, *transactions)
	})

	// Case 8: the bytes are deleted in batches no larger than a listing page, so one bulk
	// delete never names more keys than the store takes in one call.
	t.Run("deletes the bytes in batches", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		entries := make([]models.StorageObject, unitTestListPageSize+1)
		keys := make([]string, len(entries))
		for i := range entries {
			entries[i] = sampleStorageObject(
				fmt.Sprintf("store/%04d", i), pastUnreferencedWindow,
			)
			keys[i] = entries[i].ObjectKey
		}

		expectTransactions(mocks)
		expectUnreferencedListing(mocks, entries)
		mocks.database.EXPECT().
			DeleteStorageObject(mock.Anything, mock.Anything).
			Return(nil).
			Times(len(entries))
		expectObjectDelete(mocks, keys[:unitTestListPageSize]...)
		expectObjectDelete(mocks, keys[unitTestListPageSize:]...)

		report, err := manager.DeleteUnreferencedStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(len(entries), report.Deleted)
	})
}

/*
TestReconcileStorageObjects validates the two-directional storage reconciliation of DESIGN
§8.2.1 items 2 and 3 - the only place a final object with no entry is deleted, and the only place
a lost one is ever reported.

One read of the `storage_objects` entries under the store prefix answers both questions: which
listed objects no entry claims, and which entries the listing never showed.
*/
func TestReconcileStorageObjects(t *testing.T) {
	log.SetLevel(log.DebugLevel)
	utCtx := context.Background()

	// Case 1: an object no entry claims, past the grace window, is reclaimed. It is left by a
	// register or update whose copy succeeded but whose transaction did not, by a copy of content
	// another upload recorded first, or by an edit that lost the compare-and-swap (see DESIGN
	// §8.2.1 item 2).
	t.Run("reclaims an unclaimed aged object", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{})
		expectObjectPage(mocks, "store/", firstPage, aged("store/orphan", agedOut))
		expectObjectDelete(mocks, "store/orphan")

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(1, report.Examined)
		assert.Equal(1, report.Deleted)
		assert.Empty(report.MissingObjects)
	})

	// Case 2: an unclaimed object inside the grace window is left alone, and `DeleteObjects` is
	// not arranged so reclaiming it fails the case.
	//
	// This is the window's entire purpose. A registration copies its object and only then
	// inserts the entry, so an upload mid-flight looks exactly like an orphan; the window is the
	// only thing telling them apart.
	t.Run("retains an unclaimed object inside the window", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{})
		expectObjectPage(mocks, "store/", firstPage, aged("store/inflight", stillFresh))

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(1, report.Retained)
		assert.Equal(0, report.Deleted)
	})

	// Case 3: a claimed object is kept no matter how old it is. The object here is well past the
	// grace window, so age alone would condemn it - being claimed is what saves it, and that has
	// to be the test the sweep applies first.
	//
	// An entry claims its key whether or not a version uses it: an entry left after its versions
	// were pruned, or its artifact deleted, still holds its object (see DESIGN §8.2.1).
	t.Run("keeps a claimed object however aged", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/live", agedOut)

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{entry})
		expectObjectPage(mocks, "store/", firstPage, aged(entry.ObjectKey, agedOut))

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(1, report.Examined)
		assert.Equal(0, report.Deleted)
		assert.Empty(report.MissingObjects)
	})

	// Case 4: the other direction. An entry the store had no object for has lost its bytes, and
	// the entry is removed with `DeleteMissingStorageObject`. The versions that used it keep a
	// NULL object as the record of the loss; that is the persistence layer's job, and its own
	// tests cover it (see DESIGN §2.2.1).
	t.Run("removes an entry with no object", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/lost", agedOut)

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{entry})
		expectObjectPage(mocks, "store/", firstPage)

		mocks.database.EXPECT().
			DeleteMissingStorageObject(mock.Anything, entry.ID).
			Return(true, nil).
			Once()

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal([]string{entry.ID}, report.MissingObjects)
	})

	// Case 5: an entry written moments ago is left alone, and `DeleteMissingStorageObject` is not
	// arranged so removing it fails the case. The removal is an incident report rather than a
	// retryable correction, so only a settled entry makes a claim worth publishing - an entry
	// still in flux may simply have its object landing right now.
	t.Run("does not remove an unsettled entry", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/just-written", stillFresh)

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{entry})
		expectObjectPage(mocks, "store/", firstPage)

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Empty(report.MissingObjects)
	})

	// Case 6: the entries are read BEFORE the store is listed, and the ordering is load-bearing.
	// An entry is only inserted after its object copy completes, so an entry read first is
	// guaranteed to have had its object and the later listing will find it. Listing first
	// inverts that - a registration completing between the two reads leaves an entry pointing
	// at an object the listing never returned, and the sweep would remove the entry of a
	// perfectly healthy object as missing.
	t.Run("reads entries before listing the store", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)

		var order []string

		expectTransactions(mocks)
		mocks.database.EXPECT().
			ListStorageObjects(mock.Anything, mock.Anything).
			RunAndReturn(
				func(context.Context, db.StorageObjectQueryFilter) ([]models.StorageObject, error) {
					order = append(order, "entries")
					return []models.StorageObject{}, nil
				},
			).
			Once()
		mocks.objects.EXPECT().
			ListObjects(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(
				func(
					context.Context, string, *string, *string, *int,
				) ([]goutils.S3ObjectStat, error) {
					order = append(order, "objects")
					return []goutils.S3ObjectStat{}, nil
				},
			).
			Once()

		_, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal([]string{"entries", "objects"}, order)
	})

	// Case 7: a failed entry read aborts before the store is touched. `ListObjects` is not
	// arranged, so listing fails the case - without the entries there is no way to tell an
	// orphan from live data, and every object would look unclaimed.
	t.Run("aborts before listing when the entry read fails", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		dbFailure := fmt.Errorf("database is unreachable")

		expectTransactions(mocks)
		mocks.database.EXPECT().
			ListStorageObjects(mock.Anything, mock.Anything).
			Return(nil, dbFailure).
			Once()

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.NotNil(err)
		assert.ErrorIs(err, dbFailure)
		assert.Equal(0, report.Examined)
	})

	// Case 8: one entry failing to be removed does not hold back the others, and the report
	// still names the one that was removed.
	t.Run("keeps removing after one entry fails", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		doomed := sampleStorageObject("store/lost-a", agedOut)
		healthy := sampleStorageObject("store/lost-b", agedOut)
		writeFailure := fmt.Errorf("row is locked")

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{doomed, healthy})
		expectObjectPage(mocks, "store/", firstPage)

		mocks.database.EXPECT().
			DeleteMissingStorageObject(mock.Anything, doomed.ID).
			Return(false, writeFailure).
			Once()
		mocks.database.EXPECT().
			DeleteMissingStorageObject(mock.Anything, healthy.ID).
			Return(true, nil).
			Once()

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.NotNil(err)
		assert.ErrorIs(err, writeFailure)
		assert.Equal([]string{healthy.ID}, report.MissingObjects)
	})

	// Case 9: both directions in one pass, each landing in its own bucket, off a single entry
	// read. This is what makes the two a single call rather than two scans of the same store.
	t.Run("reclaims and removes in one pass", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		live := sampleStorageObject("store/live", agedOut)
		lost := sampleStorageObject("store/lost", agedOut)

		transactions := expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{live, lost})
		expectObjectPage(
			mocks, "store/", firstPage,
			aged(live.ObjectKey, agedOut),
			aged("store/orphan", agedOut),
		)
		expectObjectDelete(mocks, "store/orphan")

		mocks.database.EXPECT().
			DeleteMissingStorageObject(mock.Anything, lost.ID).
			Return(true, nil).
			Once()

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(2, report.Examined)
		assert.Equal(1, report.Deleted)
		assert.Equal([]string{lost.ID}, report.MissingObjects)

		// One transaction for the read plus one per removal - a failed removal can't roll back
		// another entry's.
		assert.Equal(2, *transactions)
	})

	// Case 10: an entry is matched against every page of the listing, not just the first. A full
	// page means there may be more, so the sweep resumes from its last key; the entry's object
	// is on the second page. Each page starts after the last key of the one before, so a key is
	// listed once, and it is crossed off when it is seen.
	//
	// Everything on the first page is fresh and unclaimed, so nothing is reclaimed.
	// `DeleteMissingStorageObject` is not arranged, so an entry left unmatched fails the case.
	t.Run("matches entries across pages", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		entry := sampleStorageObject("store/tail", agedOut)

		fullPage := make([]listedObject, unitTestListPageSize)
		for i := range fullPage {
			fullPage[i] = aged(fmt.Sprintf("store/%04d", i), stillFresh)
		}
		lastKey := fullPage[len(fullPage)-1].key

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{entry})
		expectObjectPage(mocks, "store/", firstPage, fullPage...)
		expectObjectPage(mocks, "store/", &lastKey, aged(entry.ObjectKey, agedOut))

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal(unitTestListPageSize+1, report.Examined)
		assert.Equal(0, report.Deleted)
		assert.Equal(unitTestListPageSize, report.Retained)
		assert.Empty(report.MissingObjects)
	})

	// Case 11: an entry can already be gone when its removal runs. Another maintenance run at the
	// same time deleted it on purpose, or removed it as missing first. Nothing is removed then,
	// so the entry is not reported, and content cleaned up on purpose is not taken for lost.
	t.Run("does not report an entry another run already removed", func(t *testing.T) {
		assert := assert.New(t)

		manager, mocks := newUnitTestManager(t)
		gone := sampleStorageObject("store/gone", agedOut)
		lost := sampleStorageObject("store/lost", agedOut)

		expectTransactions(mocks)
		expectStorageObjectListing(mocks, "store/", []models.StorageObject{gone, lost})
		expectObjectPage(mocks, "store/", firstPage)

		mocks.database.EXPECT().
			DeleteMissingStorageObject(mock.Anything, gone.ID).
			Return(false, nil).
			Once()
		mocks.database.EXPECT().
			DeleteMissingStorageObject(mock.Anything, lost.ID).
			Return(true, nil).
			Once()

		report, err := manager.ReconcileStorageObjects(utCtx, unitTestSweepTime)
		assert.Nil(err)
		assert.Equal([]string{lost.ID}, report.MissingObjects)
	})
}

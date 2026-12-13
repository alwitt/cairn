package db_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
)

// unitTestChecksum build a base64 SHA-256 of some unique content, the form the object store
// checks as `x-amz-checksum-sha256`
func unitTestChecksum() string {
	digest := sha256.Sum256([]byte(ulid.Make().String()))
	return base64.StdEncoding.EncodeToString(digest[:])
}

// unitTestStoreKey build a final object key with a random suffix
func unitTestStoreKey() string {
	return fmt.Sprintf("store/%s", ulid.Make().String())
}

// defineUnitTestStorageObject record a storage object with a unique key and checksum
func defineUnitTestStorageObject(
	ctx context.Context, t *testing.T, persistence db.Client,
) models.StorageObject {
	return defineUnitTestStorageObjectWithKey(ctx, t, persistence, unitTestStoreKey())
}

// defineUnitTestStorageObjectWithKey record a storage object with the given key and a unique
// checksum
func defineUnitTestStorageObjectWithKey(
	ctx context.Context, t *testing.T, persistence db.Client, objectKey string,
) models.StorageObject {
	assert := assert.New(t)

	var object models.StorageObject
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			object, err = dbClient.DefineNewStorageObject(ctx, db.NewStorageObjectParameter{
				ObjectKey: objectKey,
				Size:      128,
				MIMEType:  "text/plain",
				Checksum:  unitTestChecksum(),
			})
			return err
		},
	))

	return object
}

// listUnitTestSystemEvents list the recorded system events of one type
func listUnitTestSystemEvents(
	ctx context.Context,
	t *testing.T,
	persistence db.Client,
	eventType models.SystemEventTypeENUM,
) []models.SystemEventAudit {
	assert := assert.New(t)

	var events []models.SystemEventAudit
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			events, err = dbClient.ListSystemEvents(ctx, db.SystemEventQueryFilter{
				EventTypes: []models.SystemEventTypeENUM{eventType},
			})
			return err
		},
	))

	return events
}

func TestStorageObjectDefineNewStorageObject(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	// Case 0: record a storage object
	objectKey0 := unitTestStoreKey()
	checksum0 := unitTestChecksum()
	var object0 models.StorageObject
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			object0, err = dbClient.DefineNewStorageObject(ctx, db.NewStorageObjectParameter{
				ObjectKey: objectKey0,
				Size:      1024,
				MIMEType:  "text/plain",
				Checksum:  checksum0,
			})
			return err
		},
	))
	assert.NotEmpty(object0.ID)
	assert.Equal(objectKey0, object0.ObjectKey)
	assert.Equal(int64(1024), object0.Size)
	assert.Equal("text/plain", object0.MIMEType)
	assert.Equal(checksum0, object0.Checksum)

	// Case 1: the entry persisted and reads back identically
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			readBack, err := dbClient.GetStorageObject(ctx, object0.ID)
			if err != nil {
				return err
			}
			assert.Equal(object0.ID, readBack.ID)
			assert.Equal(object0.ObjectKey, readBack.ObjectKey)
			assert.Equal(object0.Size, readBack.Size)
			assert.Equal(object0.MIMEType, readBack.MIMEType)
			assert.Equal(object0.Checksum, readBack.Checksum)
			return nil
		},
	))

	// Case 2: the NEW_STORAGE_OBJECT event captured the object
	{
		events := listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeNewStorageObject,
		)
		assert.Len(events, 1)
		parsed, err := events[0].ParseMetadata(validate)
		assert.Nil(err)
		meta, ok := parsed.(models.SystemEventNewStorageObject)
		assert.True(ok, "expected SystemEventNewStorageObject, got %T", parsed)
		assert.Equal(object0.ID, meta.ObjectID)
		assert.Equal(objectKey0, meta.ObjectKey)
		assert.Equal(checksum0, meta.Checksum)
		assert.Equal("text/plain", meta.MIMEType)
		assert.Equal(int64(1024), meta.Size)
	}

	// Case 3: a zero-byte object is fine
	var object3 models.StorageObject
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			object3, err = dbClient.DefineNewStorageObject(ctx, db.NewStorageObjectParameter{
				ObjectKey: unitTestStoreKey(),
				Size:      0,
				MIMEType:  "application/octet-stream",
				Checksum:  unitTestChecksum(),
			})
			return err
		},
	))
	assert.Equal(int64(0), object3.Size)
	// storage object IDs are ULIDs, so they are creation-ordered
	assert.Greater(object3.ID, object0.ID)

	// Case 4: the same checksum again is refused with a StorageObjectExistsError. The refused
	// insert leaves the transaction usable, so the caller can look up the existing entry in the
	// same transaction and use it instead.
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.DefineNewStorageObject(ctx, db.NewStorageObjectParameter{
				ObjectKey: unitTestStoreKey(),
				Size:      1024,
				MIMEType:  "text/plain",
				Checksum:  checksum0,
			})
			assert.NotNil(err)
			var exists models.StorageObjectExistsError
			assert.True(errors.As(err, &exists), "expected StorageObjectExistsError, got %T", err)
			var consistency goutils.ConsistencyError
			assert.True(errors.As(err, &consistency), "expected ConsistencyError, got %T", err)

			existing, err := dbClient.GetStorageObjectByChecksum(ctx, checksum0)
			if err != nil {
				return err
			}
			assert.Equal(object0.ID, existing.ID)
			assert.Equal(objectKey0, existing.ObjectKey)
			return nil
		},
	))

	// Case 5: the same object key again is an ordinary insert failure, not a de-dup case
	{
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.DefineNewStorageObject(ctx, db.NewStorageObjectParameter{
					ObjectKey: objectKey0,
					Size:      1024,
					MIMEType:  "text/plain",
					Checksum:  unitTestChecksum(),
				})
				return err
			},
		)
		assert.NotNil(err)
		var exists models.StorageObjectExistsError
		assert.False(errors.As(err, &exists), "a key clash is not StorageObjectExistsError")
	}

	// Case 6: the object fields are required, the size may not be negative, and the checksum must
	// be a base64 SHA-256
	{
		hexDigest := sha256.Sum256([]byte("unit test content"))
		badParams := map[string]db.NewStorageObjectParameter{
			"missing object key": {
				Size: 1, MIMEType: "text/plain", Checksum: unitTestChecksum(),
			},
			"missing MIME type": {
				ObjectKey: unitTestStoreKey(), Size: 1, Checksum: unitTestChecksum(),
			},
			"negative size": {
				ObjectKey: unitTestStoreKey(), Size: -1, MIMEType: "text/plain",
				Checksum: unitTestChecksum(),
			},
			"missing checksum": {
				ObjectKey: unitTestStoreKey(), Size: 1, MIMEType: "text/plain",
			},
			"hex checksum": {
				ObjectKey: unitTestStoreKey(), Size: 1, MIMEType: "text/plain",
				Checksum: hex.EncodeToString(hexDigest[:]),
			},
		}
		for reason, params := range badParams {
			err := persistence.UseDatabaseInTransaction(
				utCtx, func(ctx context.Context, dbClient db.Database) error {
					_, err := dbClient.DefineNewStorageObject(ctx, params)
					return err
				},
			)
			assert.NotNil(err, "%s should be rejected", reason)
			var validationError goutils.ValidationError
			assert.True(
				errors.As(err, &validationError), "%s: expected ValidationError, got %T", reason, err,
			)
		}
	}

	// Case 7: only the successful definitions were recorded or audited
	{
		events := listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeNewStorageObject,
		)
		assert.Len(events, 2)

		var objects []models.StorageObject
		assert.Nil(persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				objects, err = dbClient.ListStorageObjects(ctx, db.StorageObjectQueryFilter{})
				return err
			},
		))
		assert.Len(objects, 2)
	}
}

func TestStorageObjectGetStorageObject(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)

	// Case 0: fetch by ID
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			readBack, err := dbClient.GetStorageObject(ctx, object1.ID)
			if err != nil {
				return err
			}
			assert.Equal(object1.ID, readBack.ID)
			assert.Equal(object1.ObjectKey, readBack.ObjectKey)
			assert.Equal(object1.Checksum, readBack.Checksum)
			return nil
		},
	))

	// Case 1: fetch by checksum
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			readBack, err := dbClient.GetStorageObjectByChecksum(ctx, object0.Checksum)
			if err != nil {
				return err
			}
			assert.Equal(object0.ID, readBack.ID)
			assert.Equal(object0.ObjectKey, readBack.ObjectKey)
			return nil
		},
	))

	// Case 2: an unknown ID is a NotFoundError
	{
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.GetStorageObject(ctx, ulid.Make().String())
				return err
			},
		)
		assert.NotNil(err)
		var notFound goutils.NotFoundError
		assert.True(errors.As(err, &notFound), "expected NotFoundError, got %T", err)
	}

	// Case 3: content cairn does not hold is a NotFoundError
	{
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.GetStorageObjectByChecksum(ctx, unitTestChecksum())
				return err
			},
		)
		assert.NotNil(err)
		var notFound goutils.NotFoundError
		assert.True(errors.As(err, &notFound), "expected NotFoundError, got %T", err)
	}
}

func TestStorageObjectListStorageObjects(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	// helper: run a listing and return it
	listObjects := func(filters db.StorageObjectQueryFilter) []models.StorageObject {
		var objects []models.StorageObject
		assert.Nil(persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				objects, err = dbClient.ListStorageObjects(ctx, filters)
				return err
			},
		))
		return objects
	}

	// helper: collect the IDs of a listing
	idsOf := func(objects []models.StorageObject) []string {
		ids := []string{}
		for _, object := range objects {
			ids = append(ids, object.ID)
		}
		return ids
	}

	// Case 0: an empty store lists nothing - and returns an empty slice, not nil
	{
		listing := listObjects(db.StorageObjectQueryFilter{})
		assert.NotNil(listing)
		assert.Empty(listing)
	}

	// Define the fixture in a fixed order, so `created_at` / ULID ordering is the order here
	one := defineUnitTestStorageObject(utCtx, t, persistence)
	two := defineUnitTestStorageObject(utCtx, t, persistence)
	three := defineUnitTestStorageObject(utCtx, t, persistence)
	four := defineUnitTestStorageObject(utCtx, t, persistence)
	all := []models.StorageObject{one, two, three, four}

	// Case 1: no filter lists everything, in creation order
	{
		listing := listObjects(db.StorageObjectQueryFilter{})
		assert.Len(listing, 4)
		assert.Equal(idsOf(all), idsOf(listing))
	}

	// Case 2: filter by IDs
	{
		listing := listObjects(db.StorageObjectQueryFilter{TargetIDs: []string{one.ID, three.ID}})
		assert.Equal([]string{one.ID, three.ID}, idsOf(listing))
	}

	// Case 3: filter by checksums
	{
		listing := listObjects(db.StorageObjectQueryFilter{
			Checksums: []string{two.Checksum, four.Checksum},
		})
		assert.Equal([]string{two.ID, four.ID}, idsOf(listing))
	}

	// Case 4: filter by object keys
	{
		listing := listObjects(db.StorageObjectQueryFilter{
			ObjectKeys: []string{three.ObjectKey},
		})
		assert.Equal([]string{three.ID}, idsOf(listing))
	}

	// Case 5: filters combine - an ID and another object's checksum match nothing
	{
		listing := listObjects(db.StorageObjectQueryFilter{
			TargetIDs: []string{one.ID},
			Checksums: []string{two.Checksum},
		})
		assert.NotNil(listing)
		assert.Empty(listing)

		listing = listObjects(db.StorageObjectQueryFilter{
			TargetIDs:  []string{one.ID, two.ID},
			Checksums:  []string{two.Checksum},
			ObjectKeys: []string{two.ObjectKey},
		})
		assert.Equal([]string{two.ID}, idsOf(listing))
	}

	// Case 6: limit and offset page through the creation order
	{
		limit := 2
		offset := 2
		listing := listObjects(db.StorageObjectQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: &limit},
		})
		assert.Equal([]string{one.ID, two.ID}, idsOf(listing))

		listing = listObjects(db.StorageObjectQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{
				Limit: &limit, Offset: &offset,
			},
		})
		assert.Equal([]string{three.ID, four.ID}, idsOf(listing))
	}

	// Case 7: an invalid paging or checksum filter is a ValidationError
	{
		zero := 0
		negative := -1
		// A `+` sent unencoded in a query string arrives as a space
		mangled := " " + one.Checksum[1:]
		badFilters := map[string]db.StorageObjectQueryFilter{
			"zero limit": {
				CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: &zero},
			},
			"negative offset": {
				CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Offset: &negative},
			},
			"checksum not base64": {
				Checksums: []string{two.Checksum, "not-a-checksum"},
			},
			"checksum with a space": {
				Checksums: []string{mangled},
			},
		}
		for reason, filters := range badFilters {
			err := persistence.UseDatabaseInTransaction(
				utCtx, func(ctx context.Context, dbClient db.Database) error {
					_, err := dbClient.ListStorageObjects(ctx, filters)
					return err
				},
			)
			assert.NotNil(err, "%s should be rejected", reason)
			var validationError goutils.ValidationError
			assert.True(
				errors.As(err, &validationError), "%s: expected ValidationError, got %T", reason, err,
			)
		}
	}

	// Case 8: filter by key prefix - a plain, case-sensitive compare
	{
		underA1 := defineUnitTestStorageObjectWithKey(utCtx, t, persistence, "pfx_a/1")
		underA2 := defineUnitTestStorageObjectWithKey(utCtx, t, persistence, "pfx_a/2")
		// `_` would match `X` if the prefix were a LIKE pattern
		wildcard := defineUnitTestStorageObjectWithKey(utCtx, t, persistence, "pfxXa/1")
		// differs from `pfx_a/1` only in case
		upper := defineUnitTestStorageObjectWithKey(utCtx, t, persistence, "PFX_A/1")
		// a multi-byte prefix, so the length must count characters, not bytes
		multiByte := defineUnitTestStorageObjectWithKey(utCtx, t, persistence, "pfx_ü/1")

		prefix := func(value string) *string { return &value }

		listing := listObjects(db.StorageObjectQueryFilter{ObjectKeyPrefix: prefix("pfx_a/")})
		assert.Equal([]string{underA1.ID, underA2.ID}, idsOf(listing))

		listing = listObjects(db.StorageObjectQueryFilter{ObjectKeyPrefix: prefix("pfxXa/")})
		assert.Equal([]string{wildcard.ID}, idsOf(listing))

		listing = listObjects(db.StorageObjectQueryFilter{ObjectKeyPrefix: prefix("PFX_A/")})
		assert.Equal([]string{upper.ID}, idsOf(listing))

		listing = listObjects(db.StorageObjectQueryFilter{ObjectKeyPrefix: prefix("pfx_ü/")})
		assert.Equal([]string{multiByte.ID}, idsOf(listing))

		// A prefix no key starts with lists nothing - and returns an empty slice, not nil
		listing = listObjects(db.StorageObjectQueryFilter{ObjectKeyPrefix: prefix("nope/")})
		assert.NotNil(listing)
		assert.Empty(listing)

		// The prefix combines with the other filters
		listing = listObjects(db.StorageObjectQueryFilter{
			ObjectKeyPrefix: prefix("pfx_a/"),
			TargetIDs:       []string{underA2.ID, wildcard.ID},
		})
		assert.Equal([]string{underA2.ID}, idsOf(listing))

		// The objects from the earlier cases are all under `store/`
		listing = listObjects(db.StorageObjectQueryFilter{ObjectKeyPrefix: prefix("store/")})
		assert.Equal(idsOf(all), idsOf(listing))
	}
}

func TestStorageObjectDeleteStorageObject(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	// helper: list the recorded storage object delete events
	deleteEvents := func() []models.SystemEventAudit {
		return listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeDeleteStorageObject,
		)
	}

	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	sibling := defineUnitTestStorageObject(utCtx, t, persistence)

	// Case 0: delete a storage object
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.DeleteStorageObject(ctx, object0.ID)
		},
	))

	// the entry is gone, by ID and by checksum
	for name, fetch := range map[string]func(ctx context.Context, dbClient db.Database) error{
		"by ID": func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.GetStorageObject(ctx, object0.ID)
			return err
		},
		"by checksum": func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.GetStorageObjectByChecksum(ctx, object0.Checksum)
			return err
		},
	} {
		err := persistence.UseDatabaseInTransaction(utCtx, fetch)
		assert.NotNil(err, "fetch %s should fail", name)
		var notFound goutils.NotFoundError
		assert.True(errors.As(err, &notFound), "fetch %s: expected NotFoundError, got %T", name, err)
	}

	// Case 1: the delete event outlives the deleted row, and keeps the object key. The bucket
	// is not touched, so this event is the record of where the bytes were.
	{
		events := deleteEvents()
		assert.Len(events, 1)
		parsed, err := events[0].ParseMetadata(validate)
		assert.Nil(err)
		meta, ok := parsed.(models.SystemEventDeleteStorageObject)
		assert.True(ok, "expected SystemEventDeleteStorageObject, got %T", parsed)
		assert.Equal(object0.ID, meta.ObjectID)
		assert.Equal(object0.ObjectKey, meta.ObjectKey)
		assert.Equal(object0.Checksum, meta.Checksum)
	}

	// Case 2: the delete is idempotent - deleting an already deleted entry does nothing and
	// records nothing
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.DeleteStorageObject(ctx, object0.ID)
		},
	))
	assert.Len(deleteEvents(), 1)

	// Case 3: deleting an entry which never existed is likewise a silent no-op
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.DeleteStorageObject(ctx, ulid.Make().String())
		},
	))
	assert.Len(deleteEvents(), 1)

	// Case 4: once the entry is gone, the same content can be recorded again as a new object
	var object4 models.StorageObject
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			object4, err = dbClient.DefineNewStorageObject(ctx, db.NewStorageObjectParameter{
				ObjectKey: unitTestStoreKey(),
				Size:      object0.Size,
				MIMEType:  object0.MIMEType,
				Checksum:  object0.Checksum,
			})
			return err
		},
	))
	assert.NotEqual(object0.ID, object4.ID)
	assert.Equal(object0.Checksum, object4.Checksum)

	// Case 5: deleting one entry leaves the others alone
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			readBack, err := dbClient.GetStorageObject(ctx, sibling.ID)
			if err != nil {
				return err
			}
			assert.Equal(sibling.ObjectKey, readBack.ObjectKey)
			return nil
		},
	))
}

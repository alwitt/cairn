package db_test

import (
	"context"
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

// defineUnitTestArtifact define an artifact with a unique name in a workspace. Its first
// version, its HEAD, is on the given storage object.
func defineUnitTestArtifact(
	ctx context.Context, t *testing.T, persistence db.Client, workspaceID, objectID string,
) models.Artifact {
	return defineUnitTestArtifactWith(ctx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspaceID,
		Name:        fmt.Sprintf("ut-artifact-%s", ulid.Make().String()),
		ObjectID:    objectID,
	})
}

// defineUnitTestArtifactVersion define a version of an artifact on a storage object
func defineUnitTestArtifactVersion(
	ctx context.Context, t *testing.T, persistence db.Client, artifactID, objectID string,
) models.ArtifactVersion {
	assert := assert.New(t)

	var version models.ArtifactVersion
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			version, err = dbClient.DefineNewArtifactVersion(ctx, db.NewArtifactVersionParameter{
				ArtifactID: artifactID, ObjectID: objectID,
			})
			return err
		},
	))

	return version
}

// getUnitTestArtifactVersion fetch an artifact version, returning the fetch error
func getUnitTestArtifactVersion(
	ctx context.Context, persistence db.Client, versionID string,
) (models.ArtifactVersion, error) {
	var version models.ArtifactVersion
	err := persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			version, err = dbClient.GetArtifactVersion(ctx, versionID)
			return err
		},
	)
	return version, err
}

// listUnitTestArtifactVersionIDs list artifact versions, returning their IDs in listing order
func listUnitTestArtifactVersionIDs(
	ctx context.Context,
	t *testing.T,
	persistence db.Client,
	list func(ctx context.Context, dbClient db.Database) ([]models.ArtifactVersion, error),
) []string {
	assert := assert.New(t)

	ids := []string{}
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			versions, err := list(ctx, dbClient)
			if err != nil {
				return err
			}
			for _, version := range versions {
				ids = append(ids, version.ID)
			}
			return nil
		},
	))

	return ids
}

// listUnitTestStorageObjectIDs list storage objects, returning their IDs in listing order
func listUnitTestStorageObjectIDs(
	ctx context.Context, t *testing.T, persistence db.Client, filters db.StorageObjectQueryFilter,
) []string {
	assert := assert.New(t)

	ids := []string{}
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			objects, err := dbClient.ListStorageObjects(ctx, filters)
			if err != nil {
				return err
			}
			for _, object := range objects {
				ids = append(ids, object.ID)
			}
			return nil
		},
	))

	return ids
}

// deleteUnitTestArtifact delete an artifact
func deleteUnitTestArtifact(
	ctx context.Context, t *testing.T, persistence db.Client, artifactID string,
) {
	assert := assert.New(t)
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.DeleteArtifact(ctx, artifactID)
		},
	))
}

// deleteUnitTestMissingStorageObject delete the entry of a storage object whose bytes are gone,
// and check that the entry was there to remove
func deleteUnitTestMissingStorageObject(
	ctx context.Context, t *testing.T, persistence db.Client, objectID string,
) {
	assert := assert.New(t)
	removed := false
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			removed, err = dbClient.DeleteMissingStorageObject(ctx, objectID)
			return err
		},
	))
	assert.True(removed, "storage object %s should have been removed", objectID)
}

func TestArtifactVersionDefineNewArtifactVersion(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	workspace0 := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	workspace1 := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-1")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact0 := defineUnitTestArtifact(utCtx, t, persistence, workspace0.ID, object0.ID)
	artifact1 := defineUnitTestArtifact(utCtx, t, persistence, workspace1.ID, object0.ID)

	// Case 0: define a version, and read it back
	version0 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object0.ID)
	assert.NotEmpty(version0.ID)
	assert.Equal(artifact0.ID, version0.ArtifactID)
	if assert.NotNil(version0.ObjectID) {
		assert.Equal(object0.ID, *version0.ObjectID)
	}
	{
		readBack, err := getUnitTestArtifactVersion(utCtx, persistence, version0.ID)
		assert.Nil(err)
		assert.Equal(version0.ID, readBack.ID)
		assert.Equal(artifact0.ID, readBack.ArtifactID)
		if assert.NotNil(readBack.ObjectID) {
			assert.Equal(object0.ID, *readBack.ObjectID)
		}
	}

	// Case 1: a second version of the same artifact. IDs come out in creation order.
	version1 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object1.ID)
	assert.Less(version0.ID, version1.ID)

	// Case 2: one object backs versions of two artifacts in different workspaces
	version2 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact1.ID, object0.ID)
	if assert.NotNil(version2.ObjectID) {
		assert.Equal(object0.ID, *version2.ObjectID)
	}

	// Case 3: an unknown artifact or object is a NotFoundError
	for name, params := range map[string]db.NewArtifactVersionParameter{
		"unknown artifact": {ArtifactID: ulid.Make().String(), ObjectID: object0.ID},
		"unknown object":   {ArtifactID: artifact0.ID, ObjectID: ulid.Make().String()},
	} {
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.DefineNewArtifactVersion(ctx, params)
				return err
			},
		)
		assert.NotNil(err, name)
		var notFound goutils.NotFoundError
		assert.True(errors.As(err, &notFound), "%s: expected NotFoundError, got %T", name, err)
	}

	// Case 4: a new version must have an object
	for name, params := range map[string]db.NewArtifactVersionParameter{
		"no object":   {ArtifactID: artifact0.ID},
		"no artifact": {ObjectID: object0.ID},
	} {
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.DefineNewArtifactVersion(ctx, params)
				return err
			},
		)
		assert.NotNil(err, name)
		if name == "no object" {
			var validationErr goutils.ValidationError
			assert.True(
				errors.As(err, &validationErr), "%s: expected ValidationError, got %T", name, err,
			)
		}
	}

	// Case 5: only the successful definitions are stored and audited, next to each artifact's
	// first version
	allVersions := listUnitTestArtifactVersionIDs(
		utCtx, t, persistence,
		func(ctx context.Context, dbClient db.Database) ([]models.ArtifactVersion, error) {
			return dbClient.ListArtifactVersions(ctx, db.ArtifactVersionQueryFilter{})
		},
	)
	assert.Equal(
		[]string{
			artifact0.CurrentVersionID,
			artifact1.CurrentVersionID,
			version0.ID,
			version1.ID,
			version2.ID,
		},
		allVersions,
	)

	// Case 6: a defined version is not HEAD; the artifact still points at its first version
	assert.Equal(
		artifact0.CurrentVersionID,
		readUnitTestArtifact(utCtx, t, persistence, artifact0.ID).CurrentVersionID,
	)

	events := listUnitTestSystemEvents(
		utCtx, t, persistence, models.SystemEventTypeNewArtifactVersion,
	)
	assert.Len(events, 5)
	expected := map[string]struct {
		workspace models.Workspace
		artifact  models.Artifact
		objectID  string
	}{
		artifact0.CurrentVersionID: {workspace: workspace0, artifact: artifact0, objectID: object0.ID},
		artifact1.CurrentVersionID: {workspace: workspace1, artifact: artifact1, objectID: object0.ID},
		version0.ID:                {workspace: workspace0, artifact: artifact0, objectID: object0.ID},
		version1.ID:                {workspace: workspace0, artifact: artifact0, objectID: object1.ID},
		version2.ID:                {workspace: workspace1, artifact: artifact1, objectID: object0.ID},
	}
	for _, event := range events {
		parsed, err := event.ParseMetadata(validate)
		assert.Nil(err)
		meta, ok := parsed.(models.SystemEventNewArtifactVersion)
		assert.True(ok, "expected SystemEventNewArtifactVersion, got %T", parsed)
		want, ok := expected[meta.VersionID]
		assert.True(ok, "unexpected version %s in event", meta.VersionID)
		assert.Equal(want.workspace.ID, meta.WorkspaceID)
		assert.Equal(want.artifact.ID, meta.ArtifactID)
		assert.Equal(want.artifact.Name, meta.ArtifactName)
		assert.Equal(want.objectID, meta.ObjectID)
	}
}

func TestArtifactVersionGetArtifactVersion(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	object := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object.ID)
	version := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact.ID, object.ID)

	// Case 0: fetch by ID
	readBack, err := getUnitTestArtifactVersion(utCtx, persistence, version.ID)
	assert.Nil(err)
	assert.Equal(version.ID, readBack.ID)
	assert.Equal(artifact.ID, readBack.ArtifactID)

	// Case 1: an unknown ID is a NotFoundError
	_, err = getUnitTestArtifactVersion(utCtx, persistence, ulid.Make().String())
	assert.NotNil(err)
	var notFound goutils.NotFoundError
	assert.True(errors.As(err, &notFound), "expected NotFoundError, got %T", err)
}

func TestArtifactVersionListArtifactVersions(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	// helper: list versions with a filter
	listVersions := func(filters db.ArtifactVersionQueryFilter) []string {
		return listUnitTestArtifactVersionIDs(
			utCtx, t, persistence,
			func(ctx context.Context, dbClient db.Database) ([]models.ArtifactVersion, error) {
				return dbClient.ListArtifactVersions(ctx, filters)
			},
		)
	}
	// helper: list one artifact's versions with a filter
	listVersionsOf := func(artifactID string, filters db.ArtifactVersionQueryFilter) []string {
		return listUnitTestArtifactVersionIDs(
			utCtx, t, persistence,
			func(ctx context.Context, dbClient db.Database) ([]models.ArtifactVersion, error) {
				return dbClient.ListVersionsOfArtifact(ctx, artifactID, filters)
			},
		)
	}
	intPtr := func(v int) *int { return &v }

	// Case 0: nothing to list yet
	assert.Empty(listVersions(db.ArtifactVersionQueryFilter{}))

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	// each artifact's first version is on its own object, apart from the objects the object
	// filters below look for
	base := defineUnitTestStorageObject(utCtx, t, persistence)
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact0 := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, base.ID)
	artifact1 := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, base.ID)
	first0 := artifact0.CurrentVersionID
	first1 := artifact1.CurrentVersionID

	version0 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object0.ID)
	version1 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object1.ID)
	version2 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object0.ID)
	version3 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact1.ID, object1.ID)

	// Case 1: no filter lists everything, oldest first
	assert.Equal(
		[]string{first0, first1, version0.ID, version1.ID, version2.ID, version3.ID},
		listVersions(db.ArtifactVersionQueryFilter{}),
	)

	// Case 2: by artifact
	assert.Equal(
		[]string{first0, version0.ID, version1.ID, version2.ID},
		listVersions(db.ArtifactVersionQueryFilter{ArtifactID: &artifact0.ID}),
	)
	unknownArtifact := ulid.Make().String()
	assert.Empty(listVersions(db.ArtifactVersionQueryFilter{ArtifactID: &unknownArtifact}))

	// Case 3: by ID
	assert.Equal(
		[]string{version0.ID, version3.ID},
		listVersions(db.ArtifactVersionQueryFilter{TargetIDs: []string{version3.ID, version0.ID}}),
	)

	// Case 4: by object
	assert.Equal(
		[]string{version0.ID, version2.ID},
		listVersions(db.ArtifactVersionQueryFilter{ObjectIDs: []string{object0.ID}}),
	)

	// Case 5: filters combine
	assert.Equal(
		[]string{version3.ID},
		listVersions(db.ArtifactVersionQueryFilter{
			ArtifactID: &artifact1.ID, ObjectIDs: []string{object1.ID},
		}),
	)
	assert.Empty(listVersions(db.ArtifactVersionQueryFilter{
		ArtifactID: &artifact1.ID, ObjectIDs: []string{object0.ID},
	}))

	// Case 6: limit and offset
	assert.Equal(
		[]string{first1, version0.ID},
		listVersions(db.ArtifactVersionQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{
				Limit: intPtr(2), Offset: intPtr(1),
			},
		}),
	)

	// Case 7: an invalid limit or offset is a ValidationError
	for name, filters := range map[string]db.ArtifactVersionQueryFilter{
		"zero limit": {CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{
			Limit: intPtr(0),
		}},
		"negative offset": {CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{
			Offset: intPtr(-1),
		}},
	} {
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.ListArtifactVersions(ctx, filters)
				return err
			},
		)
		assert.NotNil(err, name)
		var validationErr goutils.ValidationError
		assert.True(
			errors.As(err, &validationErr), "%s: expected ValidationError, got %T", name, err,
		)
	}

	// Case 8: ListVersionsOfArtifact lists only that artifact's versions, even when the filter
	// passed in names another artifact
	assert.Equal(
		[]string{first1, version3.ID},
		listVersionsOf(artifact1.ID, db.ArtifactVersionQueryFilter{ArtifactID: &artifact0.ID}),
	)

	// Case 9: ListVersionsOfArtifact still applies the other filters and the limit
	assert.Equal(
		[]string{version0.ID},
		listVersionsOf(artifact0.ID, db.ArtifactVersionQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: intPtr(1)},
			ObjectIDs:                  []string{object0.ID},
		}),
	)
	assert.Empty(listVersionsOf(unknownArtifact, db.ArtifactVersionQueryFilter{}))

	// Case 10: by whether the version has its object. object1's bytes are lost, so version1 and
	// version3 have no object.
	deleteUnitTestMissingStorageObject(utCtx, t, persistence, object1.ID)
	assert.Equal(
		[]string{version1.ID, version3.ID},
		listVersions(db.ArtifactVersionQueryFilter{ObjectState: models.HeadObjectStateMissing}),
	)
	assert.Equal(
		[]string{first0, first1, version0.ID, version2.ID},
		listVersions(db.ArtifactVersionQueryFilter{ObjectState: models.HeadObjectStatePresent}),
	)
	assert.Equal(
		[]string{first0, first1, version0.ID, version1.ID, version2.ID, version3.ID},
		listVersions(db.ArtifactVersionQueryFilter{ObjectState: models.HeadObjectStateAny}),
	)
	assert.Equal(
		[]string{version1.ID},
		listVersionsOf(artifact0.ID, db.ArtifactVersionQueryFilter{
			ObjectState: models.HeadObjectStateMissing,
		}),
	)

	// Case 11: an unknown state is a ValidationError
	{
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.ListArtifactVersions(ctx, db.ArtifactVersionQueryFilter{
					ObjectState: models.HeadObjectStateENUM("LOST"),
				})
				return err
			},
		)
		assert.NotNil(err)
		var validationErr goutils.ValidationError
		assert.True(errors.As(err, &validationErr), "expected ValidationError, got %T", err)
	}
}

// assertUnitTestVersionObject check that a version read with its storage object reports the
// given object
func assertUnitTestVersionObject(
	t *testing.T, version models.ArtifactVersionWithObject, object models.StorageObject,
) {
	assert := assert.New(t)
	if assert.NotNil(version.ObjectID, "version %s should have an object", version.ID) {
		assert.Equal(object.ID, *version.ObjectID)
	}
	if assert.NotNil(version.Object, "version %s should report its object", version.ID) {
		assert.Equal(object.ID, version.Object.ID)
		assert.Equal(object.ObjectKey, version.Object.ObjectKey)
		assert.Equal(object.Size, version.Object.Size)
		assert.Equal(object.MIMEType, version.Object.MIMEType)
		assert.Equal(object.Checksum, version.Object.Checksum)
	}
}

func TestArtifactVersionGetArtifactVersionWithObject(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	// helper: fetch a version with its storage object
	getVersion := func(versionID string) (models.ArtifactVersionWithObject, error) {
		var version models.ArtifactVersionWithObject
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				version, err = dbClient.GetArtifactVersionWithObject(ctx, versionID)
				return err
			},
		)
		return version, err
	}

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object0.ID)
	version := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact.ID, object1.ID)

	// Case 0: fetch a version with its object
	{
		readBack, err := getVersion(version.ID)
		assert.Nil(err)
		assert.Equal(version.ID, readBack.ID)
		assert.Equal(artifact.ID, readBack.ArtifactID)
		assertUnitTestVersionObject(t, readBack, object1)
	}

	// Case 1: a version whose bytes were lost is still returned, with no object
	deleteUnitTestMissingStorageObject(utCtx, t, persistence, object1.ID)
	{
		readBack, err := getVersion(version.ID)
		assert.Nil(err)
		assert.Equal(version.ID, readBack.ID)
		assert.Equal(artifact.ID, readBack.ArtifactID)
		assert.Nil(readBack.ObjectID)
		assert.Nil(readBack.Object)
	}

	// Case 2: the other version of the artifact keeps its object
	{
		readBack, err := getVersion(artifact.CurrentVersionID)
		assert.Nil(err)
		assertUnitTestVersionObject(t, readBack, object0)
	}

	// Case 3: an unknown ID is a NotFoundError
	{
		_, err := getVersion(ulid.Make().String())
		assert.NotNil(err)
		var notFound goutils.NotFoundError
		assert.True(errors.As(err, &notFound), "expected NotFoundError, got %T", err)
	}
}

func TestArtifactVersionListArtifactVersionsWithObject(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	// helper: list versions with their storage objects
	listVersions := func(
		filters db.ArtifactVersionQueryFilter,
	) ([]models.ArtifactVersionWithObject, error) {
		var versions []models.ArtifactVersionWithObject
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				versions, err = dbClient.ListArtifactVersionsWithObject(ctx, filters)
				return err
			},
		)
		return versions, err
	}
	// helper: list versions with their storage objects, returning their IDs in listing order
	listVersionIDs := func(filters db.ArtifactVersionQueryFilter) []string {
		versions, err := listVersions(filters)
		assert.Nil(err)
		ids := []string{}
		for _, version := range versions {
			ids = append(ids, version.ID)
		}
		return ids
	}
	intPtr := func(v int) *int { return &v }

	// Case 0: nothing to list yet
	assert.Empty(listVersionIDs(db.ArtifactVersionQueryFilter{}))

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact0 := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object0.ID)
	artifact1 := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object0.ID)
	first0 := artifact0.CurrentVersionID
	first1 := artifact1.CurrentVersionID

	version0 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object1.ID)
	version1 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object0.ID)
	version2 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact1.ID, object1.ID)

	// Case 1: each version comes with its object, oldest first
	{
		versions, err := listVersions(db.ArtifactVersionQueryFilter{ArtifactID: &artifact0.ID})
		assert.Nil(err)
		if assert.Len(versions, 3) {
			assert.Equal(first0, versions[0].ID)
			assertUnitTestVersionObject(t, versions[0], object0)
			assert.Equal(version0.ID, versions[1].ID)
			assertUnitTestVersionObject(t, versions[1], object1)
			assert.Equal(version1.ID, versions[2].ID)
			assertUnitTestVersionObject(t, versions[2], object0)
		}
	}

	// Case 2: no filter lists everything, oldest first
	assert.Equal(
		[]string{first0, first1, version0.ID, version1.ID, version2.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{}),
	)

	// Case 3: the other filters, limit and offset apply as in ListArtifactVersions
	assert.Equal(
		[]string{version0.ID, version2.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{ObjectIDs: []string{object1.ID}}),
	)
	assert.Equal(
		[]string{version0.ID, version1.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{
				Limit: intPtr(2), Offset: intPtr(1),
			},
			ArtifactID: &artifact0.ID,
		}),
	)

	// Case 3b: by the checksum of the version's object, across artifacts, or within one
	assert.Equal(
		[]string{version0.ID, version2.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{Checksums: []string{object1.Checksum}}),
	)
	assert.Equal(
		[]string{first0, first1, version0.ID, version1.ID, version2.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{
			Checksums: []string{object0.Checksum, object1.Checksum},
		}),
	)
	assert.Equal(
		[]string{first0, version1.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{
			ArtifactID: &artifact0.ID, Checksums: []string{object0.Checksum},
		}),
	)
	assert.Equal(
		[]string{version2.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{
			ArtifactID: &artifact1.ID, Checksums: []string{object1.Checksum},
		}),
	)
	{
		// A checksum no storage object has lists nothing - and returns an empty slice, not nil
		versions, err := listVersions(db.ArtifactVersionQueryFilter{
			Checksums: []string{unitTestChecksum()},
		})
		assert.Nil(err)
		assert.NotNil(versions)
		assert.Empty(versions)
	}

	// Case 4: versions whose bytes were lost are listed with no object
	deleteUnitTestMissingStorageObject(utCtx, t, persistence, object1.ID)
	{
		versions, err := listVersions(db.ArtifactVersionQueryFilter{ArtifactID: &artifact0.ID})
		assert.Nil(err)
		if assert.Len(versions, 3) {
			assertUnitTestVersionObject(t, versions[0], object0)
			assert.Equal(version0.ID, versions[1].ID)
			assert.Nil(versions[1].ObjectID)
			assert.Nil(versions[1].Object)
			assertUnitTestVersionObject(t, versions[2], object0)
		}
	}

	// Case 5: by whether the version has its object
	assert.Equal(
		[]string{version0.ID, version2.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{ObjectState: models.HeadObjectStateMissing}),
	)
	assert.Equal(
		[]string{first0, first1, version1.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{ObjectState: models.HeadObjectStatePresent}),
	)

	// Case 5b: a version whose bytes were lost has no object, so no checksum matches it
	assert.Empty(
		listVersionIDs(db.ArtifactVersionQueryFilter{Checksums: []string{object1.Checksum}}),
	)
	assert.Equal(
		[]string{first0, first1, version1.ID},
		listVersionIDs(db.ArtifactVersionQueryFilter{
			Checksums: []string{object0.Checksum, object1.Checksum},
		}),
	)

	// Case 6: an invalid filter is a ValidationError
	{
		badFilters := map[string]db.ArtifactVersionQueryFilter{
			"zero limit": {
				CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: intPtr(0)},
			},
			"checksum not base64": {
				Checksums: []string{object0.Checksum, "not-a-checksum"},
			},
		}
		for reason, filters := range badFilters {
			_, err := listVersions(filters)
			assert.NotNil(err, "%s should be rejected", reason)
			var validationErr goutils.ValidationError
			assert.True(
				errors.As(err, &validationErr), "%s: expected ValidationError, got %T", reason, err,
			)
		}
	}
}

func TestArtifactVersionCascadeDelete(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	// helper: check whether a version still exists
	versionExists := func(versionID string) bool {
		_, err := getUnitTestArtifactVersion(utCtx, persistence, versionID)
		if err == nil {
			return true
		}
		var notFound goutils.NotFoundError
		assert.True(errors.As(err, &notFound), "expected NotFoundError, got %T", err)
		return false
	}
	// helper: check whether a storage object still exists
	objectExists := func(objectID string) bool {
		return len(listUnitTestStorageObjectIDs(
			utCtx, t, persistence, db.StorageObjectQueryFilter{TargetIDs: []string{objectID}},
		)) == 1
	}

	workspace0 := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	workspace1 := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-1")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact0 := defineUnitTestArtifact(utCtx, t, persistence, workspace0.ID, object0.ID)
	artifact1 := defineUnitTestArtifact(utCtx, t, persistence, workspace0.ID, object0.ID)
	artifact2 := defineUnitTestArtifact(utCtx, t, persistence, workspace1.ID, object1.ID)

	// Case 0 also covers the artifact's HEAD: the version the artifact points at goes too
	head0 := artifact0.CurrentVersionID
	version0 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object0.ID)
	version1 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object0.ID)
	version2 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact1.ID, object0.ID)
	version3 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact2.ID, object1.ID)

	// Case 0: deleting an artifact deletes its versions. Other artifacts' versions and the
	// object stay.
	deleteUnitTestArtifact(utCtx, t, persistence, artifact0.ID)
	assert.False(versionExists(head0))
	assert.False(versionExists(version0.ID))
	assert.False(versionExists(version1.ID))
	assert.True(versionExists(version2.ID))
	assert.True(versionExists(version3.ID))
	assert.True(objectExists(object0.ID))

	// Case 1: deleting a workspace deletes its artifacts' versions too, through the artifacts
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.DeleteWorkspace(ctx, workspace1.ID)
		},
	))
	assert.False(versionExists(version3.ID))
	assert.True(versionExists(version2.ID))
	assert.True(objectExists(object1.ID))
}

func TestArtifactVersionDeleteStorageObjectInUse(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	// helper: list the unused storage objects
	listUnused := func() []string {
		return listUnitTestStorageObjectIDs(
			utCtx, t, persistence, db.StorageObjectQueryFilter{UnusedOnly: true},
		)
	}
	// helper: list the recorded storage object delete events
	deleteEvents := func() []models.SystemEventAudit {
		return listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeDeleteStorageObject,
		)
	}

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	object2 := defineUnitTestStorageObject(utCtx, t, persistence)

	// Case 0: with no versions, every object is unused
	assert.Equal([]string{object0.ID, object1.ID, object2.ID}, listUnused())

	// each artifact's first version uses one object
	artifact0 := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object0.ID)
	defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object1.ID)
	version0, err := getUnitTestArtifactVersion(utCtx, persistence, artifact0.CurrentVersionID)
	assert.Nil(err)

	// Case 1: an object a version points at is not listed as unused
	assert.Equal([]string{object2.ID}, listUnused())

	// Case 2: UnusedOnly combines with the other filters
	assert.Empty(listUnitTestStorageObjectIDs(
		utCtx, t, persistence,
		db.StorageObjectQueryFilter{UnusedOnly: true, Checksums: []string{object0.Checksum}},
	))

	// Case 3: the routine delete refuses an object a version uses
	err = persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.DeleteStorageObject(ctx, object0.ID)
		},
	)
	assert.NotNil(err)
	var inUse models.StorageObjectInUseError
	assert.True(errors.As(err, &inUse), "expected StorageObjectInUseError, got %T", err)
	var consistencyErr goutils.ConsistencyError
	assert.True(errors.As(err, &consistencyErr), "expected ConsistencyError, got %T", err)

	// the object and the version are untouched, and nothing was recorded
	assert.Equal(
		[]string{object0.ID},
		listUnitTestStorageObjectIDs(
			utCtx, t, persistence, db.StorageObjectQueryFilter{TargetIDs: []string{object0.ID}},
		),
	)
	{
		readBack, err := getUnitTestArtifactVersion(utCtx, persistence, version0.ID)
		assert.Nil(err)
		if assert.NotNil(readBack.ObjectID) {
			assert.Equal(object0.ID, *readBack.ObjectID)
		}
	}
	assert.Empty(deleteEvents())

	// Case 4: once the artifact is deleted, the object is unused and the delete succeeds
	deleteUnitTestArtifact(utCtx, t, persistence, artifact0.ID)
	assert.Equal([]string{object0.ID, object2.ID}, listUnused())
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.DeleteStorageObject(ctx, object0.ID)
		},
	))
	assert.Equal([]string{object2.ID}, listUnused())
	assert.Len(deleteEvents(), 1)
}

func TestArtifactVersionDeleteMissingStorageObject(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	// helper: delete a storage object whose bytes are gone, and report whether it was removed
	deleteMissing := func(objectID string) (bool, error) {
		removed := false
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				removed, err = dbClient.DeleteMissingStorageObject(ctx, objectID)
				return err
			},
		)
		return removed, err
	}
	// helper: list the recorded missing storage object delete events
	missingEvents := func() []models.SystemEventAudit {
		return listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeDeleteMissingStorageObject,
		)
	}
	// helper: parse a missing storage object delete event
	parseMissingEvent := func(
		event models.SystemEventAudit,
	) models.SystemEventDeleteMissingStorageObject {
		parsed, err := event.ParseMetadata(validate)
		assert.Nil(err)
		meta, ok := parsed.(models.SystemEventDeleteMissingStorageObject)
		assert.True(ok, "expected SystemEventDeleteMissingStorageObject, got %T", parsed)
		return meta
	}

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "ut-ws-0")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	object2 := defineUnitTestStorageObject(utCtx, t, persistence)

	// object0 backs both artifacts' HEADs; object1 backs a version which is not HEAD
	artifact0 := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object0.ID)
	version0 := models.ArtifactVersion{ID: artifact0.CurrentVersionID}
	version1 := defineUnitTestArtifactVersion(utCtx, t, persistence, artifact0.ID, object1.ID)
	artifact1 := defineUnitTestArtifact(utCtx, t, persistence, workspace.ID, object0.ID)
	version2 := models.ArtifactVersion{ID: artifact1.CurrentVersionID}

	// Case 0: delete an object versions still use
	{
		removed, err := deleteMissing(object0.ID)
		assert.Nil(err)
		assert.True(removed)
	}

	// the object entry is gone
	assert.Empty(listUnitTestStorageObjectIDs(
		utCtx, t, persistence, db.StorageObjectQueryFilter{TargetIDs: []string{object0.ID}},
	))

	// the versions which used it stay, with no object
	for _, versionID := range []string{version0.ID, version2.ID} {
		readBack, err := getUnitTestArtifactVersion(utCtx, persistence, versionID)
		assert.Nil(err)
		assert.Nil(readBack.ObjectID, "version %s should have no object", versionID)
	}

	// a version on another object is untouched
	{
		readBack, err := getUnitTestArtifactVersion(utCtx, persistence, version1.ID)
		assert.Nil(err)
		if assert.NotNil(readBack.ObjectID) {
			assert.Equal(object1.ID, *readBack.ObjectID)
		}
	}

	// Case 1: the event lists the emptied versions, and the routine delete event is not used
	{
		events := missingEvents()
		assert.Len(events, 1)
		meta := parseMissingEvent(events[0])
		assert.Equal(object0.ID, meta.ObjectID)
		assert.Equal(object0.ObjectKey, meta.ObjectKey)
		assert.Equal(object0.Checksum, meta.Checksum)
		assert.Equal([]string{version0.ID, version2.ID}, meta.VersionIDs)
	}
	assert.Empty(listUnitTestSystemEvents(
		utCtx, t, persistence, models.SystemEventTypeDeleteStorageObject,
	))

	// Case 2: the delete is idempotent, and says nothing was removed
	{
		removed, err := deleteMissing(object0.ID)
		assert.Nil(err)
		assert.False(removed)
	}
	assert.Len(missingEvents(), 1)

	// Case 3: an object no version uses can be deleted the same way, with an empty list
	{
		removed, err := deleteMissing(object2.ID)
		assert.Nil(err)
		assert.True(removed)
	}
	{
		events := missingEvents()
		assert.Len(events, 2)
		for _, event := range events {
			meta := parseMissingEvent(event)
			if meta.ObjectID == object2.ID {
				assert.Empty(meta.VersionIDs)
			}
		}
	}

	// Case 4: an artifact whose versions lost their object can still be deleted, and its
	// versions go with it
	deleteUnitTestArtifact(utCtx, t, persistence, artifact1.ID)
	_, err := getUnitTestArtifactVersion(utCtx, persistence, version2.ID)
	var notFound goutils.NotFoundError
	assert.True(errors.As(err, &notFound), "expected NotFoundError, got %T", err)
}

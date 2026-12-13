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
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
)

// defineUnitTestWorkspace define a parent workspace for artifacts to hang off of
func defineUnitTestWorkspace(
	ctx context.Context, t *testing.T, persistence db.Client, name string,
) models.Workspace {
	assert := assert.New(t)

	var workspace models.Workspace
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			workspace, err = dbClient.DefineNewWorkspace(ctx, db.NewWorkspaceParameter{
				Name: name, AppName: fmt.Sprintf("ut-app-%s", ulid.Make().String()),
			})
			return err
		},
	))

	return workspace
}

// defineUnitTestArtifactWith define an artifact with the given parameters, which must succeed
func defineUnitTestArtifactWith(
	ctx context.Context, t *testing.T, persistence db.Client, params db.NewArtifactParameter,
) models.Artifact {
	assert := assert.New(t)

	var artifact models.Artifact
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			artifact, err = dbClient.DefineNewArtifact(ctx, params)
			return err
		},
	))

	return artifact
}

// readUnitTestArtifact fetch an artifact, which must exist
func readUnitTestArtifact(
	ctx context.Context, t *testing.T, persistence db.Client, artifactID string,
) models.Artifact {
	assert := assert.New(t)

	var artifact models.Artifact
	assert.Nil(persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			artifact, err = dbClient.GetArtifact(ctx, artifactID)
			return err
		},
	))

	return artifact
}

// readUnitTestArtifactWithHead fetch an artifact with its HEAD, returning the fetch error
func readUnitTestArtifactWithHead(
	ctx context.Context, persistence db.Client, artifactID string,
) (models.ArtifactWithHead, error) {
	var artifact models.ArtifactWithHead
	err := persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			artifact, err = dbClient.GetArtifactWithHead(ctx, artifactID)
			return err
		},
	)
	return artifact, err
}

// readUnitTestArtifactByNameWithHead read an artifact by name with its HEAD, returning the read
// error
func readUnitTestArtifactByNameWithHead(
	ctx context.Context, persistence db.Client, workspaceID, name string,
) (models.ArtifactWithHead, error) {
	var artifact models.ArtifactWithHead
	err := persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			var err error
			artifact, err = dbClient.GetArtifactByNameWithHead(ctx, workspaceID, name)
			return err
		},
	)
	return artifact, err
}

// updateUnitTestArtifactObject add a version of an artifact and move HEAD to it, returning the
// update error
func updateUnitTestArtifactObject(
	ctx context.Context,
	persistence db.Client,
	artifactID string,
	objectID string,
	expectedRevision *int64,
) error {
	return persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.UpdateArtifactObject(ctx, artifactID, objectID, expectedRevision)
		},
	)
}

// moveUnitTestArtifactHead move an artifact's HEAD, returning the move error
func moveUnitTestArtifactHead(
	ctx context.Context,
	persistence db.Client,
	artifactID string,
	versionID string,
	expectedRevision *int64,
) error {
	return persistence.UseDatabaseInTransaction(
		ctx, func(ctx context.Context, dbClient db.Database) error {
			return dbClient.MoveArtifactHead(ctx, artifactID, versionID, expectedRevision)
		},
	)
}

// unitTestVersionsOf list the version IDs of one artifact, oldest first
func unitTestVersionsOf(
	ctx context.Context, t *testing.T, persistence db.Client, artifactID string,
) []string {
	return listUnitTestArtifactVersionIDs(
		ctx, t, persistence,
		func(ctx context.Context, dbClient db.Database) ([]models.ArtifactVersion, error) {
			return dbClient.ListVersionsOfArtifact(ctx, artifactID, db.ArtifactVersionQueryFilter{})
		},
	)
}

// parseUnitTestEvent parse an audit event's metadata into its typed structure
func parseUnitTestEvent[T any](
	t *testing.T, validate *validator.Validate, event models.SystemEventAudit,
) T {
	parsed, err := event.ParseMetadata(validate)
	assert.Nil(t, err)
	meta, ok := parsed.(T)
	assert.True(t, ok, "expected %T, got %T", *new(T), parsed)
	return meta
}

// assertUnitTestErrorType check that an error is, or wraps, an error of type T
func assertUnitTestErrorType[T error](t *testing.T, err error, reason string) {
	var target T
	assert.True(
		t, errors.As(err, &target), "%s: expected %T, got %T (%v)", reason, target, err, err,
	)
}

// int64Ptr make a pointer to an int64 value
func int64Ptr(v int64) *int64 { return &v }

// intPtrOf make a pointer to an int value
func intPtrOf(v int) *int { return &v }

func TestArtifactDefineNewArtifact(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-define-parent")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)

	// helper: define an artifact, returning the define error
	tryDefine := func(params db.NewArtifactParameter) error {
		return persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.DefineNewArtifact(ctx, params)
				return err
			},
		)
	}

	// Case 0: define an artifact. It starts at revision 1, with a first version as HEAD.
	description := "unit test artifact description"
	artifact0 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID,
		Name:        "unit-test-artifact-0",
		Description: &description,
		ObjectID:    object0.ID,
	})
	assert.NotEmpty(artifact0.ID)
	assert.Equal(workspace.ID, artifact0.WorkspaceID)
	assert.Equal("unit-test-artifact-0", artifact0.Name)
	if assert.NotNil(artifact0.Description) {
		assert.Equal(description, *artifact0.Description)
	}
	assert.NotEmpty(artifact0.CurrentVersionID)
	assert.Equal(int64(1), artifact0.Revision)
	assert.Nil(artifact0.MaxVersions)

	// the stored entry matches, HEAD included
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact0.ID)
		assert.Equal(artifact0.CurrentVersionID, readBack.CurrentVersionID)
		assert.Equal(int64(1), readBack.Revision)
	}

	// the first version is the only version, on the given object
	assert.Equal(
		[]string{artifact0.CurrentVersionID},
		unitTestVersionsOf(utCtx, t, persistence, artifact0.ID),
	)
	{
		version, err := getUnitTestArtifactVersion(utCtx, persistence, artifact0.CurrentVersionID)
		assert.Nil(err)
		assert.Equal(artifact0.ID, version.ArtifactID)
		if assert.NotNil(version.ObjectID) {
			assert.Equal(object0.ID, *version.ObjectID)
		}
	}

	// Case 1: the define records a new artifact event and a new version event
	{
		events := listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeNewArtifact,
		)
		assert.Len(events, 1)
		meta := parseUnitTestEvent[models.SystemEventNewArtifact](t, validate, events[0])
		assert.Equal(workspace.ID, meta.WorkspaceID)
		assert.Equal(artifact0.ID, meta.ArtifactID)
		assert.Equal(artifact0.Name, meta.ArtifactName)
		assert.Equal(object0.ObjectKey, meta.ObjectKey)
		assert.Equal(object0.MIMEType, meta.MIMEType)
		assert.Equal(object0.Size, meta.Size)
		assert.Equal(artifact0.CurrentVersionID, meta.VersionID)
		assert.Equal(object0.ID, meta.ObjectID)

		events = listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeNewArtifactVersion,
		)
		assert.Len(events, 1)
		versionMeta := parseUnitTestEvent[models.SystemEventNewArtifactVersion](
			t, validate, events[0],
		)
		assert.Equal(artifact0.CurrentVersionID, versionMeta.VersionID)
		assert.Equal(object0.ID, versionMeta.ObjectID)
	}

	// Case 2: a version limit given at creation is stored
	artifact2 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID,
		Name:        "unit-test-artifact-2",
		ObjectID:    object0.ID,
		MaxVersions: intPtrOf(3),
	})
	if assert.NotNil(artifact2.MaxVersions) {
		assert.Equal(3, *artifact2.MaxVersions)
	}
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact2.ID)
		if assert.NotNil(readBack.MaxVersions) {
			assert.Equal(3, *readBack.MaxVersions)
		}
	}

	// Case 3: the same object backs a second artifact; its first version points at it too
	{
		version, err := getUnitTestArtifactVersion(utCtx, persistence, artifact2.CurrentVersionID)
		assert.Nil(err)
		if assert.NotNil(version.ObjectID) {
			assert.Equal(object0.ID, *version.ObjectID)
		}
	}

	// Case 4: a storage object which does not exist is a NotFoundError
	{
		err := tryDefine(db.NewArtifactParameter{
			WorkspaceID: workspace.ID,
			Name:        "unit-test-artifact-no-object",
			ObjectID:    ulid.Make().String(),
		})
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown object")
	}

	// Case 5: bad parameters are a ValidationError
	{
		badParams := map[string]db.NewArtifactParameter{
			"missing object ID": {
				WorkspaceID: workspace.ID, Name: "unit-test-artifact-no-object-id",
			},
			"missing workspace ID": {
				Name: "unit-test-artifact-no-workspace", ObjectID: object0.ID,
			},
			"zero version limit": {
				WorkspaceID: workspace.ID,
				Name:        "unit-test-artifact-zero-limit",
				ObjectID:    object0.ID,
				MaxVersions: intPtrOf(0),
			},
		}
		for _, badName := range []string{"", "has space", "has/slash", "has.dot"} {
			badParams[fmt.Sprintf("name '%s'", badName)] = db.NewArtifactParameter{
				WorkspaceID: workspace.ID, Name: badName, ObjectID: object0.ID,
			}
		}
		for reason, params := range badParams {
			err := tryDefine(params)
			assert.NotNil(err, "%s should be rejected", reason)
			assertUnitTestErrorType[goutils.ValidationError](t, err, reason)
		}
	}

	// Case 6: a name already taken in the workspace is refused
	assert.NotNil(tryDefine(db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: artifact0.Name, ObjectID: object0.ID,
	}))

	// Case 7: an artifact can't hang off a workspace which does not exist - the parent
	// association is a foreign key
	assert.NotNil(tryDefine(db.NewArtifactParameter{
		WorkspaceID: uuid.NewString(), Name: "unit-test-artifact-orphan", ObjectID: object0.ID,
	}))

	// Case 8: only the successful definitions were stored and audited
	assert.Len(listUnitTestSystemEvents(
		utCtx, t, persistence, models.SystemEventTypeNewArtifact,
	), 2)
	assert.Len(listUnitTestSystemEvents(
		utCtx, t, persistence, models.SystemEventTypeNewArtifactVersion,
	), 2)
	assert.Len(listUnitTestArtifactVersionIDs(
		utCtx, t, persistence,
		func(ctx context.Context, dbClient db.Database) ([]models.ArtifactVersion, error) {
			return dbClient.ListArtifactVersions(ctx, db.ArtifactVersionQueryFilter{})
		},
	), 2)
}

func TestArtifactGetArtifact(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-get-artifact-parent")
	otherWorkspace := defineUnitTestWorkspace(
		utCtx, t, persistence, "unit-test-get-artifact-other-parent",
	)
	object := defineUnitTestStorageObject(utCtx, t, persistence)

	// the same artifact name in two different workspaces, so a name lookup which ignored the
	// workspace would be ambiguous
	artifact0 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-shared-name", ObjectID: object.ID,
	})
	artifact1 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: otherWorkspace.ID, Name: "unit-test-shared-name", ObjectID: object.ID,
	})

	// Case 0: fetch by ID
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact0.ID)
		assert.Equal(artifact0.ID, readBack.ID)
		assert.Equal(workspace.ID, readBack.WorkspaceID)
		assert.Equal(artifact0.CurrentVersionID, readBack.CurrentVersionID)
	}

	// Case 1: fetch by (workspace, name) - backs the MCP layer's name -> ID resolution
	// (DESIGN §3). The shared name resolves to a different entry in each workspace.
	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(ctx context.Context, dbClient db.Database) error {
			readBack, err := dbClient.GetArtifactByName(ctx, workspace.ID, "unit-test-shared-name")
			if err != nil {
				return err
			}
			assert.Equal(artifact0.ID, readBack.ID)

			readBack, err = dbClient.GetArtifactByName(
				ctx, otherWorkspace.ID, "unit-test-shared-name",
			)
			if err != nil {
				return err
			}
			assert.Equal(artifact1.ID, readBack.ID)
			return nil
		},
	))

	// Case 2: an unknown ID, an unknown name, and a name which exists only under another
	// workspace are all a NotFoundError
	thirdWorkspace := defineUnitTestWorkspace(
		utCtx, t, persistence, "unit-test-get-artifact-third-parent",
	)
	for reason, fetch := range map[string]func(ctx context.Context, dbClient db.Database) error{
		"unknown ID": func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.GetArtifact(ctx, ulid.Make().String())
			return err
		},
		"unknown name": func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.GetArtifactByName(ctx, workspace.ID, "unit-test-no-such-artifact")
			return err
		},
		"name in another workspace": func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.GetArtifactByName(ctx, thirdWorkspace.ID, "unit-test-shared-name")
			return err
		},
	} {
		err := persistence.UseDatabaseInTransaction(utCtx, fetch)
		assert.NotNil(err, reason)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, reason)
	}

	// Case 3: reading an artifact records no audit event - only the two NEW_ARTIFACT from the
	// setup were ever written
	assert.Len(listUnitTestSystemEvents(
		utCtx, t, persistence, models.SystemEventTypeNewArtifact,
	), 2)
}

func TestArtifactGetArtifactWithHead(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-head-parent")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-head-artifact", ObjectID: object0.ID,
	})

	// Every case reads by ID and by name; both reads return the same result
	readBoth := func() (models.ArtifactWithHead, error) {
		byID, err := readUnitTestArtifactWithHead(utCtx, persistence, artifact.ID)
		if err != nil {
			return byID, err
		}
		byName, err := readUnitTestArtifactByNameWithHead(
			utCtx, persistence, workspace.ID, artifact.Name,
		)
		assert.Nil(err)
		assert.Equal(byID, byName)
		return byID, nil
	}

	// Case 0: the artifact comes with its HEAD version and the HEAD's object
	{
		readBack, err := readBoth()
		assert.Nil(err)
		assert.Equal(models.HeadObjectStatePresent, readBack.HeadObjectState())
		assert.Equal(artifact.ID, readBack.ID)
		assert.Equal(artifact.Name, readBack.Name)
		assert.Equal(artifact.CurrentVersionID, readBack.Head.ID)
		assert.Equal(artifact.ID, readBack.Head.ArtifactID)
		if assert.NotNil(readBack.Head.ObjectID) {
			assert.Equal(object0.ID, *readBack.Head.ObjectID)
		}
		if assert.NotNil(readBack.HeadObject) {
			assert.Equal(object0.ID, readBack.HeadObject.ID)
			assert.Equal(object0.ObjectKey, readBack.HeadObject.ObjectKey)
			assert.Equal(object0.Checksum, readBack.HeadObject.Checksum)
			assert.Equal(object0.MIMEType, readBack.HeadObject.MIMEType)
			assert.Equal(object0.Size, readBack.HeadObject.Size)
		}
	}

	// Case 1: after an update, the read follows HEAD to the new version and object
	assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifact.ID, object1.ID, nil))
	updated := readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
	{
		readBack, err := readBoth()
		assert.Nil(err)
		assert.Equal(updated.CurrentVersionID, readBack.Head.ID)
		assert.Equal(int64(2), readBack.Revision)
		if assert.NotNil(readBack.HeadObject) {
			assert.Equal(object1.ID, readBack.HeadObject.ID)
		}
	}

	// Case 2: once the HEAD's bytes are lost, HEAD is still there but has no object
	deleteUnitTestMissingStorageObject(utCtx, t, persistence, object1.ID)
	{
		readBack, err := readBoth()
		assert.Nil(err)
		assert.Equal(updated.CurrentVersionID, readBack.Head.ID)
		assert.Nil(readBack.Head.ObjectID)
		assert.Nil(readBack.HeadObject)
		assert.Equal(models.HeadObjectStateMissing, readBack.HeadObjectState())
	}

	// Case 3: an unknown ID, an unknown name, or a name in another workspace is a NotFoundError
	{
		_, err := readUnitTestArtifactWithHead(utCtx, persistence, ulid.Make().String())
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown ID")
	}
	{
		_, err := readUnitTestArtifactByNameWithHead(
			utCtx, persistence, workspace.ID, "unit-test-head-unknown",
		)
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown name")
	}
	{
		other := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-head-other")
		_, err := readUnitTestArtifactByNameWithHead(utCtx, persistence, other.ID, artifact.Name)
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "name in another workspace")
	}
}

func TestArtifactUpdateName(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-rename-parent")
	object := defineUnitTestStorageObject(utCtx, t, persistence)

	// helper: define an artifact under the parent workspace
	defineArtifact := func(name string) models.Artifact {
		return defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
			WorkspaceID: workspace.ID, Name: name, ObjectID: object.ID,
		})
	}
	// helper: rename an artifact, returning the rename error
	rename := func(artifactID, newName string) error {
		return persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				return dbClient.UpdateArtifactName(ctx, artifactID, newName)
			},
		)
	}
	// helper: list the recorded artifact rename events
	renameEvents := func() []models.SystemEventAudit {
		return listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeRenameArtifact,
		)
	}

	artifact0 := defineArtifact("unit-test-original-artifact")

	// Case 0: rename the artifact
	assert.Nil(rename(artifact0.ID, "unit-test-renamed-artifact"))
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact0.ID)
		assert.Equal("unit-test-renamed-artifact", readBack.Name)
		// a rename is not a content change: HEAD and the revision are untouched (DESIGN §7.5.2)
		assert.Equal(artifact0.CurrentVersionID, readBack.CurrentVersionID)
		assert.Equal(artifact0.Revision, readBack.Revision)
	}

	// Case 1: the rename event captured both the old and the new name, plus the parent
	{
		events := renameEvents()
		assert.Len(events, 1)
		meta := parseUnitTestEvent[models.SystemEventRenameArtifact](t, validate, events[0])
		assert.Equal(workspace.ID, meta.WorkspaceID)
		assert.Equal(artifact0.ID, meta.ArtifactID)
		assert.Equal("unit-test-original-artifact", meta.OldArtifactName)
		assert.Equal("unit-test-renamed-artifact", meta.NewArtifactName)
	}

	// Case 2: the old name is free to be reused within the same workspace
	artifact2 := defineArtifact("unit-test-original-artifact")

	// Case 3: renaming onto a name already taken in the workspace fails, and records no event
	assert.NotNil(rename(artifact0.ID, artifact2.Name))
	assert.Len(renameEvents(), 1)

	// Case 4: an invalid new name is rejected before the update, and records no event
	{
		err := rename(artifact0.ID, "not a valid name")
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.ValidationError](t, err, "invalid name")
		assert.Len(renameEvents(), 1)
		assert.Equal(
			"unit-test-renamed-artifact",
			readUnitTestArtifact(utCtx, t, persistence, artifact0.ID).Name,
		)
	}

	// Case 5: renaming an unknown artifact surfaces a NotFoundError
	{
		err := rename(ulid.Make().String(), "unit-test-orphan-rename")
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown artifact")
		assert.Len(renameEvents(), 1)
	}
}

func TestArtifactUpdateDescription(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-describe-parent")
	object := defineUnitTestStorageObject(utCtx, t, persistence)

	originalDescription := "unit test original artifact description"
	artifact0 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID,
		Name:        "unit-test-described-artifact",
		Description: &originalDescription,
		ObjectID:    object.ID,
	})

	// helper: change the artifact's description, returning the update error
	describe := func(artifactID string, description *string) error {
		return persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				return dbClient.UpdateArtifactDescription(ctx, artifactID, description)
			},
		)
	}

	// Case 0: change the description
	newDescription := "unit test new artifact description"
	assert.Nil(describe(artifact0.ID, &newDescription))
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact0.ID).Description
		if assert.NotNil(readBack) {
			assert.Equal(newDescription, *readBack)
		}
	}

	// Case 1: a nil description clears the column
	assert.Nil(describe(artifact0.ID, nil))
	assert.Nil(readUnitTestArtifact(utCtx, t, persistence, artifact0.ID).Description)

	// Case 2: a description change is not a content change: HEAD and the revision are
	// untouched (DESIGN §7.5.2)
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact0.ID)
		assert.Equal(artifact0.CurrentVersionID, readBack.CurrentVersionID)
		assert.Equal(artifact0.Revision, readBack.Revision)
	}

	// Case 3: describing an unknown artifact surfaces a NotFoundError
	{
		err := describe(ulid.Make().String(), &newDescription)
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown artifact")
	}

	// Case 4: a description change is not an audited event, so only the setup's events were
	// ever recorded
	{
		var events []models.SystemEventAudit
		assert.Nil(persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				events, err = dbClient.ListSystemEvents(ctx, db.SystemEventQueryFilter{})
				return err
			},
		))
		eventTypes := []models.SystemEventTypeENUM{}
		for _, event := range events {
			eventTypes = append(eventTypes, event.EventType)
		}
		assert.ElementsMatch(
			[]models.SystemEventTypeENUM{
				models.SystemEventTypeNewWorkspace,
				models.SystemEventTypeNewStorageObject,
				models.SystemEventTypeNewArtifact,
				models.SystemEventTypeNewArtifactVersion,
			},
			eventTypes,
		)
	}
}

func TestArtifactUpdateObject(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-update-parent")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-updated-artifact", ObjectID: object0.ID,
	})
	version0 := artifact.CurrentVersionID

	// helper: list the recorded HEAD move events
	moveEvents := func() []models.SystemEventAudit {
		return listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeMoveArtifactHead,
		)
	}
	// helper: the object a version points at
	objectOf := func(versionID string) string {
		version, err := getUnitTestArtifactVersion(utCtx, persistence, versionID)
		assert.Nil(err)
		if assert.NotNil(version.ObjectID) {
			return *version.ObjectID
		}
		return ""
	}

	// Case 0: an update adds a version on the new object, moves HEAD to it, and raises the
	// revision by one
	assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifact.ID, object1.ID, nil))
	updated := readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
	version1 := updated.CurrentVersionID
	assert.NotEqual(version0, version1)
	assert.Equal(int64(2), updated.Revision)
	assert.Equal([]string{version0, version1}, unitTestVersionsOf(utCtx, t, persistence, artifact.ID))
	assert.Equal(object1.ID, objectOf(version1))
	// the previous version is kept, unchanged
	assert.Equal(object0.ID, objectOf(version0))

	// Case 1: the update records a new version event and a HEAD move event
	{
		events := listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeNewArtifactVersion,
		)
		assert.Len(events, 2)

		moves := moveEvents()
		assert.Len(moves, 1)
		meta := parseUnitTestEvent[models.SystemEventMoveArtifactHead](t, validate, moves[0])
		assert.Equal(workspace.ID, meta.WorkspaceID)
		assert.Equal(artifact.ID, meta.ArtifactID)
		assert.Equal(artifact.Name, meta.ArtifactName)
		assert.Equal(version0, meta.OldVersionID)
		assert.Equal(version1, meta.NewVersionID)
		assert.Equal(int64(1), meta.OldRevision)
		assert.Equal(int64(2), meta.NewRevision)
	}

	// Case 2: an update on the object HEAD already uses still adds a version
	assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifact.ID, object1.ID, nil))
	updated = readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
	version2 := updated.CurrentVersionID
	assert.NotEqual(version1, version2)
	assert.Equal(int64(3), updated.Revision)
	assert.Equal(object1.ID, objectOf(version2))

	// Case 3: an update can go back to an object an older version uses
	assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifact.ID, object0.ID, nil))
	updated = readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
	assert.Equal(int64(4), updated.Revision)
	assert.Equal(object0.ID, objectOf(updated.CurrentVersionID))
	assert.Len(unitTestVersionsOf(utCtx, t, persistence, artifact.ID), 4)

	// Case 4: an unknown artifact or object is a NotFoundError, and a missing object ID is a
	// ValidationError. None of them change anything.
	for reason, check := range map[string]func(err error){
		"unknown artifact": func(err error) {
			assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown artifact")
		},
		"unknown object": func(err error) {
			assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown object")
		},
		"no object": func(err error) {
			assertUnitTestErrorType[goutils.ValidationError](t, err, "no object")
		},
	} {
		artifactID, objectID := artifact.ID, object1.ID
		switch reason {
		case "unknown artifact":
			artifactID = ulid.Make().String()
		case "unknown object":
			objectID = ulid.Make().String()
		case "no object":
			objectID = ""
		}
		err := updateUnitTestArtifactObject(utCtx, persistence, artifactID, objectID, nil)
		assert.NotNil(err, reason)
		check(err)
	}
	assert.Equal(int64(4), readUnitTestArtifact(utCtx, t, persistence, artifact.ID).Revision)
	assert.Len(unitTestVersionsOf(utCtx, t, persistence, artifact.ID), 4)
	assert.Len(moveEvents(), 3)
}

func TestArtifactUpdateObjectExpectedRevision(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-cas-parent")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-cas-artifact", ObjectID: object0.ID,
	})

	// helper: count the HEAD move events
	moveCount := func() int {
		return len(listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeMoveArtifactHead,
		))
	}

	// Case 0: an update guarded by the current revision goes through
	assert.Nil(updateUnitTestArtifactObject(
		utCtx, persistence, artifact.ID, object1.ID, int64Ptr(1),
	))
	assert.Equal(int64(2), readUnitTestArtifact(utCtx, t, persistence, artifact.ID).Revision)

	// Case 1: an update guarded by a revision the artifact has moved past is a conflict. It
	// leaves no new version behind, and records nothing.
	for _, expected := range []int64{1, 5} {
		err := updateUnitTestArtifactObject(
			utCtx, persistence, artifact.ID, object0.ID, int64Ptr(expected),
		)
		reason := fmt.Sprintf("expected revision %d", expected)
		assert.NotNil(err, reason)
		assertUnitTestErrorType[models.ArtifactRevisionConflictError](t, err, reason)
		assertUnitTestErrorType[goutils.ConsistencyError](t, err, reason)
	}
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
		assert.Equal(int64(2), readBack.Revision)
		assert.Len(unitTestVersionsOf(utCtx, t, persistence, artifact.ID), 2)
		assert.Equal(1, moveCount())
	}

	// Case 2: an expected revision below 1 is a ValidationError
	for _, expected := range []int64{0, -1} {
		err := updateUnitTestArtifactObject(
			utCtx, persistence, artifact.ID, object0.ID, int64Ptr(expected),
		)
		reason := fmt.Sprintf("expected revision %d", expected)
		assert.NotNil(err, reason)
		assertUnitTestErrorType[goutils.ValidationError](t, err, reason)
	}

	// Case 3: guarded by the new current revision, the next update goes through
	assert.Nil(updateUnitTestArtifactObject(
		utCtx, persistence, artifact.ID, object0.ID, int64Ptr(2),
	))
	assert.Equal(int64(3), readUnitTestArtifact(utCtx, t, persistence, artifact.ID).Revision)
	assert.Len(unitTestVersionsOf(utCtx, t, persistence, artifact.ID), 3)
	assert.Equal(2, moveCount())
}

func TestArtifactMoveArtifactHead(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-move-parent")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-moved-artifact", ObjectID: object0.ID,
	})
	other := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-other-artifact", ObjectID: object0.ID,
	})
	version0 := artifact.CurrentVersionID
	assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifact.ID, object1.ID, nil))
	version1 := readUnitTestArtifact(utCtx, t, persistence, artifact.ID).CurrentVersionID

	// helper: list the recorded HEAD move events of the artifact
	moveEvents := func() []models.SystemEventMoveArtifactHead {
		moves := []models.SystemEventMoveArtifactHead{}
		for _, event := range listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeMoveArtifactHead,
		) {
			moves = append(
				moves, parseUnitTestEvent[models.SystemEventMoveArtifactHead](t, validate, event),
			)
		}
		return moves
	}

	// Case 0: move HEAD back to the first version. The revision still goes up, and no version
	// is added.
	assert.Nil(moveUnitTestArtifactHead(utCtx, persistence, artifact.ID, version0, nil))
	{
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
		assert.Equal(version0, readBack.CurrentVersionID)
		assert.Equal(int64(3), readBack.Revision)
		assert.Equal(
			[]string{version0, version1}, unitTestVersionsOf(utCtx, t, persistence, artifact.ID),
		)

		moves := moveEvents()
		assert.Len(moves, 2)
		last := moves[len(moves)-1]
		assert.Equal(version1, last.OldVersionID)
		assert.Equal(version0, last.NewVersionID)
		assert.Equal(int64(2), last.OldRevision)
		assert.Equal(int64(3), last.NewRevision)
	}

	// Case 1: a move to the version already at HEAD is still a move
	assert.Nil(moveUnitTestArtifactHead(utCtx, persistence, artifact.ID, version0, nil))
	assert.Equal(int64(4), readUnitTestArtifact(utCtx, t, persistence, artifact.ID).Revision)

	// Case 2: another artifact's version, an unknown version, and an unknown artifact are all a
	// NotFoundError
	for reason, params := range map[string][2]string{
		"another artifact's version": {artifact.ID, other.CurrentVersionID},
		"unknown version":            {artifact.ID, ulid.Make().String()},
		"unknown artifact":           {ulid.Make().String(), version0},
	} {
		err := moveUnitTestArtifactHead(utCtx, persistence, params[0], params[1], nil)
		assert.NotNil(err, reason)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, reason)
	}

	// Case 3: the expected revision guards a move like it guards an update
	{
		err := moveUnitTestArtifactHead(utCtx, persistence, artifact.ID, version1, int64Ptr(3))
		assert.NotNil(err)
		assertUnitTestErrorType[models.ArtifactRevisionConflictError](t, err, "stale revision")

		err = moveUnitTestArtifactHead(utCtx, persistence, artifact.ID, version1, int64Ptr(0))
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.ValidationError](t, err, "revision 0")

		assert.Nil(moveUnitTestArtifactHead(utCtx, persistence, artifact.ID, version1, int64Ptr(4)))
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
		assert.Equal(version1, readBack.CurrentVersionID)
		assert.Equal(int64(5), readBack.Revision)
	}

	// Case 4: HEAD can move off a version whose bytes were lost, but not onto one
	deleteUnitTestMissingStorageObject(utCtx, t, persistence, object1.ID)
	assert.Nil(moveUnitTestArtifactHead(utCtx, persistence, artifact.ID, version0, nil))
	{
		err := moveUnitTestArtifactHead(utCtx, persistence, artifact.ID, version1, nil)
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.ConsistencyError](t, err, "lost content")
		readBack := readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
		assert.Equal(version0, readBack.CurrentVersionID)
		assert.Equal(int64(6), readBack.Revision)
	}

	// Case 5: the refused moves recorded nothing
	assert.Len(moveEvents(), 5)
}

func TestArtifactVersionLimit(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-limit-parent")
	objects := []models.StorageObject{}
	for range 4 {
		objects = append(objects, defineUnitTestStorageObject(utCtx, t, persistence))
	}

	// helper: change an artifact's version limit, returning the update error
	setLimit := func(artifactID string, maxVersions *int) error {
		return persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				return dbClient.UpdateArtifactVersionLimit(ctx, artifactID, maxVersions)
			},
		)
	}
	// helper: list the pruned version IDs recorded for an artifact, one list per prune
	pruneEvents := func(artifactID string) [][]string {
		prunes := [][]string{}
		for _, event := range listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypePruneArtifactVersions,
		) {
			meta := parseUnitTestEvent[models.SystemEventPruneArtifactVersions](t, validate, event)
			if meta.ArtifactID == artifactID {
				prunes = append(prunes, meta.VersionIDs)
			}
		}
		return prunes
	}
	// helper: list the recorded limit changes of an artifact
	limitEvents := func(artifactID string) []models.SystemEventUpdateArtifactVersionLimit {
		changes := []models.SystemEventUpdateArtifactVersionLimit{}
		for _, event := range listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeUpdateArtifactVersionLimit,
		) {
			meta := parseUnitTestEvent[models.SystemEventUpdateArtifactVersionLimit](
				t, validate, event,
			)
			if meta.ArtifactID == artifactID {
				changes = append(changes, meta)
			}
		}
		return changes
	}
	// helper: update an artifact onto an object and return its new HEAD
	update := func(artifactID string, objectID string) string {
		assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifactID, objectID, nil))
		return readUnitTestArtifact(utCtx, t, persistence, artifactID).CurrentVersionID
	}

	// Case 0: a limit set at creation prunes the oldest versions as updates add more
	limited := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID,
		Name:        "unit-test-limited-artifact",
		ObjectID:    objects[0].ID,
		MaxVersions: intPtrOf(2),
	})
	limitedV0 := limited.CurrentVersionID
	limitedV1 := update(limited.ID, objects[1].ID)
	assert.Equal(
		[]string{limitedV0, limitedV1}, unitTestVersionsOf(utCtx, t, persistence, limited.ID),
	)
	assert.Empty(pruneEvents(limited.ID))

	limitedV2 := update(limited.ID, objects[2].ID)
	assert.Equal(
		[]string{limitedV1, limitedV2}, unitTestVersionsOf(utCtx, t, persistence, limited.ID),
	)
	assert.Equal([][]string{{limitedV0}}, pruneEvents(limited.ID))

	// the pruned version's object stays, for the reaper
	assert.Equal(
		[]string{objects[0].ID},
		listUnitTestStorageObjectIDs(
			utCtx, t, persistence, db.StorageObjectQueryFilter{TargetIDs: []string{objects[0].ID}},
		),
	)

	// Case 1: no limit keeps every version
	unlimited := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-unlimited-artifact", ObjectID: objects[0].ID,
	})
	unlimitedV0 := unlimited.CurrentVersionID
	unlimitedV1 := update(unlimited.ID, objects[1].ID)
	unlimitedV2 := update(unlimited.ID, objects[2].ID)
	unlimitedV3 := update(unlimited.ID, objects[3].ID)
	assert.Equal(
		[]string{unlimitedV0, unlimitedV1, unlimitedV2, unlimitedV3},
		unitTestVersionsOf(utCtx, t, persistence, unlimited.ID),
	)
	assert.Empty(pruneEvents(unlimited.ID))

	// Case 2: raising the limit prunes nothing, and records the change
	assert.Nil(setLimit(unlimited.ID, intPtrOf(10)))
	assert.Len(unitTestVersionsOf(utCtx, t, persistence, unlimited.ID), 4)
	{
		changes := limitEvents(unlimited.ID)
		assert.Len(changes, 1)
		assert.Nil(changes[0].OldMaxVersions)
		if assert.NotNil(changes[0].NewMaxVersions) {
			assert.Equal(10, *changes[0].NewMaxVersions)
		}
	}

	// Case 3: setting the same limit again changes nothing and records nothing
	assert.Nil(setLimit(unlimited.ID, intPtrOf(10)))
	assert.Len(limitEvents(unlimited.ID), 1)

	// Case 4: with HEAD moved back to the oldest version, lowering the limit prunes at once,
	// oldest first, but never HEAD
	assert.Nil(moveUnitTestArtifactHead(utCtx, persistence, unlimited.ID, unlimitedV0, nil))
	assert.Nil(setLimit(unlimited.ID, intPtrOf(2)))
	assert.Equal(
		[]string{unlimitedV0, unlimitedV3}, unitTestVersionsOf(utCtx, t, persistence, unlimited.ID),
	)
	assert.Equal(
		unlimitedV0, readUnitTestArtifact(utCtx, t, persistence, unlimited.ID).CurrentVersionID,
	)
	assert.Equal([][]string{{unlimitedV1, unlimitedV2}}, pruneEvents(unlimited.ID))
	{
		changes := limitEvents(unlimited.ID)
		assert.Len(changes, 2)
		if assert.NotNil(changes[1].OldMaxVersions) && assert.NotNil(changes[1].NewMaxVersions) {
			assert.Equal(10, *changes[1].OldMaxVersions)
			assert.Equal(2, *changes[1].NewMaxVersions)
		}
	}

	// Case 5: a limit of 1 keeps only HEAD, so a version defined next to HEAD is pruned at once
	assert.Nil(setLimit(unlimited.ID, intPtrOf(1)))
	assert.Equal([]string{unlimitedV0}, unitTestVersionsOf(utCtx, t, persistence, unlimited.ID))
	extra := defineUnitTestArtifactVersion(utCtx, t, persistence, unlimited.ID, objects[1].ID)
	assert.Equal([]string{unlimitedV0}, unitTestVersionsOf(utCtx, t, persistence, unlimited.ID))
	assert.Equal(
		[][]string{{unlimitedV1, unlimitedV2}, {unlimitedV3}, {extra.ID}},
		pruneEvents(unlimited.ID),
	)

	// Case 6: clearing the limit prunes nothing, and records the change
	assert.Nil(setLimit(unlimited.ID, nil))
	assert.Nil(readUnitTestArtifact(utCtx, t, persistence, unlimited.ID).MaxVersions)
	{
		changes := limitEvents(unlimited.ID)
		assert.Len(changes, 4)
		assert.Nil(changes[3].NewMaxVersions)
	}
	assert.Len(pruneEvents(unlimited.ID), 3)

	// Case 7: a limit below 1 is a ValidationError, and an unknown artifact a NotFoundError
	{
		err := setLimit(unlimited.ID, intPtrOf(0))
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.ValidationError](t, err, "zero limit")
		assert.Nil(readUnitTestArtifact(utCtx, t, persistence, unlimited.ID).MaxVersions)

		err = setLimit(ulid.Make().String(), intPtrOf(3))
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "unknown artifact")
	}
}

func TestArtifactDeleteArtifact(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)
	validate := getUnitTestValidator(t)

	workspace := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-delete-parent")
	object0 := defineUnitTestStorageObject(utCtx, t, persistence)
	object1 := defineUnitTestStorageObject(utCtx, t, persistence)
	artifact0 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-deleted-artifact", ObjectID: object0.ID,
	})
	assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifact0.ID, object1.ID, nil))
	versions0 := unitTestVersionsOf(utCtx, t, persistence, artifact0.ID)
	assert.Len(versions0, 2)
	artifact1 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace.ID, Name: "unit-test-kept-artifact", ObjectID: object0.ID,
	})

	// helper: delete an artifact, returning the delete error
	deleteArtifact := func(artifactID string) error {
		return persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				return dbClient.DeleteArtifact(ctx, artifactID)
			},
		)
	}
	// helper: list the recorded artifact delete events
	deleteEvents := func() []models.SystemEventAudit {
		return listUnitTestSystemEvents(
			utCtx, t, persistence, models.SystemEventTypeDeleteArtifact,
		)
	}

	// Case 0: delete an artifact. Its versions go with it.
	assert.Nil(deleteArtifact(artifact0.ID))
	{
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.GetArtifact(ctx, artifact0.ID)
				return err
			},
		)
		assert.NotNil(err)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "deleted artifact")
	}
	for _, versionID := range versions0 {
		_, err := getUnitTestArtifactVersion(utCtx, persistence, versionID)
		assertUnitTestErrorType[goutils.NotFoundError](t, err, "deleted artifact's version")
	}

	// Case 1: the other artifact, its version, and the storage objects all stay
	assert.Equal(
		[]string{artifact1.CurrentVersionID},
		unitTestVersionsOf(utCtx, t, persistence, artifact1.ID),
	)
	assert.Equal(
		[]string{object0.ID, object1.ID},
		listUnitTestStorageObjectIDs(utCtx, t, persistence, db.StorageObjectQueryFilter{}),
	)

	// Case 2: the delete event lists the deleted versions
	{
		events := deleteEvents()
		assert.Len(events, 1)
		meta := parseUnitTestEvent[models.SystemEventDeleteArtifact](t, validate, events[0])
		assert.Equal(workspace.ID, meta.WorkspaceID)
		assert.Equal(artifact0.ID, meta.ArtifactID)
		assert.Equal(artifact0.Name, meta.ArtifactName)
		assert.Equal(versions0, meta.VersionIDs)
		assert.Empty(meta.ObjectKey)
	}

	// Case 3: the delete is idempotent, and deleting an unknown artifact does nothing
	assert.Nil(deleteArtifact(artifact0.ID))
	assert.Nil(deleteArtifact(ulid.Make().String()))
	assert.Len(deleteEvents(), 1)
}

func TestArtifactListArtifacts(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	// helper: list artifacts, returning their IDs in listing order
	list := func(filters db.ArtifactQueryFilter) []string {
		ids := []string{}
		assert.Nil(persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				artifacts, err := dbClient.ListArtifacts(ctx, filters)
				if err != nil {
					return err
				}
				for _, artifact := range artifacts {
					ids = append(ids, artifact.ID)
				}
				return nil
			},
		))
		return ids
	}
	// helper: list artifacts with their HEADs
	listWithHead := func(filters db.ArtifactQueryFilter) []models.ArtifactWithHead {
		var artifacts []models.ArtifactWithHead
		assert.Nil(persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				artifacts, err = dbClient.ListArtifactsWithHead(ctx, filters)
				return err
			},
		))
		return artifacts
	}
	// helper: list one workspace's artifacts, returning their IDs in listing order
	listOf := func(workspaceID string, filters db.ArtifactQueryFilter) []string {
		ids := []string{}
		assert.Nil(persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				artifacts, err := dbClient.ListWorkspaceArtifacts(ctx, workspaceID, filters)
				if err != nil {
					return err
				}
				for _, artifact := range artifacts {
					ids = append(ids, artifact.ID)
				}
				return nil
			},
		))
		return ids
	}
	page := func(limit, offset int) db.CommonListEntryQueryFilter {
		return db.CommonListEntryQueryFilter{Limit: &limit, Offset: &offset}
	}

	// Case 0: nothing to list yet
	assert.Empty(list(db.ArtifactQueryFilter{}))
	assert.Empty(listWithHead(db.ArtifactQueryFilter{}))

	workspace0 := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-list-parent-0")
	workspace1 := defineUnitTestWorkspace(utCtx, t, persistence, "unit-test-list-parent-1")
	objectA := defineUnitTestStorageObject(utCtx, t, persistence)
	objectB := defineUnitTestStorageObject(utCtx, t, persistence)
	objectC := defineUnitTestStorageObject(utCtx, t, persistence)
	objectD := defineUnitTestStorageObject(utCtx, t, persistence)

	artifact0 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace0.ID, Name: "unit-test-list-artifact-0", ObjectID: objectA.ID,
	})
	artifact1 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace0.ID, Name: "unit-test-list-artifact-1", ObjectID: objectB.ID,
	})
	artifact2 := defineUnitTestArtifactWith(utCtx, t, persistence, db.NewArtifactParameter{
		WorkspaceID: workspace1.ID, Name: "unit-test-list-artifact-0", ObjectID: objectC.ID,
	})
	all := []string{artifact0.ID, artifact1.ID, artifact2.ID}

	// Case 1: no filter lists everything, oldest first
	assert.Equal(all, list(db.ArtifactQueryFilter{}))

	// Case 2: each filter, and the filters combined
	assert.Equal(
		[]string{artifact0.ID, artifact1.ID},
		list(db.ArtifactQueryFilter{WorkspaceID: &workspace0.ID}),
	)
	assert.Equal(
		[]string{artifact0.ID, artifact2.ID},
		list(db.ArtifactQueryFilter{TargetIDs: []string{artifact2.ID, artifact0.ID}}),
	)
	assert.Equal(
		[]string{artifact0.ID, artifact2.ID},
		list(db.ArtifactQueryFilter{TargetNames: []string{"unit-test-list-artifact-0"}}),
	)
	assert.Equal(
		[]string{artifact2.ID},
		list(db.ArtifactQueryFilter{
			WorkspaceID: &workspace1.ID, TargetNames: []string{"unit-test-list-artifact-0"},
		}),
	)

	// Case 3: limit and offset
	assert.Equal(
		[]string{artifact1.ID, artifact2.ID},
		list(db.ArtifactQueryFilter{CommonListEntryQueryFilter: page(2, 1)}),
	)

	// Case 4: an invalid limit or offset is a ValidationError, for both listings
	for name, filters := range map[string]db.ArtifactQueryFilter{
		"zero limit":      {CommonListEntryQueryFilter: page(0, 0)},
		"negative offset": {CommonListEntryQueryFilter: page(1, -1)},
	} {
		for listing, run := range map[string]func(ctx context.Context, dbClient db.Database) error{
			"plain": func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.ListArtifacts(ctx, filters)
				return err
			},
			"with HEAD": func(ctx context.Context, dbClient db.Database) error {
				_, err := dbClient.ListArtifactsWithHead(ctx, filters)
				return err
			},
		} {
			reason := fmt.Sprintf("%s, %s", name, listing)
			err := persistence.UseDatabaseInTransaction(utCtx, run)
			assert.NotNil(err, reason)
			assertUnitTestErrorType[goutils.ValidationError](t, err, reason)
		}
	}

	// Case 5: ListWorkspaceArtifacts lists only that workspace, whatever the filter names
	assert.Equal(
		[]string{artifact2.ID},
		listOf(workspace1.ID, db.ArtifactQueryFilter{WorkspaceID: &workspace0.ID}),
	)
	assert.Equal(
		[]string{artifact1.ID},
		listOf(workspace0.ID, db.ArtifactQueryFilter{CommonListEntryQueryFilter: page(1, 1)}),
	)

	// Case 6: filter by whether HEAD has its object. Before any loss, every HEAD has one.
	byHeadObject := func(state models.HeadObjectStateENUM) db.ArtifactQueryFilter {
		return db.ArtifactQueryFilter{HeadObjectState: state}
	}
	assert.Empty(list(byHeadObject(models.HeadObjectStateMissing)))
	assert.Equal(all, list(byHeadObject(models.HeadObjectStatePresent)))
	assert.Equal(all, list(byHeadObject(models.HeadObjectStateAny)))

	// Case 7: lose the bytes of a version which is not HEAD, and of a version which is. Only
	// the artifact whose HEAD lost its object is listed as missing it.
	assert.Nil(updateUnitTestArtifactObject(utCtx, persistence, artifact0.ID, objectD.ID, nil))
	for _, objectID := range []string{objectA.ID, objectB.ID} {
		deleteUnitTestMissingStorageObject(utCtx, t, persistence, objectID)
	}
	assert.Equal([]string{artifact1.ID}, list(byHeadObject(models.HeadObjectStateMissing)))
	assert.Equal(
		[]string{artifact0.ID, artifact2.ID}, list(byHeadObject(models.HeadObjectStatePresent)),
	)
	assert.Equal(all, list(byHeadObject(models.HeadObjectStateAny)))
	assert.Equal(all, list(db.ArtifactQueryFilter{}))
	assert.Empty(list(db.ArtifactQueryFilter{
		HeadObjectState: models.HeadObjectStateMissing, WorkspaceID: &workspace1.ID,
	}))

	// Case 8: an unknown state is a ValidationError, for both listings
	for listing, run := range map[string]func(ctx context.Context, dbClient db.Database) error{
		"plain": func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.ListArtifacts(ctx, byHeadObject("LOST"))
			return err
		},
		"with HEAD": func(ctx context.Context, dbClient db.Database) error {
			_, err := dbClient.ListArtifactsWithHead(ctx, byHeadObject("LOST"))
			return err
		},
	} {
		err := persistence.UseDatabaseInTransaction(utCtx, run)
		assert.NotNil(err, listing)
		assertUnitTestErrorType[goutils.ValidationError](t, err, listing)
	}

	// Case 9: the listing with HEADs takes the same filters, in the same order, and reports
	// each HEAD and its object, or no object where it was lost
	{
		artifacts := listWithHead(db.ArtifactQueryFilter{})
		ids := []string{}
		for _, artifact := range artifacts {
			ids = append(ids, artifact.ID)
		}
		assert.Equal(all, ids)

		expectedObjects := map[string]*string{
			artifact0.ID: &objectD.ID,
			artifact1.ID: nil,
			artifact2.ID: &objectC.ID,
		}
		for _, artifact := range artifacts {
			current := readUnitTestArtifact(utCtx, t, persistence, artifact.ID)
			assert.Equal(current.CurrentVersionID, artifact.Head.ID)
			assert.Equal(current.Revision, artifact.Revision)
			expected := expectedObjects[artifact.ID]
			if expected == nil {
				assert.Nil(artifact.Head.ObjectID, "artifact %s HEAD", artifact.ID)
				assert.Nil(artifact.HeadObject, "artifact %s HEAD object", artifact.ID)
			} else if assert.NotNil(artifact.HeadObject, "artifact %s HEAD object", artifact.ID) {
				assert.Equal(*expected, artifact.HeadObject.ID)
			}
		}

		missing := listWithHead(byHeadObject(models.HeadObjectStateMissing))
		if assert.Len(missing, 1) {
			assert.Equal(artifact1.ID, missing[0].ID)
			assert.Equal(models.HeadObjectStateMissing, missing[0].HeadObjectState())
		}

		present := listWithHead(byHeadObject(models.HeadObjectStatePresent))
		if assert.Len(present, 2) {
			assert.Equal(artifact0.ID, present[0].ID)
			assert.Equal(artifact2.ID, present[1].ID)
			for _, artifact := range present {
				assert.Equal(models.HeadObjectStatePresent, artifact.HeadObjectState())
			}
		}

		paged := listWithHead(db.ArtifactQueryFilter{
			WorkspaceID: &workspace0.ID, CommonListEntryQueryFilter: page(1, 1),
		})
		if assert.Len(paged, 1) {
			assert.Equal(artifact1.ID, paged[0].ID)
		}
	}
}

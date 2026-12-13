package artifact_test

import (
	"context"
	"fmt"
	"testing"

	mockdb "github.com/alwitt/cairn/mocks/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// RenameArtifact

// TestManagerRenameArtifact validates renaming, the read-back which turns the write into the
// returned entry, and that a rename never touches the object store.
func TestManagerRenameArtifact(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("renames and returns the updated entry", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "old-name")
		newName := "new-name"

		renamed := entry
		renamed.Name = newName

		mockDatabase := mockdb.NewDatabase(t)
		// The pre-read, which supplies the workspace that scopes the uniqueness check.
		mockDatabase.EXPECT().
			GetArtifact(mock.Anything, entry.ID).
			Return(entry.Artifact, nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactByName(mock.Anything, workspace.ID, newName).
			Return(models.Artifact{}, artifactNameFreeError(workspace.ID, newName)).
			Once()
		mockDatabase.EXPECT().UpdateArtifactName(mock.Anything, entry.ID, newName).Return(nil).Once()
		// The read-back, which returns the artifact with its HEAD.
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(renamed, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No object store expectations at all: the object key carries a random suffix rather
		// than the name, so a rename is a pure DB update (see DESIGN §2.2). Any call onto the
		// S3 mock would fail this case.
		got, err := manager.RenameArtifact(context.Background(), entry.ID, newName, nil)

		assert.Nil(err)
		// The returned entry is the read-back, so the caller sees the new name rather than
		// having to re-fetch.
		assert.Equal(renamed, got)
		assert.Equal(newName, got.Name)
		// The rename adds no version: the HEAD, and the object holding its bytes, stay as they
		// were.
		assert.Equal(entry.Head, got.Head)
		assert.Equal(entry.HeadObject, got.HeadObject)
	})

	t.Run("renames within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "old-name")
		newName := "in-session"

		renamed := entry
		renamed.Name = newName

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			GetArtifact(mock.Anything, entry.ID).
			Return(entry.Artifact, nil).
			Once()
		activeSession.EXPECT().
			GetArtifactByName(mock.Anything, workspace.ID, newName).
			Return(models.Artifact{}, artifactNameFreeError(workspace.ID, newName)).
			Once()
		activeSession.EXPECT().
			UpdateArtifactName(mock.Anything, entry.ID, newName).
			Return(nil).
			Once()
		activeSession.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(renamed, nil).
			Once()

		// No UseDatabaseInTransaction expectation: with an active session the manager must
		// reuse the caller's transaction, so the name check, the write, and its read-back all
		// stay inside the caller's unit of work - and the check sees the same snapshot the
		// write lands in.
		got, err := manager.RenameArtifact(
			context.Background(), entry.ID, newName, activeSession,
		)

		assert.Nil(err)
		assert.Equal(renamed, got)
	})

	t.Run("reports a name collision as a caller error", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "old-name")
		occupant := sampleArtifact(workspace, "taken")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifact(mock.Anything, entry.ID).
			Return(entry.Artifact, nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactByName(mock.Anything, workspace.ID, "taken").
			Return(occupant.Artifact, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No UpdateArtifactName expectation, and that is the whole point: the write is never
		// attempted, so the unique index never gets to answer with a raw constraint violation
		// naming `artifact_workspace_name`. The caller gets a BadInputError instead.
		got, err := manager.RenameArtifact(context.Background(), entry.ID, "taken", nil)

		assertBadInputError(assert, err)
		assert.Contains(err.Error(), "already has an artifact named 'taken'")
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("treats a rename to the current name as a no-op", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "same-name")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifact(mock.Anything, entry.ID).
			Return(entry.Artifact, nil).
			Once()
		// The lookup finds this very artifact. Comparing IDs is what separates that from a real
		// collision: the row the index would clash with is the row being renamed, so there is
		// nothing to clash with. Without the ID check this reports the artifact colliding with
		// itself.
		mockDatabase.EXPECT().
			GetArtifactByName(mock.Anything, workspace.ID, "same-name").
			Return(entry.Artifact, nil).
			Once()
		mockDatabase.EXPECT().
			UpdateArtifactName(mock.Anything, entry.ID, "same-name").
			Return(nil).
			Once()
		mockDatabase.EXPECT().GetArtifactWithHead(mock.Anything, entry.ID).Return(entry, nil).Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.RenameArtifact(context.Background(), entry.ID, "same-name", nil)

		assert.Nil(err)
		assert.Equal(entry, got)
	})

	t.Run("surfaces a failed name check rather than assuming the name is free", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "old-name")
		dbErr := fmt.Errorf("database is unreachable")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifact(mock.Anything, entry.ID).
			Return(entry.Artifact, nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactByName(mock.Anything, workspace.ID, "renamed").
			Return(models.Artifact{}, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// Only not-found means the name is free. Treating any failure that way would let a
		// database outage fall through to the constraint violation the check exists to replace,
		// so no UpdateArtifactName is expected here either.
		got, err := manager.RenameArtifact(context.Background(), entry.ID, "renamed", nil)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("surfaces a pre-read failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		dbErr := fmt.Errorf("artifact vanished")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifact(mock.Anything, artifactID).
			Return(models.Artifact{}, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// Without the parent workspace there is no uniqueness question to ask, so the call
		// stops here rather than renaming unchecked.
		got, err := manager.RenameArtifact(context.Background(), artifactID, "renamed", nil)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("surfaces a read back failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "old-name")
		dbErr := fmt.Errorf("artifact vanished")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifact(mock.Anything, entry.ID).
			Return(entry.Artifact, nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactByName(mock.Anything, workspace.ID, "renamed").
			Return(models.Artifact{}, artifactNameFreeError(workspace.ID, "renamed")).
			Once()
		mockDatabase.EXPECT().
			UpdateArtifactName(mock.Anything, entry.ID, "renamed").
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(models.ArtifactWithHead{}, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// The read-back is inside the transaction, so its failure fails the whole call rather
		// than returning a half-known entry.
		got, err := manager.RenameArtifact(context.Background(), entry.ID, "renamed", nil)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, got)
	})
}

// artifactNameFreeError build the not-found the persistence layer returns for a name no
// artifact holds - the answer that tells a rename its target name is available.
//
// Bare rather than wrapped, unlike the operator's `artifactNotFoundError`: the rename checks
// through the db client directly, inside the caller's transaction, so no manager layer sits
// between the two to add wrapping.
func artifactNameFreeError(workspaceID string, name string) error {
	return goutils.NewNotFoundError(
		fmt.Sprintf("artifact '%s/%s' does not exist", workspaceID, name), nil, true,
	)
}

// ======================================================================================
// UpdateArtifactDescription

// TestManagerUpdateArtifactDescription validates description changes, including clearing, and
// the read-back which turns the write into the returned entry.
func TestManagerUpdateArtifactDescription(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("updates and returns the updated entry", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "described")
		newDescription := "a freshly described artifact"

		updated := entry
		updated.Description = &newDescription

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactDescription(mock.Anything, entry.ID, &newDescription).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(updated, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No object store expectations: a description change is metadata only.
		got, err := manager.UpdateArtifactDescription(
			context.Background(), entry.ID, &newDescription, nil,
		)

		assert.Nil(err)
		assert.Equal(updated, got)
		assert.Equal(&newDescription, got.Description)
	})

	t.Run("clears the description when passed nil", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		existing := "a description about to be cleared"
		entry := sampleArtifact(workspace, "described")
		entry.Description = &existing

		cleared := entry
		cleared.Description = nil

		// A nil description is passed straight through rather than being treated as "no
		// change" - clearing is a legitimate update.
		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactDescription(mock.Anything, entry.ID, (*string)(nil)).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(cleared, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.UpdateArtifactDescription(context.Background(), entry.ID, nil, nil)

		assert.Nil(err)
		assert.Nil(got.Description)
	})

	t.Run("updates within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "described")
		newDescription := "in session"

		updated := entry
		updated.Description = &newDescription

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			UpdateArtifactDescription(mock.Anything, entry.ID, &newDescription).
			Return(nil).
			Once()
		activeSession.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(updated, nil).
			Once()

		// No UseDatabaseInTransaction expectation: the caller's transaction must be reused.
		got, err := manager.UpdateArtifactDescription(
			context.Background(), entry.ID, &newDescription, activeSession,
		)

		assert.Nil(err)
		assert.Equal(updated, got)
	})

	t.Run("surfaces an update failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		dbErr := fmt.Errorf("no such artifact")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactDescription(mock.Anything, artifactID, mock.Anything).
			Return(dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No GetArtifactWithHead expectation: the read-back is reached only after a successful
		// write.
		got, err := manager.UpdateArtifactDescription(context.Background(), artifactID, nil, nil)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("surfaces a read back failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		dbErr := fmt.Errorf("artifact vanished")
		newDescription := "a description"

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactDescription(mock.Anything, artifactID, &newDescription).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, artifactID).
			Return(models.ArtifactWithHead{}, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.UpdateArtifactDescription(
			context.Background(), artifactID, &newDescription, nil,
		)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, got)
	})
}

// ======================================================================================
// UpdateArtifactVersionLimit

// TestManagerUpdateArtifactVersionLimit validates setting and removing an artifact's version
// limit, and the read-back which turns the write into the returned entry.
func TestManagerUpdateArtifactVersionLimit(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("sets the limit and returns the updated entry", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "limited")
		maxVersions := 3

		updated := entry
		updated.MaxVersions = &maxVersions

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactVersionLimit(mock.Anything, entry.ID, &maxVersions).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(updated, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No object store expectations: a version limit change is metadata only.
		got, err := manager.UpdateArtifactVersionLimit(
			context.Background(), entry.ID, &maxVersions, nil,
		)

		assert.Nil(err)
		assert.Equal(updated, got)
		if assert.NotNil(got.MaxVersions) {
			assert.Equal(maxVersions, *got.MaxVersions)
		}
	})

	t.Run("removes the limit when passed nil", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		existing := 5
		entry := sampleArtifact(sampleWorkspace("test-workspace"), "limited")
		entry.MaxVersions = &existing

		unlimited := entry
		unlimited.MaxVersions = nil

		// A nil limit is passed straight through rather than being treated as "no change" -
		// removing the limit is a legitimate update.
		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactVersionLimit(mock.Anything, entry.ID, (*int)(nil)).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(unlimited, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.UpdateArtifactVersionLimit(context.Background(), entry.ID, nil, nil)

		assert.Nil(err)
		assert.Nil(got.MaxVersions)
	})

	t.Run("updates within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "in-session")
		maxVersions := 2

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			UpdateArtifactVersionLimit(mock.Anything, entry.ID, &maxVersions).
			Return(nil).
			Once()
		activeSession.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(entry, nil).
			Once()

		// No UseDatabaseInTransaction expectation: the caller's transaction must be reused.
		got, err := manager.UpdateArtifactVersionLimit(
			context.Background(), entry.ID, &maxVersions, activeSession,
		)

		assert.Nil(err)
		assert.Equal(entry, got)
	})

	t.Run("surfaces an invalid limit", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		maxVersions := 0
		refusal := goutils.NewValidationError("limit must be at least 1", nil, true)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactVersionLimit(mock.Anything, artifactID, &maxVersions).
			Return(refusal).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No GetArtifactWithHead expectation: the read-back is reached only after a successful
		// write.
		got, err := manager.UpdateArtifactVersionLimit(
			context.Background(), artifactID, &maxVersions, nil,
		)

		assertManagerPersistenceError(assert, err, refusal)
		assertManagerErrorOfKind[goutils.ValidationError](assert, err)
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("surfaces a read back failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		dbErr := fmt.Errorf("artifact vanished")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			UpdateArtifactVersionLimit(mock.Anything, artifactID, (*int)(nil)).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, artifactID).
			Return(models.ArtifactWithHead{}, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.UpdateArtifactVersionLimit(context.Background(), artifactID, nil, nil)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, got)
	})
}

// ======================================================================================
// MoveArtifactHead

// TestManagerMoveArtifactHead validates moving HEAD to an existing version, the read-back which
// turns the move into the returned entry, and that a refused move surfaces its kind.
func TestManagerMoveArtifactHead(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("moves HEAD and returns the updated entry", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "versioned")
		target := sampleVersion(entry)

		moved := entry
		moved.CurrentVersionID = target.ID
		moved.Revision = entry.Revision + 1
		moved.Head = target.ArtifactVersion
		moved.HeadObject = target.Object

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			MoveArtifactHead(mock.Anything, entry.ID, target.ID, (*int64)(nil)).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(moved, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No object store expectations: the version's object already exists.
		got, err := manager.MoveArtifactHead(context.Background(), entry.ID, target.ID, nil, nil)

		assert.Nil(err)
		assert.Equal(moved, got)
	})

	t.Run("passes the expected revision through", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "guarded")
		target := sampleVersion(entry)
		expectedRevision := int64(3)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			MoveArtifactHead(
				mock.Anything, entry.ID, target.ID,
				mock.MatchedBy(func(got *int64) bool {
					return got != nil && *got == expectedRevision
				}),
			).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(entry, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		_, err := manager.MoveArtifactHead(
			context.Background(), entry.ID, target.ID, &expectedRevision, nil,
		)

		assert.Nil(err)
	})

	t.Run("moves within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "in-session")
		target := sampleVersion(entry)

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			MoveArtifactHead(mock.Anything, entry.ID, target.ID, (*int64)(nil)).
			Return(nil).
			Once()
		activeSession.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(entry, nil).
			Once()

		// No UseDatabaseInTransaction expectation: the caller's transaction must be reused.
		got, err := manager.MoveArtifactHead(
			context.Background(), entry.ID, target.ID, nil, activeSession,
		)

		assert.Nil(err)
		assert.Equal(entry, got)
	})

	// arrangeRefusedMove arrange a move the persistence layer refuses with the given error
	arrangeRefusedMove := func(
		t *testing.T, mocks unitTestManagerMocks, artifactID, versionID string, refusal error,
	) {
		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			MoveArtifactHead(mock.Anything, artifactID, versionID, mock.Anything).
			Return(refusal).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()
	}

	t.Run("surfaces another artifact's version as not found", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		versionID := ulid.Make().String()
		refusal := goutils.NewNotFoundError("artifact has no such version", nil, true)
		arrangeRefusedMove(t, mocks, artifactID, versionID, refusal)

		// No GetArtifactWithHead expectation: the read-back is reached only after a move.
		got, err := manager.MoveArtifactHead(context.Background(), artifactID, versionID, nil, nil)

		assertManagerPersistenceError(assert, err, refusal)
		assertManagerErrorOfKind[goutils.NotFoundError](assert, err)
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("surfaces a version whose bytes were lost", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		versionID := ulid.Make().String()
		refusal := goutils.NewConsistencyError("version lost its bytes", nil, true)
		arrangeRefusedMove(t, mocks, artifactID, versionID, refusal)

		got, err := manager.MoveArtifactHead(context.Background(), artifactID, versionID, nil, nil)

		assertManagerPersistenceError(assert, err, refusal)
		assertManagerErrorOfKind[goutils.ConsistencyError](assert, err)
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("surfaces a revision conflict", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		versionID := ulid.Make().String()
		expectedRevision := int64(2)
		refusal := models.NewArtifactRevisionConflictError(
			"artifact is at revision 3, not 2", nil, true,
		)
		arrangeRefusedMove(t, mocks, artifactID, versionID, refusal)

		got, err := manager.MoveArtifactHead(
			context.Background(), artifactID, versionID, &expectedRevision, nil,
		)

		assertManagerPersistenceError(assert, err, refusal)
		assertManagerErrorOfKind[models.ArtifactRevisionConflictError](assert, err)
		assert.Equal(models.ArtifactWithHead{}, got)
	})

	t.Run("surfaces a read back failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		versionID := ulid.Make().String()
		dbErr := fmt.Errorf("artifact vanished")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			MoveArtifactHead(mock.Anything, artifactID, versionID, (*int64)(nil)).
			Return(nil).
			Once()
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, artifactID).
			Return(models.ArtifactWithHead{}, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.MoveArtifactHead(context.Background(), artifactID, versionID, nil, nil)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, got)
	})
}

// ======================================================================================
// DeleteArtifact

// TestManagerDeleteArtifact validates deletion, and that the objects the artifact's versions
// used are deliberately left in the store rather than removed here.
func TestManagerDeleteArtifact(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("deletes the entry without touching the object store", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "doomed")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().DeleteArtifact(mock.Anything, entry.ID).Return(nil).Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No object store expectations. The objects the artifact's versions used stay in the
		// store, together with their storage objects; only the maintenance sweep ever deletes a
		// final object (see DESIGN §4.1, §8.2.1). A DeleteObject call would fail this case.
		assert.Nil(manager.DeleteArtifact(context.Background(), entry.ID, nil))

		mocks.s3.AssertNotCalled(
			t, "DeleteObject", mock.Anything, unitTestBucket, entry.HeadObject.ObjectKey,
		)
	})

	t.Run("deletes within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		artifactID := ulid.Make().String()

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().DeleteArtifact(mock.Anything, artifactID).Return(nil).Once()

		// No UseDatabaseInTransaction expectation: the caller's transaction must be reused, so
		// a rollback there takes this delete with it.
		assert.Nil(manager.DeleteArtifact(context.Background(), artifactID, activeSession))
	})

	t.Run("treats an absent entry as a no-op", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()

		// Idempotence is the persistence layer's: it reports success for an entry that is
		// already gone, and the manager passes that through rather than manufacturing an error.
		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().DeleteArtifact(mock.Anything, artifactID).Return(nil).Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		assert.Nil(manager.DeleteArtifact(context.Background(), artifactID, nil))
	})

	t.Run("surfaces a delete failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		dbErr := fmt.Errorf("delete rejected")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().DeleteArtifact(mock.Anything, artifactID).Return(dbErr).Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		err := manager.DeleteArtifact(context.Background(), artifactID, nil)

		assertManagerPersistenceError(assert, err, dbErr)
	})
}

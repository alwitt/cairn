package artifact_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/alwitt/cairn/db"
	mockdb "github.com/alwitt/cairn/mocks/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// Test harness

// sampleArtifact build an artifact entry of the shape persistence returns: at revision 1, with
// its HEAD version and the storage object holding the HEAD's bytes.
func sampleArtifact(workspace models.Workspace, name string) models.ArtifactWithHead {
	return withHead(models.Artifact{
		ID:          ulid.Make().String(),
		WorkspaceID: workspace.ID,
		Name:        name,
		Revision:    1,
	})
}

// withHead give an artifact entry a new HEAD version, and a new storage object holding that
// version's bytes. The artifact's HEAD pointer follows.
func withHead(entry models.Artifact) models.ArtifactWithHead {
	object := models.StorageObject{
		ID:        ulid.Make().String(),
		ObjectKey: fmt.Sprintf("%s/%s", unitTestStorePrefix, ulid.Make().String()),
		Size:      128,
		MIMEType:  "text/plain; charset=utf-8",
		Checksum:  unitTestStagedChecksum,
	}
	head := models.ArtifactVersion{
		ID:         ulid.Make().String(),
		ArtifactID: entry.ID,
		ObjectID:   &object.ID,
	}
	entry.CurrentVersionID = head.ID
	return models.ArtifactWithHead{Artifact: entry, Head: head, HeadObject: &object}
}

// withNewContent the entry a content update returns: a new HEAD version on a new storage
// object, one revision higher. The storage object is a new allocation, so changing it never
// changes the entry it was made from.
func withNewContent(entry models.ArtifactWithHead) models.ArtifactWithHead {
	updated := withHead(entry.Artifact)
	updated.Revision = entry.Revision + 1
	if entry.HeadObject != nil {
		updated.HeadObject.MIMEType = entry.HeadObject.MIMEType
		updated.HeadObject.Size = entry.HeadObject.Size
	}
	return updated
}

// withLostContent the entry of an artifact whose HEAD bytes were lost: the storage object entry
// is gone, so the HEAD version has no object.
func withLostContent(entry models.ArtifactWithHead) models.ArtifactWithHead {
	entry.Head.ObjectID = nil
	entry.HeadObject = nil
	return entry
}

// assertManagerPersistenceError verify an error is an ArtifactManagerError wrapping a
// PersistenceError which in turn still carries the original persistence failure. The manager
// stacks both layers, and the chain must stay walkable so callers can `errors.As` for the
// underlying goutils error kind.
func assertManagerPersistenceError(assert *assert.Assertions, err error, wrapped error) {
	assertManagerError(assert, err, wrapped)

	var persistenceErr goutils.PersistenceError
	assert.True(
		errors.As(err, &persistenceErr), "expected PersistenceError, got %T: %v", err, err,
	)
}

// ======================================================================================
// ListWorkspaceArtifacts

// TestManagerListWorkspaceArtifacts validates that listing scopes to the workspace, forwards the
// caller's other filters, returns each artifact with its HEAD, and honors an active session.
func TestManagerListWorkspaceArtifacts(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("lists artifacts scoped to the workspace", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		expected := []models.ArtifactWithHead{
			sampleArtifact(workspace, "first"), sampleArtifact(workspace, "second"),
		}

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			ListArtifactsWithHead(
				mock.Anything, db.ArtifactQueryFilter{WorkspaceID: &workspace.ID},
			).
			Return(expected, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		entries, err := manager.ListWorkspaceArtifacts(
			context.Background(), workspace, db.ArtifactQueryFilter{}, nil,
		)

		assert.Nil(err)
		assert.Equal(expected, entries)
	})

	t.Run("forwards the caller's filter scoped to the workspace", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		limit := 25
		// The state is a listing option, not a hardcoded filter: the manager must forward
		// whatever the caller asked for rather than defaulting it (see DESIGN §7.1). The only
		// thing it adds is the workspace scope.
		filters := db.ArtifactQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: &limit},
			HeadObjectState:            models.HeadObjectStateMissing,
			TargetNames:                []string{"triage-me"},
		}

		var forwarded db.ArtifactQueryFilter
		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			ListArtifactsWithHead(mock.Anything, mock.Anything).
			Run(func(_ context.Context, got db.ArtifactQueryFilter) {
				forwarded = got
			}).
			Return([]models.ArtifactWithHead{}, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		_, err := manager.ListWorkspaceArtifacts(
			context.Background(), workspace, filters, nil,
		)

		assert.Nil(err)
		expected := filters
		expected.WorkspaceID = &workspace.ID
		assert.Equal(expected, forwarded)
	})

	t.Run("scopes to the workspace over a caller's workspace ID", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		// A workspace ID in the caller's filter must not widen or move the listing: the
		// workspace handed in is the one listed.
		otherWorkspace := sampleWorkspace("other-workspace")
		filters := db.ArtifactQueryFilter{WorkspaceID: &otherWorkspace.ID}

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			ListArtifactsWithHead(
				mock.Anything, db.ArtifactQueryFilter{WorkspaceID: &workspace.ID},
			).
			Return([]models.ArtifactWithHead{}, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		_, err := manager.ListWorkspaceArtifacts(
			context.Background(), workspace, filters, nil,
		)

		assert.Nil(err)
	})

	t.Run("lists within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		expected := []models.ArtifactWithHead{sampleArtifact(workspace, "in-session")}

		// No UseDatabaseInTransaction expectation: with an active session the manager must
		// reuse the caller's transaction rather than opening its own.
		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			ListArtifactsWithHead(
				mock.Anything, db.ArtifactQueryFilter{WorkspaceID: &workspace.ID},
			).
			Return(expected, nil).
			Once()

		entries, err := manager.ListWorkspaceArtifacts(
			context.Background(), workspace, db.ArtifactQueryFilter{}, activeSession,
		)

		assert.Nil(err)
		assert.Equal(expected, entries)
	})

	t.Run("surfaces a persistence failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		dbErr := fmt.Errorf("artifact table unavailable")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			ListArtifactsWithHead(mock.Anything, mock.Anything).
			Return(nil, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		entries, err := manager.ListWorkspaceArtifacts(
			context.Background(), workspace, db.ArtifactQueryFilter{}, nil,
		)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Nil(entries)
	})
}

// ======================================================================================
// GetArtifact

// TestManagerGetArtifact validates the ID-addressed fetch.
func TestManagerGetArtifact(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("fetches an artifact by ID", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		expected := sampleArtifact(sampleWorkspace("test-workspace"), "fetch-me")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, expected.ID).
			Return(expected, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		entry, err := manager.GetArtifact(context.Background(), expected.ID, nil)

		assert.Nil(err)
		assert.Equal(expected, entry)
	})

	t.Run("fetches within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		expected := sampleArtifact(sampleWorkspace("test-workspace"), "in-session")

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			GetArtifactWithHead(mock.Anything, expected.ID).
			Return(expected, nil).
			Once()

		entry, err := manager.GetArtifact(context.Background(), expected.ID, activeSession)

		assert.Nil(err)
		assert.Equal(expected, entry)
	})

	t.Run("surfaces a not found artifact", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		notFound := goutils.NewNotFoundError(
			fmt.Sprintf("artifact '%s' does not exist", artifactID), nil, true,
		)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, artifactID).
			Return(models.ArtifactWithHead{}, notFound).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		entry, err := manager.GetArtifact(context.Background(), artifactID, nil)

		assertManagerPersistenceError(assert, err, notFound)

		// The not-found kind must stay walkable through both wrapping layers, so the API can
		// map it onto a 404 rather than a generic failure.
		var notFoundErr goutils.NotFoundError
		assert.True(errors.As(err, &notFoundErr), "expected NotFoundError, got %T: %v", err, err)
		assert.Equal(models.ArtifactWithHead{}, entry)
	})
}

// ======================================================================================
// GetArtifactByName

// TestManagerGetArtifactByName validates the name-addressed fetch that backs the MCP layer's
// name -> ID resolution.
func TestManagerGetArtifactByName(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("resolves a workspace and name to one entry", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		expected := sampleArtifact(workspace, "by-name")

		// The name is scoped by the workspace ID: artifact names are only unique within a
		// workspace, so the lookup must carry both (see DESIGN §3).
		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactByNameWithHead(mock.Anything, workspace.ID, "by-name").
			Return(expected, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		entry, err := manager.GetArtifactByName(
			context.Background(), workspace, "by-name", nil,
		)

		assert.Nil(err)
		assert.Equal(expected, entry)
	})

	t.Run("fetches within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		expected := sampleArtifact(workspace, "in-session")

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			GetArtifactByNameWithHead(mock.Anything, workspace.ID, "in-session").
			Return(expected, nil).
			Once()

		entry, err := manager.GetArtifactByName(
			context.Background(), workspace, "in-session", activeSession,
		)

		assert.Nil(err)
		assert.Equal(expected, entry)
	})

	t.Run("surfaces a not found artifact", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		notFound := goutils.NewNotFoundError("artifact does not exist", nil, true)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactByNameWithHead(mock.Anything, workspace.ID, "absent").
			Return(models.ArtifactWithHead{}, notFound).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		entry, err := manager.GetArtifactByName(context.Background(), workspace, "absent", nil)

		assertManagerPersistenceError(assert, err, notFound)

		var notFoundErr goutils.NotFoundError
		assert.True(errors.As(err, &notFoundErr), "expected NotFoundError, got %T: %v", err, err)
		assert.Equal(models.ArtifactWithHead{}, entry)
	})
}

// ======================================================================================
// GenerateGetURLForArtifact

// TestManagerGenerateGetURLForArtifact validates the serving path: the refusal of an artifact
// whose HEAD lost its content, and the unconditional attachment disposition that neutralizes
// stored XSS (see DESIGN §6.5, §7.1).
func TestManagerGenerateGetURLForArtifact(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("mints an attachment URL for the HEAD object", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "servable")
		presigned, err := url.Parse("https://s3.unit-test/stored?signature=abc")
		assert.Nil(err)
		ttl := time.Minute * 5

		var disposition *string
		mocks.s3.EXPECT().
			GeneratePresignedGetURL(
				mock.Anything, unitTestBucket, entry.HeadObject.ObjectKey, ttl, mock.Anything,
			).
			Run(func(_ context.Context, _ string, _ string, _ time.Duration, got *string) {
				disposition = got
			}).
			Return(presigned, nil).
			Once()

		getURL, err := manager.GenerateGetURLForArtifact(context.Background(), entry, ttl)

		assert.Nil(err)
		assert.Equal(presigned.String(), getURL)

		// A browser honors `attachment` by downloading rather than rendering, which is what
		// neutralizes a stored-XSS payload regardless of the object's Content-Type.
		assert.NotNil(disposition)
		assert.Equal("attachment", *disposition)
	})

	t.Run("mints attachment even for a renderable MIME type", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		// The disposition never branches on what the object claims to be - a text/html
		// artifact is exactly the case the safeguard exists for.
		entry := sampleArtifact(sampleWorkspace("test-workspace"), "page-html")
		entry.HeadObject.MIMEType = "text/html"
		presigned, err := url.Parse("https://s3.unit-test/stored")
		assert.Nil(err)

		var disposition *string
		mocks.s3.EXPECT().
			GeneratePresignedGetURL(
				mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
			).
			Run(func(_ context.Context, _ string, _ string, _ time.Duration, got *string) {
				disposition = got
			}).
			Return(presigned, nil).
			Once()

		_, err = manager.GenerateGetURLForArtifact(context.Background(), entry, time.Minute)

		assert.Nil(err)
		assert.NotNil(disposition)
		assert.Equal("attachment", *disposition)
	})

	t.Run("refuses an artifact whose HEAD lost its content", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		entry := withLostContent(sampleArtifact(sampleWorkspace("test-workspace"), "lost"))

		// No object store expectation: an artifact whose HEAD lost its content has no servable
		// object, so a URL must never be minted for it - it would only resolve to a not-found
		// (see DESIGN §7.1).
		getURL, err := manager.GenerateGetURLForArtifact(
			context.Background(), entry, time.Minute,
		)

		assert.NotNil(err)

		var managerErr models.ArtifactManagerError
		assert.True(
			errors.As(err, &managerErr), "expected ArtifactManagerError, got %T: %v", err, err,
		)

		var consistencyErr goutils.ConsistencyError
		assert.True(
			errors.As(err, &consistencyErr), "expected ConsistencyError, got %T: %v", err, err,
		)
		assert.Empty(getURL)
	})

	t.Run("surfaces an object store client acquisition failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManagerCore(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "unservable")
		acquireErr := fmt.Errorf("object store client unavailable")

		// No client to mint with, so no object store expectation: the failure surfaces from
		// the acquisition itself, wrapped the same way a mint failure would be.
		mocks.s3Manager.EXPECT().
			GetClient(mock.Anything, mock.Anything).
			Return(nil, acquireErr).
			Once()

		getURL, err := manager.GenerateGetURLForArtifact(
			context.Background(), entry, time.Minute,
		)

		assertManagerError(assert, err, acquireErr)
		assert.Empty(getURL)
	})

	t.Run("surfaces a mint failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "unmintable")
		storeErr := fmt.Errorf("presign rejected")

		mocks.s3.EXPECT().
			GeneratePresignedGetURL(
				mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
			).
			Return(nil, storeErr).
			Once()

		getURL, err := manager.GenerateGetURLForArtifact(
			context.Background(), entry, time.Minute,
		)

		assertManagerError(assert, err, storeErr)
		assert.Empty(getURL)
	})
}

// ======================================================================================
// Artifact versions

// sampleVersion build a version of an artifact, of the shape persistence returns: with the
// storage object holding its bytes.
func sampleVersion(artifact models.ArtifactWithHead) models.ArtifactVersionWithObject {
	head := withHead(artifact.Artifact)
	return models.ArtifactVersionWithObject{ArtifactVersion: head.Head, Object: head.HeadObject}
}

// withLostVersionContent the entry of a version whose bytes were lost: the storage object entry
// is gone, so the version has no object.
func withLostVersionContent(
	version models.ArtifactVersionWithObject,
) models.ArtifactVersionWithObject {
	version.ObjectID = nil
	version.Object = nil
	return version
}

// TestManagerListArtifactVersions validates that the listing reads the artifact first, scopes
// the versions to it, forwards the caller's other filters, and honors an active session.
func TestManagerListArtifactVersions(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("lists the versions with the artifact", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "versioned")
		versions := []models.ArtifactVersionWithObject{
			{ArtifactVersion: entry.Head, Object: entry.HeadObject},
			sampleVersion(entry),
			withLostVersionContent(sampleVersion(entry)),
		}

		// The filter names another artifact; the manager must replace it, and keep the rest.
		otherArtifact := ulid.Make().String()
		limit := 10
		filters := db.ArtifactVersionQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: &limit},
			ArtifactID:                 &otherArtifact,
			ObjectState:                models.HeadObjectStateMissing,
		}

		var listed db.ArtifactVersionQueryFilter
		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(entry, nil).
			Once()
		mockDatabase.EXPECT().
			ListArtifactVersionsWithObject(mock.Anything, mock.Anything).
			Run(func(_ context.Context, got db.ArtifactVersionQueryFilter) { listed = got }).
			Return(versions, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		gotArtifact, gotVersions, err := manager.ListArtifactVersions(
			context.Background(), entry.ID, filters, nil,
		)

		assert.Nil(err)
		assert.Equal(entry, gotArtifact)
		assert.Equal(versions, gotVersions)

		if assert.NotNil(listed.ArtifactID) {
			assert.Equal(entry.ID, *listed.ArtifactID)
		}
		assert.Equal(models.HeadObjectStateMissing, listed.ObjectState)
		if assert.NotNil(listed.Limit) {
			assert.Equal(limit, *listed.Limit)
		}
	})

	t.Run("lists within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "in-session")
		versions := []models.ArtifactVersionWithObject{
			{ArtifactVersion: entry.Head, Object: entry.HeadObject},
		}

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(entry, nil).
			Once()
		activeSession.EXPECT().
			ListArtifactVersionsWithObject(mock.Anything, mock.Anything).
			Return(versions, nil).
			Once()

		// No UseDatabaseInTransaction expectation: the caller's transaction must be reused.
		gotArtifact, gotVersions, err := manager.ListArtifactVersions(
			context.Background(), entry.ID, db.ArtifactVersionQueryFilter{}, activeSession,
		)

		assert.Nil(err)
		assert.Equal(entry, gotArtifact)
		assert.Equal(versions, gotVersions)
	})

	t.Run("surfaces a not found artifact", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		artifactID := ulid.Make().String()
		notFound := goutils.NewNotFoundError(
			fmt.Sprintf("artifact '%s' does not exist", artifactID), nil, true,
		)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, artifactID).
			Return(models.ArtifactWithHead{}, notFound).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		// No ListArtifactVersionsWithObject expectation: an unknown artifact is a not-found,
		// not an empty list.
		gotArtifact, gotVersions, err := manager.ListArtifactVersions(
			context.Background(), artifactID, db.ArtifactVersionQueryFilter{}, nil,
		)

		assertManagerPersistenceError(assert, err, notFound)
		var notFoundErr goutils.NotFoundError
		assert.True(errors.As(err, &notFoundErr), "expected NotFoundError, got %T: %v", err, err)
		assert.Equal(models.ArtifactWithHead{}, gotArtifact)
		assert.Nil(gotVersions)
	})

	t.Run("surfaces a list failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "unlistable")
		dbErr := fmt.Errorf("listing failed")

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactWithHead(mock.Anything, entry.ID).
			Return(entry, nil).
			Once()
		mockDatabase.EXPECT().
			ListArtifactVersionsWithObject(mock.Anything, mock.Anything).
			Return(nil, dbErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		gotArtifact, gotVersions, err := manager.ListArtifactVersions(
			context.Background(), entry.ID, db.ArtifactVersionQueryFilter{}, nil,
		)

		assertManagerPersistenceError(assert, err, dbErr)
		assert.Equal(models.ArtifactWithHead{}, gotArtifact)
		assert.Nil(gotVersions)
	})
}

// TestManagerGetArtifactVersion validates fetching one version, and that a version of another
// artifact is a not-found.
func TestManagerGetArtifactVersion(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("fetches a version of the artifact", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "versioned")
		version := sampleVersion(entry)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactVersionWithObject(mock.Anything, version.ID).
			Return(version, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.GetArtifactVersion(context.Background(), entry.ID, version.ID, nil)

		assert.Nil(err)
		assert.Equal(version, got)
	})

	t.Run("fetches a version whose bytes were lost", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "versioned")
		version := withLostVersionContent(sampleVersion(entry))

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			GetArtifactVersionWithObject(mock.Anything, version.ID).
			Return(version, nil).
			Once()

		// No UseDatabaseInTransaction expectation: the caller's transaction must be reused.
		got, err := manager.GetArtifactVersion(
			context.Background(), entry.ID, version.ID, activeSession,
		)

		assert.Nil(err)
		assert.Equal(version, got)
		assert.Nil(got.Object)
	})

	t.Run("refuses a version of another artifact", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		workspace := sampleWorkspace("test-workspace")
		entry := sampleArtifact(workspace, "asked-for")
		version := sampleVersion(sampleArtifact(workspace, "owner"))

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactVersionWithObject(mock.Anything, version.ID).
			Return(version, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.GetArtifactVersion(context.Background(), entry.ID, version.ID, nil)

		assertManagerErrorOfKind[goutils.NotFoundError](assert, err)
		assert.Equal(models.ArtifactVersionWithObject{}, got)
	})

	t.Run("surfaces a not found version", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "versioned")
		versionID := ulid.Make().String()
		notFound := goutils.NewNotFoundError(
			fmt.Sprintf("artifact version '%s' does not exist", versionID), nil, true,
		)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			GetArtifactVersionWithObject(mock.Anything, versionID).
			Return(models.ArtifactVersionWithObject{}, notFound).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		got, err := manager.GetArtifactVersion(context.Background(), entry.ID, versionID, nil)

		assertManagerPersistenceError(assert, err, notFound)
		var notFoundErr goutils.NotFoundError
		assert.True(errors.As(err, &notFoundErr), "expected NotFoundError, got %T: %v", err, err)
		assert.Equal(models.ArtifactVersionWithObject{}, got)
	})
}

// TestManagerGenerateGetURLForVersion validates serving one version: the refusal of a version
// whose bytes were lost, and the same attachment disposition as the artifact's URL.
func TestManagerGenerateGetURLForVersion(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("mints an attachment URL for the version's object", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		version := sampleVersion(sampleArtifact(sampleWorkspace("test-workspace"), "servable"))
		presigned, err := url.Parse("https://s3.unit-test/stored?signature=abc")
		assert.Nil(err)
		ttl := time.Minute * 5

		var disposition *string
		mocks.s3.EXPECT().
			GeneratePresignedGetURL(
				mock.Anything, unitTestBucket, version.Object.ObjectKey, ttl, mock.Anything,
			).
			Run(func(_ context.Context, _ string, _ string, _ time.Duration, got *string) {
				disposition = got
			}).
			Return(presigned, nil).
			Once()

		getURL, err := manager.GenerateGetURLForVersion(context.Background(), version, ttl)

		assert.Nil(err)
		assert.Equal(presigned.String(), getURL)
		if assert.NotNil(disposition) {
			assert.Equal("attachment", *disposition)
		}
	})

	t.Run("refuses a version whose bytes were lost", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		version := withLostVersionContent(
			sampleVersion(sampleArtifact(sampleWorkspace("test-workspace"), "lost")),
		)

		// No object store expectation: the version has no object to serve.
		getURL, err := manager.GenerateGetURLForVersion(context.Background(), version, time.Minute)

		assertManagerErrorOfKind[goutils.ConsistencyError](assert, err)
		assert.Empty(getURL)
	})

	t.Run("surfaces a mint failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		version := sampleVersion(sampleArtifact(sampleWorkspace("test-workspace"), "unmintable"))
		storeErr := fmt.Errorf("presign rejected")

		mocks.s3.EXPECT().
			GeneratePresignedGetURL(
				mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
			).
			Return(nil, storeErr).
			Once()

		getURL, err := manager.GenerateGetURLForVersion(context.Background(), version, time.Minute)

		assertManagerError(assert, err, storeErr)
		assert.Empty(getURL)
	})
}

// ======================================================================================
// Storage objects

// TestManagerListStorageObjects validates that the listing passes the caller's filter through
// unchanged, returns what persistence lists, honors an active session, and keeps a persistence
// failure's kind findable with `errors.As`.
func TestManagerListStorageObjects(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("lists with the caller's filter", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "with-object")
		objects := []models.StorageObject{*entry.HeadObject, *sampleVersion(entry).Object}

		limit := 5
		filters := db.StorageObjectQueryFilter{
			CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: &limit},
			TargetIDs:                  []string{objects[0].ID, objects[1].ID},
			Checksums:                  []string{unitTestStagedChecksum},
			UnusedOnly:                 true,
		}

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			ListStorageObjects(mock.Anything, filters).
			Return(objects, nil).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		listed, err := manager.ListStorageObjects(context.Background(), filters, nil)

		assert.Nil(err)
		assert.Equal(objects, listed)
	})

	t.Run("lists within an active session", func(t *testing.T) {
		assert := assert.New(t)
		manager, _ := newUnitTestManager(t)

		entry := sampleArtifact(sampleWorkspace("test-workspace"), "in-session")
		objects := []models.StorageObject{*entry.HeadObject}

		activeSession := mockdb.NewDatabase(t)
		activeSession.EXPECT().
			ListStorageObjects(mock.Anything, db.StorageObjectQueryFilter{}).
			Return(objects, nil).
			Once()

		// No UseDatabaseInTransaction expectation: the caller's transaction must be reused.
		listed, err := manager.ListStorageObjects(
			context.Background(), db.StorageObjectQueryFilter{}, activeSession,
		)

		assert.Nil(err)
		assert.Equal(objects, listed)
	})

	t.Run("surfaces a validation failure", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		badChecksum := db.StorageObjectQueryFilter{Checksums: []string{"not-a-checksum"}}
		validationErr := goutils.NewValidationError(
			"storage object query filter is not valid", nil, true,
		)

		mockDatabase := mockdb.NewDatabase(t)
		mockDatabase.EXPECT().
			ListStorageObjects(mock.Anything, badChecksum).
			Return(nil, validationErr).
			Once()
		mocks.persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(runTxForManager(mockDatabase)).
			Once()

		listed, err := manager.ListStorageObjects(context.Background(), badChecksum, nil)

		assertManagerPersistenceError(assert, err, validationErr)
		var validation goutils.ValidationError
		assert.True(errors.As(err, &validation), "expected ValidationError, got %T: %v", err, err)
		assert.Nil(listed)
	})
}

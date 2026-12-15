package artifact

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
)

// ======================================================================================
// Artifact Staging & Registration
//
// The upload path is two calls with no DB write until the bytes exist (see DESIGN §6.1):
// a staging PUT URL is minted first, and only once the caller has uploaded against it does
// registration promote the staged object into storage and record the entry.

/*
GetArtifactStagingPutURL generate a artifact staging PUT URL for a particular workspace.

This function defines a new staging object key within the namespace of this workspace and
produces a upload PUT URL for it with a pre-configured TTL.

Once a user uploads the artifact using the PUT URL, they can then register the artifact in
the requested workspace by pointing the system at the staging object key returned by this
function.

Purely an object-store operation - no DB entry is created here. Deferring the entry to
registration means an abandoned upload leaves only a staging object, which the maintenance
sweep reclaims, rather than a dangling row (see DESIGN §6.1).

The URL binds the upload to the supplied size and checksum, so the HTTP client using it MUST
send these headers with exactly these values or the object store rejects the request:

  - `Content-Length` - `artifactSize`
  - `x-amz-checksum-sha256` - `b64ArtifactSHA256`
  - `Content-Type` - `contentType`, only when one was supplied here

Binding the checksum is what makes the object store verify the uploaded bytes, so a size or
hash mismatch fails the upload rather than storing corrupt content.

	@param ctx context.Context - execution context
	@param workspace models.Workspace - workspace this is for
	@param artifactSize int64 - artifact file size
	@param b64ArtifactSHA256 string - artifact file SHA256SUM in base64 encoding
	@param contentType *string - optionally, specify the Content-Type / MIMEType of the artifact
	@returns parameters for staging the artifact
*/
func (m *managerImpl) GetArtifactStagingPutURL(
	ctx context.Context,
	workspace models.Workspace,
	artifactSize int64,
	b64ArtifactSHA256 string,
	contentType *string,
) (StagingUploadBundle, error) {
	// Fail fast on the caller-declared size, before anything is minted. The authoritative
	// check happens at registration against the bytes that actually landed.
	if err := m.enforceSizeCap(
		artifactSize, fmt.Sprintf("artifact staged for workspace %s", workspace.ID),
	); err != nil {
		return StagingUploadBundle{}, models.NewArtifactManagerError(
			fmt.Sprintf(
				"failed to generate staging upload URL for workspace %s", workspace.ID,
			), err, true,
		)
	}

	stagingObjKey := m.newStagingObjectKey(workspace.ID)

	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return StagingUploadBundle{}, models.NewArtifactManagerError(
			fmt.Sprintf(
				"failed to generate staging upload URL for workspace %s", workspace.ID,
			), err, true,
		)
	}

	// The TTL bounds, the non-negative size, and the checksum's base64 encoding are all
	// validated by the object store client, so they are not re-checked here.
	putURL, err := s3Client.GeneratePresignedPutURL(
		ctx,
		m.storeConfig.Bucket,
		stagingObjKey,
		artifactSize,
		b64ArtifactSHA256,
		m.storeConfig.UploadPutURLTTL(),
		contentType,
	)
	if err != nil {
		return StagingUploadBundle{}, models.NewArtifactManagerError(
			fmt.Sprintf(
				"failed to generate staging upload URL for workspace %s", workspace.ID,
			), err, true,
		)
	}

	log.
		WithFields(m.GetLogTagsForContext(ctx)).
		WithField("workspace", workspace.ID).
		WithField("staging_object_key", stagingObjKey).
		Debug("Generated artifact staging upload URL")

	return StagingUploadBundle{
		StagingObjectKey: stagingObjKey, PutURL: putURL.String(),
	}, nil
}

/*
RegisterNewArtifact register a new artifact within a workspace given a artifact staging
object key.

In preparation, the function verified the staging object key is a valid for objects staged
for this particular workspace; this is based on object key prefix matching.

Once verified, it reads the staged object's size and SHA-256 checksum. Every staging path sets
the checksum; an object without one is refused.

The checksum is then looked up. When a storage object already holds the content, the new
artifact's first version uses it, and nothing is sniffed or copied. Otherwise the object's MIME
type is computed from a portion of its data with a magic number library, and the staging object
is copied to a new final storage object key with that MIME type.

Finally, in one transaction, any copy is recorded as a storage object, and a new artifact entry
is defined in that workspace with a first version on the storage object. If another upload of
the same content recorded a storage object since the lookup, the artifact uses it instead, and
the new copy is left unreferenced (see DESIGN §6.1).

The order is load-bearing: copy, then insert, then a best-effort staging delete. Inserting
before the copy would leave a row pointing at nothing, so it is never done. The accepted
consequence runs the other way - a failure between the copy and the insert, including a
rollback of an enclosing `activeSession`, leaves the final object unreferenced. That is by
design; the object-reaping GC reclaims it as an aged final object with no storage object entry
(see DESIGN §6.1, §8.2.1).

The parent workspace is taken as already resolved by the caller and is not re-read here; the
foreign key constraint remains the real guard (see DESIGN §7.5).

	@param ctx context.Context - execution context
	@param workspace models.Workspace - workspace this is for
	@param stagingObjKey string - the staging object returned by `GetArtifactStagingPutURL`.
	    The system expects the artifact entry's data file is stored at this location already.
	@param name string - name a user will reference artifact by. This is typically
	    structured as a file system path.
	@param description *string - an optional description for the artifact
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the new artifact entry
*/
func (m *managerImpl) RegisterNewArtifact(
	ctx context.Context,
	workspace models.Workspace,
	stagingObjKey string,
	name string,
	description *string,
	activeSession db.Database,
) (models.ArtifactWithHead, error) {
	logTags := m.GetLogTagsForContext(ctx)

	failure := func(err error) (models.ArtifactWithHead, error) {
		return models.ArtifactWithHead{}, models.NewArtifactManagerError(
			fmt.Sprintf(
				"failed to register artifact '%s' in workspace %s", name, workspace.ID,
			), err, true,
		)
	}

	// Prove the caller is not pointing at another workspace's staging object.
	if err := m.verifyStagingKeyOwnership(workspace.ID, stagingObjKey); err != nil {
		return failure(err)
	}

	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return failure(err)
	}

	// Measure what actually landed. The mint-time check trusted a caller-declared size; this
	// one is authoritative, and runs before any copy so an over-cap object costs nothing.
	stagingStat, err := s3Client.GetObjectStat(ctx, m.storeConfig.Bucket, stagingObjKey)
	if err != nil {
		return failure(err)
	}
	if err := m.enforceSizeCap(
		stagingStat.Size, fmt.Sprintf("staged object '%s'", stagingObjKey),
	); err != nil {
		return failure(err)
	}
	if err := requireStagedChecksum(stagingObjKey, stagingStat); err != nil {
		return failure(err)
	}

	content, err := m.storeStagedContent(ctx, stagingObjKey, stagingStat, activeSession)
	if err != nil {
		return failure(err)
	}

	var newEntry models.ArtifactWithHead
	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			object, err := m.storageObjectFor(dbCtx, dbClient, content)
			if err != nil {
				return err
			}

			created, err := dbClient.DefineNewArtifact(dbCtx, db.NewArtifactParameter{
				WorkspaceID: workspace.ID,
				Name:        name,
				Description: description,
				ObjectID:    object.ID,
			})
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf(
						"failed to define new artifact '%s' in workspace %s", name, workspace.ID,
					), err, true,
				)
			}

			// Re-read within the same transaction for the HEAD version and its object.
			newEntry, err = dbClient.GetArtifactWithHead(dbCtx, created.ID)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to read back new artifact %s", created.ID), err, true,
				)
			}
			return nil
		},
	); err != nil {
		return failure(err)
	}

	m.deleteStagingObject(ctx, stagingObjKey, "registration")

	log.
		WithFields(logTags).
		WithField("workspace", workspace.ID).
		WithField("artifact", newEntry.ID).
		WithField("version", newEntry.Head.ID).
		Debug("Registered new artifact")

	return newEntry, nil
}

/*
deleteStagingObject delete a staging object once its content is in the entry, best-effort.

The entry is already committed, so failing the call over leftover staging debris would be
strictly worse than leaving it. The maintenance sweep reclaims aged staging objects (see DESIGN
§6.1 step 7, §8.2.1). Failing to even acquire a client is the same class of failure, so it takes
the same path. Either failure is only logged.

	@param ctx context.Context - execution context
	@param stagingObjKey string - the staging object to delete
	@param step string - the step the staging object was used for, for the log
*/
func (m *managerImpl) deleteStagingObject(ctx context.Context, stagingObjKey string, step string) {
	logTags := m.GetLogTagsForContext(ctx)
	if s3Client, err := m.s3Client(ctx); err != nil {
		log.
			WithError(err).
			WithFields(logTags).
			WithField("staging_object_key", stagingObjKey).
			Warn("Failed to acquire object store client to delete staging object; left for reclamation")
	} else if err := s3Client.DeleteObject(ctx, m.storeConfig.Bucket, stagingObjKey); err != nil {
		log.
			WithError(err).
			WithFields(logTags).
			WithField("staging_object_key", stagingObjKey).
			Warnf("Failed to delete staging object after %s; left for reclamation", step)
	}
}

/*
requireStagedChecksum refuse a staged object the object store reports no SHA-256 checksum for.

The checksum is the storage object's de-dup key, so an object without one can't be recorded.
Every staging path sets it: the presigned PUT binds `x-amz-checksum-sha256`, and the text
path's `PutObject` sends one. Checked before the copy, so a refused object costs nothing.

	@param stagingObjKey string - the staged object, for the error message
	@param stat goutils.S3ObjectStat - the staged object's stats
*/
func requireStagedChecksum(stagingObjKey string, stat goutils.S3ObjectStat) error {
	if stat.CheckSum == "" {
		return goutils.NewBadInputError(
			fmt.Sprintf(
				"staged object '%s' has no SHA-256 checksum; upload it with one", stagingObjKey,
			), nil, true,
		)
	}
	return nil
}

// stagedContent where a staged object's content is stored: a storage object that already holds
// it, or a copy just made to a new final key that is still to be recorded.
type stagedContent struct {
	// stored the storage object already holding the content. Nil when the content was copied.
	stored *models.StorageObject
	// copied the copy to record as a storage object, when stored is nil
	copied db.NewStorageObjectParameter
}

/*
storeStagedContent make sure a staged object's content is in storage, copying it only when cairn
does not hold it yet.

The checksum is looked up first. When a storage object already holds the content, it is used:
the staged object is neither sniffed nor copied, and the MIME type is the one the stored object
was given when its own bytes were sniffed. Otherwise the staged object is sniffed and copied to a
new random final key with that MIME type (see DESIGN §6.1 step 2). A key is never reused.

Nothing is locked between the lookup and the version insert that follows. If the unreferenced
object sweep deletes the storage object in that gap, the insert fails, and a retry misses the
lookup and copies (see DESIGN §8.2.1 item 4). A hit makes no object store call before the
insert, so the gap is short.

	@param ctx context.Context - execution context
	@param stagingObjKey string - the staged object
	@param stagingStat goutils.S3ObjectStat - the staged object's stats, with its checksum
	@param activeSession db.Database - if set, the lookup runs within this transaction
	@returns where the content is stored
*/
func (m *managerImpl) storeStagedContent(
	ctx context.Context,
	stagingObjKey string,
	stagingStat goutils.S3ObjectStat,
	activeSession db.Database,
) (stagedContent, error) {
	stored, err := m.findStoredContent(ctx, stagingStat.CheckSum, activeSession)
	if err != nil {
		return stagedContent{}, err
	}
	if stored != nil {
		log.
			WithFields(m.GetLogTagsForContext(ctx)).
			WithField("object", stored.ID).
			WithField("object_key", stored.ObjectKey).
			WithField("staging_object_key", stagingObjKey).
			Debug("Content already stored; skipped the copy")
		return stagedContent{stored: stored}, nil
	}

	mimeType, err := m.sniffObjectMIMEType(ctx, stagingObjKey)
	if err != nil {
		return stagedContent{}, err
	}

	storeObjKey := m.newStoreObjectKey()

	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return stagedContent{}, err
	}

	// Staging and storage share one bucket, distinguished by key prefix (see DESIGN §8.1), so
	// this is a server-side copy within the bucket that rewrites the MIME type to the sniffed
	// value.
	if err := s3Client.CopyObject(
		ctx, m.storeConfig.Bucket, stagingObjKey, m.storeConfig.Bucket, storeObjKey, &mimeType,
	); err != nil {
		return stagedContent{}, err
	}

	return stagedContent{copied: db.NewStorageObjectParameter{
		ObjectKey: storeObjKey,
		Size:      stagingStat.Size,
		MIMEType:  mimeType,
		Checksum:  stagingStat.CheckSum,
	}}, nil
}

/*
findStoredContent look up the storage object that already holds some content, by its checksum.

	@param ctx context.Context - execution context
	@param checksum string - SHA-256 of the content, base64 encoded
	@param activeSession db.Database - if set, the lookup runs within this transaction
	@returns the storage object holding the content, or nil when cairn does not hold it yet
*/
func (m *managerImpl) findStoredContent(
	ctx context.Context, checksum string, activeSession db.Database,
) (*models.StorageObject, error) {
	var stored *models.StorageObject
	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			object, err := dbClient.GetStorageObjectByChecksum(dbCtx, checksum)
			if err == nil {
				stored = &object
				return nil
			}
			// A miss is not a SQL error, so it leaves an active session usable.
			var notFound goutils.NotFoundError
			if errors.As(err, &notFound) {
				return nil
			}
			return goutils.NewPersistenceError(
				fmt.Sprintf("failed to look up the storage object holding checksum '%s'", checksum),
				err,
				true,
			)
		},
	); err != nil {
		return nil, err
	}
	return stored, nil
}

/*
storageObjectFor the storage object a new version goes on: the one that already holds the
content, or the copy, recorded now with `recordStorageObject`.

It runs inside the caller's transaction.

	@param ctx context.Context - execution context
	@param dbClient db.Database - the open transaction to record within
	@param content stagedContent - where the content is stored, from `storeStagedContent`
	@returns the storage object holding the content
*/
func (m *managerImpl) storageObjectFor(
	ctx context.Context, dbClient db.Database, content stagedContent,
) (models.StorageObject, error) {
	if content.stored != nil {
		return *content.stored, nil
	}
	return m.recordStorageObject(ctx, dbClient, content.copied)
}

/*
recordStorageObject record an object just copied to its final key as a storage object, or find
the storage object that already holds the same content.

It runs inside the caller's transaction, so the storage object entry and the artifact version
that uses it are written together.

The checksum was looked up before the copy, so a storage object with the same checksum exists
here only when another upload of the same content recorded it since. `DefineNewStorageObject`
then refuses the new entry with a `StorageObjectExistsError`, and the existing entry is returned
instead. The new copy is left with no entry, and the object-reaping GC reclaims it (see DESIGN
§6.1, §8.2.1). The insert skips on conflict rather than failing the statement, so the
transaction is still usable for the lookup.

	@param ctx context.Context - execution context
	@param dbClient db.Database - the open transaction to record within
	@param params db.NewStorageObjectParameter - the copied object
	@returns the storage object holding the content
*/
func (m *managerImpl) recordStorageObject(
	ctx context.Context, dbClient db.Database, params db.NewStorageObjectParameter,
) (models.StorageObject, error) {
	object, err := dbClient.DefineNewStorageObject(ctx, params)
	if err == nil {
		return object, nil
	}

	var exists models.StorageObjectExistsError
	if !errors.As(err, &exists) {
		return models.StorageObject{}, goutils.NewPersistenceError(
			fmt.Sprintf("failed to record storage object '%s'", params.ObjectKey), err, true,
		)
	}

	object, err = dbClient.GetStorageObjectByChecksum(ctx, params.Checksum)
	if err != nil {
		return models.StorageObject{}, goutils.NewPersistenceError(
			fmt.Sprintf(
				"failed to read the storage object already holding checksum '%s'", params.Checksum,
			), err, true,
		)
	}

	log.
		WithFields(m.GetLogTagsForContext(ctx)).
		WithField("object", object.ID).
		WithField("unused_object_key", params.ObjectKey).
		Debug("Content already stored; using the existing storage object")

	return object, nil
}

/*
UpdateArtifactContent replace an existing artifact's content with a newly staged object.

This is `RegisterNewArtifact` minus the insert: the artifact entry already exists, so the
function only needs to measure the newly staged object, find or make the storage object holding
its content, and add a new version on it that becomes HEAD (see DESIGN §6.3).

The checksum is looked up twice, before anything is sniffed or copied:
  - When one of the artifact's own versions already holds the content, HEAD moves to that
    version, and nothing else happens: no new version, no sniff, no copy. HEAD moves even when
    the version is already HEAD, so the revision still goes up by one.
  - Otherwise, as at registration, content cairn already holds is used, with no sniff and no
    copy. Content it does not hold yet has its MIME type sniffed, and is copied into a new final
    storage object key and recorded as a storage object.

Every pre-copy check `RegisterNewArtifact` performs applies here unchanged - the staging
object key is verified as belonging to this artifact's workspace, and the object's
measured size is checked against the single-PUT size cap before anything is copied, so an
over-cap object never reaches the entry (see DESIGN §7.5).

Content that is copied always goes to a NEW final object key rather than over the existing one.
HEAD then moves to the new version in a single update, so a reader never observes it pointing
at a half-written object. The old object stays, used by the old version (see DESIGN §6.2,
§6.3).

Concurrent updates are last-writer-wins. Each writer adds its own version, and the HEAD update
that runs last decides which one is HEAD. The update carries
no expected revision, so it is unguarded, though it still raises the entry's revision (see
DESIGN §7.5.2).

An artifact whose HEAD lost its content is a legitimate target: re-uploading its bytes is
exactly how it is brought back into service, so no check on the HEAD's object is applied here.

	@param ctx context.Context - execution context
	@param artifact models.ArtifactWithHead - the artifact to update
	@param stagingObjKey string - the staging object returned by `GetArtifactStagingPutURL`.
	    The system expects the artifact entry's new data file is stored at this location
	    already.
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the updated artifact entry
*/
func (m *managerImpl) UpdateArtifactContent(
	ctx context.Context,
	artifact models.ArtifactWithHead,
	stagingObjKey string,
	activeSession db.Database,
) (models.ArtifactWithHead, error) {
	return m.updateArtifactContent(ctx, artifact, stagingObjKey, nil, activeSession)
}

/*
updateArtifactContent replace an existing artifact's content with a newly staged object,
optionally as a compare-and-swap.

`UpdateArtifactContent` with one addition: given an expected revision, HEAD only moves while
the entry is still at that revision, and otherwise the entry is left untouched with an
`ArtifactRevisionConflictError` returned (see DESIGN §7.5.2). This holds whether HEAD moves to a
new version or to the version that already holds the content. The transaction rolls back, so
neither the new version nor a new storage object entry stays. When the content was copied, the
copy to the new final key has already happened by then, so a refused update leaves that object
unreferenced for the reaping GC, like any other failure after the copy.

	@param ctx context.Context - execution context
	@param artifact models.ArtifactWithHead - the artifact to update
	@param stagingObjKey string - the staging object holding the new content
	@param expectedRevision *int64 - if set, only update the entry while it is still at this
	    revision
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the updated artifact entry
*/
func (m *managerImpl) updateArtifactContent(
	ctx context.Context,
	artifact models.ArtifactWithHead,
	stagingObjKey string,
	expectedRevision *int64,
	activeSession db.Database,
) (models.ArtifactWithHead, error) {
	logTags := m.GetLogTagsForContext(ctx)

	failure := func(err error) (models.ArtifactWithHead, error) {
		return models.ArtifactWithHead{}, models.NewArtifactManagerError(
			fmt.Sprintf("failed to update artifact %s content", artifact.ID), err, true,
		)
	}

	// Prove the caller is not pointing at another workspace's staging object.
	if err := m.verifyStagingKeyOwnership(artifact.WorkspaceID, stagingObjKey); err != nil {
		return failure(err)
	}

	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return failure(err)
	}

	// Measure what actually landed, before any copy, so an over-cap object costs nothing and
	// leaves the entry pointing at its existing content.
	stagingStat, err := s3Client.GetObjectStat(ctx, m.storeConfig.Bucket, stagingObjKey)
	if err != nil {
		return failure(err)
	}
	if err := m.enforceSizeCap(
		stagingStat.Size, fmt.Sprintf("staged object '%s'", stagingObjKey),
	); err != nil {
		return failure(err)
	}
	if err := requireStagedChecksum(stagingObjKey, stagingStat); err != nil {
		return failure(err)
	}

	// Content one of the artifact's versions already holds makes no new version: HEAD moves to
	// that version, and nothing is sniffed or copied.
	moved, found, err := m.moveHeadToStoredVersion(
		ctx, artifact, stagingStat.CheckSum, expectedRevision, activeSession,
	)
	if err != nil {
		return failure(err)
	}
	if found {
		m.deleteStagingObject(ctx, stagingObjKey, "content update")

		log.
			WithFields(logTags).
			WithField("workspace", artifact.WorkspaceID).
			WithField("artifact", artifact.ID).
			WithField("old_version", artifact.Head.ID).
			WithField("version", moved.Head.ID).
			Debug("Content already held by a version; moved HEAD to it")

		return moved, nil
	}

	// Content cairn does not hold yet is sniffed again rather than given the entry's MIME type:
	// new content may be of a different type than what the artifact held before. It is copied
	// to a NEW key, never over the existing object, which would make the update non-atomic
	// (see DESIGN §6.2).
	content, err := m.storeStagedContent(ctx, stagingObjKey, stagingStat, activeSession)
	if err != nil {
		return failure(err)
	}

	var updated models.ArtifactWithHead
	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			object, err := m.storageObjectFor(dbCtx, dbClient, content)
			if err != nil {
				return err
			}

			if err := dbClient.UpdateArtifactObject(
				dbCtx, artifact.ID, object.ID, expectedRevision,
			); err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to move artifact %s HEAD to a new version", artifact.ID),
					err,
					true,
				)
			}
			// Re-read within the same transaction so the returned entry reflects the update.
			updated, err = dbClient.GetArtifactWithHead(dbCtx, artifact.ID)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to read back updated artifact %s", artifact.ID), err, true,
				)
			}
			return nil
		},
	); err != nil {
		return failure(err)
	}

	m.deleteStagingObject(ctx, stagingObjKey, "content update")

	log.
		WithFields(logTags).
		WithField("workspace", artifact.WorkspaceID).
		WithField("artifact", artifact.ID).
		WithField("old_version", artifact.Head.ID).
		WithField("version", updated.Head.ID).
		Debug("Updated artifact content")

	return updated, nil
}

/*
moveHeadToStoredVersion move an artifact's HEAD to the version that already holds some content,
if it has one.

The artifact's versions are looked up by the content's checksum. When none holds it, nothing
changes and false is returned. Otherwise HEAD moves to the matching version with
`MoveArtifactHead`, and the entry is read back, in the same transaction. The move raises the
revision even when the version is already HEAD (see DESIGN §7.5.2).

More than one version can hold the content: two updates with the same new content at once can
both miss this lookup and both add a version. The caller's HEAD is then preferred when it is one
of them, so HEAD stays where it is; otherwise the newest is taken.

The lookup takes no lock. A prune between it and the move can remove the matched version, and
the move then fails; a retry finds what is left.

	@param ctx context.Context - execution context
	@param artifact models.ArtifactWithHead - the artifact being updated
	@param checksum string - SHA-256 of the new content, base64 encoded
	@param expectedRevision *int64 - if set, only move HEAD while the entry is still at this
	    revision
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the updated artifact entry, and whether a version held the content
*/
func (m *managerImpl) moveHeadToStoredVersion(
	ctx context.Context,
	artifact models.ArtifactWithHead,
	checksum string,
	expectedRevision *int64,
	activeSession db.Database,
) (models.ArtifactWithHead, bool, error) {
	var updated models.ArtifactWithHead
	found := false

	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			versions, err := dbClient.ListArtifactVersionsWithObject(
				dbCtx, db.ArtifactVersionQueryFilter{
					ArtifactID: &artifact.ID, Checksums: []string{checksum},
				},
			)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf(
						"failed to look up the version of artifact %s holding checksum '%s'",
						artifact.ID, checksum,
					),
					err,
					true,
				)
			}
			if len(versions) == 0 {
				return nil
			}

			// Pick the version HEAD moves to. More than one version can hold the same content.
			// When HEAD is one of them, HEAD stays on its own version: the content is unchanged,
			// so the HEAD version ID must not change either. Moving to another version with the
			// same bytes would report a version change that never happened. Otherwise take the
			// newest match; the listing is oldest first, so that is the last one.
			target := versions[len(versions)-1].ID
			for _, version := range versions {
				if version.ID == artifact.CurrentVersionID {
					target = version.ID
					break
				}
			}

			if err := dbClient.MoveArtifactHead(
				dbCtx, artifact.ID, target, expectedRevision,
			); err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to move artifact %s HEAD to version %s", artifact.ID, target),
					err,
					true,
				)
			}

			// Re-read within the same transaction so the returned entry reflects the move.
			updated, err = dbClient.GetArtifactWithHead(dbCtx, artifact.ID)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to read back updated artifact %s", artifact.ID), err, true,
				)
			}
			found = true
			return nil
		},
	); err != nil {
		return models.ArtifactWithHead{}, false, err
	}

	return updated, found, nil
}

// ======================================================================================
// Text Artifact Staging & Editing
//
// The inline text path (see DESIGN §6.6): the content travels in the call itself, so the
// service writes the staging object directly - no presigned URL, no sidecar - and then hands it
// to the same register / update core the other upload paths use.

/*
StageTextBlob record a blob of plain text as a staging object within a workspace.

The text counterpart of `GetArtifactStagingPutURL`: the content arrives in the call
rather than through a presigned PUT, so the service writes the staging object itself
(see DESIGN §6.6). `CreateTextArtifact` pairs the returned staging object key with
`RegisterNewArtifact` to record a new text artifact.

The content is held to the rules every text tool applies, before anything is written:
  - it must fit under the text size cap;
  - it must be plain text - valid UTF-8, with no control character other than tab, LF,
    and CR as part of CRLF, and one line ending throughout (see DESIGN §7.6.1);
  - it must sniff as a text MIME type, so the text tools never create an artifact they
    would then refuse to read.

Purely an object-store operation - no DB entry is created here.

	@param ctx context.Context - execution context
	@param workspace models.Workspace - workspace this is for
	@param content string - the full text to stage
	@returns the staging object key
*/
func (m *managerImpl) StageTextBlob(
	ctx context.Context, workspace models.Workspace, content string,
) (string, error) {
	stagingObjKey, err := m.stageTextBlob(ctx, workspace.ID, content)
	if err != nil {
		return "", models.NewArtifactManagerError(
			fmt.Sprintf("failed to stage text for workspace %s", workspace.ID), err, true,
		)
	}
	return stagingObjKey, nil
}

/*
CreateTextArtifact record a new plain text artifact from text sent in the call.

Three steps, the same ones the volume upload runs: the name is checked as free, the text is
staged with `StageTextBlob`, and the staging object is registered with `RegisterNewArtifact`
(see DESIGN §6.6, §7.6.5). The text is held to `StageTextBlob`'s rules, and the new artifact
starts at revision 1.

The name check is a fail-fast, so a taken name costs no staging write. The database's
uniqueness constraint remains the real guard for a caller that races another (see DESIGN
§7.5).

A failure after the text is staged leaves the staging object unreferenced. It is not cleaned
up here: the aged-staging sweep reclaims it (see DESIGN §8.2.1).

The parent workspace is taken as already resolved by the caller (see DESIGN §3).

	@param ctx context.Context - execution context
	@param workspace models.Workspace - workspace this is for
	@param content string - the full text of the new artifact
	@param name string - name a user will reference the artifact by
	@param description *string - an optional description for the artifact
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it. Normally pass nil: a transaction handed in here is held open across the
	    object store calls, and the only work inside it is the name check and the final
	    insert.
	@returns the new artifact entry
*/
func (m *managerImpl) CreateTextArtifact(
	ctx context.Context,
	workspace models.Workspace,
	content string,
	name string,
	description *string,
	activeSession db.Database,
) (models.ArtifactWithHead, error) {
	if err := verifyArtifactNameFree(ctx, m, workspace, name, activeSession); err != nil {
		return models.ArtifactWithHead{}, models.NewArtifactManagerError(
			fmt.Sprintf(
				"failed to create text artifact '%s' in workspace %s", name, workspace.ID,
			), err, true,
		)
	}

	// Both calls below already return a manager error naming the step that failed, so their
	// errors are passed back as they are rather than wrapped a second time.
	stagingObjKey, err := m.StageTextBlob(ctx, workspace, content)
	if err != nil {
		return models.ArtifactWithHead{}, err
	}

	return m.RegisterNewArtifact(ctx, workspace, stagingObjKey, name, description, activeSession)
}

/*
stageTextBlob record a blob of plain text as a staging object, by workspace ID.

The body of `StageTextBlob`, taking only the workspace ID so an edit can stage its result
from the artifact entry alone.

	@param ctx context.Context - execution context
	@param workspaceID string - ID of the workspace to stage the text in
	@param content string - the full text to stage
	@returns the staging object key
*/
func (m *managerImpl) stageTextBlob(
	ctx context.Context, workspaceID string, content string,
) (string, error) {
	if err := m.enforceTextSizeCap(
		int64(len(content)), fmt.Sprintf("text staged for workspace %s", workspaceID),
	); err != nil {
		return "", err
	}

	if _, err := checkPlainText([]byte(content)); err != nil {
		return "", goutils.NewBadInputError("text is not plain text", err, true)
	}

	// Sniffed here from the bytes in hand, ahead of the authoritative sniff at register or
	// commit. Both read the same leading bytes through the same detector, so this predicts the
	// MIME type the artifact will carry - and refusing a non-text one now keeps the text tools
	// from creating an artifact they would then refuse to read.
	sniffWindow := content
	if len(sniffWindow) > mimeSniffWindowBytes {
		sniffWindow = sniffWindow[:mimeSniffWindowBytes]
	}
	if mimeType := m.detectMIMEType([]byte(sniffWindow)); !isTextMIMEType(mimeType) {
		return "", goutils.NewBadInputError(
			fmt.Sprintf("text sniffs as '%s', which is not a plain text format", mimeType),
			nil,
			true,
		)
	}

	stagingObjKey := m.newStagingObjectKey(workspaceID)

	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return "", err
	}

	// No content type is set: the staging object's own type is never read, and the artifact's
	// MIME type comes from the server-side sniff at register or commit (see DESIGN §6.4).
	if err := s3Client.PutObject(
		ctx,
		m.storeConfig.Bucket,
		stagingObjKey,
		strings.NewReader(content),
		int64(len(content)),
		nil,
	); err != nil {
		return "", err
	}

	log.
		WithFields(m.GetLogTagsForContext(ctx)).
		WithField("workspace", workspaceID).
		WithField("staging_object_key", stagingObjKey).
		Debug("Staged text blob")

	return stagingObjKey, nil
}

/*
StageUpdatedArtifactText make one attempt at editing a plain text artifact, staging the
result.

The artifact entry is read fresh, its content fetched from the object store, and the
edits applied to it in order, all or nothing (see DESIGN §7.6.4). The edits are matched
against the content with LF line endings, whatever the artifact uses, and the result is
staged in the artifact's own line ending (see DESIGN §7.6.2) under `StageTextBlob`'s
rules.

Nothing is committed: HEAD is still the existing version. The entry returned
is the one the edits were applied to, and committing the staging object guarded on that
entry's revision is what makes the edit a compare-and-swap (see DESIGN §7.5.2).
`EditTextArtifact` does exactly that, starting over on a conflict.

A conflict can also surface here, before any commit: when the entry is not at the base
revision, or when its HEAD content changed while it was being read.

	@param ctx context.Context - execution context
	@param artifactID string - ID of the artifact to edit
	@param edits []models.TextEdit - the edits to apply, in order
	@param baseRevision *int64 - if set, refuse unless the artifact is still at this
	    revision
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the artifact entry the edits were applied to
	@returns the staging object key holding the edited content
*/
func (m *managerImpl) StageUpdatedArtifactText(
	ctx context.Context,
	artifactID string,
	edits []models.TextEdit,
	baseRevision *int64,
	activeSession db.Database,
) (models.ArtifactWithHead, string, error) {
	failure := func(err error) (models.ArtifactWithHead, string, error) {
		return models.ArtifactWithHead{}, "", models.NewArtifactManagerError(
			fmt.Sprintf("failed to stage edit of artifact %s", artifactID), err, true,
		)
	}

	entry, err := m.readArtifactEntry(ctx, artifactID, activeSession)
	if err != nil {
		return failure(err)
	}

	// A fail fast only: the guarded commit's WHERE clause is what enforces the base revision.
	// Refusing here just spares the fetch, the edit, and the staging write.
	if baseRevision != nil && entry.Revision != *baseRevision {
		return failure(models.NewArtifactRevisionConflictError(
			fmt.Sprintf(
				"artifact %s is at revision %d, not the base revision %d",
				artifactID, entry.Revision, *baseRevision,
			),
			goutils.NewConsistencyError(
				fmt.Sprintf("artifact %s changed after revision %d", artifactID, *baseRevision),
				nil,
				false,
			),
			true,
		))
	}

	raw, err := m.readTextObject(ctx, entry, activeSession)
	if err != nil {
		return failure(err)
	}

	lineEnding, err := checkPlainText(raw)
	if err != nil {
		return failure(goutils.NewBadInputError(
			fmt.Sprintf("artifact %s content is not plain text", artifactID), err, true,
		))
	}

	edited, err := applyTextEdits(toLF(string(raw)), edits)
	if err != nil {
		return failure(err)
	}

	stagingObjKey, err := m.stageTextBlob(ctx, entry.WorkspaceID, fromLF(edited, lineEnding))
	if err != nil {
		return failure(err)
	}

	return entry, stagingObjKey, nil
}

/*
EditTextArtifact apply a list of exact-text replacements to a plain text artifact.

Each attempt stages the edit with `StageUpdatedArtifactText`, then commits it as a
compare-and-swap: HEAD moves to a version on the edited content only while the entry is
still at the revision the edits were applied to (see DESIGN §7.5.2).

Without a base revision, a conflict starts the attempt over against the newer content,
up to the configured number of attempts. The edits are re-applied, so a concurrent
change elsewhere in the artifact lets the edit through, while one to the text it targets
fails it with a legible error. With a base revision, a conflict is returned at once: the
revision only ever goes up, so a retry could never match it.

There is no `activeSession`. Each step runs in its own short transaction, since holding
one open across object store calls and retries is exactly the long transaction the
compare-and-swap exists to avoid.

	@param ctx context.Context - execution context
	@param artifactID string - ID of the artifact to edit
	@param edits []models.TextEdit - the edits to apply, in order
	@param baseRevision *int64 - if set, refuse unless the artifact is still at this
	    revision
	@returns the updated artifact entry
*/
func (m *managerImpl) EditTextArtifact(
	ctx context.Context, artifactID string, edits []models.TextEdit, baseRevision *int64,
) (models.ArtifactWithHead, error) {
	maxAttempts := m.storeConfig.TextMaxAttempts

	var lastConflict error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		updated, err := m.editTextArtifactOnce(ctx, artifactID, edits, baseRevision)
		if err == nil {
			return updated, nil
		}

		// Only a conflict is worth starting over on, and only without a base revision: the
		// revision never goes back down, so a newer one can never match the base again.
		if !isRevisionConflict(err) || baseRevision != nil {
			return models.ArtifactWithHead{}, err
		}

		lastConflict = err
		log.
			WithError(err).
			WithFields(m.GetLogTagsForContext(ctx)).
			WithField("artifact", artifactID).
			WithField("attempt", attempt).
			Debug("Artifact changed during a text edit; starting over")
	}

	return models.ArtifactWithHead{}, models.NewArtifactManagerError(
		fmt.Sprintf(
			"artifact %s kept changing; gave up editing it after %d attempt(s)",
			artifactID, maxAttempts,
		),
		lastConflict,
		true,
	)
}

/*
editTextArtifactOnce make one complete attempt at a text edit: stage it, then commit it guarded
on the revision it was applied to.

	@param ctx context.Context - execution context
	@param artifactID string - ID of the artifact to edit
	@param edits []models.TextEdit - the edits to apply, in order
	@param baseRevision *int64 - if set, refuse unless the artifact is still at this
	    revision
	@returns the updated artifact entry
*/
func (m *managerImpl) editTextArtifactOnce(
	ctx context.Context, artifactID string, edits []models.TextEdit, baseRevision *int64,
) (models.ArtifactWithHead, error) {
	entry, stagingObjKey, err := m.StageUpdatedArtifactText(
		ctx, artifactID, edits, baseRevision, nil,
	)
	if err != nil {
		return models.ArtifactWithHead{}, err
	}

	// Guarded on the revision the edits were applied to, not on the base revision: the two are
	// equal whenever a base was given, and without one this is still what keeps a concurrent
	// writer's change from being overwritten unseen.
	expectedRevision := entry.Revision
	return m.updateArtifactContent(ctx, entry, stagingObjKey, &expectedRevision, nil)
}

package artifact

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
)

// ======================================================================================
// Artifact Read Operations

/*
ListWorkspaceArtifacts list artifacts in a particular workspace, each with its HEAD

The filter's HEAD object state is a listing option rather than a hardcoded filter: leaving it
unset returns every artifact, and the caller decides what to surface - typically `PRESENT`,
or `MISSING` when triaging lost content (see DESIGN §7.1).

	@param ctx context.Context - execution context
	@param workspace models.Workspace - workspace this is for
	@param filters db.ArtifactQueryFilter - query filtering conditions
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns list of artifacts
*/
func (m *managerImpl) ListWorkspaceArtifacts(
	ctx context.Context,
	workspace models.Workspace,
	filters db.ArtifactQueryFilter,
	activeSession db.Database,
) ([]models.ArtifactWithHead, error) {
	var entries []models.ArtifactWithHead

	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			var err error
			filters.WorkspaceID = &workspace.ID
			entries, err = dbClient.ListArtifactsWithHead(dbCtx, filters)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to list workspace %s artifacts", workspace.ID), err, true,
				)
			}
			return nil
		},
	); err != nil {
		return nil, models.NewArtifactManagerError(
			fmt.Sprintf("failed to list workspace %s artifacts", workspace.ID), err, true,
		)
	}

	return entries, nil
}

/*
GetArtifact fetch a particular artifact

	@param ctx context.Context - execution context
	@param artifactID string - ID of artifact to fetch
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns artifact entry
*/
func (m *managerImpl) GetArtifact(
	ctx context.Context, artifactID string, activeSession db.Database,
) (models.ArtifactWithHead, error) {
	entry, err := m.readArtifactEntry(ctx, artifactID, activeSession)
	if err != nil {
		return models.ArtifactWithHead{}, models.NewArtifactManagerError(
			fmt.Sprintf("failed to fetch artifact %s", artifactID), err, true,
		)
	}
	return entry, nil
}

// readArtifactEntry read one artifact entry, for the manager's own use.
//
// The failure is the persistence layer's, wrapped once; a public method wraps it in its own
// manager error, so a helper calling this does not stack a second one.
func (m *managerImpl) readArtifactEntry(
	ctx context.Context, artifactID string, activeSession db.Database,
) (models.ArtifactWithHead, error) {
	var entry models.ArtifactWithHead

	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			var err error
			entry, err = dbClient.GetArtifactWithHead(dbCtx, artifactID)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to read artifact %s", artifactID), err, true,
				)
			}
			return nil
		},
	); err != nil {
		return models.ArtifactWithHead{}, err
	}

	return entry, nil
}

/*
GetArtifactByName fetch a particular artifact by name

Artifact names are unique within a workspace, so this resolves a (workspace, name) pair to
exactly one entry. It backs the MCP layer's name -> ID resolution (see DESIGN §3).

	@param ctx context.Context - execution context
	@param workspace models.Workspace - workspace this is for
	@param name string - name of the artifact to fetch
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns artifact entry
*/
func (m *managerImpl) GetArtifactByName(
	ctx context.Context, workspace models.Workspace, name string, activeSession db.Database,
) (models.ArtifactWithHead, error) {
	var entry models.ArtifactWithHead

	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			var err error
			entry, err = dbClient.GetArtifactByNameWithHead(dbCtx, workspace.ID, name)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf(
						"failed to read artifact '%s' of workspace %s", name, workspace.ID,
					), err, true,
				)
			}
			return nil
		},
	); err != nil {
		return models.ArtifactWithHead{}, models.NewArtifactManagerError(
			fmt.Sprintf("failed to fetch artifact '%s' of workspace %s", name, workspace.ID),
			err,
			true,
		)
	}

	return entry, nil
}

/*
verifyArtifactNameFree confirm no artifact by this name exists in the workspace yet.

A fail-fast before any bytes are staged. The volume upload would otherwise spend two
container runs (see DESIGN §7.3), and the inline text create a staging write, a sniff, and a
copy, only to be rejected by the database's uniqueness constraint. The constraint is still the
real guard - this loses to a caller that races another between here and the insert, and is
meant to.

The three-way branch is the point of the function. Treating any error as "the name is free"
would turn a database outage into wasted staging work followed by a constraint violation,
which is exactly the outcome being avoided.

	@param ctx context.Context - execution context
	@param manager Manager - the artifact manager to look the name up through
	@param workspace models.Workspace - workspace this is for
	@param name string - the artifact name to check
	@param activeSession db.Database - if set, an existing open DB transaction to work within
*/
func verifyArtifactNameFree(
	ctx context.Context,
	manager Manager,
	workspace models.Workspace,
	name string,
	activeSession db.Database,
) error {
	_, err := manager.GetArtifactByName(ctx, workspace, name, activeSession)

	if err == nil {
		return goutils.NewBadInputError(
			fmt.Sprintf(
				"workspace %s already has an artifact named '%s'", workspace.ID, name,
			), nil, true,
		)
	}

	// Not-found is the success case here. It survives the manager's wrapping because the
	// goutils error types unwrap, so matching on the type reaches it through the chain.
	var notFound goutils.NotFoundError
	if errors.As(err, &notFound) {
		return nil
	}

	return err
}

/*
GenerateGetURLForArtifact generate a GET URL for a particular artifact

The caller need to specify a valid TTL for the GET URL.

Only an artifact whose HEAD has its storage object can be served: one whose HEAD lost its
content has no object, so a URL minted for it would only resolve to a not-found at fetch time
(see DESIGN §7.1).

Every URL is minted forcing `Content-Disposition: attachment`, with no branch on who
consumes it. Minting time is what makes this hold - the disposition is a signed query
parameter, so neither an uploader nor a sidecar can undermine it (see DESIGN §6.5).

	@param ctx context.Context - execution context
	@param artifact models.ArtifactWithHead - artifact this is for
	@param ttl time.Duration - the TTL for the artifact GET URL
	@returns the GET URL
*/
func (m *managerImpl) GenerateGetURLForArtifact(
	ctx context.Context, artifact models.ArtifactWithHead, ttl time.Duration,
) (string, error) {
	if artifact.HeadObject == nil {
		return "", models.NewArtifactManagerError(
			fmt.Sprintf("failed to generate GET URL for artifact %s", artifact.ID),
			goutils.NewConsistencyError(
				fmt.Sprintf(
					"artifact %s HEAD version %s lost its content; there is no object to serve",
					artifact.ID, artifact.Head.ID,
				), nil, true,
			),
			true,
		)
	}

	getURL, err := m.presignObjectGetURL(ctx, artifact.HeadObject.ObjectKey, ttl)
	if err != nil {
		return "", models.NewArtifactManagerError(
			fmt.Sprintf("failed to generate GET URL for artifact %s", artifact.ID), err, true,
		)
	}

	return getURL, nil
}

/*
presignObjectGetURL mint a presigned GET URL for an object in the artifact store.

The URL forces `Content-Disposition: attachment` (see DESIGN §6.5). The TTL bounds are validated
by the object store client, so they are not checked here.

	@param ctx context.Context - execution context
	@param objectKey string - key of the object to serve
	@param ttl time.Duration - the TTL for the GET URL
	@returns the GET URL
*/
func (m *managerImpl) presignObjectGetURL(
	ctx context.Context, objectKey string, ttl time.Duration,
) (string, error) {
	disposition := getURLContentDisposition

	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return "", err
	}

	getURL, err := s3Client.GeneratePresignedGetURL(
		ctx, m.storeConfig.Bucket, objectKey, ttl, &disposition,
	)
	if err != nil {
		return "", err
	}

	return getURL.String(), nil
}

/*
ReadTextArtifactContent read a range of lines from a plain text artifact.

Only a plain text artifact can be read: its MIME type must name a text format, checked
before anything is fetched, and its content must be plain text (see DESIGN §7.6.1). The
lines are returned with LF line endings, whatever the artifact uses, and the artifact's
own line ending is reported alongside (see DESIGN §7.6.2).

The content returned always belongs to the revision of the entry returned with it. If
the artifact moves to a new object while its content is being read, the read starts over
against the newer entry, up to the configured number of attempts.

	@param ctx context.Context - execution context
	@param artifact models.ArtifactWithHead - the artifact to read
	@param offset int - 1-based number of the first line to return
	@param limit *int - if set, the most lines to return; otherwise every line from offset
	@returns the selected lines and the entry they were read from
*/
func (m *managerImpl) ReadTextArtifactContent(
	ctx context.Context, artifact models.ArtifactWithHead, offset int, limit *int,
) (TextArtifactContent, error) {
	failure := func(err error) (TextArtifactContent, error) {
		return TextArtifactContent{}, models.NewArtifactManagerError(
			fmt.Sprintf("failed to read text artifact %s", artifact.ID), err, true,
		)
	}

	if offset < 1 {
		return failure(goutils.NewValidationError(
			fmt.Sprintf("offset %d is not valid; lines are numbered from 1", offset), nil, true,
		))
	}
	if limit != nil && *limit < 1 {
		return failure(goutils.NewValidationError(
			fmt.Sprintf("limit %d is not valid; it must be at least 1", *limit), nil, true,
		))
	}

	entry, raw, err := m.readHeadContent(ctx, artifact, m.textContentRule())
	if err != nil {
		return failure(err)
	}

	lineEnding, err := checkPlainText(raw)
	if err != nil {
		return failure(goutils.NewBadInputError(
			fmt.Sprintf("artifact %s content is not plain text", entry.ID), err, true,
		))
	}

	content, totalLines := sliceLines(toLF(string(raw)), offset, limit)
	return TextArtifactContent{
		Artifact:   entry,
		Content:    content,
		StartLine:  offset,
		TotalLines: totalLines,
		LineEnding: lineEnding,
	}, nil
}

/*
ReadImageArtifactContent read the whole of an image artifact.

Only a PNG, JPEG, GIF, or WebP image can be read, and only whole: its stored MIME type and size
are checked against the image size cap before anything is fetched (see DESIGN §7.7). The MIME
type it is reported as is returned alongside it.

Nothing is checked once the content arrives. The stored MIME type was sniffed from these same
bytes when the storage object was recorded, and a storage object never changes.

The content returned always belongs to the revision of the entry returned with it. If the
artifact moves to a new object while its content is being read, the read starts over against
the newer entry, up to the configured number of attempts.

	@param ctx context.Context - execution context
	@param artifact models.ArtifactWithHead - the artifact to read
	@returns the image and the entry it was read from
*/
func (m *managerImpl) ReadImageArtifactContent(
	ctx context.Context, artifact models.ArtifactWithHead,
) (ImageArtifactContent, error) {
	entry, raw, err := m.readHeadContent(ctx, artifact, m.imageContentRule())
	if err != nil {
		return ImageArtifactContent{}, models.NewArtifactManagerError(
			fmt.Sprintf("failed to read image artifact %s", artifact.ID), err, true,
		)
	}

	// Content only comes back for an entry whose MIME type passed the image rule, so this finds it.
	mimeType, _ := imageMIMEType(entry.HeadObject.MIMEType)
	return ImageArtifactContent{Artifact: entry, Content: raw, MIMEType: mimeType}, nil
}

/*
readHeadContent fetch an artifact's HEAD content under a content rule, starting over if the
artifact moves to a new object while it is being read.

Each attempt is one `readHeadObject`. A revision conflict re-reads the entry and tries again
against it, up to the configured number of attempts. Any other failure is returned at once.

	@param ctx context.Context - execution context
	@param artifact models.ArtifactWithHead - the artifact to read
	@param rule headContentRule - what the caller accepts
	@returns the entry the content was read from
	@returns the content
*/
func (m *managerImpl) readHeadContent(
	ctx context.Context, artifact models.ArtifactWithHead, rule headContentRule,
) (models.ArtifactWithHead, []byte, error) {
	entry := artifact
	for attempt := 1; ; attempt++ {
		raw, err := m.readHeadObject(ctx, entry, rule, nil)
		if err == nil {
			return entry, raw, nil
		}
		if !isRevisionConflict(err) || attempt >= m.storeConfig.TextMaxAttempts {
			return models.ArtifactWithHead{}, nil, err
		}
		log.
			WithError(err).
			WithFields(m.GetLogTagsForContext(ctx)).
			WithField("artifact", artifact.ID).
			WithField("attempt", attempt).
			Debug("Artifact changed while its content was being read; starting over")
		if entry, err = m.readArtifactEntry(ctx, artifact.ID, nil); err != nil {
			return models.ArtifactWithHead{}, nil, err
		}
	}
}

// ======================================================================================
// Artifact Version Read Operations

/*
ListArtifactVersions list the versions of an artifact, oldest first, each with the storage
object holding its bytes

The artifact is read first, in the same session, so an unknown artifact is a not-found rather
than an empty list. It is returned with the versions, so the caller can tell which one is HEAD.

The filter's object state is a listing option: leaving it unset returns every version.

	@param ctx context.Context - execution context
	@param artifactID string - ID of the artifact
	@param filters db.ArtifactVersionQueryFilter - query filtering conditions. Its artifact ID
	    is replaced with artifactID.
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the artifact, and the list of its versions
*/
func (m *managerImpl) ListArtifactVersions(
	ctx context.Context,
	artifactID string,
	filters db.ArtifactVersionQueryFilter,
	activeSession db.Database,
) (models.ArtifactWithHead, []models.ArtifactVersionWithObject, error) {
	var artifact models.ArtifactWithHead
	var versions []models.ArtifactVersionWithObject

	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			var err error
			artifact, err = dbClient.GetArtifactWithHead(dbCtx, artifactID)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to read artifact %s", artifactID), err, true,
				)
			}

			filters.ArtifactID = &artifactID
			versions, err = dbClient.ListArtifactVersionsWithObject(dbCtx, filters)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to list versions of artifact %s", artifactID), err, true,
				)
			}
			return nil
		},
	); err != nil {
		return models.ArtifactWithHead{}, nil, models.NewArtifactManagerError(
			fmt.Sprintf("failed to list versions of artifact %s", artifactID), err, true,
		)
	}

	return artifact, versions, nil
}

/*
GetArtifactVersion fetch one version of an artifact, with the storage object holding its bytes

The version must belong to the artifact. Another artifact's version is, for this artifact, a
version that does not exist, so it is a not-found.

	@param ctx context.Context - execution context
	@param artifactID string - ID of the artifact the version belongs to
	@param versionID string - ID of the version to fetch
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the artifact version
*/
func (m *managerImpl) GetArtifactVersion(
	ctx context.Context, artifactID string, versionID string, activeSession db.Database,
) (models.ArtifactVersionWithObject, error) {
	var version models.ArtifactVersionWithObject

	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			var err error
			version, err = dbClient.GetArtifactVersionWithObject(dbCtx, versionID)
			if err != nil {
				return goutils.NewPersistenceError(
					fmt.Sprintf("failed to read version %s", versionID), err, true,
				)
			}
			return nil
		},
	); err != nil {
		return models.ArtifactVersionWithObject{}, models.NewArtifactManagerError(
			fmt.Sprintf("failed to fetch version %s of artifact %s", versionID, artifactID),
			err,
			true,
		)
	}

	if version.ArtifactID != artifactID {
		return models.ArtifactVersionWithObject{}, models.NewArtifactManagerError(
			fmt.Sprintf("failed to fetch version %s of artifact %s", versionID, artifactID),
			goutils.NewNotFoundError(
				fmt.Sprintf("artifact %s has no version '%s'", artifactID, versionID), nil, true,
			),
			true,
		)
	}

	return version, nil
}

/*
GenerateGetURLForVersion generate a GET URL for one version of an artifact

The caller need to specify a valid TTL for the GET URL.

Only a version that has its storage object can be served: one whose bytes were lost has no
object, so a URL minted for it would only resolve to a not-found at fetch time.

Like `GenerateGetURLForArtifact`, every URL is minted forcing `Content-Disposition:
attachment` (see DESIGN §6.5).

	@param ctx context.Context - execution context
	@param version models.ArtifactVersionWithObject - the version to serve
	@param ttl time.Duration - the TTL for the GET URL
	@returns the GET URL
*/
func (m *managerImpl) GenerateGetURLForVersion(
	ctx context.Context, version models.ArtifactVersionWithObject, ttl time.Duration,
) (string, error) {
	failureMsg := fmt.Sprintf(
		"failed to generate GET URL for version %s of artifact %s", version.ID, version.ArtifactID,
	)

	if version.Object == nil {
		return "", models.NewArtifactManagerError(
			failureMsg,
			goutils.NewConsistencyError(
				fmt.Sprintf(
					"version %s of artifact %s lost its content; there is no object to serve",
					version.ID, version.ArtifactID,
				), nil, true,
			),
			true,
		)
	}

	getURL, err := m.presignObjectGetURL(ctx, version.Object.ObjectKey, ttl)
	if err != nil {
		return "", models.NewArtifactManagerError(failureMsg, err, true)
	}

	return getURL, nil
}

// ======================================================================================
// Storage Object Read Operations

/*
ListStorageObjects list the storage objects cairn holds, oldest first

A storage object belongs to no workspace, so the listing covers the whole deployment (see
DESIGN §2.3).

	@param ctx context.Context - execution context
	@param filters db.StorageObjectQueryFilter - query filtering conditions
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns list of storage objects
*/
func (m *managerImpl) ListStorageObjects(
	ctx context.Context, filters db.StorageObjectQueryFilter, activeSession db.Database,
) ([]models.StorageObject, error) {
	var objects []models.StorageObject

	if err := db.ActiveSessionWrapper(
		ctx, activeSession, m.persistence, func(dbCtx context.Context, dbClient db.Database) error {
			var err error
			objects, err = dbClient.ListStorageObjects(dbCtx, filters)
			if err != nil {
				return goutils.NewPersistenceError("failed to list storage objects", err, true)
			}
			return nil
		},
	); err != nil {
		return nil, models.NewArtifactManagerError("failed to list storage objects", err, true)
	}

	return objects, nil
}

// Package artifact - artifact management code
package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/gabriel-vasile/mimetype"
	"github.com/go-playground/validator/v10"
	"github.com/oklog/ulid/v2"
)

// StagingUploadBundle response bundle containing information needed to upload files for staging
type StagingUploadBundle struct {
	// StagingObjectKey staging artifact object key. Artifact staged at this location
	// will later be read and copied to the final storage location.
	StagingObjectKey string `json:"staging_object_key"`
	// PutURL the PUR URL for uploading the artifact
	PutURL string `json:"put_url"`
}

// TextArtifactContent a range of lines read from a plain text artifact
type TextArtifactContent struct {
	// Artifact the artifact entry the content was read from. Its revision is the one the
	// content belongs to, so it is what a strict edit passes as its base revision.
	Artifact models.ArtifactWithHead
	// Content the requested lines verbatim, with LF line endings. It is an exact substring of
	// the artifact's LF content, so any part of it can be used as an edit's `old_text`.
	Content string
	// StartLine 1-based number of the first line in Content
	StartLine int
	// TotalLines number of lines in the whole artifact
	TotalLines int
	// LineEnding the line ending the artifact itself uses
	LineEnding models.TextLineEndingENUM
}

// ImageArtifactContent the content of an image artifact
type ImageArtifactContent struct {
	// Artifact the artifact entry the content was read from. Its revision is the one the
	// content belongs to.
	Artifact models.ArtifactWithHead
	// Content the image, whole, as stored
	Content []byte
	// MIMEType the MIME type to report the image as, with no parameters. One of `image/png`,
	// `image/jpeg`, `image/gif`, or `image/webp`.
	MIMEType string
}

// Manager artifact manager
type Manager interface {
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
	GetArtifactStagingPutURL(
		ctx context.Context,
		workspace models.Workspace,
		artifactSize int64,
		b64ArtifactSHA256 string,
		contentType *string,
	) (StagingUploadBundle, error)

	/*
		RegisterNewArtifact register a new artifact within a workspace given a artifact staging
		object key.

		In preparation, the function verified the staging object key is a valid for objects staged
		for this particular workspace; this is based on object key prefix matching.

		Once verified, it reads the staged object's size and SHA-256 checksum. Every staging path
		sets the checksum; an object without one is refused.

		The checksum is then looked up. When a storage object already holds the content, the new
		artifact's first version uses it, and nothing is sniffed or copied. Otherwise the object's
		MIME type is computed from a portion of its data with a magic number library, and the
		staging object is copied to a new final storage object key with that MIME type.

		Finally, in one transaction, any copy is recorded as a storage object, and a new artifact
		entry is defined in that workspace with a first version on the storage object. If another
		upload of the same content recorded a storage object since the lookup, the artifact uses
		it instead, and the new copy is left unreferenced (see DESIGN §6.1).

		The order is load-bearing: copy, then insert, then a best-effort staging delete. Inserting
		before the copy would leave a row pointing at nothing, so it is never done. The accepted
		consequence runs the other way - a failure between the copy and the insert, including a
		rollback of an enclosing `activeSession`, leaves the final object unreferenced. That is by
		design; the object-reaping GC reclaims it as an aged final object with no storage object
		entry (see DESIGN §6.1, §8.2.1).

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
	RegisterNewArtifact(
		ctx context.Context,
		workspace models.Workspace,
		stagingObjKey string,
		name string,
		description *string,
		activeSession db.Database,
	) (models.ArtifactWithHead, error)

	/*
		UpdateArtifactContent replace an existing artifact's content with a newly staged object.

		This is `RegisterNewArtifact` minus the insert: the artifact entry already exists, so the
		function only needs to measure the newly staged object, find or make the storage object
		holding its content, and add a new version on it that becomes HEAD (see DESIGN §6.3).

		The checksum is looked up twice, before anything is sniffed or copied:
		  - When one of the artifact's own versions already holds the content, HEAD moves to
		    that version, and nothing else happens: no new version, no sniff, no copy. HEAD
		    moves even when the version is already HEAD, so the revision still goes up by one.
		  - Otherwise, as at registration, content cairn already holds is used, with no sniff
		    and no copy. Content it does not hold yet has its MIME type sniffed, and is copied
		    into a new final storage object key and recorded as a storage object.

		Every pre-copy check `RegisterNewArtifact` performs applies here unchanged - the staging
		object key is verified as belonging to this artifact's workspace, and the object's
		measured size is checked against the single-PUT size cap before anything is copied, so an
		over-cap object never reaches the entry (see DESIGN §7.5).

		Content that is copied always goes to a NEW final object key rather than over the
		existing one.
		HEAD then moves to the new version in a single update, so a reader never observes it
		pointing at a half-written object. The old object stays, used by the old version (see
		DESIGN §6.2, §6.3).

		Concurrent updates are last-writer-wins. Each writer adds its own version, and the HEAD
		update that runs last decides which one is HEAD. The update
		carries no expected revision, so it is unguarded, though it still raises the entry's
		revision (see DESIGN §7.5.2).

		An artifact whose HEAD lost its content is a legitimate target: re-uploading its bytes is
		exactly how it is brought back into service, so no check on the HEAD's object is applied
		here.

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
	UpdateArtifactContent(
		ctx context.Context,
		artifact models.ArtifactWithHead,
		stagingObjKey string,
		activeSession db.Database,
	) (models.ArtifactWithHead, error)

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
	StageTextBlob(ctx context.Context, workspace models.Workspace, content string) (string, error)

	/*
		CreateTextArtifact record a new plain text artifact from text sent in the call.

		Three steps, the same ones the volume upload runs: the name is checked as free, the
		text is staged with `StageTextBlob`, and the staging object is registered with
		`RegisterNewArtifact` (see DESIGN §6.6, §7.6.5). The text is held to `StageTextBlob`'s
		rules, and the new artifact starts at revision 1.

		The name check is a fail-fast, so a taken name costs no staging write. The database's
		uniqueness constraint remains the real guard for a caller that races another (see
		DESIGN §7.5).

		A failure after the text is staged leaves the staging object unreferenced. It is not
		cleaned up here: the aged-staging sweep reclaims it (see DESIGN §8.2.1).

		The parent workspace is taken as already resolved by the caller (see DESIGN §3).

			@param ctx context.Context - execution context
			@param workspace models.Workspace - workspace this is for
			@param content string - the full text of the new artifact
			@param name string - name a user will reference the artifact by
			@param description *string - an optional description for the artifact
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it. Normally pass nil: a transaction handed in here is held open across
			    the object store calls, and the only work inside it is the name check and the
			    final insert.
			@returns the new artifact entry
	*/
	CreateTextArtifact(
		ctx context.Context,
		workspace models.Workspace,
		content string,
		name string,
		description *string,
		activeSession db.Database,
	) (models.ArtifactWithHead, error)

	/*
		StageUpdatedArtifactText make one attempt at editing a plain text artifact, staging the
		result.

		The artifact entry is read fresh, its content fetched from the object store, and the
		edits applied to it in order, all or nothing (see DESIGN §7.6.4). The edits are matched
		against the content with LF line endings, whatever the artifact uses, and the result is
		staged in the artifact's own line ending (see DESIGN §7.6.2) under `StageTextBlob`'s
		rules.

		Nothing is committed: the entry still points at its existing content. The entry returned
		is the one the edits were applied to, and committing the staging object guarded on that
		entry's revision is what makes the edit a compare-and-swap (see DESIGN §7.5.2).
		`EditTextArtifact` does exactly that, starting over on a conflict.

		A conflict can also surface here, before any commit: when the entry is not at the base
		revision, or when it moved to a new object while its content was being read.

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
	StageUpdatedArtifactText(
		ctx context.Context,
		artifactID string,
		edits []models.TextEdit,
		baseRevision *int64,
		activeSession db.Database,
	) (models.ArtifactWithHead, string, error)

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
	EditTextArtifact(
		ctx context.Context, artifactID string, edits []models.TextEdit, baseRevision *int64,
	) (models.ArtifactWithHead, error)

	/*
		ListWorkspaceArtifacts list artifacts in a particular workspace, each with its HEAD

		The filter's HEAD object state is a listing option rather than a hardcoded filter:
		leaving it unset returns every artifact, and the caller decides what to surface -
		typically `PRESENT`, or `MISSING` when triaging lost content (see DESIGN §7.1).

			@param ctx context.Context - execution context
			@param workspace models.Workspace - workspace this is for
			@param filters db.ArtifactQueryFilter - query filtering conditions
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns list of artifacts
	*/
	ListWorkspaceArtifacts(
		ctx context.Context,
		workspace models.Workspace,
		filters db.ArtifactQueryFilter,
		activeSession db.Database,
	) ([]models.ArtifactWithHead, error)

	/*
		GetArtifact fetch a particular artifact

			@param ctx context.Context - execution context
			@param artifactID string - ID of artifact to fetch
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns artifact entry
	*/
	GetArtifact(
		ctx context.Context, artifactID string, activeSession db.Database,
	) (models.ArtifactWithHead, error)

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
	GetArtifactByName(
		ctx context.Context, workspace models.Workspace, name string, activeSession db.Database,
	) (models.ArtifactWithHead, error)

	/*
		GenerateGetURLForArtifact generate a GET URL for a particular artifact

		The caller need to specify a valid TTL for the GET URL.

		Only an artifact whose HEAD has its storage object can be served: one whose HEAD lost its
		content has no object, so a URL minted for it would only resolve to a not-found at fetch
		time (see DESIGN §7.1).

		Every URL is minted forcing `Content-Disposition: attachment`, with no branch on who
		consumes it. Minting time is what makes this hold - the disposition is a signed query
		parameter, so neither an uploader nor a sidecar can undermine it (see DESIGN §6.5).

			@param ctx context.Context - execution context
			@param artifact models.ArtifactWithHead - artifact this is for
			@param ttl time.Duration - the TTL for the artifact GET URL
			@returns the GET URL
	*/
	GenerateGetURLForArtifact(
		ctx context.Context, artifact models.ArtifactWithHead, ttl time.Duration,
	) (string, error)

	/*
		ListArtifactVersions list the versions of an artifact, oldest first, each with the
		storage object holding its bytes

		The artifact is read first, in the same session, so an unknown artifact is a not-found
		rather than an empty list. It is returned with the versions, so the caller can tell
		which one is HEAD.

		The filter's object state is a listing option: leaving it unset returns every version.

			@param ctx context.Context - execution context
			@param artifactID string - ID of the artifact
			@param filters db.ArtifactVersionQueryFilter - query filtering conditions. Its
			    artifact ID is replaced with artifactID.
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns the artifact, and the list of its versions
	*/
	ListArtifactVersions(
		ctx context.Context,
		artifactID string,
		filters db.ArtifactVersionQueryFilter,
		activeSession db.Database,
	) (models.ArtifactWithHead, []models.ArtifactVersionWithObject, error)

	/*
		GetArtifactVersion fetch one version of an artifact, with the storage object holding its
		bytes

		The version must belong to the artifact. Another artifact's version is, for this
		artifact, a version that does not exist, so it is a not-found.

			@param ctx context.Context - execution context
			@param artifactID string - ID of the artifact the version belongs to
			@param versionID string - ID of the version to fetch
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns the artifact version
	*/
	GetArtifactVersion(
		ctx context.Context, artifactID string, versionID string, activeSession db.Database,
	) (models.ArtifactVersionWithObject, error)

	/*
		GenerateGetURLForVersion generate a GET URL for one version of an artifact

		The caller need to specify a valid TTL for the GET URL.

		Only a version that has its storage object can be served: one whose bytes were lost has
		no object, so a URL minted for it would only resolve to a not-found at fetch time.

		Like `GenerateGetURLForArtifact`, every URL is minted forcing `Content-Disposition:
		attachment` (see DESIGN §6.5).

			@param ctx context.Context - execution context
			@param version models.ArtifactVersionWithObject - the version to serve
			@param ttl time.Duration - the TTL for the GET URL
			@returns the GET URL
	*/
	GenerateGetURLForVersion(
		ctx context.Context, version models.ArtifactVersionWithObject, ttl time.Duration,
	) (string, error)

	/*
		ListStorageObjects list the storage objects cairn holds, oldest first

		A storage object belongs to no workspace, so the listing covers the whole deployment
		(see DESIGN §2.3). Storage objects are cairn's own: a caller can list them, but never
		makes a version on one directly.

			@param ctx context.Context - execution context
			@param filters db.StorageObjectQueryFilter - query filtering conditions
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns list of storage objects
	*/
	ListStorageObjects(
		ctx context.Context, filters db.StorageObjectQueryFilter, activeSession db.Database,
	) ([]models.StorageObject, error)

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
	ReadTextArtifactContent(
		ctx context.Context, artifact models.ArtifactWithHead, offset int, limit *int,
	) (TextArtifactContent, error)

	/*
		ReadImageArtifactContent read the whole of an image artifact.

		Only a PNG, JPEG, GIF, or WebP image can be read, and only whole: its stored MIME type
		and size are checked against the image size cap before anything is fetched (see DESIGN
		§7.7). The MIME type it is reported as is returned alongside it.

		The content returned always belongs to the revision of the entry returned with it. If
		the artifact moves to a new object while its content is being read, the read starts over
		against the newer entry, up to the configured number of attempts.

			@param ctx context.Context - execution context
			@param artifact models.ArtifactWithHead - the artifact to read
			@returns the image and the entry it was read from
	*/
	ReadImageArtifactContent(
		ctx context.Context, artifact models.ArtifactWithHead,
	) (ImageArtifactContent, error)

	/*
		RenameArtifact change an artifact's name.

		A pure DB update - object keys carry a random suffix rather than the name, so a rename
		never touches the object store (see DESIGN §2.2).

		Names are unique within the parent workspace, and that constraint is the real guard: a
		collision surfaces as a persistence failure rather than being pre-checked here.

			@param ctx context.Context - execution context
			@param artifactID string - ID of artifact to rename
			@param newName string - the new artifact name
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns the artifact entry with an updated name
	*/
	RenameArtifact(
		ctx context.Context, artifactID string, newName string, activeSession db.Database,
	) (models.ArtifactWithHead, error)

	/*
		UpdateArtifactDescription change an artifact's description

			@param ctx context.Context - execution context
			@param artifactID string - ID of artifact to update
			@param newDescription *string - the new description, nil to clear it
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns the artifact entry with an updated description
	*/
	UpdateArtifactDescription(
		ctx context.Context,
		artifactID string,
		newDescription *string,
		activeSession db.Database,
	) (models.ArtifactWithHead, error)

	/*
		UpdateArtifactVersionLimit change the most versions an artifact keeps.

		nil removes the limit, and every version is kept. A limit lower than the artifact's
		version count prunes the oldest versions at once, in the same transaction. HEAD is
		never pruned. A pruned version's storage object stays until maintenance removes it (see
		DESIGN §2.2, §8.2.1). The artifact's revision does not change.

			@param ctx context.Context - execution context
			@param artifactID string - ID of artifact to update
			@param maxVersions *int - the most versions the artifact keeps; nil keeps every
			    version. When set, it must be at least 1.
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns the artifact entry with its new version limit
	*/
	UpdateArtifactVersionLimit(
		ctx context.Context,
		artifactID string,
		maxVersions *int,
		activeSession db.Database,
	) (models.ArtifactWithHead, error)

	/*
		MoveArtifactHead move an artifact's HEAD to one of its existing versions.

		The version must belong to the artifact; another artifact's version is a not-found. A
		version whose bytes were lost is refused with a `ConsistencyError`. Every move,
		including one to the version already at HEAD, raises the revision by one (see DESIGN
		§7.5.2).

		With an expected revision, the move is a compare-and-swap: an artifact that has moved
		past it is left untouched, and an `ArtifactRevisionConflictError` is returned. Without
		one, the move is last-writer-wins.

			@param ctx context.Context - execution context
			@param artifactID string - ID of the artifact
			@param versionID string - ID of the version to make HEAD
			@param expectedRevision *int64 - if set, only move HEAD while the artifact is still
			    at this revision
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
			@returns the artifact entry with its new HEAD
	*/
	MoveArtifactHead(
		ctx context.Context,
		artifactID string,
		versionID string,
		expectedRevision *int64,
		activeSession db.Database,
	) (models.ArtifactWithHead, error)

	/*
		DeleteArtifact delete an artifact entry, and its versions with it.

		Idempotent - deleting an absent entry is a no-op.

		No object-store interaction: the storage objects its versions used stay, both their
		entries and their bytes. Deleting them here would place a second reclaimer alongside
		maintenance, and the DB is what is authoritative for what exists (see DESIGN §2.2.1,
		§4.1, §8.2.1).

			@param ctx context.Context - execution context
			@param artifactID string - ID of artifact to delete
			@param activeSession db.Database - if set, this is an existing open DB persistence
			    layer transaction, and function will perform additional persistence operations
			    within it.
	*/
	DeleteArtifact(ctx context.Context, artifactID string, activeSession db.Database) error
}

/*
MIMETypeDetector derives an object's MIME type from its leading bytes.

Injected rather than called directly so the manager holds no dependency on any particular
detection library, and so a unit test can drive the sniff without crafting bytes a real
magic-number detector would recognize.

	@param data []byte - the object's leading bytes
	@returns the detected MIME type
*/
type MIMETypeDetector func(data []byte) string

/*
DefaultMIMETypeDetector the production MIME type detector, backed by a magic-number library.

	@param data []byte - the object's leading bytes
	@returns the detected MIME type
*/
func DefaultMIMETypeDetector(data []byte) string {
	return mimetype.Detect(data).String()
}

// mimeSniffWindowBytes the number of leading bytes read from an object to detect its MIME type.
const mimeSniffWindowBytes = 3072

// getURLContentDisposition the `Content-Disposition` every presigned GET URL is minted with.
//
// A browser honors `attachment` by downloading rather than rendering, which neutralizes a
// stored-XSS payload independent of the object's `Content-Type` — which is why the sniffed
// MIME type can be demoted to advisory metadata (see DESIGN §6.5).
const getURLContentDisposition = "attachment"

// managerImpl implements Manager
type managerImpl struct {
	goutils.Component

	appName string

	validator *validator.Validate

	persistence db.Client

	s3Manager goutils.S3ClientManager

	// storeConfig artifact storage config
	storeConfig models.ArtifactStorageConfig

	// detectMIMEType derives an object's MIME type from its leading bytes
	detectMIMEType MIMETypeDetector
}

/*
NewManager define a new artifact manager

	@param appName string - the per-deployment application name
	@param persistence db.Client - persistence client
	@param s3Manager goutils.S3ClientManager - provides the object store client holding this
	    deployment's credentials. The manager owns the client's lifecycle, replacing it once
	    it has aged past its TTL, so a client is acquired per object store call rather than
	    held on to.
	@param storeConfig models.ArtifactStorageConfig - artifact storage config
	@param detectMIMEType MIMETypeDetector - derives an object's MIME type from its leading
	    bytes. Pass `DefaultMIMETypeDetector` outside of tests.
	@returns the new artifact manager
*/
func NewManager(
	appName string,
	persistence db.Client,
	s3Manager goutils.S3ClientManager,
	storeConfig models.ArtifactStorageConfig,
	detectMIMEType MIMETypeDetector,
) (Manager, error) {
	logTags := log.Fields{
		"package": "cairn", "module": "artifact", "component": "manager", "instance": appName,
	}

	validate := validator.New()
	if err := models.RegisterWithValidator(validate); err != nil {
		return nil, goutils.NewRuntimeError(
			"failed to install custom validation macros", err, true,
		)
	}

	if err := validate.Var(appName, "required,valid_name"); err != nil {
		return nil, goutils.NewValidationError(
			fmt.Sprintf("application name '%s' is not valid", appName), err, true,
		)
	}

	if persistence == nil {
		return nil, goutils.NewValidationError("persistence client is required", nil, true)
	}

	if s3Manager == nil {
		return nil, goutils.NewValidationError(
			"object store client manager is required", nil, true,
		)
	}

	// Required rather than defaulted to `DefaultMIMETypeDetector`, so the choice of detector
	// stays explicit at the wiring site.
	if detectMIMEType == nil {
		return nil, goutils.NewValidationError("MIME type detector is required", nil, true)
	}

	// Validate the storage config up front so a missing bucket, prefix, or size cap fails
	// here rather than at the first upload.
	if err := validate.Struct(&storeConfig); err != nil {
		return nil, goutils.NewValidationError(
			"artifact storage config is not valid", err, true,
		)
	}

	instance := &managerImpl{
		Component: goutils.Component{
			LogTags: logTags,
			LogTagModifiers: []goutils.LogMetadataModifier{
				goutils.ModifyLogMetadataByRestRequestParam,
			},
		},
		appName:        appName,
		validator:      validate,
		persistence:    persistence,
		s3Manager:      s3Manager,
		storeConfig:    storeConfig,
		detectMIMEType: detectMIMEType,
	}

	return instance, nil
}

// newStagingObjectKey define a new staging object key within a workspace's namespace.
//
// The suffix is a ULID rather than the artifact's name, so the key is stable under a rename
// and carries no caller-controlled content (see DESIGN §2.2, §8.1).
func (m *managerImpl) newStagingObjectKey(workspaceID string) string {
	return filepath.Join(
		m.storeConfig.Prefix.WorkspaceStagingKeyPrefix(workspaceID), ulid.Make().String(),
	)
}

// newStoreObjectKey define a new final storage object key.
//
// The key carries no workspace ID. The checksum is unique across all workspaces, so a storage
// object can be shared by artifacts in any of them (see DESIGN §2.3).
//
// Every write mints a fresh random key, and a key is never reused — an update copies to a NEW
// key and adds a version on it, never editing an object in place (see DESIGN §6.2, §6.3).
func (m *managerImpl) newStoreObjectKey() string {
	return filepath.Join(m.storeConfig.Prefix.StoreKeyPrefix(), ulid.Make().String())
}

// verifyStagingKeyOwnership verify a caller-supplied staging object key was issued for this
// particular workspace.
//
// Staging keys are server-generated and workspace-scoped by construction (see DESIGN §8.1),
// so a prefix match proves the key was minted for this workspace and rejects one aimed at
// another (see DESIGN §6.1 step 2.1).
func (m *managerImpl) verifyStagingKeyOwnership(workspaceID string, stagingObjKey string) error {
	prefix := m.storeConfig.Prefix.WorkspaceStagingKeyPrefix(workspaceID) + "/"
	if !strings.HasPrefix(stagingObjKey, prefix) {
		return goutils.NewBadInputError(
			fmt.Sprintf(
				"staging object key '%s' was not issued for workspace %s",
				stagingObjKey, workspaceID,
			), nil, true,
		)
	}
	return nil
}

// enforceSizeCap reject an object larger than the single-PUT size cap.
//
// Multipart upload is out of scope for the first cut, so "too big" is an error rather than
// something to engineer around (see DESIGN §5.2). Both the mint-time fail-fast and the
// authoritative re-check at register route through here, so the two can never disagree.
func (m *managerImpl) enforceSizeCap(size int64, subject string) error {
	if size > m.storeConfig.MaxObjectSizeBytes {
		return goutils.NewBadInputError(
			fmt.Sprintf(
				"%s is %d bytes, over the %d byte single-PUT size cap",
				subject, size, m.storeConfig.MaxObjectSizeBytes,
			), nil, true,
		)
	}
	return nil
}

// headContentRule what one kind of reader accepts of an artifact's HEAD content: which MIME
// types, and how many bytes.
type headContentRule struct {
	// accepts whether a stored MIME type names content of this kind
	accepts func(mimeType string) bool
	// refusal what an artifact of any other MIME type is not, e.g. "not a plain text artifact"
	refusal string
	// maxSize the most bytes of content the reader holds
	maxSize int64
	// capName names the size cap in errors, e.g. "text size cap"
	capName string
}

// enforceSizeCap reject content larger than the rule's size cap.
func (r headContentRule) enforceSizeCap(size int64, subject string) error {
	if size > r.maxSize {
		return goutils.NewBadInputError(
			fmt.Sprintf("%s is %d bytes, over the %d byte %s", subject, size, r.maxSize, r.capName),
			nil,
			true,
		)
	}
	return nil
}

// textContentRule the rule the text tools hold content to.
//
// The text tools hold a whole file in memory and carry it inside the MCP request, so they work
// under a cap far below the single-PUT one (see DESIGN §6.6).
func (m *managerImpl) textContentRule() headContentRule {
	return headContentRule{
		accepts: isTextMIMEType,
		refusal: "not a plain text artifact",
		maxSize: m.storeConfig.MaxTextSizeBytes,
		capName: "text size cap",
	}
}

// imageContentRule the rule the image tool holds content to.
//
// An image cannot be read in parts, so an image over the cap cannot be read at all (see DESIGN
// §6.6, §7.7).
func (m *managerImpl) imageContentRule() headContentRule {
	return headContentRule{
		accepts: func(mimeType string) bool {
			_, ok := imageMIMEType(mimeType)
			return ok
		},
		refusal: "not a PNG, JPEG, GIF, or WebP image",
		maxSize: m.storeConfig.MaxImageSizeBytes,
		capName: "image size cap",
	}
}

// enforceTextSizeCap reject text larger than the text size cap.
//
// Staging text routes through here; reading it applies the same rule through `readHeadObject`.
func (m *managerImpl) enforceTextSizeCap(size int64, subject string) error {
	return m.textContentRule().enforceSizeCap(size, subject)
}

// isRevisionConflict whether a failure is a revision conflict, which a text read or edit, or an
// image read, may start over on.
func isRevisionConflict(err error) bool {
	var conflict models.ArtifactRevisionConflictError
	return errors.As(err, &conflict)
}

/*
readTextObject fetch a plain text artifact's content from the object store.

`readHeadObject` under the text content rule.

	@param ctx context.Context - execution context
	@param entry models.ArtifactWithHead - the artifact entry whose HEAD content to fetch
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the content, not yet checked for being plain text
*/
func (m *managerImpl) readTextObject(
	ctx context.Context, entry models.ArtifactWithHead, activeSession db.Database,
) ([]byte, error) {
	return m.readHeadObject(ctx, entry, m.textContentRule(), activeSession)
}

/*
readHeadObject fetch an artifact's HEAD content from the object store, under a content rule.

The checks that need no content come first - the HEAD must have its storage object, of a MIME
type the rule accepts, under the rule's size cap - so refusing the wrong kind of artifact, or
an oversized one, costs nothing.

A failed fetch is not taken at face value. The entry may have changed while the fetch was in
flight: HEAD may have moved, or its bytes may have been found lost. The entry is read again
to tell that apart: if its HEAD now has a different storage object, or none, the failure is
reported as a revision conflict, which a caller can start over on. The next attempt then
reads the new HEAD, or refuses the lost content. Otherwise the fetch failure stands.

	@param ctx context.Context - execution context
	@param entry models.ArtifactWithHead - the artifact entry whose HEAD content to fetch
	@param rule headContentRule - what the caller accepts
	@param activeSession db.Database - if set, this is an existing open DB persistence
	    layer transaction, and function will perform additional persistence operations
	    within it.
	@returns the content
*/
func (m *managerImpl) readHeadObject(
	ctx context.Context,
	entry models.ArtifactWithHead,
	rule headContentRule,
	activeSession db.Database,
) ([]byte, error) {
	object := entry.HeadObject
	if object == nil {
		return nil, goutils.NewConsistencyError(
			fmt.Sprintf(
				"artifact %s HEAD version %s lost its content; there is nothing to read",
				entry.ID, entry.Head.ID,
			), nil, true,
		)
	}

	if !rule.accepts(object.MIMEType) {
		return nil, goutils.NewBadInputError(
			fmt.Sprintf("artifact %s is '%s', %s", entry.ID, object.MIMEType, rule.refusal),
			nil,
			true,
		)
	}

	subject := fmt.Sprintf("artifact %s", entry.ID)
	if err := rule.enforceSizeCap(object.Size, subject); err != nil {
		return nil, err
	}

	content, fetchErr := m.fetchObjectContent(ctx, object.ObjectKey, rule.maxSize)
	if fetchErr == nil {
		// The object's size was checked above, but what arrived is what is held in memory.
		if err := rule.enforceSizeCap(int64(len(content)), subject); err != nil {
			return nil, err
		}
		return content, nil
	}

	current, err := m.readArtifactEntry(ctx, entry.ID, activeSession)
	if err != nil {
		return nil, err
	}
	if current.HeadObject == nil || current.HeadObject.ID != object.ID {
		return nil, models.NewArtifactRevisionConflictError(
			fmt.Sprintf(
				"artifact %s HEAD content changed while it was being read (revision %d, now %d)",
				entry.ID, entry.Revision, current.Revision,
			),
			goutils.NewConsistencyError(
				fmt.Sprintf("artifact %s content changed during the read", entry.ID), fetchErr, false,
			),
			true,
		)
	}
	return nil, fetchErr
}

/*
fetchObjectContent read an object's content into memory, up to a limit.

At most `limit + 1` bytes are read, so a caller comparing the length against `limit` can tell
an object that fits from one that does not, without holding more than one byte past the cap.

	@param ctx context.Context - execution context
	@param objectKey string - the object to read
	@param limit int64 - the most bytes the caller is prepared to hold
	@returns the content read
*/
func (m *managerImpl) fetchObjectContent(
	ctx context.Context, objectKey string, limit int64,
) ([]byte, error) {
	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return nil, err
	}

	_, reader, err := s3Client.GetObject(ctx, m.storeConfig.Bucket, objectKey)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := reader.Close(); err != nil {
			log.
				WithError(err).
				WithFields(m.GetLogTagsForContext(ctx)).
				WithField("object_key", objectKey).
				Warn("Failed to close object reader after reading its content")
		}
	}()

	content, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, goutils.NewObjectStoreError(
			fmt.Sprintf("failed to read s3://%s/%s", m.storeConfig.Bucket, objectKey), err, true,
		)
	}
	return content, nil
}

// s3Client acquire the object store client to use for a single call.
//
// The client manager hands back a shared client and rebuilds it once it has aged past its TTL,
// which is how a client that has quietly lost its connection to the object store gets replaced.
// A call site therefore asks for one each time rather than holding on to it. The error is
// returned unwrapped; every call site already wraps object store failures in its own error.
//
// This is the one place the wall clock is read - the TTL the client manager enforces is
// wall-clock based, so the current time is what it needs.
func (m *managerImpl) s3Client(ctx context.Context) (goutils.S3Client, error) {
	return m.s3Manager.GetClient(ctx, time.Now().UTC())
}

// sniffObjectMIMEType derive an object's MIME type by reading its leading bytes.
//
// The upload source is not trusted to declare its own MIME type, so the server derives it
// from the bytes (see DESIGN §6). Only the leading bytes are read: the body is closed as
// soon as the detection window is filled, so the rest never transits.
func (m *managerImpl) sniffObjectMIMEType(
	ctx context.Context, objectKey string,
) (string, error) {
	s3Client, err := m.s3Client(ctx)
	if err != nil {
		return "", err
	}

	_, reader, err := s3Client.GetObject(ctx, m.storeConfig.Bucket, objectKey)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := reader.Close(); err != nil {
			log.
				WithError(err).
				WithFields(m.GetLogTagsForContext(ctx)).
				WithField("object_key", objectKey).
				Warn("Failed to close object reader after MIME type sniff")
		}
	}()

	// An object shorter than the detection window is normal, and `ReadAll` already folds the
	// resulting `io.EOF` into a nil error.
	header, err := io.ReadAll(io.LimitReader(reader, mimeSniffWindowBytes))
	if err != nil {
		return "", goutils.NewObjectStoreError(
			fmt.Sprintf(
				"failed to read s3://%s/%s to detect its MIME type", m.storeConfig.Bucket, objectKey,
			), err, true,
		)
	}

	return m.detectMIMEType(header), nil
}

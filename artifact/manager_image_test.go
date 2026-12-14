package artifact_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/alwitt/cairn/artifact"
	mockdb "github.com/alwitt/cairn/mocks/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// ======================================================================================
// Image tool harness

// unitTestPNG the leading bytes of a PNG file. The harness fetches whatever it is told to, so
// the bytes only have to be recognizable in an assertion.
var unitTestPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

// sampleImageArtifact an image artifact entry whose HEAD holds content of a MIME type.
func sampleImageArtifact(
	workspace models.Workspace, mimeType string, content []byte,
) models.ArtifactWithHead {
	entry := sampleArtifact(workspace, "unit-test-image-artifact")
	entry.HeadObject.MIMEType = mimeType
	entry.HeadObject.Size = int64(len(content))
	return entry
}

// ======================================================================================
// ReadImageArtifactContent

// TestManagerReadImageArtifactContent validates an image is returned whole with the MIME type a
// model platform expects, and that anything the image tool cannot return is refused before it
// is fetched.
func TestManagerReadImageArtifactContent(t *testing.T) {
	workspace := sampleWorkspace("unit-test-image-workspace")

	t.Run("returns the image whole with its type", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleImageArtifact(workspace, "image/png", unitTestPNG)
		expectObjectContent(mocks, entry.HeadObject.ObjectKey, string(unitTestPNG))

		read, err := manager.ReadImageArtifactContent(context.Background(), entry)
		assert.Nil(err)
		assert.Equal(artifact.ImageArtifactContent{
			Artifact: entry,
			Content:  unitTestPNG,
			MIMEType: "image/png",
		}, read)
	})

	t.Run("reports an animated PNG as a PNG", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		entry := sampleImageArtifact(workspace, "image/vnd.mozilla.apng", unitTestPNG)
		expectObjectContent(mocks, entry.HeadObject.ObjectKey, string(unitTestPNG))

		read, err := manager.ReadImageArtifactContent(context.Background(), entry)
		assert.Nil(err)
		assert.Equal("image/png", read.MIMEType)
	})

	t.Run("holds an image to the image size cap, not the text one", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)

		content := make([]byte, unitTestMaxTextSize+1)
		entry := sampleImageArtifact(workspace, "image/jpeg", content)
		expectObjectContent(mocks, entry.HeadObject.ObjectKey, string(content))

		read, err := manager.ReadImageArtifactContent(context.Background(), entry)
		assert.Nil(err)
		assert.Equal(content, read.Content)
		assert.Equal("image/jpeg", read.MIMEType)
	})

	t.Run("refuses an artifact the image tool cannot return before fetching it", func(t *testing.T) {
		manager, _ := newUnitTestManager(t)

		for _, mimeType := range []string{
			"image/svg+xml", "image/bmp", "text/plain; charset=utf-8", "application/pdf",
		} {
			entry := sampleImageArtifact(workspace, mimeType, unitTestPNG)
			_, err := manager.ReadImageArtifactContent(context.Background(), entry)
			assertManagerErrorOfKind[goutils.BadInputError](assert.New(t), err)
		}
	})

	t.Run("refuses an image over the image size cap before fetching it", func(t *testing.T) {
		manager, _ := newUnitTestManager(t)

		entry := sampleImageArtifact(workspace, "image/png", unitTestPNG)
		entry.HeadObject.Size = unitTestMaxImageSize + 1
		_, err := manager.ReadImageArtifactContent(context.Background(), entry)
		assertManagerErrorOfKind[goutils.BadInputError](assert.New(t), err)
	})

	t.Run("refuses more bytes than the image size cap when they arrive", func(t *testing.T) {
		manager, mocks := newUnitTestManager(t)

		// The entry under-reports its size, so only what arrives can catch it.
		entry := sampleImageArtifact(workspace, "image/png", unitTestPNG)
		expectObjectContent(
			mocks, entry.HeadObject.ObjectKey, string(make([]byte, unitTestMaxImageSize+1)),
		)

		_, err := manager.ReadImageArtifactContent(context.Background(), entry)
		assertManagerErrorOfKind[goutils.BadInputError](assert.New(t), err)
	})

	t.Run("refuses an artifact whose HEAD lost its content before fetching it", func(t *testing.T) {
		manager, _ := newUnitTestManager(t)

		entry := withLostContent(sampleImageArtifact(workspace, "image/png", unitTestPNG))
		_, err := manager.ReadImageArtifactContent(context.Background(), entry)
		assertManagerErrorOfKind[goutils.ConsistencyError](assert.New(t), err)
	})

	t.Run("starts over when the object is replaced mid-read", func(t *testing.T) {
		assert := assert.New(t)
		manager, mocks := newUnitTestManager(t)
		mockDatabase := mockdb.NewDatabase(t)

		entry := sampleImageArtifact(workspace, "image/png", unitTestPNG)
		moved := withNewContent(entry)

		mocks.s3.EXPECT().
			GetObject(mock.Anything, unitTestBucket, entry.HeadObject.ObjectKey).
			Return(goutils.S3ObjectStat{}, nil, fmt.Errorf("object reaped")).
			Once()
		// once to find the entry has moved on, once more to start over from it
		expectEntryRead(mocks, mockDatabase, moved)
		expectEntryRead(mocks, mockDatabase, moved)
		expectObjectContent(mocks, moved.HeadObject.ObjectKey, string(unitTestPNG))

		read, err := manager.ReadImageArtifactContent(context.Background(), entry)
		assert.Nil(err)
		// the content and the entry it is reported with always agree
		assert.Equal(moved, read.Artifact)
		assert.Equal(unitTestPNG, read.Content)
	})

	t.Run("gives up once the attempt limit is reached", func(t *testing.T) {
		manager, mocks := newUnitTestManager(t)
		mockDatabase := mockdb.NewDatabase(t)

		// Every fetch fails because the entry has moved on again by the time it lands.
		first := sampleImageArtifact(workspace, "image/png", unitTestPNG)
		current := first
		for attempt := 1; attempt <= unitTestTextMaxAttempts; attempt++ {
			moved := withNewContent(current)
			mocks.s3.EXPECT().
				GetObject(mock.Anything, unitTestBucket, current.HeadObject.ObjectKey).
				Return(goutils.S3ObjectStat{}, nil, fmt.Errorf("object reaped")).
				Once()
			expectEntryRead(mocks, mockDatabase, moved)
			if attempt < unitTestTextMaxAttempts {
				expectEntryRead(mocks, mockDatabase, moved)
			}
			current = moved
		}

		_, err := manager.ReadImageArtifactContent(context.Background(), first)
		assertRevisionConflict(assert.New(t), err)
	})
}

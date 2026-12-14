package artifact

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// These exercise the I/O free image rules directly. They live in the package itself because
// the rules are unexported.

// TestImageMIMEType validates the image tool returns exactly the formats the model platforms
// accept, and reports each under the MIME type a platform expects.
func TestImageMIMEType(t *testing.T) {
	assert := assert.New(t)

	accepted := map[string]string{
		"image/png":  "image/png",
		"image/jpeg": "image/jpeg",
		"image/gif":  "image/gif",
		"image/webp": "image/webp",
		"IMAGE/PNG":  "image/png",
		// parameters are dropped from what is reported
		"image/jpeg; foo=bar": "image/jpeg",
		// a malformed parameter list still carries a usable base type
		"image/webp; foo": "image/webp",
		// an animated PNG is a valid PNG
		"image/vnd.mozilla.apng": "image/png",
	}
	for mimeType, expected := range accepted {
		reported, ok := imageMIMEType(mimeType)
		assert.True(ok, "%q should be accepted", mimeType)
		assert.Equal(expected, reported, "%q is reported as the wrong type", mimeType)
	}

	rejected := []string{
		"",
		"image",
		"image/svg+xml",
		"image/bmp",
		"image/tiff",
		"image/heic",
		"image/avif",
		"image/x-icon",
		"text/plain; charset=utf-8",
		"application/octet-stream",
		"application/pdf",
	}
	for _, mimeType := range rejected {
		_, ok := imageMIMEType(mimeType)
		assert.False(ok, "%q should be rejected", mimeType)
	}
}

package artifact

// ======================================================================================
// Image Rules
//
// The I/O free rules the image tool applies to an artifact (see DESIGN §7.7). Kept apart from
// the manager so each rule can be exercised directly.

// imageMIMETypes the image formats the image tool returns, each mapped to the MIME type it is
// reported as.
//
// These are the formats the model platforms accept as an image: PNG, JPEG, GIF, and WebP. The
// sniffer reports an animated PNG as `image/vnd.mozilla.apng`; it is still a valid PNG, so it
// is reported as one, and a reader shows its first frame. SVG is not here: it is XML text, and
// the text tools read it.
var imageMIMETypes = map[string]string{
	"image/png":              "image/png",
	"image/vnd.mozilla.apng": "image/png",
	"image/jpeg":             "image/jpeg",
	"image/gif":              "image/gif",
	"image/webp":             "image/webp",
}

/*
imageMIMEType the MIME type an image artifact is reported as, if the image tool can return it.

The stored MIME type is enough to decide: it was sniffed from the object's own bytes when the
object was stored, by the same magic number check a model platform applies, and a storage
object never changes (see DESIGN §2.3, §6).

	@param mimeType string - the artifact's stored MIME type, with or without parameters
	@returns the MIME type to report the image as
	@returns whether the image tool can return the artifact
*/
func imageMIMEType(mimeType string) (string, bool) {
	reported, ok := imageMIMETypes[baseMediaType(mimeType)]
	return reported, ok
}

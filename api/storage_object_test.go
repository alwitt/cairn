package api_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/alwitt/cairn/api"
	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// routeStorageObjects the route pattern the storage object listing is registered under in
// BuildHTTPServer
const routeStorageObjects = "/v1/objects"

// sampleStorageObject build a storage object entry of the shape the manager returns, with the
// checksum of some unique content
func sampleStorageObject() models.StorageObject {
	digest := sha256.Sum256([]byte(uuid.NewString()))
	return models.StorageObject{
		ID:        uuid.NewString(),
		ObjectKey: fmt.Sprintf("store/%s", uuid.NewString()),
		Size:      2048,
		MIMEType:  "application/octet-stream",
		Checksum:  base64.StdEncoding.EncodeToString(digest[:]),
	}
}

// TestArtifactAPIListStorageObjects validates listing storage objects.
func TestArtifactAPIListStorageObjects(t *testing.T) {
	log.SetLevel(log.DebugLevel)

	t.Run("no parameters lists with an empty filter", func(t *testing.T) {
		assert := assert.New(t)
		uut, mocks := buildArtifactAPIHandler(assert, t)

		objects := []models.StorageObject{sampleStorageObject(), sampleStorageObject()}

		mocks.artifacts.EXPECT().
			ListStorageObjects(mock.Anything, db.StorageObjectQueryFilter{}, nil).
			Return(objects, nil).
			Once()

		req, err := http.NewRequest("GET", "/v1/objects", nil)
		assert.Nil(err)

		respRecorder := serveOneArtifactRequest(
			uut, routeStorageObjects, uut.ListStorageObjects, req,
		)

		assert.Equal(http.StatusOK, respRecorder.Code)
		var parsed api.StorageObjectListResponse
		assert.Nil(json.Unmarshal(respRecorder.Body.Bytes(), &parsed))
		if assert.Len(parsed.Objects, 2) {
			assert.Equal(objects[0].ID, parsed.Objects[0].ID)
			assert.Equal(objects[0].Checksum, parsed.Objects[0].Checksum)
			assert.Equal(objects[1].ID, parsed.Objects[1].ID)
		}
	})

	// Every filter reaches the manager in the shape it expects. The checksum holds `+` and `/`,
	// sent URL-encoded, and reaches the manager as it was before encoding.
	t.Run("filters translated", func(t *testing.T) {
		assert := assert.New(t)
		uut, mocks := buildArtifactAPIHandler(assert, t)

		withSymbols := "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="
		plain := sampleStorageObject().Checksum
		idOne, idTwo := uuid.NewString(), uuid.NewString()
		limit, offset := 10, 5

		mocks.artifacts.EXPECT().
			ListStorageObjects(
				mock.Anything,
				db.StorageObjectQueryFilter{
					CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{
						Limit: &limit, Offset: &offset,
					},
					TargetIDs:  []string{idOne, idTwo},
					Checksums:  []string{withSymbols, plain},
					UnusedOnly: true,
				},
				nil,
			).
			Return([]models.StorageObject{}, nil).
			Once()

		query := url.Values{
			"checksum": {withSymbols, plain},
			"id":       {idOne, idTwo},
			"unused":   {"true"},
			"limit":    {"10"},
			"offset":   {"5"},
		}
		req, err := http.NewRequest("GET", "/v1/objects?"+query.Encode(), nil)
		assert.Nil(err)

		respRecorder := serveOneArtifactRequest(
			uut, routeStorageObjects, uut.ListStorageObjects, req,
		)

		assert.Equal(http.StatusOK, respRecorder.Code)
		var parsed api.StorageObjectListResponse
		assert.Nil(json.Unmarshal(respRecorder.Body.Bytes(), &parsed))
		assert.Empty(parsed.Objects)
	})

	// `unused` is a flag: a bare `?unused` reads as true, and an explicit value is honoured.
	t.Run("unused flag", func(t *testing.T) {
		for query, expected := range map[string]bool{
			"unused":       true,
			"unused=true":  true,
			"unused=false": false,
		} {
			assert := assert.New(t)
			uut, mocks := buildArtifactAPIHandler(assert, t)

			mocks.artifacts.EXPECT().
				ListStorageObjects(
					mock.Anything, db.StorageObjectQueryFilter{UnusedOnly: expected}, nil,
				).
				Return([]models.StorageObject{}, nil).
				Once()

			req, err := http.NewRequest("GET", "/v1/objects?"+query, nil)
			assert.Nil(err)

			respRecorder := serveOneArtifactRequest(
				uut, routeStorageObjects, uut.ListStorageObjects, req,
			)

			assert.Equal(http.StatusOK, respRecorder.Code, "query '%s'", query)
		}
	})

	// A malformed query is the caller's to fix, and is caught before the manager is reached.
	t.Run("malformed query rejected before the manager", func(t *testing.T) {
		assert := assert.New(t)
		uut, _ := buildArtifactAPIHandler(assert, t)

		for _, query := range []string{
			"offset=not-a-number", "limit=not-a-number", "unused=maybe",
		} {
			req, err := http.NewRequest("GET", "/v1/objects?"+query, nil)
			assert.Nil(err)

			respRecorder := serveOneArtifactRequest(
				uut, routeStorageObjects, uut.ListStorageObjects, req,
			)

			assert.Equal(
				http.StatusBadRequest, respRecorder.Code, "query '%s' should be rejected", query,
			)
		}
	})

	// A checksum sent with its `+` unencoded arrives with a space. The persistence layer
	// refuses it as not a base64 SHA-256, rather than quietly matching nothing.
	t.Run("invalid filter is a bad request", func(t *testing.T) {
		assert := assert.New(t)
		uut, mocks := buildArtifactAPIHandler(assert, t)

		mangled := "47DEQpj8HBSa /TImW 5JCeuQeRkm5NMpJWZG3hSuFU="

		mocks.artifacts.EXPECT().
			ListStorageObjects(
				mock.Anything, db.StorageObjectQueryFilter{Checksums: []string{mangled}}, nil,
			).
			Return(nil, artifactDBFailure(goutils.NewValidationError(
				"storage object query filter is not valid", nil, true,
			))).
			Once()

		req, err := http.NewRequest(
			"GET", "/v1/objects?checksum=47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=", nil,
		)
		assert.Nil(err)

		respRecorder := serveOneArtifactRequest(
			uut, routeStorageObjects, uut.ListStorageObjects, req,
		)

		assert.Equal(http.StatusBadRequest, respRecorder.Code)
	})

	t.Run("persistence failure is a server error", func(t *testing.T) {
		assert := assert.New(t)
		uut, mocks := buildArtifactAPIHandler(assert, t)

		mocks.artifacts.EXPECT().
			ListStorageObjects(mock.Anything, db.StorageObjectQueryFilter{}, nil).
			Return(nil, artifactDBFailure(goutils.NewSQLError("simulated", nil, true))).
			Once()

		req, err := http.NewRequest("GET", "/v1/objects", nil)
		assert.Nil(err)

		respRecorder := serveOneArtifactRequest(
			uut, routeStorageObjects, uut.ListStorageObjects, req,
		)

		assert.Equal(http.StatusInternalServerError, respRecorder.Code)
	})
}

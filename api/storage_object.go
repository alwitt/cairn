// Package api - application REST API
package api //revive:disable-line:var-naming

import (
	"encoding/json"
	"net/http"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
)

// ======================================================================================
// Storage Objects - List

// StorageObjectListResponse response containing a list of storage objects
type StorageObjectListResponse struct {
	goutils.RestAPIBaseResponse
	// Objects the storage objects, oldest first
	Objects []models.StorageObject `json:"objects,omitempty" validate:"omitempty,dive"`
}

// ListStorageObjects godoc
// @Summary List storage objects
// @Description List the storage objects cairn holds, oldest first. Metadata only. A storage
// @Description object belongs to no workspace, so the listing covers the whole deployment.
// @Description Ask for a checksum to learn whether cairn already holds some content. A
// @Description checksum is base64, so it must be URL-encoded: a `+` sent as-is arrives as a
// @Description space, and the checksum is refused.
// @tags management
// @Produce json
// @Param X-Request-ID header string false "Request ID"
// @Param checksum query []string false "Filter by SHA-256 checksum, base64 and URL-encoded" collectionFormat(multi)
// @Param id query []string false "Filter by storage object ID" collectionFormat(multi)
// @Param unused query bool false "Only list objects no artifact version uses"
// @Param offset query int false "Number of leading entries to skip"
// @Param limit query int false "Max number of entries to return"
// @Success 200 {object} StorageObjectListResponse "success"
// @Failure 400 {object} goutils.RestAPIBaseResponse "error"
// @Failure 403 {object} goutils.RestAPIBaseResponse "error"
// @Failure 404 {string} string "error"
// @Failure 500 {object} goutils.RestAPIBaseResponse "error"
// @Router /v1/objects [get]
func (h ArtifactAPIHandler) ListStorageObjects(w http.ResponseWriter, r *http.Request) {
	var respCode int
	var response interface{}
	var handlerError error
	var errorMsg string
	logTags := h.GetLogTagsForContext(r.Context())
	defer func() {
		if handlerError != nil {
			logAPIHandlerError(logTags, handlerError, errorMsg)
			response = h.GetStdRESTErrorMsg(
				r.Context(), respCode, errorMsg, handlerError.Error(),
			)
		}
		if err := h.WriteRESTResponse(w, respCode, response, nil); err != nil {
			log.
				WithError(err).
				WithFields(goutils.UpdateCodePositionInTags(logTags)).
				Error("Failed to form response")
		}
	}()

	query := r.URL.Query()
	var filters db.StorageObjectQueryFilter

	// Parse pagination parameters
	page, msg, err := parsePagination(query)
	if err != nil {
		goutils.UpdateCodePositionInTags(logTags)
		handlerError, errorMsg, respCode = err, msg, http.StatusBadRequest
		return
	}
	filters.CommonListEntryQueryFilter = page

	// Parse the checksum and ID filter lists. Both are unique, so each selects an exact set.
	// The persistence layer checks each checksum is a base64 SHA-256.
	filters.Checksums = append(filters.Checksums, query["checksum"]...)
	filters.TargetIDs = append(filters.TargetIDs, query["id"]...)

	// Parse the unused flag: only objects no artifact version uses
	filters.UnusedOnly, msg, err = parseBoolFlag(query, "unused")
	if err != nil {
		goutils.UpdateCodePositionInTags(logTags)
		handlerError, errorMsg, respCode = err, msg, http.StatusBadRequest
		return
	}

	{
		t, _ := json.Marshal(&filters)
		log.
			WithFields(goutils.UpdateCodePositionInTags(logTags)).
			WithField("filters", string(t)).
			Debug("Listing storage objects")
	}

	objects, err := h.artifactMgr.ListStorageObjects(r.Context(), filters, nil)
	if err != nil {
		goutils.UpdateCodePositionInTags(logTags)
		handlerError = err
		errorMsg = "Failed to list storage objects"
		respCode = mapErrorToStatus(err)
		return
	}

	// Return the storage objects
	respCode = http.StatusOK
	response = StorageObjectListResponse{
		RestAPIBaseResponse: h.GetStdRESTSuccessMsg(r.Context()), Objects: objects,
	}
}

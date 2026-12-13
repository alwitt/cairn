// Package api - application REST API
package api //revive:disable-line:var-naming

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/gorilla/mux"
)

// methodHandlers DICT of method-endpoint handler
type methodHandlers map[string]http.HandlerFunc

// registerPathPrefix registers new method handler for a path prefix
func registerPathPrefix(parent *mux.Router, prefix string, handler methodHandlers) *mux.Router {
	router := parent.PathPrefix(prefix).Subrouter()
	for method, handler := range handler {
		router.Methods(method).Path("").HandlerFunc(handler)
	}
	return router
}

/*
withMiddleware wrap each handler in a method map with its own API handler's request logging and
payload dump middleware.

Applied per route rather than per router because one router tree is shared by several API
handlers, and the middleware logs each request under the log tags of the handler it was built
from - so a router level `Use` would attribute every request beneath it to whichever handler
happened to install it. Nesting a second `Use` on a sub-router does not fix that: gorilla/mux
applies a parent's middleware to a sub-router's matches as well, so both would run and every
request would be logged twice.

	@param handler goutils.RestAPIHandler - the API handler these endpoints belong to
	@param handlers methodHandlers - the method to endpoint handler map to wrap
	@returns the wrapped method to endpoint handler map
*/
func withMiddleware(handler goutils.RestAPIHandler, handlers methodHandlers) methodHandlers {
	wrapped := make(methodHandlers, len(handlers))
	for method, endpoint := range handlers {
		wrapped[method] = handler.LoggingMiddleware(
			handler.RequestPayloadDumpMiddleware(endpoint),
		)
	}
	return wrapped
}

/*
mapErrorToStatus map an error onto the HTTP status that describes it.

A manager or operator stacks its own error over the `goutils` error the layer beneath raised, so
the kind is read with `errors.As` rather than from the outermost type. Anything unrecognized - a
`SQLError` from a broken database, a `DockerError` from an unreachable daemon, an
`ObjectStoreError` - is the caller's problem to retry, not to correct, so it answers 500.

	@param err error - the failure to classify
	@returns the HTTP status code to answer with
*/
func mapErrorToStatus(err error) int {
	var validation goutils.ValidationError
	var badInput goutils.BadInputError
	var notFound goutils.NotFoundError
	var consistency goutils.ConsistencyError
	var revisionConflict models.ArtifactRevisionConflictError

	switch {
	case errors.As(err, &validation):
		return http.StatusBadRequest
	// What the caller supplied is well formed but wrong: a path outside the workspace volume
	// mount, a staging object key issued for another workspace, an object over the single-PUT
	// size cap, an artifact name already taken.
	case errors.As(err, &badInput):
		return http.StatusBadRequest
	case errors.As(err, &notFound):
		return http.StatusNotFound
	// A precondition the caller can act on: the workspace still has a volume (see DESIGN §4.3),
	// the volume is still mounted, the volume metadata can no longer be edited (§4.2), or the
	// artifact or version has no servable object to mint a GET URL for or move HEAD to (§7.1).
	case errors.As(err, &consistency):
		return http.StatusConflict
	// The artifact moved past the revision the caller expected (§7.5.2). The caller reads it
	// again and decides whether to retry.
	case errors.As(err, &revisionConflict):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

// logAPIHandlerError helper function to log errors encountered by the API handler. This is
// meant to be called right before the API handler function exits
//
// The `logTags` should capture the file and line number where the error is first encountered
// using `goutils.UpdateCodePositionInTags(logTags)`.
func logAPIHandlerError(logTags log.Fields, err error, msg string) {
	deepestErrorsWithStack := goutils.AllDeepestErrorsWithTrace(err)
	logEntry := log.WithError(err).WithFields(logTags)
	if deepestErrorsWithStack != nil {
		logEntry.Errorf(
			"[REST API Failure] %s:\n%s", msg, goutils.PrintErrorsWithTrace(deepestErrorsWithStack),
		)
	} else {
		logEntry.Errorf("[REST API Failure] %s", msg)
	}
}

/*
parsePagination parse the `offset` and `limit` query parameters of a listing. Their bounds are
checked by the persistence layer, which reports an invalid value as a validation failure.

	@param query url.Values - the request's query parameters
	@returns the pagination filter, with each field nil when not given. On failure, the message
	    to report and the parse error.
*/
func parsePagination(query url.Values) (db.CommonListEntryQueryFilter, string, error) {
	var page db.CommonListEntryQueryFilter
	if raw := query.Get("offset"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return db.CommonListEntryQueryFilter{}, "Query parameter 'offset' must be an integer", err
		}
		page.Offset = &parsed
	}
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return db.CommonListEntryQueryFilter{}, "Query parameter 'limit' must be an integer", err
		}
		page.Limit = &parsed
	}
	return page, "", nil
}

/*
parseObjectStateFilter parse the `state` query parameter of a listing: whether an entry has its
storage object. It takes one value at most. The value is validated by the persistence layer,
which reports an unknown state as a validation failure.

	@param query url.Values - the request's query parameters
	@param fallback models.HeadObjectStateENUM - the state to use when none is given
	@returns the state to filter on. On failure, the message to report and the error.
*/
func parseObjectStateFilter(
	query url.Values, fallback models.HeadObjectStateENUM,
) (models.HeadObjectStateENUM, string, error) {
	switch states := query["state"]; len(states) {
	case 0:
		return fallback, "", nil
	case 1:
		return models.HeadObjectStateENUM(states[0]), "", nil
	default:
		return "",
			"Query parameter 'state' takes one value: PRESENT, MISSING or ANY",
			goutils.NewBadInputError(fmt.Sprintf("%d state filters given", len(states)), nil, true)
	}
}

/*
parseBoolFlag parse a query parameter that is an on or off flag.

A bare `?name` reads as true. An explicit value is parsed, so `?name=false` behaves as though
the flag were absent.

	@param query url.Values - the request's query parameters
	@param name string - the flag's query parameter name
	@returns whether the flag is on. On failure, the message to report and the parse error.
*/
func parseBoolFlag(query url.Values, name string) (bool, string, error) {
	values, present := query[name]
	if !present {
		return false, "", nil
	}
	if len(values) == 0 || values[0] == "" {
		return true, "", nil
	}
	parsed, err := strconv.ParseBool(values[0])
	if err != nil {
		return false, fmt.Sprintf("Query parameter '%s' must be a boolean", name), err
	}
	return parsed, "", nil
}

/*
parseGetURLRequest parse the `presign` and `ttl` query parameters of a fetch that can also mint
a presigned GET URL.

`presign` is a flag (see `parseBoolFlag`).

The configured maximum TTL is both the ceiling and the default: a caller may ask for a shorter
lived link than the deployment allows - a reasonable thing to want for one that is about to be
shared - but never a longer one.

	@param query url.Values - the request's query parameters
	@param maxTTL time.Duration - the longest a GET URL may stay valid
	@returns whether a GET URL was asked for, and its TTL. On failure, the message to report and
	    the error.
*/
func parseGetURLRequest(
	query url.Values, maxTTL time.Duration,
) (bool, time.Duration, string, error) {
	withGetURL, msg, err := parseBoolFlag(query, "presign")
	if err != nil {
		return false, 0, msg, err
	}

	ttl := maxTTL
	if raw := query.Get("ttl"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return false, 0, "Query parameter 'ttl' must be an integer number of seconds", err
		}
		if parsed <= 0 {
			msg := "Query parameter 'ttl' must be a positive number of seconds"
			return false, 0, msg, goutils.NewValidationError(msg, nil, true)
		}
		if requested := time.Second * time.Duration(parsed); requested < ttl {
			ttl = requested
		}
	}

	return withGetURL, ttl, "", nil
}

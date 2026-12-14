package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alwitt/cairn/api"
	"github.com/alwitt/cairn/db"
	mockdb "github.com/alwitt/cairn/mocks/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func TestLivenessReady(t *testing.T) {
	logConfig := models.HTTPRequestLogging{
		LogLevel:        goutils.HTTPLogLevelWARN,
		HealthLogLevel:  goutils.HTTPLogLevelWARN,
		RequestIDHeader: "unit-test",
		DoNotLogHeaders: []string{},
	}

	// callReady run the readiness check over a database whose own check returns dbErr
	callReady := func(t *testing.T, dbErr error) *httptest.ResponseRecorder {
		database := mockdb.NewDatabase(t)
		database.EXPECT().Ready().Return(dbErr).Once()

		persistence := mockdb.NewClient(t)
		persistence.EXPECT().
			UseDatabaseInTransaction(mock.Anything, mock.Anything).
			RunAndReturn(
				func(ctx context.Context, coreLogic func(context.Context, db.Database) error) error {
					return coreLogic(ctx, database)
				},
			).
			Once()

		handler := api.NewLivenessHandler(persistence, logConfig, nil)
		recorder := httptest.NewRecorder()
		handler.Ready(recorder, httptest.NewRequest(http.MethodGet, "/liveness/ready", nil))
		return recorder
	}

	t.Run("ready when the database answers", func(t *testing.T) {
		recorder := callReady(t, nil)
		assert.Equal(t, http.StatusOK, recorder.Code)
	})

	t.Run("not ready when the database fails", func(t *testing.T) {
		recorder := callReady(t, errors.New("database is unreachable"))
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Contains(t, recorder.Body.String(), "not ready")
	})
}

func TestBuildMetricsCollectionServer(t *testing.T) {
	assert := assert.New(t)

	collector, err := goutils.GetNewMetricsCollector(log.Fields{}, nil)
	assert.Nil(err)
	collector.InstallApplicationMetrics()

	server := api.BuildMetricsCollectionServer(
		models.HTTPServerConfig{
			ListenOn: "127.0.0.1",
			Port:     9090,
			Timeouts: models.HTTPServerTimeoutConfig{
				ReadTimeout: 1, WriteTimeout: 2, IdleTimeout: 3,
			},
		},
		collector,
		"/metrics",
		4,
	)

	assert.Equal("127.0.0.1:9090", server.Addr)
	assert.Equal(time.Second, server.ReadTimeout)
	assert.Equal(2*time.Second, server.WriteTimeout)
	assert.Equal(3*time.Second, server.IdleTimeout)

	// The handler serves the collection endpoint, and nothing else
	recorder := httptest.NewRecorder()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(http.StatusOK, recorder.Code)
	assert.Contains(recorder.Body.String(), "go_goroutines")

	recorder = httptest.NewRecorder()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/other", nil))
	assert.Equal(http.StatusNotFound, recorder.Code)
}

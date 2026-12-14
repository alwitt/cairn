package db_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alwitt/cairn/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/apex/log"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListSystemEventsFilters(t *testing.T) {
	assert := assert.New(t)
	log.SetLevel(log.DebugLevel)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())
	log.WithField("db", testDB).Debug("Test database")

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	appName := fmt.Sprintf("ut-app-%s", ulid.Make().String())

	// Record three NEW_WORKSPACE events, noting the time between each one
	var gaps []time.Time
	var workspaceIDs []string
	for idx := range 3 {
		gaps = append(gaps, time.Now())
		assert.Nil(persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				workspace, err := dbClient.DefineNewWorkspace(ctx, db.NewWorkspaceParameter{
					Name: fmt.Sprintf("unit-test-workspace-%d", idx), AppName: appName,
				})
				workspaceIDs = append(workspaceIDs, workspace.ID)
				return err
			},
		))
	}
	gaps = append(gaps, time.Now())

	// listEvents list the NEW_WORKSPACE events with a filter, and return the workspace
	// IDs they name
	listEvents := func(filter db.SystemEventQueryFilter) ([]string, error) {
		filter.EventTypes = []models.SystemEventTypeENUM{models.SystemEventTypeNewWorkspace}
		var events []models.SystemEventAudit
		err := persistence.UseDatabaseInTransaction(
			utCtx, func(ctx context.Context, dbClient db.Database) error {
				var err error
				events, err = dbClient.ListSystemEvents(ctx, filter)
				return err
			},
		)
		if err != nil {
			return nil, err
		}
		validate := getUnitTestValidator(t)
		ids := []string{}
		for _, event := range events {
			parsed, err := event.ParseMetadata(validate)
			if err != nil {
				return nil, err
			}
			ids = append(ids, parsed.(models.SystemEventNewWorkspace).WorkspaceID)
		}
		return ids, nil
	}

	intPtr := func(v int) *int { return &v }

	for name, testCase := range map[string]struct {
		filter   db.SystemEventQueryFilter
		expected []string
	}{
		"no filter": {
			filter:   db.SystemEventQueryFilter{},
			expected: workspaceIDs,
		},
		"events after": {
			filter:   db.SystemEventQueryFilter{EventsAfter: &gaps[1]},
			expected: workspaceIDs[1:],
		},
		"events before": {
			filter:   db.SystemEventQueryFilter{EventsBefore: &gaps[1]},
			expected: workspaceIDs[:1],
		},
		"events between": {
			filter:   db.SystemEventQueryFilter{EventsAfter: &gaps[1], EventsBefore: &gaps[2]},
			expected: workspaceIDs[1:2],
		},
		"limit": {
			filter: db.SystemEventQueryFilter{
				CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: intPtr(2)},
			},
			expected: workspaceIDs[:2],
		},
		"limit and offset": {
			filter: db.SystemEventQueryFilter{
				CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{
					Limit: intPtr(2), Offset: intPtr(1),
				},
			},
			expected: workspaceIDs[1:],
		},
	} {
		t.Run(name, func(t *testing.T) {
			ids, err := listEvents(testCase.filter)
			require.NoError(t, err)
			require.Equal(t, testCase.expected, ids)
		})
	}

	// A filter that fails validation is rejected
	_, err := listEvents(db.SystemEventQueryFilter{
		CommonListEntryQueryFilter: db.CommonListEntryQueryFilter{Limit: intPtr(0)},
	})
	assert.NotNil(err)
	var validationErr goutils.ValidationError
	assert.ErrorAs(err, &validationErr)
}

func TestDatabaseReady(t *testing.T) {
	assert := assert.New(t)

	utCtx := context.Background()
	testDB := fmt.Sprintf("/tmp/cairn_ut_%s.db", ulid.Make().String())

	persistence := getUnitTestPersistence(utCtx, t, testDB)

	assert.Nil(persistence.UseDatabaseInTransaction(
		utCtx, func(_ context.Context, dbClient db.Database) error {
			return dbClient.Ready()
		},
	))
}

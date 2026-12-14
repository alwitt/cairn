package models_test

import (
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"gorm.io/datatypes"
)

func TestSystemEventAuditParseMetadata(t *testing.T) {
	assert := assert.New(t)

	validate := validator.New()
	assert.Nil(models.RegisterWithValidator(validate))

	workspaceID := uuid.NewString()

	// Case 0: metadata that matches its event type parses into that type's struct
	{
		event := models.SystemEventAudit{
			EventType: models.SystemEventTypeNewWorkspace,
			Metadata: datatypes.JSON(`{"workspace_id":"` + workspaceID +
				`","workspace_name":"unit-test-ws","volume_name":"unit-test-volume"}`),
		}
		parsed, err := event.ParseMetadata(validate)
		assert.Nil(err)
		assert.Equal(models.SystemEventNewWorkspace{
			WorkspaceID:   workspaceID,
			WorkspaceName: "unit-test-ws",
			VolumeName:    "unit-test-volume",
		}, parsed)
	}

	// Case 1: metadata that is not JSON
	{
		event := models.SystemEventAudit{
			EventType: models.SystemEventTypeNewWorkspace,
			Metadata:  datatypes.JSON(`not json`),
		}
		_, err := event.ParseMetadata(validate)
		var consistencyErr goutils.ConsistencyError
		assert.ErrorAs(err, &consistencyErr)
	}

	// Case 2: JSON that does not pass the event type's validation
	{
		event := models.SystemEventAudit{
			EventType: models.SystemEventTypeNewWorkspace,
			Metadata:  datatypes.JSON(`{"workspace_id":"not-a-uuid","workspace_name":"ws"}`),
		}
		_, err := event.ParseMetadata(validate)
		var validationErr goutils.ValidationError
		assert.ErrorAs(err, &validationErr)
	}

	// Case 3: an unknown event type
	{
		event := models.SystemEventAudit{
			EventType: models.SystemEventTypeENUM("UNKNOWN_EVENT"),
			Metadata:  datatypes.JSON(`{}`),
		}
		parsed, err := event.ParseMetadata(validate)
		assert.Nil(parsed)
		var consistencyErr goutils.ConsistencyError
		assert.ErrorAs(err, &consistencyErr)
	}
}

package models_test

import (
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/stretchr/testify/assert"
)

func TestWorkspaceValidVolumeNextState(t *testing.T) {
	assert := assert.New(t)

	known := []models.WorkspaceVolumeStateENUM{
		models.WorkspaceVolumeStateNone, models.WorkspaceVolumeStateReady,
	}

	// Case 0: every move between the known states is allowed, including staying put
	for _, current := range known {
		for _, next := range known {
			workspace := models.Workspace{VolumeName: "unit-test-volume", VolumeState: current}
			assert.Nil(workspace.ValidVolumeNextState(next), "%s -> %s", current, next)
		}
	}

	// Case 1: a workspace in an unknown state can't move
	{
		workspace := models.Workspace{VolumeName: "unit-test-volume", VolumeState: "UNKNOWN"}
		assert.NotNil(workspace.ValidVolumeNextState(models.WorkspaceVolumeStateReady))
	}

	// Case 2: a workspace can't move to an unknown state
	for _, current := range known {
		workspace := models.Workspace{VolumeName: "unit-test-volume", VolumeState: current}
		assert.NotNil(workspace.ValidVolumeNextState("UNKNOWN"), "%s -> UNKNOWN", current)
	}
}

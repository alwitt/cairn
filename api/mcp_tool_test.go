package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/alwitt/cairn/api"
	"github.com/alwitt/cairn/artifact"
	"github.com/alwitt/cairn/db"
	mockartifact "github.com/alwitt/cairn/mocks/artifact"
	mockworkspace "github.com/alwitt/cairn/mocks/workspace"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// mcpToolNames every tool DESIGN §7.2 specifies. A tool an agent can see is a tool it will
// try, so the registration test holds the advertised set to exactly this.
var mcpToolNames = []string{
	"get_workspace",
	"list_workspaces",
	"list_artifacts",
	"download_artifact",
	"upload_artifact",
	"update_artifact",
	"delete_artifact",
	"rename_artifact",
	"read_text_artifact",
	"create_text_artifact",
	"edit_text_artifact",
	"read_image_artifact",
}

// mcpToolMocks the mocked collaborators an MCP handler under test drives. Every one fails the
// test on an unarranged call, which is how several cases assert that a tool stopped before it
// reached the next layer.
type mcpToolMocks struct {
	workspaces *mockworkspace.Manager
	artifacts  *mockartifact.Manager
	operator   *mockartifact.Operator
}

// buildMCPToolSession stand up the handler, register every tool against a real MCP server, and
// connect a client to it over an in-memory transport pair.
//
// The tools are driven through the actual protocol rather than by calling their handler
// closures: the closures are unexported, and more to the point a direct call would skip the
// generated input schema, which is the part most likely to be wrong.
func buildMCPToolSession(t *testing.T) (*mcp.ClientSession, mcpToolMocks) {
	assert := assert.New(t)
	ctxt := context.Background()

	mocks := mcpToolMocks{
		workspaces: mockworkspace.NewManager(t),
		artifacts:  mockartifact.NewManager(t),
		operator:   mockartifact.NewOperator(t),
	}

	handler, err := api.NewMCPHandler(
		unitTestAppName,
		mocks.workspaces,
		mocks.artifacts,
		mocks.operator,
		models.HTTPRequestLogging{
			LogLevel:        goutils.HTTPLogLevelWARN,
			HealthLogLevel:  goutils.HTTPLogLevelWARN,
			RequestIDHeader: "unit-test",
			DoNotLogHeaders: []string{},
		},
	)
	assert.Nil(err)

	server := mcp.NewServer(&mcp.Implementation{Name: "cairn", Version: "unit-test"}, nil)
	assert.Nil(handler.RegisterTools(server))

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctxt, serverTransport, nil)
	assert.Nil(err)

	client := mcp.NewClient(&mcp.Implementation{Name: "unit-test-agent", Version: "unit-test"}, nil)
	clientSession, err := client.Connect(ctxt, clientTransport, nil)
	assert.Nil(err)

	t.Cleanup(func() {
		_ = clientSession.Close()
		_ = serverSession.Wait()
	})

	return clientSession, mocks
}

// callMCPTool invoke one tool by name. A transport level failure fails the test outright; a
// tool level refusal comes back on the result as IsError, which is what the cases assert on.
func callMCPTool(
	t *testing.T, session *mcp.ClientSession, name string, args map[string]interface{},
) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(
		context.Background(), &mcp.CallToolParams{Name: name, Arguments: args},
	)
	assert.Nil(t, err)
	assert.NotNil(t, result)
	return result
}

// decodeMCPStructured decode a tool result's structured content into the response type the tool
// declares. It arrives as generic JSON over the wire, so this is the round trip a real MCP
// client performs to get a typed value back.
func decodeMCPStructured(t *testing.T, result *mcp.CallToolResult, out interface{}) {
	t.Helper()
	raw, err := json.Marshal(result.StructuredContent)
	assert.Nil(t, err)
	assert.Nil(t, json.Unmarshal(raw, out))
}

// mcpResultText read the single text block an action tool's confirmation is carried in.
func mcpResultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	assert.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	assert.True(t, ok)
	return text.Text
}

// TestMCPRegisterTools validates what the agent facing catalog advertises. Everything DESIGN
// §7.2 specifies must be there, nothing else may be, and each entry needs the description and
// input schema an agent forms its call from.
func TestMCPRegisterTools(t *testing.T) {
	assert := assert.New(t)

	session, _ := buildMCPToolSession(t)

	listed, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	assert.Nil(err)

	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		assert.NotEmpty(tool.Description, "tool '%s' has no description", tool.Name)
		assert.NotNil(tool.InputSchema, "tool '%s' has no input schema", tool.Name)
	}
	assert.ElementsMatch(mcpToolNames, names)
}

// TestMCPGetWorkspaceTool validates the get_workspace tool.
func TestMCPGetWorkspaceTool(t *testing.T) {
	// Case 1: the name is resolved through the manager and answered with the narrow
	// projection.
	t.Run("resolves a workspace by name", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 3, nil).
			Once()

		result := callMCPTool(
			t, session, "get_workspace", map[string]interface{}{"workspace_name": workspace.Name},
		)
		assert.False(result.IsError)

		var decoded api.MCPGetWorkspaceResp
		decodeMCPStructured(t, result, &decoded)
		assert.Equal(workspace.Name, decoded.Workspace.Name)
		assert.Equal(models.WorkspaceVolumeStateReady, decoded.Workspace.VolumeState)
		assert.Equal(workspace.CreatedAt, decoded.Workspace.CreatedAt)
	})

	// Case 2: the mount count the manager returns alongside the entry is dropped. The agent
	// cannot act on it, and DESIGN §7.2 no longer reports it.
	t.Run("drops the volume mount count", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 7, nil).
			Once()

		result := callMCPTool(
			t, session, "get_workspace", map[string]interface{}{"workspace_name": workspace.Name},
		)
		assert.False(result.IsError)

		raw, err := json.Marshal(result.StructuredContent)
		assert.Nil(err)
		assert.NotContains(string(raw), "mount_count")
		assert.NotContains(string(raw), "7")
	})

	// Case 3: an unknown workspace is a tool level refusal carrying the manager's reason, not a
	// transport failure.
	t.Run("refuses an unknown workspace", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, "no-such-ws", nil).
			Return(models.Workspace{}, 0, dbFailure(unknownWorkspace("no-such-ws"))).
			Once()

		result := callMCPTool(
			t, session, "get_workspace", map[string]interface{}{"workspace_name": "no-such-ws"},
		)
		assert.True(result.IsError)
	})

	// Case 4: a name outside the permitted charset never reaches the manager. `valid_name` is
	// not expressible in the generated input schema, so this exercises the handler's own
	// validate pass - and the mocks failing on an unarranged call are what assert it stopped.
	t.Run("rejects a malformed workspace name", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(
			t, session, "get_workspace", map[string]interface{}{"workspace_name": "has spaces"},
		)
		assert.True(result.IsError)
		// The handler's own message, not the schema validator's - the schema accepts any
		// string here, so a refusal from it would mean something else went wrong.
		assert.Contains(mcpResultText(t, result), "get_workspace parameters are not valid")
	})
}

// TestMCPListWorkspacesTool validates the list_workspaces tool.
func TestMCPListWorkspacesTool(t *testing.T) {
	// Case 1: the listing options reach the persistence filter, and every entry comes back
	// projected.
	t.Run("translates the listing options", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspaces := []models.Workspace{
			mcpSampleWorkspace("first-ws", models.WorkspaceVolumeStateReady),
			mcpSampleWorkspace("second-ws", models.WorkspaceVolumeStateReady),
		}

		mocks.workspaces.EXPECT().
			ListWorkspaces(mock.Anything, mock.Anything, nil).
			RunAndReturn(func(
				_ context.Context, filters db.WorkspaceQueryFilter, _ db.Database,
			) ([]models.Workspace, error) {
				assert.Equal([]string{"first-ws", "second-ws"}, filters.TargetNames)
				assert.Equal(
					[]models.WorkspaceVolumeStateENUM{models.WorkspaceVolumeStateReady},
					filters.VolumeStates,
				)
				assert.Equal(10, *filters.Limit)
				assert.Equal(5, *filters.Offset)
				return workspaces, nil
			}).
			Once()

		result := callMCPTool(t, session, "list_workspaces", map[string]interface{}{
			"workspace_names": []string{"first-ws", "second-ws"},
			"volume_states":   []string{string(models.WorkspaceVolumeStateReady)},
			"limit":           10,
			"offset":          5,
		})
		assert.False(result.IsError)

		var decoded api.MCPListWorkspacesResp
		decodeMCPStructured(t, result, &decoded)
		assert.Len(decoded.Workspaces, 2)
		assert.Equal("first-ws", decoded.Workspaces[0].Name)
		assert.Equal("second-ws", decoded.Workspaces[1].Name)
	})

	// Case 2: an unfiltered call selects no volume state at all - unlike the artifact listing,
	// there is no state a workspace listing keeps back.
	t.Run("applies no volume state default", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)

		mocks.workspaces.EXPECT().
			ListWorkspaces(mock.Anything, mock.Anything, nil).
			RunAndReturn(func(
				_ context.Context, filters db.WorkspaceQueryFilter, _ db.Database,
			) ([]models.Workspace, error) {
				assert.Empty(filters.VolumeStates)
				assert.Empty(filters.TargetNames)
				return nil, nil
			}).
			Once()

		result := callMCPTool(t, session, "list_workspaces", map[string]interface{}{})
		assert.False(result.IsError)

		var decoded api.MCPListWorkspacesResp
		decodeMCPStructured(t, result, &decoded)
		assert.Empty(decoded.Workspaces)
	})

	// Case 3: a persistence failure is a tool level refusal.
	t.Run("refuses on a persistence failure", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)

		mocks.workspaces.EXPECT().
			ListWorkspaces(mock.Anything, mock.Anything, nil).
			Return(nil, dbFailure(goutils.NewSQLError("simulated", nil, true))).
			Once()

		result := callMCPTool(t, session, "list_workspaces", map[string]interface{}{})
		assert.True(result.IsError)
	})

	// Case 4: a name filter outside the permitted charset is refused before the manager.
	t.Run("rejects a malformed workspace name filter", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "list_workspaces", map[string]interface{}{
			"workspace_names": []string{"has spaces"},
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "list_workspaces parameters are not valid")
	})
}

// TestMCPListArtifactsTool validates the list_artifacts tool.
func TestMCPListArtifactsTool(t *testing.T) {
	// Case 1: the workspace is resolved first, then its artifacts listed with the translated
	// filter.
	t.Run("resolves the workspace then lists", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		description := "artifact description"
		artifacts := []models.ArtifactWithHead{
			mcpSampleArtifact(workspace.ID, "report-tar", &description),
		}

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			ListWorkspaceArtifacts(mock.Anything, workspace, mock.Anything, nil).
			RunAndReturn(func(
				_ context.Context,
				_ models.Workspace,
				filters db.ArtifactQueryFilter,
				_ db.Database,
			) ([]models.ArtifactWithHead, error) {
				assert.Equal([]string{"report-tar"}, filters.TargetNames)
				assert.Equal(20, *filters.Limit)
				return artifacts, nil
			}).
			Once()

		result := callMCPTool(t, session, "list_artifacts", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_names": []string{"report-tar"},
			"limit":          20,
		})
		assert.False(result.IsError)

		var decoded api.MCPListArtifactsResp
		decodeMCPStructured(t, result, &decoded)
		assert.Len(decoded.Artifacts, 1)
		assert.Equal("report-tar", decoded.Artifacts[0].Name)
		assert.Equal(&description, decoded.Artifacts[0].Description)
		assert.Equal(models.HeadObjectStatePresent, decoded.Artifacts[0].State)
	})

	// Case 2: omitting the state asks the persistence layer for PRESENT only. An unset state
	// there means `ANY`, which would show an agent the lost content it never asked about (see
	// DESIGN §7.1).
	t.Run("defaults the state to PRESENT", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			ListWorkspaceArtifacts(mock.Anything, workspace, mock.Anything, nil).
			RunAndReturn(func(
				_ context.Context,
				_ models.Workspace,
				filters db.ArtifactQueryFilter,
				_ db.Database,
			) ([]models.ArtifactWithHead, error) {
				assert.Equal(models.HeadObjectStatePresent, filters.HeadObjectState)
				return nil, nil
			}).
			Once()

		result := callMCPTool(t, session, "list_artifacts", map[string]interface{}{
			"workspace_name": workspace.Name,
		})
		assert.False(result.IsError)
	})

	// Case 3: an explicit state is passed through, which is how a caller asks for the artifacts
	// whose content was lost while triaging.
	t.Run("passes an explicit state through", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			ListWorkspaceArtifacts(mock.Anything, workspace, mock.Anything, nil).
			RunAndReturn(func(
				_ context.Context,
				_ models.Workspace,
				filters db.ArtifactQueryFilter,
				_ db.Database,
			) ([]models.ArtifactWithHead, error) {
				assert.Equal(models.HeadObjectStateMissing, filters.HeadObjectState)
				return nil, nil
			}).
			Once()

		result := callMCPTool(t, session, "list_artifacts", map[string]interface{}{
			"workspace_name": workspace.Name,
			"state":          string(models.HeadObjectStateMissing),
		})
		assert.False(result.IsError)
	})

	// Case 4: an unknown workspace is answered before the artifact manager is touched. The
	// artifact mock failing on an unarranged call is the assertion.
	t.Run("refuses an unknown workspace before listing", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, "no-such-ws", nil).
			Return(models.Workspace{}, 0, dbFailure(unknownWorkspace("no-such-ws"))).
			Once()

		result := callMCPTool(t, session, "list_artifacts", map[string]interface{}{
			"workspace_name": "no-such-ws",
		})
		assert.True(result.IsError)
	})

	// Case 5: a name filter outside the permitted charset is refused before any lookup.
	t.Run("rejects a malformed artifact name filter", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "list_artifacts", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_names": []string{"has spaces"},
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "list_artifacts parameters are not valid")
	})

	// Case 6: a persistence failure while listing is a tool level refusal.
	t.Run("refuses on a listing failure", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			ListWorkspaceArtifacts(mock.Anything, workspace, mock.Anything, nil).
			Return(nil, artifactDBFailure(goutils.NewSQLError("simulated", nil, true))).
			Once()

		result := callMCPTool(t, session, "list_artifacts", map[string]interface{}{
			"workspace_name": workspace.Name,
		})
		assert.True(result.IsError)
	})
}

// TestMCPDownloadArtifactTool validates the download_artifact tool.
func TestMCPDownloadArtifactTool(t *testing.T) {
	// Case 1: workspace then artifact are resolved, and both entries plus the target path reach
	// the operator.
	t.Run("resolves both entries then downloads", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "report-tar", nil)
		targetPath := models.WorkspaceMountPath + "/out/report.tar"

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, entry.Name, nil).
			Return(entry, nil).
			Once()
		mocks.operator.EXPECT().
			DownloadArtifact(mock.Anything, workspace, entry, targetPath).
			Return(nil).
			Once()

		result := callMCPTool(t, session, "download_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"target_path":    targetPath,
		})
		assert.False(result.IsError)

		confirmation := mcpResultText(t, result)
		assert.Contains(confirmation, entry.Name)
		assert.Contains(confirmation, workspace.Name)
		assert.Contains(confirmation, targetPath)
	})

	// Case 2: an unknown artifact is answered before the operator runs, so a bad name costs no
	// container.
	t.Run("refuses an unknown artifact before the operator", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, "no-such-artifact", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(unknownArtifact("no-such-artifact"))).
			Once()

		result := callMCPTool(t, session, "download_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "no-such-artifact",
			"target_path":    models.WorkspaceMountPath + "/out/report.tar",
		})
		assert.True(result.IsError)
	})

	// Case 3: the operator owns the path and volume preconditions, so its refusal - a path
	// outside the mount, a workspace with no runtime volume - is what the agent is told.
	t.Run("surfaces an operator refusal", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateNone)
		entry := mcpSampleArtifact(workspace.ID, "report-tar", nil)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, entry.Name, nil).
			Return(entry, nil).
			Once()
		mocks.operator.EXPECT().
			DownloadArtifact(mock.Anything, workspace, entry, mock.Anything).
			Return(artifactOpFailure(goutils.NewBadInputError(
				"workspace has no runtime volume", nil, true,
			))).
			Once()

		result := callMCPTool(t, session, "download_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"target_path":    models.WorkspaceMountPath + "/out/report.tar",
		})
		assert.True(result.IsError)
	})

	// Case 4: a name outside the permitted charset is refused before any lookup.
	t.Run("rejects a malformed artifact name before any lookup", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "download_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "not a valid name",
			"target_path":    models.WorkspaceMountPath + "/out/report.tar",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "download_artifact parameters are not valid")
	})

	// Case 5: an unknown workspace is refused before the artifact lookup.
	t.Run("refuses an unknown workspace before the artifact lookup", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, "no-such-ws", nil).
			Return(models.Workspace{}, 0, dbFailure(unknownWorkspace("no-such-ws"))).
			Once()

		result := callMCPTool(t, session, "download_artifact", map[string]interface{}{
			"workspace_name": "no-such-ws",
			"artifact_name":  "report-tar",
			"target_path":    models.WorkspaceMountPath + "/out/report.tar",
		})
		assert.True(result.IsError)
	})
}

// TestMCPUploadArtifactTool validates the upload_artifact tool.
func TestMCPUploadArtifactTool(t *testing.T) {
	// Case 1: the workspace is resolved and the operator is handed the source path, the new
	// name, and the description. No artifact lookup happens - the name is meant to be free, and
	// the operator pre-checks that itself. The agent gets both the confirmation and the revision
	// as a field.
	t.Run("resolves the workspace then uploads", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		description := "collected scan output"
		sourcePath := models.WorkspaceMountPath + "/work/scan.json"
		created := mcpSampleArtifact(workspace.ID, "scan-json", &description)
		created.Revision = 1

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.operator.EXPECT().
			UploadArtifact(mock.Anything, workspace, sourcePath, "scan-json", &description, nil).
			Return(created, nil).
			Once()

		result := callMCPTool(t, session, "upload_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"source_path":    sourcePath,
			"artifact_name":  "scan-json",
			"description":    description,
		})
		assert.False(result.IsError)

		confirmation := mcpResultText(t, result)
		assert.Contains(confirmation, "scan-json")
		assert.Contains(confirmation, workspace.Name)
		assert.Contains(confirmation, sourcePath)
		assert.Contains(confirmation, "revision 1")

		// the confirmation is repeated for clients that show only the structured result
		var decoded api.MCPUploadArtifactResp
		decodeMCPStructured(t, result, &decoded)
		assert.Equal(int64(1), decoded.Revision)
		assert.Equal(confirmation, decoded.Message)
	})

	// Case 2: the description is optional, and its absence reaches the operator as nil rather
	// than as an empty string.
	t.Run("carries an absent description through as nil", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		sourcePath := models.WorkspaceMountPath + "/work/scan.json"

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.operator.EXPECT().
			UploadArtifact(
				mock.Anything, workspace, sourcePath, "scan-json", (*string)(nil), nil,
			).
			Return(mcpSampleArtifact(workspace.ID, "scan-json", nil), nil).
			Once()

		result := callMCPTool(t, session, "upload_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"source_path":    sourcePath,
			"artifact_name":  "scan-json",
		})
		assert.False(result.IsError)
	})

	// Case 3: a name outside the permitted charset never reaches the operator, which is the
	// whole point of validating here - the schema cannot express the charset, and the database
	// would only catch it after both containers had already run.
	t.Run("rejects a malformed artifact name before the operator", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "upload_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"source_path":    models.WorkspaceMountPath + "/work/scan.json",
			"artifact_name":  "not a valid name",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "upload_artifact parameters are not valid")
	})

	// Case 4: the operator's refusal of a taken name is what the agent is told.
	t.Run("surfaces an operator refusal", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.operator.EXPECT().
			UploadArtifact(
				mock.Anything, workspace, mock.Anything, "scan-json", mock.Anything, nil,
			).
			Return(models.ArtifactWithHead{}, artifactOpFailure(goutils.NewBadInputError(
				"artifact name is already taken", nil, true,
			))).
			Once()

		result := callMCPTool(t, session, "upload_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"source_path":    models.WorkspaceMountPath + "/work/scan.json",
			"artifact_name":  "scan-json",
		})
		assert.True(result.IsError)
	})

	// Case 5: an unknown workspace is refused before the operator runs.
	t.Run("refuses an unknown workspace before the operator", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, "no-such-ws", nil).
			Return(models.Workspace{}, 0, dbFailure(unknownWorkspace("no-such-ws"))).
			Once()

		result := callMCPTool(t, session, "upload_artifact", map[string]interface{}{
			"workspace_name": "no-such-ws",
			"source_path":    models.WorkspaceMountPath + "/work/scan.json",
			"artifact_name":  "scan-json",
		})
		assert.True(result.IsError)
	})
}

// TestMCPUpdateArtifactTool validates the update_artifact tool.
func TestMCPUpdateArtifactTool(t *testing.T) {
	// Case 1: unlike upload, the artifact is resolved first - update replaces an existing
	// entry, and resolving it is the pre-container check that it exists (see DESIGN §7.3). The
	// revision reported is the one the update returns, one past the resolved entry's, so a
	// revision read off the resolved entry would fail this.
	t.Run("resolves both entries then updates", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "scan-json", nil)
		sourcePath := models.WorkspaceMountPath + "/work/scan.json"
		updated := entry
		updated.Revision = entry.Revision + 1

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, entry.Name, nil).
			Return(entry, nil).
			Once()
		mocks.operator.EXPECT().
			UpdateArtifact(mock.Anything, workspace, entry, sourcePath, nil).
			Return(updated, nil).
			Once()

		result := callMCPTool(t, session, "update_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"source_path":    sourcePath,
		})
		assert.False(result.IsError)

		confirmation := mcpResultText(t, result)
		assert.Contains(confirmation, entry.Name)
		assert.Contains(confirmation, sourcePath)
		assert.Contains(confirmation, fmt.Sprintf("revision %d", updated.Revision))

		// the confirmation is repeated for clients that show only the structured result
		var decoded api.MCPUpdateArtifactResp
		decodeMCPStructured(t, result, &decoded)
		assert.Equal(updated.Revision, decoded.Revision)
		assert.Equal(confirmation, decoded.Message)
	})

	// Case 2: an unknown artifact is refused before the operator, so the two containers are
	// never spent on a target that does not exist.
	t.Run("refuses an unknown artifact before the operator", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, "no-such-artifact", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(unknownArtifact("no-such-artifact"))).
			Once()

		result := callMCPTool(t, session, "update_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "no-such-artifact",
			"source_path":    models.WorkspaceMountPath + "/work/scan.json",
		})
		assert.True(result.IsError)
	})

	// Case 3: a name outside the permitted charset is refused before any lookup.
	t.Run("rejects a malformed artifact name before any lookup", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "update_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "not a valid name",
			"source_path":    models.WorkspaceMountPath + "/work/scan.json",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "update_artifact parameters are not valid")
	})

	// Case 4: the operator's refusal, such as a source file that is gone, is what the agent is
	// told.
	t.Run("surfaces an operator refusal", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "scan-json", nil)

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.operator.EXPECT().
			UpdateArtifact(mock.Anything, workspace, entry, mock.Anything, nil).
			Return(models.ArtifactWithHead{}, artifactOpFailure(goutils.NewBadInputError(
				"source file not found", nil, true,
			))).
			Once()

		result := callMCPTool(t, session, "update_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"source_path":    models.WorkspaceMountPath + "/work/gone.json",
		})
		assert.True(result.IsError)
	})
}

// TestMCPDeleteArtifactTool validates the delete_artifact tool.
func TestMCPDeleteArtifactTool(t *testing.T) {
	// Case 1: the name is resolved to an entry and the deletion is issued by ID - the name only
	// ever exists at this boundary (see DESIGN §3).
	t.Run("resolves the artifact then deletes by ID", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "report-tar", nil)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, entry.Name, nil).
			Return(entry, nil).
			Once()
		mocks.artifacts.EXPECT().
			DeleteArtifact(mock.Anything, entry.ID, nil).
			Return(nil).
			Once()

		result := callMCPTool(t, session, "delete_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
		})
		assert.False(result.IsError)

		confirmation := mcpResultText(t, result)
		assert.Contains(confirmation, entry.Name)
		assert.Contains(confirmation, workspace.Name)
	})

	// Case 2: an unknown artifact is refused before the delete is issued.
	t.Run("refuses an unknown artifact", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, "no-such-artifact", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(unknownArtifact("no-such-artifact"))).
			Once()

		result := callMCPTool(t, session, "delete_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "no-such-artifact",
		})
		assert.True(result.IsError)
	})

	// Case 3: a name outside the permitted charset is refused before any lookup.
	t.Run("rejects a malformed artifact name before any lookup", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "delete_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "not a valid name",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "delete_artifact parameters are not valid")
	})

	// Case 4: a persistence failure on the delete is a tool level refusal.
	t.Run("surfaces a delete failure", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "report-tar", nil)

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			DeleteArtifact(mock.Anything, entry.ID, nil).
			Return(artifactDBFailure(goutils.NewSQLError("simulated", nil, true))).
			Once()

		result := callMCPTool(t, session, "delete_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
		})
		assert.True(result.IsError)
	})
}

// TestMCPRenameArtifactTool validates the rename_artifact tool.
func TestMCPRenameArtifactTool(t *testing.T) {
	// Case 1: the current name is resolved to an entry and the rename is issued by ID.
	t.Run("resolves the artifact then renames by ID", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "report-tar", nil)

		renamed := entry
		renamed.Name = "final-report-tar"

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, entry.Name, nil).
			Return(entry, nil).
			Once()
		mocks.artifacts.EXPECT().
			RenameArtifact(mock.Anything, entry.ID, "final-report-tar", nil).
			Return(renamed, nil).
			Once()

		result := callMCPTool(t, session, "rename_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"new_name":       "final-report-tar",
		})
		assert.False(result.IsError)

		confirmation := mcpResultText(t, result)
		assert.Contains(confirmation, entry.Name)
		assert.Contains(confirmation, "final-report-tar")
	})

	// Case 2: a malformed new name is rejected before either manager call. The charset is not
	// expressible in the input schema, so only the handler's validate pass catches it.
	t.Run("rejects a malformed new name", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "rename_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "report-tar",
			"new_name":       "has/slash",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "rename_artifact parameters are not valid")
	})

	// Case 3: names are unique within a workspace and that constraint is the real guard, so a
	// collision surfaces from the rename rather than from a pre-check.
	t.Run("surfaces a name collision from the rename", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "report-tar", nil)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, entry.Name, nil).
			Return(entry, nil).
			Once()
		mocks.artifacts.EXPECT().
			RenameArtifact(mock.Anything, entry.ID, "taken-name", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(
				goutils.NewSQLError("unique constraint violated", nil, true),
			)).
			Once()

		result := callMCPTool(t, session, "rename_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"new_name":       "taken-name",
		})
		assert.True(result.IsError)
	})

	// Case 4: an unknown artifact is refused before the rename is issued.
	t.Run("refuses an unknown artifact", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, "no-such-artifact", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(unknownArtifact("no-such-artifact"))).
			Once()

		result := callMCPTool(t, session, "rename_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "no-such-artifact",
			"new_name":       "new-name",
		})
		assert.True(result.IsError)
	})
}

// expectMCPArtifactResolved arrange for a workspace name then an artifact name to resolve to
// their entries.
func expectMCPArtifactResolved(
	mocks mcpToolMocks, workspace models.Workspace, entry models.ArtifactWithHead,
) {
	mocks.workspaces.EXPECT().
		GetWorkspaceByName(mock.Anything, workspace.Name, nil).
		Return(workspace, 0, nil).
		Once()
	mocks.artifacts.EXPECT().
		GetArtifactByName(mock.Anything, workspace, entry.Name, nil).
		Return(entry, nil).
		Once()
}

// TestMCPReadTextArtifactTool validates the read_text_artifact tool.
func TestMCPReadTextArtifactTool(t *testing.T) {
	// Case 1: with no range given, the read starts at line 1 with no limit, and the revision the
	// agent is shown is the one the content was read from.
	t.Run("resolves the artifact then reads from line 1", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateNone)
		entry := mcpSampleArtifact(workspace.ID, "notes", nil)
		readFrom := entry
		readFrom.Revision = entry.Revision + 1

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			ReadTextArtifactContent(mock.Anything, entry, 1, (*int)(nil)).
			Return(artifact.TextArtifactContent{
				Artifact:   readFrom,
				Content:    "one\ntwo\n",
				StartLine:  1,
				TotalLines: 2,
				LineEnding: models.TextLineEndingLF,
			}, nil).
			Once()

		result := callMCPTool(t, session, "read_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
		})
		assert.False(result.IsError)

		var decoded api.MCPReadTextArtifactResp
		decodeMCPStructured(t, result, &decoded)
		assert.Equal("one\ntwo\n", decoded.Content)
		assert.Equal(1, decoded.StartLine)
		assert.Equal(2, decoded.TotalLines)
		assert.Equal(readFrom.Revision, decoded.Revision)
		assert.Equal(models.TextLineEndingLF, decoded.LineEnding)
	})

	// Case 2: an explicit range is passed through, and line numbers are added on request.
	t.Run("passes the range through and numbers lines", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "notes", nil)

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			ReadTextArtifactContent(
				mock.Anything,
				entry,
				2,
				mock.MatchedBy(func(limit *int) bool { return limit != nil && *limit == 1 }),
			).
			Return(artifact.TextArtifactContent{
				Artifact:   entry,
				Content:    "two\n",
				StartLine:  2,
				TotalLines: 3,
				LineEnding: models.TextLineEndingCRLF,
			}, nil).
			Once()

		result := callMCPTool(t, session, "read_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"offset":         2,
			"limit":          1,
			"line_numbers":   true,
		})
		assert.False(result.IsError)

		var decoded api.MCPReadTextArtifactResp
		decodeMCPStructured(t, result, &decoded)
		assert.Equal("2\ttwo\n", decoded.Content)
		assert.Equal(models.TextLineEndingCRLF, decoded.LineEnding)
	})

	// Case 3: lines are numbered from 1, so a zero offset is rejected before any lookup.
	t.Run("rejects a zero offset before any lookup", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "read_text_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "notes",
			"offset":         0,
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "read_text_artifact parameters are not valid")
	})

	// Case 4: an unknown artifact is answered before any read.
	t.Run("refuses an unknown artifact before reading", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, "no-such-artifact", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(unknownArtifact("no-such-artifact"))).
			Once()

		result := callMCPTool(t, session, "read_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "no-such-artifact",
		})
		assert.True(result.IsError)
	})

	// Case 5: the manager owns the plain text checks, and its reason reaches the agent.
	t.Run("surfaces the manager's refusal", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "archive", nil)

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			ReadTextArtifactContent(mock.Anything, entry, 1, (*int)(nil)).
			Return(artifact.TextArtifactContent{}, artifactMgrFailure(goutils.NewBadInputError(
				"artifact is 'application/zip', not a plain text artifact", nil, true,
			))).
			Once()

		result := callMCPTool(t, session, "read_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "not a plain text artifact")
	})
}

// TestMCPCreateTextArtifactTool validates the create_text_artifact tool.
func TestMCPCreateTextArtifactTool(t *testing.T) {
	// Case 1: the workspace is resolved and the manager is handed the content, the new name, and
	// the description. No artifact lookup happens - the manager pre-checks the name itself. The
	// agent gets both the confirmation and the revision as a field.
	t.Run("resolves the workspace then creates", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateNone)
		description := "running notes"
		content := "first line\r\nsecond line\r\n"
		created := mcpSampleArtifact(workspace.ID, "notes", &description)
		created.Revision = 1

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			CreateTextArtifact(mock.Anything, workspace, content, "notes", &description, nil).
			Return(created, nil).
			Once()

		result := callMCPTool(t, session, "create_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "notes",
			"content":        content,
			"description":    description,
		})
		assert.False(result.IsError)

		confirmation := mcpResultText(t, result)
		assert.Contains(confirmation, "notes")
		assert.Contains(confirmation, workspace.Name)
		assert.Contains(confirmation, "revision 1")

		// the confirmation is repeated for clients that show only the structured result
		var decoded api.MCPCreateTextArtifactResp
		decodeMCPStructured(t, result, &decoded)
		assert.Equal(int64(1), decoded.Revision)
		assert.Equal(confirmation, decoded.Message)
	})

	// Case 2: the description is optional, and its absence reaches the manager as nil. An empty
	// file is a legitimate artifact, so empty content is passed through too.
	t.Run("carries an absent description through as nil", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			CreateTextArtifact(mock.Anything, workspace, "", "notes", (*string)(nil), nil).
			Return(mcpSampleArtifact(workspace.ID, "notes", nil), nil).
			Once()

		result := callMCPTool(t, session, "create_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "notes",
			"content":        "",
		})
		assert.False(result.IsError)
	})

	// Case 3: a name outside the permitted charset never reaches the manager.
	t.Run("rejects a malformed artifact name before the manager", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "create_text_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "notes.txt",
			"content":        "hello\n",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "create_text_artifact parameters are not valid")
	})

	// Case 4: the manager's refusal of a taken name is what the agent is told.
	t.Run("surfaces the manager's refusal", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			CreateTextArtifact(mock.Anything, workspace, mock.Anything, "notes", mock.Anything, nil).
			Return(models.ArtifactWithHead{}, artifactMgrFailure(goutils.NewBadInputError(
				"workspace already has an artifact named 'notes'", nil, true,
			))).
			Once()

		result := callMCPTool(t, session, "create_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "notes",
			"content":        "hello\n",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "already has an artifact named 'notes'")
	})

	// Case 5: an unknown workspace is refused before the manager is asked to create anything.
	t.Run("refuses an unknown workspace before the manager", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, "no-such-ws", nil).
			Return(models.Workspace{}, 0, dbFailure(unknownWorkspace("no-such-ws"))).
			Once()

		result := callMCPTool(t, session, "create_text_artifact", map[string]interface{}{
			"workspace_name": "no-such-ws",
			"artifact_name":  "notes",
			"content":        "hello\n",
		})
		assert.True(result.IsError)
	})
}

// TestMCPEditTextArtifactTool validates the edit_text_artifact tool.
func TestMCPEditTextArtifactTool(t *testing.T) {
	// Case 1: the artifact is resolved, then edited by ID with the edits as sent. An omitted
	// replace_all arrives as false, and an omitted base_revision as nil.
	t.Run("resolves the artifact then edits by ID", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateNone)
		entry := mcpSampleArtifact(workspace.ID, "notes", nil)
		updated := entry
		updated.Revision = entry.Revision + 1

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			EditTextArtifact(
				mock.Anything,
				entry.ID,
				[]models.TextEdit{
					{OldText: "port: 8080", NewText: "port: 9090"},
					{OldText: "debug: false", NewText: "debug: true", ReplaceAll: true},
				},
				(*int64)(nil),
			).
			Return(updated, nil).
			Once()

		result := callMCPTool(t, session, "edit_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"edits": []map[string]interface{}{
				{"old_text": "port: 8080", "new_text": "port: 9090"},
				{"old_text": "debug: false", "new_text": "debug: true", "replace_all": true},
			},
		})
		assert.False(result.IsError)

		confirmation := mcpResultText(t, result)
		assert.Contains(confirmation, entry.Name)
		assert.Contains(confirmation, fmt.Sprintf("revision %d", updated.Revision))

		// the confirmation is repeated for clients that show only the structured result
		var decoded api.MCPEditTextArtifactResp
		decodeMCPStructured(t, result, &decoded)
		assert.Equal(updated.Revision, decoded.Revision)
		assert.Equal(confirmation, decoded.Message)
	})

	// Case 2: a base revision is passed through for a strict edit.
	t.Run("passes a base revision through", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "notes", nil)

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			EditTextArtifact(
				mock.Anything,
				entry.ID,
				mock.Anything,
				mock.MatchedBy(func(base *int64) bool { return base != nil && *base == entry.Revision }),
			).
			Return(entry, nil).
			Once()

		result := callMCPTool(t, session, "edit_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"edits":          []map[string]interface{}{{"old_text": "a", "new_text": "b"}},
			"base_revision":  entry.Revision,
		})
		assert.False(result.IsError)
	})

	// Case 3: an empty edit list is rejected before any lookup.
	t.Run("rejects an empty edit list before any lookup", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "edit_text_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "notes",
			"edits":          []map[string]interface{}{},
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "edit_text_artifact parameters are not valid")
	})

	// Case 4: a strict edit that lost to another writer is refused, and the agent is told why.
	t.Run("surfaces a revision conflict", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "notes", nil)

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			EditTextArtifact(mock.Anything, entry.ID, mock.Anything, mock.Anything).
			Return(models.ArtifactWithHead{}, artifactMgrFailure(models.NewArtifactRevisionConflictError(
				"artifact is at revision 4, not the base revision 3",
				goutils.NewConsistencyError("content changed", nil, false),
				true,
			))).
			Once()

		result := callMCPTool(t, session, "edit_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
			"edits":          []map[string]interface{}{{"old_text": "a", "new_text": "b"}},
			"base_revision":  3,
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "not the base revision 3")
	})

	// Case 5: an unknown artifact is refused before the manager is asked to edit anything.
	t.Run("refuses an unknown artifact before the manager", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, "no-such-artifact", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(unknownArtifact("no-such-artifact"))).
			Once()

		result := callMCPTool(t, session, "edit_text_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "no-such-artifact",
			"edits":          []map[string]interface{}{{"old_text": "a", "new_text": "b"}},
		})
		assert.True(result.IsError)
	})
}

// TestMCPReadImageArtifactTool validates the read_image_artifact tool.
func TestMCPReadImageArtifactTool(t *testing.T) {
	// Case 1: the artifact is resolved and read, and the result is a caption followed by the
	// image itself. There is no structured result, so a client cannot show it in place of the
	// image.
	t.Run("returns a caption then the image", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateNone)
		entry := mcpSampleArtifact(workspace.ID, "chart", nil)
		readFrom := entry
		readFrom.Revision = entry.Revision + 1
		image := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			ReadImageArtifactContent(mock.Anything, entry).
			Return(artifact.ImageArtifactContent{
				Artifact: readFrom,
				Content:  image,
				MIMEType: "image/png",
			}, nil).
			Once()

		result := callMCPTool(t, session, "read_image_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
		})
		assert.False(result.IsError)
		assert.Nil(result.StructuredContent)
		assert.Len(result.Content, 2)

		caption, ok := result.Content[0].(*mcp.TextContent)
		assert.True(ok)
		assert.Equal(
			fmt.Sprintf(
				"artifact 'chart' of workspace 'unit-test-ws': image/png, %d bytes, at revision %d",
				len(image), readFrom.Revision,
			),
			caption.Text,
		)

		// The bytes cross the wire base64 encoded; the client decodes them back to the original.
		content, ok := result.Content[1].(*mcp.ImageContent)
		assert.True(ok)
		assert.Equal(image, content.Data)
		assert.Equal("image/png", content.MIMEType)
	})

	// Case 2: an unknown artifact is answered before any read.
	t.Run("refuses an unknown artifact before reading", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)

		mocks.workspaces.EXPECT().
			GetWorkspaceByName(mock.Anything, workspace.Name, nil).
			Return(workspace, 0, nil).
			Once()
		mocks.artifacts.EXPECT().
			GetArtifactByName(mock.Anything, workspace, "no-such-artifact", nil).
			Return(models.ArtifactWithHead{}, artifactDBFailure(unknownArtifact("no-such-artifact"))).
			Once()

		result := callMCPTool(t, session, "read_image_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  "no-such-artifact",
		})
		assert.True(result.IsError)
	})

	// Case 3: a name that is not valid is rejected before any lookup.
	t.Run("rejects a name that is not valid before any lookup", func(t *testing.T) {
		assert := assert.New(t)

		session, _ := buildMCPToolSession(t)

		result := callMCPTool(t, session, "read_image_artifact", map[string]interface{}{
			"workspace_name": "unit-test-ws",
			"artifact_name":  "not a valid name",
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "read_image_artifact parameters are not valid")
	})

	// Case 4: the manager owns the format and size checks, and its reason reaches the agent.
	t.Run("surfaces the manager's refusal", func(t *testing.T) {
		assert := assert.New(t)

		session, mocks := buildMCPToolSession(t)
		workspace := mcpSampleWorkspace("unit-test-ws", models.WorkspaceVolumeStateReady)
		entry := mcpSampleArtifact(workspace.ID, "diagram", nil)

		expectMCPArtifactResolved(mocks, workspace, entry)
		mocks.artifacts.EXPECT().
			ReadImageArtifactContent(mock.Anything, entry).
			Return(artifact.ImageArtifactContent{}, artifactMgrFailure(goutils.NewBadInputError(
				"artifact is 'image/svg+xml', not a PNG, JPEG, GIF, or WebP image", nil, true,
			))).
			Once()

		result := callMCPTool(t, session, "read_image_artifact", map[string]interface{}{
			"workspace_name": workspace.Name,
			"artifact_name":  entry.Name,
		})
		assert.True(result.IsError)
		assert.Contains(mcpResultText(t, result), "not a PNG, JPEG, GIF, or WebP image")
	})
}

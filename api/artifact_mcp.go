// Package api - application REST API
package api //revive:disable-line:var-naming

import (
	"context"
	"fmt"

	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpVolumeMountNote the sentence every volume touching tool's description ends with. Built
// from the mount path constant rather than written out, so the canonical location has one
// definition and the tools cannot drift from it (see DESIGN §4.4).
var mcpVolumeMountNote = fmt.Sprintf(
	"The workspace's persistent volume is mounted at %s, in your own container and in the "+
		"transfer container alike, so the path you give is used verbatim. It must be absolute "+
		"and inside that mount. The workspace's volume state must be READY; you cannot "+
		"provision a volume yourself, an operator must do it.",
	models.WorkspaceMountPath,
)

// registerListArtifactsTool register the list_artifacts tool.
func (h MCPHandler) registerListArtifactsTool(server *mcp.Server) error {
	toolName := "list_artifacts"
	toolDescription :=
		"List the artifacts stored in a workspace, optionally filtered by name or state, with " +
			"paging. Metadata only - use download_artifact to get an artifact's content, or " +
			"read_text_artifact for a plain text artifact. This is also how you check whether a " +
			"particular artifact exists: list with its name."

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPListArtifactsParams,
		) (*mcp.CallToolResult, MCPListArtifactsResp, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, MCPListArtifactsResp{}, goutils.NewValidationError(
					"list_artifacts parameters are not valid", err, true,
				)
			}

			workspaceEntry, err := h.resolveWorkspace(ctxt, in.WorkspaceName)
			if err != nil {
				return nil, MCPListArtifactsResp{}, goutils.NewRuntimeError(
					"Failed to fetch workspace '"+in.WorkspaceName+"'", err, true,
				)
			}

			entries, err := h.artifactMgr.ListWorkspaceArtifacts(
				ctxt, workspaceEntry, in.ToQueryFilter(), nil,
			)
			if err != nil {
				return nil, MCPListArtifactsResp{}, goutils.NewRuntimeError(
					"Failed to list artifacts of workspace '"+in.WorkspaceName+"'", err, true,
				)
			}

			return nil, NewMCPListArtifactsResp(entries), nil
		},
	)
}

// registerDownloadArtifactTool register the download_artifact tool.
//
// The read direction of the artifact transfer, run to completion before the call returns (see
// DESIGN §7.3).
func (h MCPHandler) registerDownloadArtifactTool(server *mcp.Server) error {
	toolName := "download_artifact"
	toolDescription :=
		"Write an artifact's content into the workspace's persistent volume, so a tool running " +
			"against that volume can read it. Performed synchronously - the file is in place when " +
			"this returns. The destination's parent directory must already exist; it is NOT " +
			"created for you. Only an artifact whose content is stored (state PRESENT) can be downloaded. " +
			mcpVolumeMountNote

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPDownloadArtifactParams,
		) (*mcp.CallToolResult, any, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, nil, goutils.NewValidationError(
					"download_artifact parameters are not valid", err, true,
				)
			}

			workspaceEntry, artifactEntry, err := h.resolveArtifact(
				ctxt, in.WorkspaceName, in.ArtifactName,
			)
			if err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to fetch artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// The path check, the volume precondition, and the refusal to serve an artifact
			// whose content was lost all live in the operator, so none is repeated here (see
			// DESIGN §7.5).
			if err := h.artifactOperator.DownloadArtifact(
				ctxt, workspaceEntry, artifactEntry, in.TargetPath,
			); err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to download artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			return goutils.MCPTextResult(fmt.Sprintf(
				"artifact '%s' of workspace '%s' downloaded to '%s'",
				in.ArtifactName, in.WorkspaceName, in.TargetPath,
			)), nil, nil
		},
	)
}

// registerUploadArtifactTool register the upload_artifact tool.
//
// The write direction, creating a NEW artifact. Two containers run behind this one call - one
// to measure and checksum the file, one to send it - and both have finished by the time it
// returns (see DESIGN §6.4, §7.3).
func (h MCPHandler) registerUploadArtifactTool(server *mcp.Server) error {
	toolName := "upload_artifact"
	toolDescription :=
		"Store a file from the workspace's persistent volume as a NEW artifact, so it outlives " +
			"the volume and can be retrieved later. Performed synchronously. The name must not " +
			"already be taken in this workspace - use update_artifact to replace an existing " +
			"artifact's content instead. Do not modify the file while this runs; a file that " +
			"changes mid-transfer fails the upload. The new artifact starts at revision 1. " +
			mcpVolumeMountNote

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPUploadArtifactParams,
		) (*mcp.CallToolResult, MCPUploadArtifactResp, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, MCPUploadArtifactResp{}, goutils.NewValidationError(
					"upload_artifact parameters are not valid", err, true,
				)
			}

			workspaceEntry, err := h.resolveWorkspace(ctxt, in.WorkspaceName)
			if err != nil {
				return nil, MCPUploadArtifactResp{}, goutils.NewRuntimeError(
					"Failed to fetch workspace '"+in.WorkspaceName+"'", err, true,
				)
			}

			// The operator pre-checks the name is free before spending either container, so
			// no availability check is made here (see DESIGN §7.3).
			created, err := h.artifactOperator.UploadArtifact(
				ctxt, workspaceEntry, in.SourcePath, in.ArtifactName, in.Description, nil,
			)
			if err != nil {
				return nil, MCPUploadArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to record artifact '%s' in workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// One sentence for both results, so the two copies cannot drift apart.
			message := fmt.Sprintf(
				"artifact '%s' recorded in workspace '%s' from '%s' at revision %d",
				in.ArtifactName, in.WorkspaceName, in.SourcePath, created.Revision,
			)
			return goutils.MCPTextResult(message),
				MCPUploadArtifactResp{Message: message, Revision: created.Revision},
				nil
		},
	)
}

// registerUpdateArtifactTool register the update_artifact tool.
//
// The same two container flow as upload, replacing an existing artifact's content rather than
// creating one (see DESIGN §6.3, §7.3).
func (h MCPHandler) registerUpdateArtifactTool(server *mcp.Server) error {
	toolName := "update_artifact"
	toolDescription :=
		"Replace an EXISTING artifact's content with a file from the workspace's persistent " +
			"volume. Performed synchronously. The artifact must already exist - use " +
			"upload_artifact to create a new one. Its name and description are left as they " +
			"are; only the content changes. This also repairs an artifact in the MISSING " +
			"state, whose stored content was lost. Do not modify the file while this runs; a " +
			"file that changes mid-transfer fails the upload. Returns the new revision. " +
			mcpVolumeMountNote

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPUpdateArtifactParams,
		) (*mcp.CallToolResult, MCPUpdateArtifactResp, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, MCPUpdateArtifactResp{}, goutils.NewValidationError(
					"update_artifact parameters are not valid", err, true,
				)
			}

			// Resolving the artifact is also the pre-container check that the target exists,
			// so an unknown name costs no container runs (see DESIGN §7.3).
			workspaceEntry, artifactEntry, err := h.resolveArtifact(
				ctxt, in.WorkspaceName, in.ArtifactName,
			)
			if err != nil {
				return nil, MCPUpdateArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to fetch artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// The revision comes from the entry the update returns, not the one resolved
			// above: the update is what moves it.
			updated, err := h.artifactOperator.UpdateArtifact(
				ctxt, workspaceEntry, artifactEntry, in.SourcePath, nil,
			)
			if err != nil {
				return nil, MCPUpdateArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to update artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// One sentence for both results, so the two copies cannot drift apart.
			message := fmt.Sprintf(
				"artifact '%s' of workspace '%s' updated from '%s'; it is now at revision %d",
				in.ArtifactName, in.WorkspaceName, in.SourcePath, updated.Revision,
			)
			return goutils.MCPTextResult(message),
				MCPUpdateArtifactResp{Message: message, Revision: updated.Revision},
				nil
		},
	)
}

// registerDeleteArtifactTool register the delete_artifact tool.
func (h MCPHandler) registerDeleteArtifactTool(server *mcp.Server) error {
	toolName := "delete_artifact"
	toolDescription :=
		"Delete an artifact from a workspace. This removes the artifact and its stored " +
			"content; it cannot be undone. Files already written into the workspace volume by " +
			"download_artifact are not touched."

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPDeleteArtifactParams,
		) (*mcp.CallToolResult, any, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, nil, goutils.NewValidationError(
					"delete_artifact parameters are not valid", err, true,
				)
			}

			_, artifactEntry, err := h.resolveArtifact(ctxt, in.WorkspaceName, in.ArtifactName)
			if err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to fetch artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// Deletion is by ID: the name only ever exists at this boundary (see DESIGN §3).
			if err := h.artifactMgr.DeleteArtifact(ctxt, artifactEntry.ID, nil); err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to delete artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			return goutils.MCPTextResult(fmt.Sprintf(
				"artifact '%s' deleted from workspace '%s'", in.ArtifactName, in.WorkspaceName,
			)), nil, nil
		},
	)
}

// registerRenameArtifactTool register the rename_artifact tool.
func (h MCPHandler) registerRenameArtifactTool(server *mcp.Server) error {
	toolName := "rename_artifact"
	toolDescription :=
		"Change an artifact's name. Its content and description are untouched, and any file " +
			"already downloaded into the workspace volume keeps the filename it was written " +
			"under. The new name must not already be taken in this workspace."

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPRenameArtifactParams,
		) (*mcp.CallToolResult, any, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, nil, goutils.NewValidationError(
					"rename_artifact parameters are not valid", err, true,
				)
			}

			_, artifactEntry, err := h.resolveArtifact(ctxt, in.WorkspaceName, in.ArtifactName)
			if err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to fetch artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// The name uniqueness constraint within the workspace is the real guard, so a
			// collision surfaces from the update rather than being pre-checked here.
			if _, err := h.artifactMgr.RenameArtifact(
				ctxt, artifactEntry.ID, in.NewName, nil,
			); err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to rename artifact '%s' of workspace '%s' to '%s'",
						in.ArtifactName, in.WorkspaceName, in.NewName,
					), err, true,
				)
			}

			return goutils.MCPTextResult(fmt.Sprintf(
				"artifact '%s' of workspace '%s' renamed to '%s'",
				in.ArtifactName, in.WorkspaceName, in.NewName,
			)), nil, nil
		},
	)
}

// mcpInlineToolNote the sentence every text and image tool's description carries: these tools
// move content through the call, never through the volume (see DESIGN §6.6, §7.6, §7.7).
const mcpInlineToolNote = "No volume or transfer container is involved, so this works whatever " +
	"the workspace's volume state."

// registerReadTextArtifactTool register the read_text_artifact tool.
func (h MCPHandler) registerReadTextArtifactTool(server *mcp.Server) error {
	toolName := "read_text_artifact"
	toolDescription :=
		"Read lines of a plain text artifact straight into this result. Only a PRESENT " +
			"artifact holding plain text - valid UTF-8, with no control characters other than " +
			"tab and line breaks - can be read; use download_artifact for anything else. Lines " +
			"come back with LF line endings, whatever the artifact uses. The content is the " +
			"artifact's exact text, so any part of it can be copied into edit_text_artifact's " +
			"old_text as is. The revision returned is what to pass as base_revision to make an " +
			"edit fail if anything changed since this read. " + mcpInlineToolNote

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPReadTextArtifactParams,
		) (*mcp.CallToolResult, MCPReadTextArtifactResp, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, MCPReadTextArtifactResp{}, goutils.NewValidationError(
					"read_text_artifact parameters are not valid", err, true,
				)
			}

			_, artifactEntry, err := h.resolveArtifact(ctxt, in.WorkspaceName, in.ArtifactName)
			if err != nil {
				return nil, MCPReadTextArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to fetch artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			offset := 1
			if in.Offset != nil {
				offset = *in.Offset
			}

			// The state, MIME type, size, and plain text checks all live in the manager, so none
			// is repeated here (see DESIGN §7.6.1).
			read, err := h.artifactMgr.ReadTextArtifactContent(
				ctxt, artifactEntry, offset, in.Limit,
			)
			if err != nil {
				return nil, MCPReadTextArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to read artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			return nil, NewMCPReadTextArtifactResp(read, in.LineNumbers), nil
		},
	)
}

// registerCreateTextArtifactTool register the create_text_artifact tool.
//
// The inline counterpart of upload_artifact: the content arrives in the call, so no container
// runs (see DESIGN §6.6, §7.6.5).
func (h MCPHandler) registerCreateTextArtifactTool(server *mcp.Server) error {
	toolName := "create_text_artifact"
	toolDescription :=
		"Store text sent in this call as a NEW plain text artifact. The name must not already " +
			"be taken in this workspace - use edit_text_artifact to change an existing text " +
			"artifact. The content is stored exactly as given, and must be plain text. The new " +
			"artifact starts at revision 1. " + mcpInlineToolNote

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPCreateTextArtifactParams,
		) (*mcp.CallToolResult, MCPCreateTextArtifactResp, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, MCPCreateTextArtifactResp{}, goutils.NewValidationError(
					"create_text_artifact parameters are not valid", err, true,
				)
			}

			workspaceEntry, err := h.resolveWorkspace(ctxt, in.WorkspaceName)
			if err != nil {
				return nil, MCPCreateTextArtifactResp{}, goutils.NewRuntimeError(
					"Failed to fetch workspace '"+in.WorkspaceName+"'", err, true,
				)
			}

			// The manager pre-checks the name is free before staging anything, so no
			// availability check is made here (see DESIGN §7.6.5).
			created, err := h.artifactMgr.CreateTextArtifact(
				ctxt, workspaceEntry, in.Content, in.ArtifactName, in.Description, nil,
			)
			if err != nil {
				return nil, MCPCreateTextArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to create artifact '%s' in workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// One sentence for both results, so the two copies cannot drift apart.
			message := fmt.Sprintf(
				"artifact '%s' created in workspace '%s' at revision %d",
				in.ArtifactName, in.WorkspaceName, created.Revision,
			)
			return goutils.MCPTextResult(message),
				MCPCreateTextArtifactResp{Message: message, Revision: created.Revision},
				nil
		},
	)
}

// registerEditTextArtifactTool register the edit_text_artifact tool.
//
// Exact-text replacement, committed as a compare-and-swap on the artifact's revision (see
// DESIGN §7.5.2, §7.6.4).
func (h MCPHandler) registerEditTextArtifactTool(server *mcp.Server) error {
	toolName := "edit_text_artifact"
	toolDescription :=
		"Change part of an existing plain text artifact by exact-text replacement, the way you " +
			"edit a file. Read it first with read_text_artifact. Each edit's old_text must match " +
			"the artifact's current text exactly, whitespace included, and be found exactly once " +
			"unless replace_all is set. Edits apply in order, and all or nothing. Match against " +
			"LF line endings; the artifact keeps its own line ending. If someone else changes the " +
			"artifact at the same time, your edits are applied again to the newer text, and fail " +
			"if an old_text no longer matches; pass base_revision to fail instead whenever " +
			"anything changed since your read. Returns the new revision. " + mcpInlineToolNote

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPEditTextArtifactParams,
		) (*mcp.CallToolResult, MCPEditTextArtifactResp, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, MCPEditTextArtifactResp{}, goutils.NewValidationError(
					"edit_text_artifact parameters are not valid", err, true,
				)
			}

			_, artifactEntry, err := h.resolveArtifact(ctxt, in.WorkspaceName, in.ArtifactName)
			if err != nil {
				return nil, MCPEditTextArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to fetch artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// By ID: the manager reads the entry afresh on every attempt, so the one resolved
			// here only supplies the ID (see DESIGN §3).
			updated, err := h.artifactMgr.EditTextArtifact(
				ctxt, artifactEntry.ID, in.Edits, in.BaseRevision,
			)
			if err != nil {
				return nil, MCPEditTextArtifactResp{}, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to edit artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// One sentence for both results, so the two copies cannot drift apart.
			message := fmt.Sprintf(
				"artifact '%s' of workspace '%s' edited; it is now at revision %d",
				in.ArtifactName, in.WorkspaceName, updated.Revision,
			)
			return goutils.MCPTextResult(message),
				MCPEditTextArtifactResp{Message: message, Revision: updated.Revision},
				nil
		},
	)
}

// registerReadImageArtifactTool register the read_image_artifact tool.
//
// The image counterpart of read_text_artifact: the image goes out in the result, so no
// container runs (see DESIGN §6.6, §7.7).
func (h MCPHandler) registerReadImageArtifactTool(server *mcp.Server) error {
	toolName := "read_image_artifact"
	toolDescription :=
		"Return an image artifact as an image you can see. Only a PRESENT artifact holding a " +
			"PNG, JPEG, GIF, or WebP image can be read, and only whole: an image over this " +
			"deployment's image size cap cannot be read this way. Use download_artifact for " +
			"such an image and for any other format. An SVG is text; read it with " +
			"read_text_artifact. The result also names the image's type, size, and revision. " +
			mcpInlineToolNote

	return goutils.MCPAddTool(
		&h.MCPHandler,
		server,
		&mcp.Tool{Name: toolName, Description: toolDescription},
		func(
			ctxt context.Context, _ *mcp.CallToolRequest, in MCPReadImageArtifactParams,
		) (*mcp.CallToolResult, any, error) {
			if err := h.validator.Struct(&in); err != nil {
				return nil, nil, goutils.NewValidationError(
					"read_image_artifact parameters are not valid", err, true,
				)
			}

			_, artifactEntry, err := h.resolveArtifact(ctxt, in.WorkspaceName, in.ArtifactName)
			if err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to fetch artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// The state, MIME type, and size checks all live in the manager, so none is
			// repeated here (see DESIGN §7.7).
			read, err := h.artifactMgr.ReadImageArtifactContent(ctxt, artifactEntry)
			if err != nil {
				return nil, nil, goutils.NewRuntimeError(
					fmt.Sprintf(
						"Failed to read artifact '%s' of workspace '%s'",
						in.ArtifactName, in.WorkspaceName,
					), err, true,
				)
			}

			// The caption comes first, so an agent knows what it is looking at.
			//
			// `ImageContent.Data` takes the raw image bytes, whatever its SDK doc comment says
			// about base64. The SDK marshals it with `encoding/json`, which writes a `[]byte` as
			// a base64 string, so encoding it here would encode it twice.
			caption := fmt.Sprintf(
				"artifact '%s' of workspace '%s': %s, %d bytes, at revision %d",
				in.ArtifactName, in.WorkspaceName, read.MIMEType, len(read.Content),
				read.Artifact.Revision,
			)
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: caption},
					&mcp.ImageContent{Data: read.Content, MIMEType: read.MIMEType},
				},
			}, nil, nil
		},
	)
}

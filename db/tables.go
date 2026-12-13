// Package db - database controllers for system persistence
package db

import (
	"github.com/alwitt/cairn/models"
)

// --------------------------------------------------------------------------------------
// Audit

// SystemEventAuditEntry system event audit entry
type SystemEventAuditEntry struct {
	models.SystemEventAudit
}

// TableName hard code table name
func (SystemEventAuditEntry) TableName() string {
	return "audit_system_events"
}

// --------------------------------------------------------------------------------------
// Workspace

// WorkspaceEntry workspace DB entry
type WorkspaceEntry struct {
	models.Workspace
}

// TableName hard code table name
func (WorkspaceEntry) TableName() string {
	return "workspaces"
}

// --------------------------------------------------------------------------------------
// Artifact

// ArtifactEntry artifact DB entry.
//
// The parent workspace association carries the ON DELETE CASCADE constraint, so deleting a
// workspace row reaps its artifact rows in the same statement (see DESIGN §4.1).
//
// The HEAD version association carries no ON DELETE action, so the database refuses to delete
// a version while it is an artifact's HEAD (see DESIGN §2.4). It is a pointer because
// `ArtifactVersionEntry` holds an `ArtifactEntry`; two value fields would make a recursive type.
type ArtifactEntry struct {
	models.Artifact
	Workspace      WorkspaceEntry        `gorm:"constraint:OnDelete:CASCADE;foreignKey:WorkspaceID" validate:"-"`
	CurrentVersion *ArtifactVersionEntry `gorm:"foreignKey:CurrentVersionID" validate:"-"`
}

// TableName hard code table name
func (ArtifactEntry) TableName() string {
	return "artifacts"
}

// --------------------------------------------------------------------------------------
// Storage Object

// StorageObjectEntry storage object DB entry
type StorageObjectEntry struct {
	models.StorageObject
}

// TableName hard code table name
func (StorageObjectEntry) TableName() string {
	return "storage_objects"
}

// --------------------------------------------------------------------------------------
// Artifact Version

// ArtifactVersionEntry artifact version DB entry.
//
// The parent artifact association carries ON DELETE CASCADE, so deleting an artifact row
// deletes its versions in the same statement. The storage object association carries
// ON DELETE SET NULL, so deleting a storage object entry leaves its versions in place with no
// object (see DESIGN §2.4).
type ArtifactVersionEntry struct {
	models.ArtifactVersion
	Artifact ArtifactEntry      `gorm:"constraint:OnDelete:CASCADE;foreignKey:ArtifactID" validate:"-"`
	Object   StorageObjectEntry `gorm:"constraint:OnDelete:SET NULL;foreignKey:ObjectID" validate:"-"`
}

// TableName hard code table name
func (ArtifactVersionEntry) TableName() string {
	return "artifact_versions"
}

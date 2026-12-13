// Package models - application data models
package models

import "time"

// ArtifactVersion is one version of one artifact, pointing at the storage object holding its
// bytes.
//
// It is also the link between artifacts and storage objects: many versions, of one artifact or
// of many, can point at the same storage object.
//
// An entry never changes after it is created, with one exception: when the bytes of its storage
// object are found gone, the storage object entry is deleted, and the database sets `ObjectID`
// to NULL. The version stays, as the record of the lost content. A version is removed only
// together with its artifact.
type ArtifactVersion struct {
	// ID artifact version ID
	ID string `json:"id" gorm:"column:id;primaryKey" validate:"required"`

	// ArtifactID ID of the parent artifact. The parent association, and with it the
	// ON DELETE CASCADE constraint, is declared on the persistence layer's
	// `ArtifactVersionEntry`.
	ArtifactID string `json:"artifact_id" gorm:"column:artifact_id;not null;index" validate:"required"`

	// ObjectID ID of the storage object holding this version's bytes. Nil when the bytes were
	// lost and the storage object entry was deleted. The association, and with it the
	// ON DELETE SET NULL constraint, is declared on the persistence layer's
	// `ArtifactVersionEntry`.
	ObjectID *string `json:"object_id" gorm:"column:object_id;default:null;index" jsonschema:"ID of the storage object holding the version's bytes; null when the bytes were lost"`

	// CreatedAt entry creation timestamp
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt entry update timestamp
	UpdatedAt time.Time `json:"updated_at"`
}

// ArtifactVersionWithObject an artifact version together with the storage object holding its
// bytes
type ArtifactVersionWithObject struct {
	ArtifactVersion

	// Object the storage object holding the version's bytes. nil when those bytes were lost:
	// the storage object entry was deleted, and the version has no object.
	Object *StorageObject `json:"object"`
}

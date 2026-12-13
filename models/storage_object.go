// Package models - application data models
package models

import "time"

// StorageObject is one object cairn stored at a final key in the object store bucket.
//
// Only final objects are recorded; staging objects never are. The checksum is the de-dup key:
// it is unique across every workspace, so the same content is stored once, however many
// artifact versions use it.
//
// An entry never changes after it is created. It has no state: when an object's bytes are
// found gone, the entry is deleted.
type StorageObject struct {
	// ID storage object ID
	ID string `json:"id" gorm:"column:id;primaryKey" validate:"required"`

	// ObjectKey the complete object key of the object in the object store
	ObjectKey string `json:"object_key" gorm:"column:object_key;not null;uniqueIndex" validate:"required"`

	// Size size of the object in bytes
	Size int64 `json:"size" gorm:"column:size;not null" validate:"gte=0" jsonschema:"size of the object in bytes"`

	// MIMEType server-sniffed content type; advisory metadata only, not a security boundary
	MIMEType string `json:"mime_type" gorm:"column:mime_type;not null" validate:"required" jsonschema:"content type of the object"`

	// Checksum SHA-256 of the object's bytes, base64 encoded. Unique: this is the de-dup key.
	Checksum string `json:"checksum" gorm:"column:checksum;not null;uniqueIndex" validate:"required,sha256_b64" jsonschema:"SHA-256 of the object's bytes, base64 encoded"`

	// CreatedAt entry creation timestamp
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt entry update timestamp
	UpdatedAt time.Time `json:"updated_at"`
}

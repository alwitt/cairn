// Package models - application data models
package models

import (
	"time"
)

// Artifact is a single durable, agent facing artifact within a workspace.
//
// An artifact is a container of versions. It records its HEAD version; the content of the
// artifact is the content of its HEAD. The object holding the bytes, and its size and content
// type, belong to the HEAD version's storage object, not to the artifact.
type Artifact struct {
	// ID artifact ID
	ID string `json:"id" gorm:"column:id;primaryKey" validate:"required"`

	// WorkspaceID ID of the parent workspace. The parent association, and with it the
	// ON DELETE CASCADE constraint, is declared on the persistence layer's `ArtifactEntry`.
	WorkspaceID string `json:"workspace_id" gorm:"column:workspace_id;not null;uniqueIndex:artifact_workspace_name" validate:"required,uuid"`

	// Name of the artifact, unique within the workspace, can only contain alphanumeric
	// characters, `-`, and `_`
	Name string `json:"name" gorm:"column:name;not null;uniqueIndex:artifact_workspace_name" validate:"required,valid_name" jsonschema:"name of the artifact, can only contain alphanumeric characters, -, and _"`

	// Description an optional description for the artifact
	Description *string `json:"description" gorm:"column:description;default:null" jsonschema:"an optional description for the artifact"`

	// CurrentVersionID ID of the artifact's HEAD version. The association, and with it the
	// foreign key, is declared on the persistence layer's `ArtifactEntry`.
	//
	// The column allows NULL only because an artifact row is inserted before its first version
	// exists. The same transaction then points HEAD at that version, so a committed artifact
	// always has a HEAD.
	CurrentVersionID string `json:"current_version_id" gorm:"column:current_version_id;default:null;index" validate:"required" jsonschema:"ID of the artifact's HEAD version"`

	// Revision content revision counter: 1 at create, +1 on every HEAD move, never lowered.
	// It moves only together with CurrentVersionID, in the same row update, which is what lets
	// a guarded content update compare on it (see DESIGN §2.2, §7.5.2).
	Revision int64 `json:"revision" gorm:"column:revision;not null;default:1" validate:"gte=1" jsonschema:"content revision of the artifact: 1 when created, and one higher after every content change"`

	// MaxVersions the most versions this artifact keeps; once the count goes past it, the
	// oldest versions are pruned. The HEAD version is never pruned. nil keeps every version.
	MaxVersions *int `json:"max_versions,omitempty" gorm:"column:max_versions;default:null" validate:"omitempty,min=1" jsonschema:"the most versions the artifact keeps; the oldest are pruned past it. Unset keeps every version."`

	// CreatedAt entry creation timestamp
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt entry update timestamp
	UpdatedAt time.Time `json:"updated_at"`
}

/*
SameVersionLimit whether the artifact's version limit is the same as the one given

nil means no limit, so no limit is the same as nil, and is never the same as a set limit.
Set limits compare by value, not by pointer.

	@param maxVersions *int - the version limit to compare against
	@returns whether it is the artifact's version limit
*/
func (a Artifact) SameVersionLimit(maxVersions *int) bool {
	if a.MaxVersions == nil || maxVersions == nil {
		return a.MaxVersions == nil && maxVersions == nil
	}
	return *a.MaxVersions == *maxVersions
}

// HeadObjectStateENUM whether an artifact's HEAD version still has its storage object. A
// listing filter uses all three values; an artifact itself is only ever `MISSING` or `PRESENT`.
//
// A version listing uses the same three values to filter on each version's own storage object.
type HeadObjectStateENUM string

const (
	// HeadObjectStateMissing the HEAD version's bytes were lost, and it has no storage object
	HeadObjectStateMissing HeadObjectStateENUM = "MISSING"

	// HeadObjectStatePresent the HEAD version has its storage object
	HeadObjectStatePresent HeadObjectStateENUM = "PRESENT"

	// HeadObjectStateAny as a listing filter, either of the other two
	HeadObjectStateAny HeadObjectStateENUM = "ANY"
)

// Values return list of valid HeadObjectStateENUM values
func (HeadObjectStateENUM) Values() []HeadObjectStateENUM {
	return []HeadObjectStateENUM{
		HeadObjectStateMissing,
		HeadObjectStatePresent,
		HeadObjectStateAny,
	}
}

// ArtifactWithHead an artifact together with its HEAD version, and the storage object holding
// the HEAD's bytes
type ArtifactWithHead struct {
	Artifact

	// Head the artifact's HEAD version
	Head ArtifactVersion `json:"head"`

	// HeadObject the storage object holding the HEAD version's bytes. nil when those bytes
	// were lost: the storage object entry was deleted, and the HEAD version has no object.
	HeadObject *StorageObject `json:"head_object"`
}

/*
HeadObjectState whether the artifact's HEAD version still has its storage object

	@returns `PRESENT` when it does, otherwise `MISSING`
*/
func (a ArtifactWithHead) HeadObjectState() HeadObjectStateENUM {
	if a.HeadObject != nil {
		return HeadObjectStatePresent
	}
	return HeadObjectStateMissing
}

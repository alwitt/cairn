// Package models - application data models
package models

import (
	"crypto/sha256"
	"encoding/base64"
	"reflect"
	"regexp"

	"github.com/alwitt/goutils"
	taskingModel "github.com/alwitt/tasking/models"
	"github.com/go-playground/validator/v10"
)

/*
RegisterWithValidator register with the validator this custom validation support

	@param v *validator.Validate - the validator to register against
	@return whether successful
*/
func RegisterWithValidator(v *validator.Validate) error {
	if err := goutils.RegisterENUMInValidator(
		v, "volume_state", goutils.ValidateStringENUM[WorkspaceVolumeStateENUM](),
	); err != nil {
		return err
	}

	if err := goutils.RegisterENUMInValidator(
		v, "system_event_type", goutils.ValidateStringENUM[SystemEventTypeENUM](),
	); err != nil {
		return err
	}

	if err := goutils.RegisterENUMInValidator(
		v, "workspace_volume_type", goutils.ValidateStringENUM[WorkspaceVolumeTypeENUM](),
	); err != nil {
		return err
	}

	if err := goutils.RegisterENUMInValidator(
		v, "head_object_state", goutils.ValidateStringENUM[HeadObjectStateENUM](),
	); err != nil {
		return err
	}

	if err := goutils.RegisterENUMInValidator(
		v, "task_type", goutils.ValidateStringENUM[TaskTypeENUM](),
	); err != nil {
		return err
	}

	if err := v.RegisterValidation(
		"partition_count", validatePartitionCount,
	); err != nil {
		return err
	}

	if err := v.RegisterValidation(
		"valid_name", validateNameType,
	); err != nil {
		return err
	}

	if err := v.RegisterValidation(
		"sha256_b64", validateSHA256B64,
	); err != nil {
		return err
	}

	return goutils.RegisterWithValidator(v)
}

var validNameREGEX = regexp.MustCompile(`^[a-zA-Z0-9-_]+$`)

func validateNameType(fl validator.FieldLevel) bool {
	if fl.Field().Kind() != reflect.String {
		return false
	}
	return validNameREGEX.MatchString(fl.Field().String())
}

// validatePartitionCount passes an int that is a usable `tasking` partition count N: a power of
// two in [1, 4096]. It uses `tasking`'s own rule, and the same tag name `tasking` uses.
func validatePartitionCount(fl validator.FieldLevel) bool {
	switch fl.Field().Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return taskingModel.IsValidPartitionCount(int(fl.Field().Int()))
	default:
		return false
	}
}

// validateSHA256B64 passes a string holding a SHA-256 digest in standard base64: it must decode
// to exactly 32 bytes. This is the encoding the object store checks as `x-amz-checksum-sha256`.
func validateSHA256B64(fl validator.FieldLevel) bool {
	if fl.Field().Kind() != reflect.String {
		return false
	}
	digest, err := base64.StdEncoding.DecodeString(fl.Field().String())
	if err != nil {
		return false
	}
	return len(digest) == sha256.Size
}

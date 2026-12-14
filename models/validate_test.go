package models_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"

	"github.com/alwitt/cairn/models"
	"github.com/go-playground/validator/v10"
	"github.com/stretchr/testify/assert"
)

func TestValidateSHA256B64(t *testing.T) {
	assert := assert.New(t)

	validate := validator.New()
	assert.Nil(models.RegisterWithValidator(validate))

	type subject struct {
		Checksum string `validate:"sha256_b64"`
	}

	digest := sha256.Sum256([]byte("unit test content"))

	// Case 0: a SHA-256 digest in standard base64 passes
	assert.Nil(validate.Struct(&subject{
		Checksum: base64.StdEncoding.EncodeToString(digest[:]),
	}))

	// Case 1: anything else is rejected
	bad := map[string]string{
		"empty":           "",
		"hex digest":      hex.EncodeToString(digest[:]),
		"16 bytes":        base64.StdEncoding.EncodeToString(digest[:16]),
		"33 bytes":        base64.StdEncoding.EncodeToString(append(digest[:], 0x00)),
		"not base64":      "not-base64!",
		"URL-safe base64": base64.URLEncoding.EncodeToString(urlUnsafeDigest(t)),
		"missing padding": base64.RawStdEncoding.EncodeToString(digest[:]),
	}
	for reason, checksum := range bad {
		assert.NotNil(validate.Struct(&subject{Checksum: checksum}), "%s should be rejected", reason)
	}
}

func TestValidatePartitionCount(t *testing.T) {
	assert := assert.New(t)

	validate := validator.New()
	assert.Nil(models.RegisterWithValidator(validate))

	type subject struct {
		TotalPartitions int `validate:"partition_count"`
	}

	// Case 0: a power of two in [1, 4096] passes
	for _, good := range []int{1, 2, 8, 4096} {
		assert.Nil(validate.Struct(&subject{TotalPartitions: good}), "%d should pass", good)
	}

	// Case 1: anything else is rejected
	for _, bad := range []int{-8, 0, 3, 12, 8192} {
		assert.NotNil(validate.Struct(&subject{TotalPartitions: bad}), "%d should be rejected", bad)
	}
}

func TestValidateTaskType(t *testing.T) {
	assert := assert.New(t)

	validate := validator.New()
	assert.Nil(models.RegisterWithValidator(validate))

	type subject struct {
		Type models.TaskTypeENUM `validate:"task_type"`
	}

	// Case 0: every known task type passes
	for _, good := range models.TaskTypeMaintenance.Values() {
		assert.Nil(validate.Struct(&subject{Type: good}), "%s should pass", good)
	}

	// Case 1: anything else is rejected, including a known type in the wrong case
	for _, bad := range []models.TaskTypeENUM{"", "unknown", "Maintenance"} {
		assert.NotNil(validate.Struct(&subject{Type: bad}), "'%s' should be rejected", bad)
	}
}

func TestValidateWrongKind(t *testing.T) {
	assert := assert.New(t)

	validate := validator.New()
	assert.Nil(models.RegisterWithValidator(validate))

	// A string tag on an int field, and an int tag on a string field, are rejected
	assert.NotNil(validate.Var(1, "valid_name"))
	assert.NotNil(validate.Var(1, "sha256_b64"))
	assert.NotNil(validate.Var("8", "partition_count"))

	// The same tags pass a good value of the right kind
	assert.Nil(validate.Var("unit-test_name-0", "valid_name"))
	assert.Nil(validate.Var(8, "partition_count"))
}

// urlUnsafeDigest find a SHA-256 digest whose standard base64 form holds a `+` or `/`, so its
// URL-safe base64 form differs from the standard one and must be rejected.
func urlUnsafeDigest(t *testing.T) []byte {
	for i := 0; i < 1000; i++ {
		digest := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		std := base64.StdEncoding.EncodeToString(digest[:])
		if std != base64.URLEncoding.EncodeToString(digest[:]) {
			return digest[:]
		}
	}
	t.Fatal("no SHA-256 digest with a URL-unsafe base64 character found")
	return nil
}

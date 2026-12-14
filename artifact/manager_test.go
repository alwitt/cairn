package artifact_test

import (
	"testing"

	"github.com/alwitt/cairn/artifact"
	"github.com/alwitt/cairn/db"
	mockdb "github.com/alwitt/cairn/mocks/db"
	"github.com/alwitt/cairn/models"
	"github.com/alwitt/goutils"
	mockgoutils "github.com/alwitt/goutils/mocks/goutils"
	"github.com/stretchr/testify/assert"
)

func TestNewManagerInputChecks(t *testing.T) {
	// args the NewManager arguments, which each case breaks one of
	type args struct {
		appName        string
		persistence    db.Client
		s3Manager      goutils.S3ClientManager
		storeConfig    models.ArtifactStorageConfig
		detectMIMEType artifact.MIMETypeDetector
	}
	goodArgs := func(t *testing.T) args {
		return args{
			appName:        unitTestAppName,
			persistence:    mockdb.NewClient(t),
			s3Manager:      mockgoutils.NewS3ClientManager(t),
			storeConfig:    unitTestStoreConfig(),
			detectMIMEType: artifact.DefaultMIMETypeDetector,
		}
	}

	for name, breakArgs := range map[string]func(*args){
		"bad app name":           func(a *args) { a.appName = "not a valid name" },
		"no app name":            func(a *args) { a.appName = "" },
		"no persistence client":  func(a *args) { a.persistence = nil },
		"no object store client": func(a *args) { a.s3Manager = nil },
		"no MIME type detector":  func(a *args) { a.detectMIMEType = nil },
		"bad store config":       func(a *args) { a.storeConfig.Bucket = "" },
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			params := goodArgs(t)
			breakArgs(&params)

			manager, err := artifact.NewManager(
				params.appName,
				params.persistence,
				params.s3Manager,
				params.storeConfig,
				params.detectMIMEType,
			)
			assert.Nil(manager)
			var validationErr goutils.ValidationError
			assert.ErrorAs(err, &validationErr)
		})
	}

	// The same arguments, unbroken, build a manager
	t.Run("good arguments", func(t *testing.T) {
		params := goodArgs(t)
		manager, err := artifact.NewManager(
			params.appName,
			params.persistence,
			params.s3Manager,
			params.storeConfig,
			params.detectMIMEType,
		)
		assert.Nil(t, err)
		assert.NotNil(t, manager)
	})
}

func TestDefaultMIMETypeDetector(t *testing.T) {
	assert := assert.New(t)

	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	assert.Equal("image/png", artifact.DefaultMIMETypeDetector(png))
	assert.Equal("text/plain; charset=utf-8", artifact.DefaultMIMETypeDetector([]byte("hello\n")))
}

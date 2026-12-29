package pkg

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLoadConfig(t *testing.T) {
	// Create temporary configuration file for testing
	configContent := `
remotes:
  - url: "http://example.com/s/xyz123"
    local_path: "sync_folder"
  - url: "http://example.com/s/xyz123"
    local_path: "/mnt/sd/books"
    abs_path: true
`
	tmpFile, err := os.CreateTemp("", "config*.yaml")
	assert.NoError(t, err)
	//nolint:errcheck
	defer os.Remove(tmpFile.Name())

	_, err = tmpFile.Write([]byte(configContent))
	assert.NoError(t, err)
	//nolint:errcheck
	tmpFile.Close()

	// Define base path for test
	basePath := "/base/path"

	// Test loading valid configuration
	config, err := LoadConfig(tmpFile.Name(), basePath)
	assert.NoError(t, err)
	assert.NotNil(t, config)
	assert.Equal(t, 2, len(config.Remotes))
	assert.Equal(t, "http://example.com/s/xyz123", config.Remotes[0].URL)
	assert.Equal(t, filepath.Join(basePath, "sync_folder"), config.Remotes[0].LocalPath)
	assert.Equal(t, "/", config.Remotes[0].RemoteFolder)
	assert.Equal(t, "xyz123", config.Remotes[0].Username)
	assert.Equal(t, "example.com:sync_folder", config.Remotes[0].String())
	assert.False(t, config.Remotes[0].AbsPath)
	// The second remote uses an absolute local path, which must not be joined with the base path
	assert.True(t, config.Remotes[1].AbsPath)
	assert.Equal(t, "/mnt/sd/books", config.Remotes[1].LocalPath)
	assert.Equal(t, "example.com:/mnt/sd/books", config.Remotes[1].String())

	// Test loading configuration with a non-existent file
	config, err = LoadConfig("nonexistent.yaml", basePath)
	assert.Error(t, err)
	assert.Nil(t, config)
	assert.Contains(t, err.Error(), "error reading config file")

	// Test loading configuration with invalid YAML content
	invalidConfigContent := `
remotes:
  - url: "http://example.com/s/xyz123"
    local_path: "sync_folder"
invalid_yaml
`
	tmpFile2, err := os.CreateTemp("", "config_invalid*.yaml")
	assert.NoError(t, err)
	//nolint:errcheck
	defer os.Remove(tmpFile2.Name())

	_, err = tmpFile2.Write([]byte(invalidConfigContent))
	assert.NoError(t, err)
	//nolint:errcheck
	tmpFile2.Close()

	config, err = LoadConfig(tmpFile2.Name(), basePath)
	assert.Error(t, err)
	assert.Nil(t, config)
	assert.Contains(t, err.Error(), "error parsing config file")
}

func TestRemote_validateAndSetup(t *testing.T) {
	basePath := "/base/path"

	// Test case with a valid shared link
	remote := &Remote{
		URL:       "http://example.com/s/xyz123",
		LocalPath: "sync_folder",
	}

	err := remote.validateAndSetup(basePath)
	assert.NoError(t, err)
	assert.Equal(t, "/", remote.RemoteFolder)
	assert.Equal(t, "xyz123", remote.Username)
	assert.Equal(t, filepath.Join(basePath, "sync_folder"), remote.LocalPath)
	assert.Equal(t, "example.com:sync_folder", remote.String())

	// Test case with missing URL
	remote = &Remote{
		LocalPath: "sync_folder",
	}

	err = remote.validateAndSetup(basePath)
	assert.Error(t, err)
	assert.Equal(t, "URL is required", err.Error())

	// Test case with missing local path
	remote = &Remote{
		URL: "http://example.com/s/xyz123",
	}

	err = remote.validateAndSetup(basePath)
	assert.Error(t, err)
	assert.Equal(t, "local path is required", err.Error())

	// Test case with username set for a shared link
	remote = &Remote{
		URL:       "http://example.com/s/xyz123",
		Username:  "user",
		LocalPath: "sync_folder",
	}

	err = remote.validateAndSetup(basePath)
	assert.Error(t, err)
	assert.Equal(t, "username should not be set for shared links", err.Error())

	// Test case with remote folder set for a shared link
	remote = &Remote{
		URL:          "http://example.com/s/xyz123",
		RemoteFolder: "should_not_set",
		LocalPath:    "sync_folder",
	}

	err = remote.validateAndSetup(basePath)
	assert.Error(t, err)
	assert.Equal(t, "remote folder should not be set for shared links", err.Error())

	// Test case with invalid URL
	remote = &Remote{
		URL:       "://invalid-url",
		LocalPath: "sync_folder",
	}

	err = remote.validateAndSetup(basePath)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid URL")
}

func TestRemote_validateAndSetupAbsPath(t *testing.T) {
	basePath := "/base/path"

	// An absolute local path is used as is (cleaned), instead of being joined with the base path
	remote := &Remote{
		URL:       "http://example.com/s/xyz123",
		LocalPath: "/mnt/sd/books/",
		AbsPath:   true,
	}

	err := remote.validateAndSetup(basePath)
	assert.NoError(t, err)
	assert.Equal(t, "/mnt/sd/books", remote.LocalPath)
	assert.Equal(t, "/", remote.RemoteFolder)
	assert.Equal(t, "xyz123", remote.Username)
	assert.Equal(t, "example.com:/mnt/sd/books/", remote.String())

	// A relative local path is not valid when abs_path is set
	remote = &Remote{
		URL:       "http://example.com/s/xyz123",
		LocalPath: "sync_folder",
		AbsPath:   true,
	}

	err = remote.validateAndSetup(basePath)
	assert.Error(t, err)
	assert.Equal(t, "local_path must be an absolute path when abs_path is true", err.Error())

	// Without abs_path, a leading slash keeps being resolved under the base path, as it always was
	remote = &Remote{
		URL:       "http://example.com/s/xyz123",
		LocalPath: "/sync_folder",
	}

	err = remote.validateAndSetup(basePath)
	assert.NoError(t, err)
	assert.Equal(t, filepath.Join(basePath, "sync_folder"), remote.LocalPath)
	assert.False(t, remote.AbsPath)
}

func TestRemote_validateAndSetupForbiddenLocalPaths(t *testing.T) {
	// Syncing into one of these would delete the Kobo system files, so they are rejected even when
	// written in a non-canonical way
	for _, localPath := range []string{"/", "/mnt", "/mnt/onboard/", "/mnt/./onboard", "//mnt/onboard"} {
		remote := &Remote{
			URL:       "http://example.com/s/xyz123",
			LocalPath: localPath,
			AbsPath:   true,
		}

		err := remote.validateAndSetup("/base/path")

		assert.Error(t, err, "local_path %q must be rejected", localPath)
		if err != nil {
			assert.Contains(t, err.Error(), filepath.Clean(localPath))
			assert.Contains(t, err.Error(), "not allowed with abs_path")
		}
	}

	// Deeper paths are allowed
	for _, localPath := range []string{"/mnt/onboard/Books", "/mnt/sd/books", "/mnt/onboard/nextcloud/share"} {
		remote := &Remote{
			URL:       "http://example.com/s/xyz123",
			LocalPath: localPath,
			AbsPath:   true,
		}

		err := remote.validateAndSetup("/base/path")

		assert.NoError(t, err, "local_path %q must be allowed", localPath)
		assert.Equal(t, filepath.Clean(localPath), remote.LocalPath)
	}
}

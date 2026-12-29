package pkg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteLocalFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "book.epub")

	err := writeLocalFile(target, strings.NewReader("content"))

	require.NoError(t, err)
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "content", string(content))
	_, err = os.Stat(target + partSuffix)
	assert.True(t, os.IsNotExist(err), "the temporary file must not remain after a successful download")
}

func TestWriteLocalFilePreservesExistingFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "book.epub")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))

	err := writeLocalFile(target, iotest.ErrReader(errors.New("boom")))

	require.Error(t, err)
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "old", string(content), "a failed download must not touch the existing file")
	_, err = os.Stat(target + partSuffix)
	assert.True(t, os.IsNotExist(err), "the temporary file must be cleaned up after a failed download")
}

func TestRequestSyncDoesNotBlock(t *testing.T) {
	n := &NetworkConnectionReconciler{syncRequests: make(chan struct{}, 1)}

	n.RequestSync()
	n.RequestSync() // the buffer is already full, this must not block

	select {
	case <-n.syncRequests:
	default:
		t.Fatal("expected one pending sync request")
	}
}

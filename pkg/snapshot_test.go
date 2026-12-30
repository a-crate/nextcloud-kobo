package pkg

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRemote(url, folder, localPath string) *Remote {
	r := &Remote{RemoteFolder: folder, LocalPath: localPath}
	r.remoteURL = mustParseURL(url)
	return r
}

func TestSnapshotRoundTrip(t *testing.T) {
	dir := t.TempDir()
	snapPath := filepath.Join(dir, "state", "snapshot.json")

	// A missing snapshot is an empty one.
	snap, err := loadSnapshot(snapPath)
	require.NoError(t, err)
	assert.Empty(t, snap.Files)
	assert.Equal(t, snapshotVersion, snap.Version)

	snap.set("Books/a.epub", &fileSnapshot{
		LocalMTime:  time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC),
		LocalSize:   10,
		RemoteMTime: time.Date(2025, 6, 1, 12, 0, 5, 0, time.UTC),
		RemoteSize:  10,
		RemoteETag:  `"abc"`,
	})
	require.NoError(t, saveSnapshot(snapPath, snap))

	loaded, err := loadSnapshot(snapPath)
	require.NoError(t, err)
	require.Len(t, loaded.Files, 1)
	assert.Equal(t, *snap.Files["Books/a.epub"], *loaded.Files["Books/a.epub"])
	assert.Equal(t, snapshotVersion, loaded.Version)
	assert.FileExists(t, snapPath)
	assert.NoFileExists(t, snapPath+".tmp", "the temporary file is renamed away")
	assert.NoDirExists(t, filepath.Dir(snapPath)+".tmp")

	// Saving replaces the previous content entirely.
	loaded.remove("Books/a.epub")
	require.NoError(t, saveSnapshot(snapPath, loaded))
	again, err := loadSnapshot(snapPath)
	require.NoError(t, err)
	assert.Empty(t, again.Files)
}

func TestLoadSnapshotCorruptOrOutdated(t *testing.T) {
	snapPath := filepath.Join(t.TempDir(), "snapshot.json")

	require.NoError(t, os.WriteFile(snapPath, []byte("{not json"), 0o644))
	snap, err := loadSnapshot(snapPath)
	require.NoError(t, err)
	assert.Empty(t, snap.Files, "a corrupt snapshot is discarded")

	require.NoError(t, os.WriteFile(snapPath, []byte(`{"version": 99, "files": {"a": {}}}`), 0o644))
	snap, err = loadSnapshot(snapPath)
	require.NoError(t, err)
	assert.Empty(t, snap.Files, "an unsupported snapshot version is discarded")

	require.NoError(t, os.WriteFile(snapPath, []byte(`{"version": 1}`), 0o644))
	snap, err = loadSnapshot(snapPath)
	require.NoError(t, err)
	assert.NotNil(t, snap.Files, "a snapshot without files gets a usable map")
	snap.set("a", &fileSnapshot{})
	assert.Len(t, snap.Files, 1)
}

func TestSnapshotPath(t *testing.T) {
	a := testRemote("https://cloud.example.com/public.php/webdav", "/", "/mnt/onboard/nextcloud/share1")
	b := testRemote("https://cloud.example.com/public.php/webdav", "/", "/mnt/onboard/nextcloud/share2")
	c := testRemote("https://cloud.example.com/public.php/webdav", "other", "/mnt/onboard/nextcloud/share1")

	pathA := snapshotPath("/mnt/onboard/.adds/nextcloud-kobo", a)
	assert.Equal(t, "/mnt/onboard/.adds/nextcloud-kobo/state/"+
		filepath.Base(pathA), pathA)
	assert.Regexp(t, `^[0-9a-f]{64}\.json$`, filepath.Base(pathA), "the name is FAT-safe")
	assert.NotEqual(t, pathA, snapshotPath("/mnt/onboard/.adds/nextcloud-kobo", b))
	assert.NotEqual(t, pathA, snapshotPath("/mnt/onboard/.adds/nextcloud-kobo", c))
	assert.Equal(t, pathA, snapshotPath("/mnt/onboard/.adds/nextcloud-kobo", a), "the name is stable")
}

func TestLoadConfigTwoWay(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte(`
remotes:
  - url: https://cloud.example.com/s/abc123
    local_path: one/
  - url: https://cloud.example.com/s/abc123
    local_path: two/
    two_way: true
`), 0o644))

	config, err := LoadConfig(configFile, "/mnt/onboard/nextcloud")
	require.NoError(t, err)
	require.Len(t, config.Remotes, 2)
	assert.False(t, config.Remotes[0].TwoWay, "two-way sync is off by default")
	assert.True(t, config.Remotes[1].TwoWay)
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

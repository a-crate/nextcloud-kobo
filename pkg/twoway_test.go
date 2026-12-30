package pkg

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testBaseTime = time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

func entryAt(t time.Time, size int64) fileEntry {
	return fileEntry{mtime: t, size: size}
}

func remoteAt(t time.Time, size int64, etag string) fileEntry {
	return fileEntry{mtime: t, size: size, etag: etag}
}

func snapshotOf(local, remote fileEntry) *fileSnapshot {
	return snapshotFor(local, remote)
}

func snapshotWith(entries map[string]*fileSnapshot) *remoteSnapshot {
	snap := newRemoteSnapshot()
	for rel, entry := range entries {
		snap.set(rel, entry)
	}
	return snap
}

// kinds maps every planned action to its kind, so that test cases can assert on the plan shape.
func kinds(actions []action) map[string]actionKind {
	result := make(map[string]actionKind, len(actions))
	for _, a := range actions {
		result[a.rel] = a.kind
	}
	return result
}

func conflictTargets(actions []action) map[string]string {
	result := make(map[string]string)
	for _, a := range actions {
		if a.kind == actionConflict {
			result[a.rel] = a.conflict
		}
	}
	return result
}

func TestPlanTwoWay(t *testing.T) {
	base := testBaseTime
	later := base.Add(time.Hour)
	a := entryAt(base, 10)
	r := remoteAt(base, 10, `"etag-a"`)
	syncedA := snapshotOf(a, r)
	remoteOnly := remoteAt(base, 5, `"etag-r"`)
	localOnly := entryAt(base, 5)

	testCases := []struct {
		name        string
		local       map[string]fileEntry
		remote      map[string]fileEntry
		snap        *remoteSnapshot
		want        map[string]actionKind
		wantOrder   []actionKind // kinds of the planned actions, in order
		conflictRel string
	}{
		{
			name:   "first sync takes files present on both sides as the baseline",
			local:  map[string]fileEntry{"a.epub": a},
			remote: map[string]fileEntry{"a.epub": r},
			snap:   newRemoteSnapshot(),
			want:   map[string]actionKind{"a.epub": actionBaseline},
		},
		{
			name:      "first sync uploads local-only files and downloads remote-only files",
			local:     map[string]fileEntry{"local.epub": localOnly},
			remote:    map[string]fileEntry{"remote.epub": remoteOnly},
			snap:      newRemoteSnapshot(),
			want:      map[string]actionKind{"local.epub": actionUpload, "remote.epub": actionDownload},
			wantOrder: []actionKind{actionUpload, actionDownload},
		},
		{
			name:   "unchanged files are left alone",
			local:  map[string]fileEntry{"a.epub": a},
			remote: map[string]fileEntry{"a.epub": r},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{},
		},
		{
			name: "a device modification time truncated by the FAT resolution is not a modification",
			// Recorded right after the download with an odd second, listed again after a reboot with
			// the even second FAT actually stored.
			local:  map[string]fileEntry{"a.epub": entryAt(base.Add(-time.Second), 10)},
			remote: map[string]fileEntry{"a.epub": r},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{},
		},
		{
			name:   "a file modified locally is uploaded",
			local:  map[string]fileEntry{"a.epub": entryAt(later, 11)},
			remote: map[string]fileEntry{"a.epub": r},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionUpload},
		},
		{
			name:   "a file modified remotely is detected by its etag even if size and time match",
			local:  map[string]fileEntry{"a.epub": a},
			remote: map[string]fileEntry{"a.epub": remoteAt(base, 10, `"etag-b"`)},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionDownload},
		},
		{
			name:   "a file modified remotely without etag is detected by its size",
			local:  map[string]fileEntry{"a.epub": entryAt(base, 10)},
			remote: map[string]fileEntry{"a.epub": remoteAt(base, 11, "")},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": snapshotOf(entryAt(base, 10), remoteAt(base, 10, ""))}),
			want:   map[string]actionKind{"a.epub": actionDownload},
		},
		{
			name:   "when both changed, the newer local file wins and is uploaded",
			local:  map[string]fileEntry{"a.epub": entryAt(base.Add(2*time.Hour), 11)},
			remote: map[string]fileEntry{"a.epub": remoteAt(base.Add(time.Hour), 12, `"etag-b"`)},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionUpload},
		},
		{
			name:   "when both changed, the newer remote file wins and is downloaded",
			local:  map[string]fileEntry{"a.epub": entryAt(base.Add(time.Hour), 11)},
			remote: map[string]fileEntry{"a.epub": remoteAt(base.Add(2*time.Hour), 12, `"etag-b"`)},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionDownload},
		},
		{
			name:        "when both changed within the mtime tolerance, both versions are kept",
			local:       map[string]fileEntry{"Books/a.epub": entryAt(base.Add(time.Second), 11)},
			remote:      map[string]fileEntry{"Books/a.epub": remoteAt(base, 12, `"etag-b"`)},
			snap:        snapshotWith(map[string]*fileSnapshot{"Books/a.epub": snapshotOf(entryAt(base, 10), remoteAt(base, 10, `"etag-a"`))}),
			want:        map[string]actionKind{"Books/a.epub": actionConflict},
			conflictRel: "Books/a (conflict).epub",
		},
		{
			name:   "a local modification time from a reset clock never wins a conflict",
			local:  map[string]fileEntry{"a.epub": entryAt(time.Unix(0, 0), 11)},
			remote: map[string]fileEntry{"a.epub": remoteAt(base.Add(2*time.Hour), 12, `"etag-b"`)},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionConflict},
		},
		{
			name:   "a local deletion is propagated to the remote",
			local:  map[string]fileEntry{},
			remote: map[string]fileEntry{"a.epub": r},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionDeleteRemote},
		},
		{
			name:   "a remote deletion is propagated locally",
			local:  map[string]fileEntry{"a.epub": a},
			remote: map[string]fileEntry{},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionDeleteLocal},
		},
		{
			name:   "a file deleted on both sides is forgotten",
			local:  map[string]fileEntry{},
			remote: map[string]fileEntry{},
			snap:   snapshotWith(map[string]*fileSnapshot{"a.epub": syncedA}),
			want:   map[string]actionKind{"a.epub": actionForget},
		},
		{
			name:   "a file never seen before and absent everywhere is ignored",
			local:  map[string]fileEntry{},
			remote: map[string]fileEntry{},
			snap:   newRemoteSnapshot(),
			want:   map[string]actionKind{},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actions := planTwoWay(tc.local, tc.remote, tc.snap)
			assert.Equal(t, tc.want, kinds(actions))
			if tc.wantOrder != nil {
				got := make([]actionKind, 0, len(actions))
				for _, a := range actions {
					got = append(got, a.kind)
				}
				assert.Equal(t, tc.wantOrder, got)
			}
			if tc.conflictRel != "" {
				assert.Equal(t, map[string]string{"Books/a.epub": tc.conflictRel}, conflictTargets(actions))
			}
		})
	}
}

func TestPlanTwoWayDeletionsComeAfterTransfers(t *testing.T) {
	base := testBaseTime
	snap := snapshotWith(map[string]*fileSnapshot{
		"gone-local.epub":  snapshotOf(entryAt(base, 1), remoteAt(base, 1, `"e1"`)),
		"gone-remote.epub": snapshotOf(entryAt(base, 1), remoteAt(base, 1, `"e2"`)),
	})
	local := map[string]fileEntry{
		"gone-remote.epub": entryAt(base, 1),
		"new.epub":         entryAt(base, 2),
	}
	remote := map[string]fileEntry{
		"gone-local.epub": remoteAt(base, 1, `"e1"`),
		"new-remote.epub": remoteAt(base, 3, `"e3"`),
	}
	actions := planTwoWay(local, remote, snap)
	require.Len(t, actions, 4)
	// Every transfer is planned before every deletion, so that deletions are only applied once all
	// transfers succeeded.
	assert.Equal(t, []actionKind{actionDownload, actionUpload, actionDeleteRemote, actionDeleteLocal},
		[]actionKind{actions[0].kind, actions[1].kind, actions[2].kind, actions[3].kind})
}

func TestConflictRelPath(t *testing.T) {
	taken := map[string]bool{"a (conflict).epub": true}
	rel := conflictRelPath("a.epub", func(s string) bool { return taken[s] })
	assert.Equal(t, "a (conflict 2).epub", rel)

	taken["a (conflict 2).epub"] = true
	rel = conflictRelPath("a.epub", func(s string) bool { return taken[s] })
	assert.Equal(t, "a (conflict 3).epub", rel)

	assert.Equal(t, "noext (conflict)", conflictRelPath("noext", func(string) bool { return false }))
	assert.Equal(t, "Books/b (conflict).epub", conflictRelPath("Books/b.epub", func(string) bool { return false }))
}

func TestResolveConflict(t *testing.T) {
	base := testBaseTime
	localWins, tie := resolveConflict(entryAt(base.Add(time.Hour), 1), entryAt(base, 1))
	assert.True(t, localWins, "a clearly newer local file wins")
	assert.False(t, tie)

	localWins, tie = resolveConflict(entryAt(base, 1), entryAt(base.Add(time.Hour), 1))
	assert.False(t, localWins, "a clearly newer remote file wins")
	assert.False(t, tie)

	localWins, tie = resolveConflict(entryAt(base.Add(time.Second), 1), entryAt(base, 1))
	assert.False(t, localWins, "a tie keeps both versions")
	assert.True(t, tie)

	localWins, tie = resolveConflict(entryAt(time.Unix(0, 0), 1), entryAt(base.Add(time.Hour), 1))
	assert.False(t, localWins, "a reset clock never wins")
	assert.True(t, tie)

	localWins, tie = resolveConflict(entryAt(time.Now().Add(48*time.Hour), 1), entryAt(base, 1))
	assert.False(t, localWins, "a clock in the future never wins")
	assert.True(t, tie)
}

func TestIsIgnored(t *testing.T) {
	assert.True(t, isIgnored(".hidden"))
	assert.True(t, isIgnored(".kobo"))
	assert.True(t, isIgnored("book.epub"+partSuffix))
	assert.True(t, isIgnored("snapshot.json.tmp"+partSuffix))
	assert.True(t, isIgnored("book.epub"+uploadPartSuffix), "temporary upload files are ignored")
	assert.False(t, isIgnored("book.epub"))
	assert.False(t, isIgnored("a.part.epub"))
	assert.False(t, isIgnored("Books"))
}

func TestListLocalFiles(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "Books", "a.epub"), "a")
	writeTestFile(t, filepath.Join(root, "Books", "b (1).epub"), "b")
	writeTestFile(t, filepath.Join(root, "Books", "stale.epub"+partSuffix), "partial")
	writeTestFile(t, filepath.Join(root, ".hidden", "x"), "x")
	writeTestFile(t, filepath.Join(root, ".DS_Store"), "x")

	files, err := listLocalFiles(root)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"Books/a.epub", "Books/b (1).epub"}, keysOf(files))
	assert.Equal(t, int64(1), files["Books/a.epub"].size)

	empty, err := listLocalFiles(filepath.Join(root, "missing"))
	require.NoError(t, err, "a missing local folder is an empty folder")
	assert.Empty(t, empty)

	notDir := filepath.Join(root, "Books", "a.epub")
	_, err = listLocalFiles(notDir)
	assert.Error(t, err, "a file cannot be a sync root")
}

func writeTestFile(t *testing.T, p, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
}

func keysOf(m map[string]fileEntry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// twoWayFixture runs a sync of a remote against the fake WebDAV server.
func twoWayFixture(t *testing.T) (*fakeDAV, *httptest.Server, *Remote, string) {
	t.Helper()
	dav := newFakeDAV()
	server := httptest.NewServer(dav)
	t.Cleanup(server.Close)
	local := t.TempDir()
	r := &Remote{RemoteFolder: "/", LocalPath: local}
	r.printableURL = "fake:" + local
	snapPath := filepath.Join(t.TempDir(), "state", "snapshot.json")
	return dav, server, r, snapPath
}
func runTwoWay(t *testing.T, server *httptest.Server, r *Remote, snapPath string) (*remoteReport, error) {
	t.Helper()
	report := &remoteReport{}
	err := syncTwoWay(fakeClient(server), context.Background(), r, snapPath, report)
	return report, err
}

func TestSyncTwoWayRoundTrip(t *testing.T) {
	dav, server, r, snapPath := twoWayFixture(t)
	local := r.LocalPath

	// Both sides know a.epub; the device has local.epub and the remote has remote.epub.
	dav.set("/Books/a.epub", "A1")
	dav.set("/Books/remote.epub", "R1")
	writeTestFile(t, filepath.Join(local, "Books", "a.epub"), "A1")
	writeTestFile(t, filepath.Join(local, "local.epub"), "L1")
	writeTestFile(t, filepath.Join(local, "Books", "stale.epub"+partSuffix), "junk")
	writeTestFile(t, filepath.Join(local, ".hidden"), "junk")

	report, err := runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{filepath.Join(local, "Books", "remote.epub")}, report.Downloaded)
	assert.ElementsMatch(t, []string{filepath.Join(local, "local.epub")}, report.Uploaded)
	assert.Empty(t, report.Deleted)
	assert.Empty(t, report.Conflicts)

	// Baseline: a.epub was not transferred, but it is recorded in the snapshot.
	snap := loadSnapshotForTest(t, snapPath)
	assert.Equal(t, []string{"Books/a.epub", "Books/remote.epub", "local.epub"}, sortedSnapshotPaths(snap))
	content, _ := dav.content("/Books/a.epub")
	assert.Equal(t, "A1", content)
	_, hasHidden := dav.content("/.hidden")
	assert.False(t, hasHidden, "hidden files are never uploaded")
	_, hasPart := dav.content("/Books/stale.epub.part")
	assert.False(t, hasPart, "temporary files are never uploaded")
	assert.Equal(t, "R1", mustContent(t, local, "Books/remote.epub"))

	// Uploads go through a temporary file that is moved into place. The fake server refuses names
	// ending in ".part" like Nextcloud 30 and later, so the temporary name must be something else.
	assert.Equal(t, dav.puts, dav.moves)
	for _, p := range dav.paths() {
		assert.False(t, filepath.Ext(p) == uploadPartSuffix, "no temporary upload is left behind: %s", p)
	}

	// Nothing left to do: a second sync changes nothing.
	before := snapshotBytes(t, snapPath)
	puts, moves := dav.puts, dav.moves
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.Equal(t, 0, report.count())
	assert.Equal(t, puts, dav.puts)
	assert.Equal(t, moves, dav.moves)
	assert.Equal(t, before, snapshotBytes(t, snapPath), "an unchanged sync leaves the snapshot untouched")

	// A file modified on the device is uploaded, also into a new folder.
	writeTestFile(t, filepath.Join(local, "Books", "a.epub"), "A2")
	setMTime(t, filepath.Join(local, "Books", "a.epub"), testBaseTime.Add(time.Hour))
	writeTestFile(t, filepath.Join(local, "Books", "New Book", "n.epub"), "N1")
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		filepath.Join(local, "Books", "a.epub"),
		filepath.Join(local, "Books", "New Book", "n.epub"),
	}, report.Uploaded)
	assert.Equal(t, "A2", mustContent(t, local, "Books/a.epub"))
	content, _ = dav.content("/Books/a.epub")
	assert.Equal(t, "A2", content)
	content, ok := dav.content("/Books/New Book/n.epub")
	require.True(t, ok, "the remote parent folder is created on upload")
	assert.Equal(t, "N1", content)
	assert.Greater(t, dav.mkcols, 0)

	// A file modified on the remote is downloaded, detected through its etag.
	dav.set("/Books/remote.epub", "R2")
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{filepath.Join(local, "Books", "remote.epub")}, report.Downloaded)
	assert.Equal(t, "R2", mustContent(t, local, "Books/remote.epub"))

	// A file deleted on the remote is deleted locally, and one deleted on the device is deleted remotely.
	dav.remove("/Books/remote.epub")
	require.NoError(t, os.Remove(filepath.Join(local, "local.epub")))
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		filepath.Join(local, "Books", "remote.epub"),
		filepath.Join(local, "local.epub"),
	}, report.Deleted)
	assert.NoFileExists(t, filepath.Join(local, "Books", "remote.epub"))
	_, stillThere := dav.content("/local.epub")
	assert.False(t, stillThere, "a local deletion is propagated to the remote")
	snap = loadSnapshotForTest(t, snapPath)
	assert.Equal(t, []string{"Books/New Book/n.epub", "Books/a.epub"}, sortedSnapshotPaths(snap))
}

func TestSyncTwoWayIgnoresFATTimestampTruncation(t *testing.T) {
	dav, server, r, snapPath := twoWayFixture(t)
	local := r.LocalPath
	book := filepath.Join(local, "Books", "a.epub")

	// Baseline: the file is recorded with the modification time the kernel reports right after the
	// download.
	dav.set("/Books/a.epub", "A1")
	writeTestFile(t, book, "A1")
	_, err := runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	before := snapshotBytes(t, snapPath)
	puts := dav.puts
	info, err := os.Stat(book)
	require.NoError(t, err)

	// After a reboot the file is listed with the time FAT stored, one second earlier. That is not a
	// modification: nothing is uploaded and the snapshot is left untouched.
	setMTime(t, book, info.ModTime().Add(-time.Second))
	report, err := runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.Equal(t, 0, report.count())
	assert.Equal(t, puts, dav.puts)
	assert.Equal(t, before, snapshotBytes(t, snapPath))

	// A real modification, further back than the tolerance, is still uploaded.
	setMTime(t, book, info.ModTime().Add(mtimeTolerance+time.Second))
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.Equal(t, []string{book}, report.Uploaded)
}

// roundTripFunc adapts a function to http.RoundTripper for tests that need to react to a response.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSyncTwoWayInterruptedSyncResumesWhereItStopped(t *testing.T) {
	dav, server, r, snapPath := twoWayFixture(t)
	local := r.LocalPath

	// Baseline with two files, then both change on the device.
	dav.set("/a.epub", "A")
	dav.set("/z.epub", "Z")
	writeTestFile(t, filepath.Join(local, "a.epub"), "A")
	writeTestFile(t, filepath.Join(local, "z.epub"), "Z")
	_, err := runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	writeTestFile(t, filepath.Join(local, "a.epub"), "A2")
	setMTime(t, filepath.Join(local, "a.epub"), testBaseTime.Add(time.Hour))
	writeTestFile(t, filepath.Join(local, "z.epub"), "Z2")
	setMTime(t, filepath.Join(local, "z.epub"), testBaseTime.Add(2*time.Hour))

	// The connection drops right after the first upload.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := fakeClient(server)
	client.SetTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err == nil && req.Method == "PUT" && resp.StatusCode == http.StatusCreated {
			cancel()
		}
		return resp, err
	}))
	report := &remoteReport{}
	err = syncTwoWay(client, ctx, r, snapPath, report)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{filepath.Join(local, "a.epub")}, report.Uploaded)
	assert.Equal(t, "A2", mustRemoteContent(t, dav, "/a.epub"))

	// The next pass resumes with z.epub instead of downloading a.epub back: the upload of a.epub
	// was recorded in the snapshot, although the sync as a whole was interrupted.
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.Empty(t, report.Downloaded, "an uploaded file must not be downloaded back after an interruption")
	assert.Equal(t, []string{filepath.Join(local, "z.epub")}, report.Uploaded)
	assert.Equal(t, "Z2", mustRemoteContent(t, dav, "/z.epub"))

	// And then there is nothing left to do.
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.Equal(t, 0, report.count())
}

func TestSyncTwoWayConflictKeepsBothVersions(t *testing.T) {
	dav, server, r, snapPath := twoWayFixture(t)
	local := r.LocalPath

	// First sync to record the baseline.
	dav.set("/a.epub", "remote")
	writeTestFile(t, filepath.Join(local, "a.epub"), "remote")
	_, err := runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)

	// Both versions change within the mtime tolerance.
	writeTestFile(t, filepath.Join(local, "a.epub"), "local")
	setMTime(t, filepath.Join(local, "a.epub"), testBaseTime.Add(time.Second))
	dav.set("/a.epub", "remote v2")
	dav.setModTime("/a.epub", testBaseTime)

	report, err := runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{filepath.Join(local, "a (conflict).epub")}, report.Conflicts)

	assert.Equal(t, "remote v2", mustContent(t, local, "a.epub"), "the remote version takes the original name")
	assert.Equal(t, "local", mustContent(t, local, "a (conflict).epub"), "the local version is kept as a conflict copy")
	content, _ := dav.content("/a.epub")
	assert.Equal(t, "remote v2", content)
	content, ok := dav.content("/a (conflict).epub")
	require.True(t, ok, "the local version is uploaded as a conflict copy")
	assert.Equal(t, "local", content)

	// Both files are now in sync, so nothing else happens.
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.Equal(t, 0, report.count())
}

func TestSyncTwoWayAbortsWithoutDeletingOrSaving(t *testing.T) {
	dav, server, r, snapPath := twoWayFixture(t)
	local := r.LocalPath

	// Baseline with two files.
	dav.set("/a.epub", "A")
	dav.set("/b.epub", "B")
	writeTestFile(t, filepath.Join(local, "a.epub"), "A")
	writeTestFile(t, filepath.Join(local, "b.epub"), "B")
	_, err := runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	before := snapshotBytes(t, snapPath)

	// The remote deletion of b.epub must be applied locally, but the new local file cannot be uploaded
	// (read-only share): the whole remote is aborted before anything is deleted.
	dav.remove("/b.epub")
	writeTestFile(t, filepath.Join(local, "new.epub"), "N")
	dav.putStatus = http.StatusForbidden
	dav.putBody = "Uploads are not allowed in a read-only share"

	// The daemon's client records the body of the error response, so that the reason given by the
	// server ends up in the error.
	client, transport := fakeClientWithTransport(server)
	report := &remoteReport{}
	err = transport.describe(syncTwoWay(client, context.Background(), r, snapPath, report))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uploading file")
	assert.Contains(t, err.Error(), "Uploads are not allowed in a read-only share", "the reason given by the server is reported")
	assert.Empty(t, report.Deleted)
	assert.FileExists(t, filepath.Join(local, "b.epub"), "no deletion is applied when a transfer fails")
	assert.Equal(t, before, snapshotBytes(t, snapPath), "a failed sync leaves the snapshot untouched")

	// A failed listing aborts before any change too.
	dav.putStatus = 0
	dav.listStatus = http.StatusNotFound
	report, err = runTwoWay(t, server, r, snapPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listing remote folder")
	assert.Empty(t, report.Deleted)
	assert.FileExists(t, filepath.Join(local, "b.epub"))

	// Once the remote is readable and writable again, the deletions are applied.
	dav.listStatus = 0
	report, err = runTwoWay(t, server, r, snapPath)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{filepath.Join(local, "b.epub")}, report.Deleted)
	assert.NoFileExists(t, filepath.Join(local, "b.epub"))
	assert.Equal(t, "N", mustRemoteContent(t, dav, "/new.epub"))
}

func TestSyncTwoWayFirstSyncFailureSavesNothing(t *testing.T) {
	dav, server, r, snapPath := twoWayFixture(t)
	writeTestFile(t, filepath.Join(r.LocalPath, "a.epub"), "A")
	dav.putStatus = http.StatusForbidden

	_, err := runTwoWay(t, server, r, snapPath)
	require.Error(t, err)
	assert.NoFileExists(t, snapPath, "nothing is recorded when the first sync fails")
}

func TestSyncTwoWayCanceledContext(t *testing.T) {
	dav, server, r, snapPath := twoWayFixture(t)
	dav.set("/a.epub", "A")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := syncTwoWay(fakeClient(server), ctx, r, snapPath, &remoteReport{})
	assert.True(t, errors.Is(err, context.Canceled))
	assert.NoFileExists(t, filepath.Join(r.LocalPath, "a.epub"))
}

func loadSnapshotForTest(t *testing.T, snapPath string) *remoteSnapshot {
	t.Helper()
	snap, err := loadSnapshot(snapPath)
	require.NoError(t, err)
	return snap
}

func sortedSnapshotPaths(snap *remoteSnapshot) []string {
	paths := make([]string, 0, len(snap.Files))
	for rel := range snap.Files {
		paths = append(paths, rel)
	}
	sortStrings(paths)
	return paths
}

func sortStrings(s []string) {
	sort.Strings(s)
}

func snapshotBytes(t *testing.T, snapPath string) []byte {
	t.Helper()
	data, err := os.ReadFile(snapPath)
	require.NoError(t, err)
	return data
}

func setMTime(t *testing.T, p string, mtime time.Time) {
	t.Helper()
	require.NoError(t, os.Chtimes(p, mtime, mtime))
}

func mustContent(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	require.NoError(t, err)
	return string(data)
}

func mustRemoteContent(t *testing.T, dav *fakeDAV, p string) string {
	t.Helper()
	content, ok := dav.content(p)
	require.True(t, ok, "remote file %s must exist", p)
	return content
}

func TestLocalPathForStaysInsideTheFolder(t *testing.T) {
	root := filepath.Clean(t.TempDir())

	p, err := localPathFor(root, "Books/a.epub")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(root, "Books", "a.epub"), p)

	// An absolute-looking relative path is joined, not escaped from.
	p, err = localPathFor(root, "/etc/passwd")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(root, "etc", "passwd"), p)

	for _, rel := range []string{"../escape.epub", "Books/../../escape.epub", "", "."} {
		_, err := localPathFor(root, rel)
		assert.Error(t, err, "path %q must be refused", rel)
	}
}

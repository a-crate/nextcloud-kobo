package pkg

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/studio-b12/gowebdav"
)

// mtimeTolerance is the window within which two modification times of a file are considered equal: a
// file on the device whose modification time moved by less than this is unchanged, and a file that
// changed on both sides within this window keeps both versions instead of the newer one winning.
// The Kobo user storage is a FAT filesystem, whose modification times have a two second resolution:
// the kernel truncates odd seconds when a timestamp is written to disk, so a modification time read
// right after a file was written can be one second off once the file is listed again after a reboot.
const mtimeTolerance = 2 * time.Second

// conflictWord is inserted into the name of a file to name a conflict copy: "name (conflict).ext".
const conflictWord = "conflict"

// fileEntry describes a file as it currently exists on one side of the synchronization.
type fileEntry struct {
	mtime time.Time
	size  int64
	// etag is only set for remote files, when the server returns one.
	etag string
}

// actionKind is what the syncer has to do for a file.
type actionKind int

const (
	// actionBaseline records the current state of both sides of a file without transferring it. It is
	// used on the first sync, when nothing is known about the files yet.
	actionBaseline actionKind = iota
	actionUpload
	actionDownload
	// actionConflict keeps both versions of a file that changed on both sides.
	actionConflict
	actionDeleteLocal
	actionDeleteRemote
	// actionForget drops a file that no longer exists on either side from the snapshot.
	actionForget
)

// String renders a kind of action for the logs.
func (k actionKind) String() string {
	switch k {
	case actionBaseline:
		return "baseline"
	case actionUpload:
		return "upload"
	case actionDownload:
		return "download"
	case actionConflict:
		return "conflict"
	case actionDeleteLocal:
		return "delete local"
	case actionDeleteRemote:
		return "delete remote"
	case actionForget:
		return "forget"
	}
	return "unknown"
}

// action is a single step of the synchronization plan for a remote.
type action struct {
	// rel is the path of the file relative to the root of the synchronized folder, with slash
	// separators, so that it is the same key for the local and the remote side.
	rel      string
	kind     actionKind
	conflict string // relative path of the conflict copy, only for actionConflict
	local    fileEntry
	remote   fileEntry
}

// planTwoWay computes what has to be done for every file known to either side or to the snapshot.
// Transfers are listed before deletions, so that deletions are only applied once every transfer of
// the remote succeeded.
func planTwoWay(local, remote map[string]fileEntry, snap *remoteSnapshot) []action {
	rels := make(map[string]struct{}, len(local)+len(remote)+len(snap.Files))
	for rel := range local {
		rels[rel] = struct{}{}
	}
	for rel := range remote {
		rels[rel] = struct{}{}
	}
	for rel := range snap.Files {
		rels[rel] = struct{}{}
	}
	sorted := make([]string, 0, len(rels))
	for rel := range rels {
		sorted = append(sorted, rel)
	}
	sort.Strings(sorted)

	exists := func(rel string) bool {
		_, inLocal := local[rel]
		_, inRemote := remote[rel]
		return inLocal || inRemote
	}
	transfers := make([]action, 0, len(sorted))
	deletes := make([]action, 0)
	for _, rel := range sorted {
		l, inLocal := local[rel]
		r, inRemote := remote[rel]
		s := snap.file(rel)
		a := action{rel: rel, local: l, remote: r}
		switch {
		case inLocal && inRemote:
			if s == nil {
				// Nothing is known about this file: take the current state of both sides as the
				// baseline instead of transferring anything.
				a.kind = actionBaseline
				transfers = append(transfers, a)
				continue
			}
			localChanged := l.size != s.LocalSize || !sameMTime(l.mtime, s.LocalMTime)
			remoteChanged := remoteChangedSince(r, s)
			switch {
			case !localChanged && !remoteChanged:
				continue
			case localChanged && !remoteChanged:
				a.kind = actionUpload
			case !localChanged && remoteChanged:
				a.kind = actionDownload
			default:
				switch localWins, tie := resolveConflict(l, r); {
				case tie:
					a.kind = actionConflict
					a.conflict = conflictRelPath(rel, exists)
				case localWins:
					a.kind = actionUpload
				default:
					a.kind = actionDownload
				}
			}
			transfers = append(transfers, a)
		case inLocal:
			if s == nil {
				// The file is new on the device: upload it.
				a.kind = actionUpload
				transfers = append(transfers, a)
			} else {
				// The file was synced before and is gone from the remote: delete it locally.
				a.kind = actionDeleteLocal
				deletes = append(deletes, a)
			}
		case inRemote:
			if s == nil {
				// The file is new on the remote: download it.
				a.kind = actionDownload
				transfers = append(transfers, a)
			} else {
				// The file was synced before and is gone from the device: delete it remotely.
				a.kind = actionDeleteRemote
				deletes = append(deletes, a)
			}
		default:
			if s != nil {
				// The file is gone from both sides: forget it.
				a.kind = actionForget
				transfers = append(transfers, a)
			}
		}
	}
	return append(transfers, deletes...)
}

// sameMTime reports whether two modification times of a file on the device are equal within
// mtimeTolerance, so that the truncation of FAT timestamps is not mistaken for a modification.
func sameMTime(a, b time.Time) bool {
	d := a.Sub(b)
	if d < 0 {
		d = -d
	}
	return d <= mtimeTolerance
}

// remoteChangedSince reports whether a remote file changed since the last sync. The ETag is used when
// known on both sides, since it changes whenever the content does, independently of timestamps. The
// size and the modification time are used as a fallback for servers that do not return an ETag.
func remoteChangedSince(r fileEntry, s *fileSnapshot) bool {
	if r.etag != "" && s.RemoteETag != "" {
		return r.etag != s.RemoteETag
	}
	return r.size != s.RemoteSize || !r.mtime.Equal(s.RemoteMTime)
}

// resolveConflict decides which version of a file that changed on both sides wins. The version with
// the newer modification time wins. When the two times are within mtimeTolerance of each other, or when
// either of them looks like it was produced by a device with a wrong clock, the versions are considered
// equally new (tie) and both are kept.
func resolveConflict(local, remote fileEntry) (localWins, tie bool) {
	if implausibleMTime(local.mtime) || implausibleMTime(remote.mtime) {
		return false, true
	}
	switch d := local.mtime.Sub(remote.mtime); {
	case d > mtimeTolerance:
		return true, false
	case d < -mtimeTolerance:
		return false, false
	default:
		return false, true
	}
}

// implausibleMTime reports whether a modification time looks like it was produced by a device whose
// clock was wrong. Kobo devices are known to reset their clock to the epoch when the battery runs
// completely flat, which would otherwise make every file written afterwards win every conflict.
func implausibleMTime(t time.Time) bool {
	return t.Before(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)) || t.After(time.Now().Add(24*time.Hour))
}

// conflictRelPath returns an unused relative path for a conflict copy of rel: "name (conflict).ext",
// then "name (conflict 2).ext", and so on. exists reports whether a relative path is already taken on
// either side.
func conflictRelPath(rel string, exists func(string) bool) string {
	ext := path.Ext(rel)
	base := strings.TrimSuffix(rel, ext)
	candidate := fmt.Sprintf("%s (%s)%s", base, conflictWord, ext)
	for i := 2; exists(candidate); i++ {
		candidate = fmt.Sprintf("%s (%s %d)%s", base, conflictWord, i, ext)
	}
	return candidate
}

// uploadPartSuffix is appended to the remote path of a file to build the temporary path used while a
// file is being uploaded, like partSuffix does for downloads. It deliberately differs from partSuffix:
// Nextcloud 30 and later reject every file name ending in ".part" or ".filepart" with "400 Bad Request",
// because it uses those extensions for its own chunked uploads.
const uploadPartSuffix = ".nkpart"

// isIgnored reports whether a file or directory must never be synchronized. The temporary files created
// by the syncer itself and hidden files are ignored on both sides, so that they are neither transferred
// nor mistaken for deletions.
func isIgnored(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasSuffix(name, partSuffix) || strings.HasSuffix(name, uploadPartSuffix)
}

// listLocalFiles returns the files under root, keyed by their path relative to root. A missing root is
// an empty folder: it is created when a file has to be downloaded into it.
func listLocalFiles(root string) (map[string]fileEntry, error) {
	files := make(map[string]fileEntry)
	info, err := os.Stat(root)
	if os.IsNotExist(err) {
		return files, nil
	}
	if err != nil {
		return nil, fmt.Errorf("error accessing local folder %s: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("local folder %s is not a directory", root)
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("error reading local folder %s: %w", p, err)
		}
		if p == root {
			return nil
		}
		if isIgnored(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("error accessing local file %s: %w", p, err)
		}
		if !info.Mode().IsRegular() {
			log.Println("Skipping", p, "because it is not a regular file")
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return fmt.Errorf("error computing the relative path of %s: %w", p, err)
		}
		files[filepath.ToSlash(rel)] = fileEntry{mtime: info.ModTime(), size: info.Size()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// listRemoteFiles returns the files under remoteRoot, keyed by their path relative to remoteRoot. Any
// error while listing aborts, so that a partial listing is never mistaken for deletions.
func listRemoteFiles(client *gowebdav.Client, ctx context.Context, remoteRoot string) (map[string]fileEntry, error) {
	files := make(map[string]fileEntry)
	var walk func(dir, relDir string) error
	walk = func(dir, relDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := client.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("error listing remote folder %s: %w", dir, err)
		}
		for _, entry := range entries {
			if isIgnored(entry.Name()) {
				continue
			}
			rel := path.Join(relDir, entry.Name())
			if entry.IsDir() {
				if err = walk(path.Join(dir, entry.Name()), rel); err != nil {
					return err
				}
				continue
			}
			files[rel] = remoteFileEntry(entry)
		}
		return nil
	}
	if err := walk(remoteRoot, ""); err != nil {
		return nil, err
	}
	return files, nil
}

// remoteFileEntry extracts the state of a remote file from the information returned by the WebDAV server.
func remoteFileEntry(info os.FileInfo) fileEntry {
	entry := fileEntry{mtime: info.ModTime(), size: info.Size()}
	if etag, ok := info.(interface{ ETag() string }); ok {
		entry.etag = etag.ETag()
	}
	return entry
}

// uploadSizer sets the Content-Length of the PUT requests issued through a gowebdav client. Go sends
// request bodies whose length it cannot determine, such as an *os.File, with chunked transfer encoding,
// which some reverse proxies in front of Nextcloud reject.
type uploadSizer struct {
	size int64
}

func (u *uploadSizer) set(size int64) {
	u.size = size
}

func (u *uploadSizer) intercept(method string, rq *http.Request) {
	if method == "PUT" && rq.Body != nil && u.size > 0 {
		rq.ContentLength = u.size
	}
}

// localPathFor returns the local path of the file at rel (relative to the synchronized folder, with slash
// separators). It refuses paths that would escape the folder, so that nothing outside of it is ever read,
// written or removed, whatever the remote file names look like.
func localPathFor(root, rel string) (string, error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	if p == root || !strings.HasPrefix(p, root+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside of the synchronized folder %s", rel, root)
	}
	return p, nil
}

// syncTwoWay synchronizes the remote r in both directions, filling report with what it did. The
// snapshot at snapPath records the state of both sides of every file whose change has been applied,
// and is saved after each of them. An interrupted sync therefore resumes where it stopped instead of
// replaying the whole plan: replaying an upload from a stale snapshot would make the next pass
// download the file back, because the upload changed the remote side in the meantime. Files whose
// change failed or was never reached are not recorded, so they are simply planned again.
func syncTwoWay(client *gowebdav.Client, ctx context.Context, r *Remote, snapPath string, report *remoteReport) (err error) {
	sizer := &uploadSizer{}
	client.SetInterceptor(sizer.intercept)

	local, err := listLocalFiles(r.LocalPath)
	if err != nil {
		return err
	}
	remote, err := listRemoteFiles(client, ctx, r.RemoteFolder)
	if err != nil {
		return err
	}
	snap, err := loadSnapshot(snapPath)
	if err != nil {
		return err
	}
	plan := planTwoWay(local, remote, snap)
	if len(plan) == 0 {
		log.Println("Nothing to sync for", r.String())
		return nil
	}
	log.Printf("Two-way sync of %s: %d change(s) to apply\n", r.String(), len(plan))

	for i, a := range plan {
		if err = ctx.Err(); err != nil {
			log.Println("The context has been canceled. Interrupting...")
			return err
		}
		log.Printf("Applying change %d/%d for %s: %s %s\n", i+1, len(plan), r.String(), a.kind, a.rel)
		localPath, err := localPathFor(r.LocalPath, a.rel)
		if err != nil {
			return err
		}
		remotePath := path.Join(r.RemoteFolder, a.rel)
		switch a.kind {
		case actionBaseline:
			snap.set(a.rel, snapshotFor(a.local, a.remote))
		case actionForget:
			snap.remove(a.rel)
		case actionUpload:
			if err = uploadFile(client, sizer, localPath, remotePath); err != nil {
				return err
			}
			if err = recordSynced(snap, a.rel, localPath, client, remotePath); err != nil {
				return err
			}
			report.Uploaded = append(report.Uploaded, localPath)
		case actionDownload:
			if err = ensureDirExists(filepath.Dir(localPath)); err != nil {
				return fmt.Errorf("error creating local folder for %s: %w", localPath, err)
			}
			if err = downloadFile(client, remotePath, localPath); err != nil {
				return err
			}
			if err = recordSynced(snap, a.rel, localPath, client, remotePath); err != nil {
				return err
			}
			report.Downloaded = append(report.Downloaded, localPath)
		case actionConflict:
			if err = syncConflict(client, sizer, r, snap, a, report); err != nil {
				return err
			}
		case actionDeleteLocal:
			log.Println("Removing locally deleted remote file", remotePath, localPath)
			if err = os.RemoveAll(localPath); err != nil {
				return fmt.Errorf("error removing local file %s: %w", localPath, err)
			}
			snap.remove(a.rel)
			report.Deleted = append(report.Deleted, localPath)
		case actionDeleteRemote:
			log.Println("Removing remotely file deleted on the device", remotePath)
			if err = client.Remove(remotePath); err != nil {
				return fmt.Errorf("error removing remote file %s: %w", remotePath, err)
			}
			snap.remove(a.rel)
			report.Deleted = append(report.Deleted, localPath)
		}
		if err = saveSnapshot(snapPath, snap); err != nil {
			return err
		}
	}
	return nil
}

// syncConflict keeps both versions of a file that changed on both sides and that cannot be ordered by
// modification time. The local version is uploaded as a conflict copy, then copied locally under the
// same name, and finally the remote version is downloaded over the local original. This order ensures
// that a failure at any step leaves at least one copy of each version somewhere.
func syncConflict(client *gowebdav.Client, sizer *uploadSizer, r *Remote, snap *remoteSnapshot, a action, report *remoteReport) error {
	localPath, err := localPathFor(r.LocalPath, a.rel)
	if err != nil {
		return err
	}
	remotePath := path.Join(r.RemoteFolder, a.rel)
	conflictLocalPath, err := localPathFor(r.LocalPath, a.conflict)
	if err != nil {
		return err
	}
	conflictRemotePath := path.Join(r.RemoteFolder, a.conflict)
	log.Printf("Conflict on %s: keeping both versions, the local one as %s\n", a.rel, a.conflict)

	if err := uploadFile(client, sizer, localPath, conflictRemotePath); err != nil {
		return err
	}
	if err := copyLocalFile(localPath, conflictLocalPath); err != nil {
		return err
	}
	if err := ensureDirExists(filepath.Dir(localPath)); err != nil {
		return fmt.Errorf("error creating local folder for %s: %w", localPath, err)
	}
	if err := downloadFile(client, remotePath, localPath); err != nil {
		return err
	}
	if err := recordSynced(snap, a.rel, localPath, client, remotePath); err != nil {
		return err
	}
	if err := recordSynced(snap, a.conflict, conflictLocalPath, client, conflictRemotePath); err != nil {
		return err
	}
	report.Conflicts = append(report.Conflicts, conflictLocalPath)
	return nil
}

// recordSynced reads the state of a file on both sides after it was transferred and records it in the
// snapshot.
func recordSynced(snap *remoteSnapshot, rel, localPath string, client *gowebdav.Client, remotePath string) error {
	localInfo, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("error reading local file %s: %w", localPath, err)
	}
	remoteInfo, err := client.Stat(remotePath)
	if err != nil {
		return fmt.Errorf("error reading remote file %s: %w", remotePath, err)
	}
	snap.set(rel, snapshotFor(
		fileEntry{mtime: localInfo.ModTime(), size: localInfo.Size()},
		remoteFileEntry(remoteInfo),
	))
	return nil
}

// uploadFile uploads localFilePath to remoteFilePath. The file is first uploaded to a temporary remote
// path and then moved into place, so that an interrupted upload never leaves a truncated file at the
// final path, which the next sync would otherwise download over the good local copy. The temporary path
// ends with uploadPartSuffix, so listings ignore it.
func uploadFile(client *gowebdav.Client, sizer *uploadSizer, localFilePath, remoteFilePath string) error {
	file, err := os.Open(localFilePath) // #nosec G304 -- localPathFor validated the path to be inside the sync folder
	if err != nil {
		return fmt.Errorf("error opening local file %s: %w", localFilePath, err)
	}
	//nolint:errcheck
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("error reading local file %s: %w", localFilePath, err)
	}
	log.Printf("Uploading file %s to %s\n", localFilePath, remoteFilePath)
	tempRemotePath := remoteFilePath + uploadPartSuffix
	if err = putFile(client, sizer, file, info.Size(), tempRemotePath); err != nil {
		//nolint:errcheck
		client.Remove(tempRemotePath)
		return err
	}
	if err = client.Rename(tempRemotePath, remoteFilePath, true); err != nil {
		// Some servers do not support MOVE on every folder (public shares for instance): fall back to
		// uploading directly to the final path.
		log.Printf("Failed to move %s to %s (%v): uploading directly to the final path",
			tempRemotePath, remoteFilePath, err)
		//nolint:errcheck
		client.Remove(tempRemotePath)
		if err = putFile(client, sizer, file, info.Size(), remoteFilePath); err != nil {
			return err
		}
	}
	log.Println("Uploaded file", localFilePath)
	return nil
}

// putFile uploads the content of file, whose size is known, to remoteFilePath.
func putFile(client *gowebdav.Client, sizer *uploadSizer, file *os.File, size int64, remoteFilePath string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error rewinding local file %s: %w", file.Name(), err)
	}
	sizer.set(size)
	if err := client.WriteStream(remoteFilePath, file, 0o644); err != nil {
		//nolint:errcheck
		client.Remove(remoteFilePath)
		return fmt.Errorf("error uploading file %s: %w", file.Name(), err)
	}
	return nil
}

// copyLocalFile copies src to dst through a temporary file, like downloads do.
func copyLocalFile(src, dst string) error {
	in, err := os.Open(src) // #nosec G304 -- localPathFor validated the path to be inside the sync folder
	if err != nil {
		return fmt.Errorf("error opening local file %s: %w", src, err)
	}
	//nolint:errcheck
	defer in.Close()
	if err = ensureDirExists(filepath.Dir(dst)); err != nil {
		return fmt.Errorf("error creating local folder for %s: %w", dst, err)
	}
	return writeLocalFile(dst, in)
}

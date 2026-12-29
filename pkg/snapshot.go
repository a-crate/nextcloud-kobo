package pkg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// snapshotVersion is the schema version of the two-way sync snapshot files. A snapshot with a different
// version is discarded and rebuilt from scratch.
const snapshotVersion = 1

// fileSnapshot records the state of a file on both sides as it was at the end of the last successful
// sync. It is what allows the syncer to tell a file that was deleted on one side from a file that was
// never there, and a file that changed from one that did not.
type fileSnapshot struct {
	LocalMTime  time.Time `json:"local_mtime"`
	LocalSize   int64     `json:"local_size"`
	RemoteMTime time.Time `json:"remote_mtime"`
	RemoteSize  int64     `json:"remote_size"`
	RemoteETag  string    `json:"remote_etag,omitempty"`
}

// remoteSnapshot records the state of every synchronized file of one remote.
type remoteSnapshot struct {
	Version int                      `json:"version"`
	Files   map[string]*fileSnapshot `json:"files"`
}

func newRemoteSnapshot() *remoteSnapshot {
	return &remoteSnapshot{Version: snapshotVersion, Files: make(map[string]*fileSnapshot)}
}

func (s *remoteSnapshot) file(rel string) *fileSnapshot {
	return s.Files[rel]
}

func (s *remoteSnapshot) set(rel string, f *fileSnapshot) {
	s.Files[rel] = f
}

func (s *remoteSnapshot) remove(rel string) {
	delete(s.Files, rel)
}

// snapshotPath returns the path of the snapshot file of a remote. The file name is a hash of the remote
// identity: Remote.String() contains a colon, which is not a valid file name character on the FAT
// filesystem used for the Kobo user storage.
func snapshotPath(configPath string, r *Remote) string {
	sum := sha256.Sum256([]byte(r.remoteURL.String() + "|" + r.RemoteFolder + "|" + r.LocalPath))
	return filepath.Join(configPath, "state", hex.EncodeToString(sum[:])+".json")
}

// loadSnapshot loads the snapshot of a remote. A missing, corrupt or outdated snapshot yields an empty
// snapshot, so that the next sync seeds a fresh baseline from the current state of both sides instead of
// acting on unreliable data.
func loadSnapshot(path string) (*remoteSnapshot, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path is built by snapshotPath from the daemon configuration directory
	if os.IsNotExist(err) {
		return newRemoteSnapshot(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("error reading sync snapshot %s: %w", path, err)
	}
	var snap remoteSnapshot
	if err = json.Unmarshal(data, &snap); err != nil {
		log.Printf("Sync snapshot %s is corrupt (%v), starting from an empty snapshot", path, err)
		return newRemoteSnapshot(), nil
	}
	if snap.Version != snapshotVersion {
		log.Printf("Sync snapshot %s has unsupported version %d, starting from an empty snapshot",
			path, snap.Version)
		return newRemoteSnapshot(), nil
	}
	if snap.Files == nil {
		snap.Files = make(map[string]*fileSnapshot)
	}
	return &snap, nil
}

// saveSnapshot atomically writes the snapshot of a remote.
func saveSnapshot(path string, snap *remoteSnapshot) error {
	snap.Version = snapshotVersion
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("error encoding sync snapshot %s: %w", path, err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("error creating sync snapshot directory for %s: %w", path, err)
	}
	return writeFileAtomic(path, data)
}

// writeFileAtomic writes data to a temporary file next to path and renames it into place, so that a
// crash never leaves a truncated file at path.
func writeFileAtomic(path string, data []byte) (err error) {
	tempPath := path + ".tmp"
	if err = os.WriteFile(tempPath, data, 0o600); err != nil {
		return fmt.Errorf("error writing file %s: %w", tempPath, err)
	}
	if err = os.Rename(tempPath, path); err != nil {
		//nolint:errcheck
		os.Remove(tempPath)
		return fmt.Errorf("error renaming %s to %s: %w", tempPath, path, err)
	}
	return nil
}

// snapshotFor builds the snapshot entry of a file from its state on both sides.
func snapshotFor(local, remote fileEntry) *fileSnapshot {
	return &fileSnapshot{
		LocalMTime:  local.mtime,
		LocalSize:   local.size,
		RemoteMTime: remote.mtime,
		RemoteSize:  remote.size,
		RemoteETag:  remote.etag,
	}
}

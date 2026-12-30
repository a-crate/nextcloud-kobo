package pkg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"time"

	"github.com/google/go-github/v55/github"

	"github.com/studio-b12/gowebdav"
)

// remoteReport describes what a sync did for one remote. Every list holds local paths.
type remoteReport struct {
	Downloaded []string // files downloaded from the remote
	Uploaded   []string // files uploaded from the device
	Deleted    []string // local paths of files deleted on one side, whose deletion was propagated to the other side
	Conflicts  []string // conflict copies created for files changed on both sides
}

// count returns the number of files the sync did something with.
func (r *remoteReport) count() int {
	return len(r.Downloaded) + len(r.Uploaded) + len(r.Deleted) + len(r.Conflicts)
}

// String renders the report, one line per file, for the toast and the logs.
func (r *remoteReport) String() (filesString string) {
	for _, file := range r.Downloaded {
		filesString += fmt.Sprintf("  - %s\n", file)
	}
	for _, file := range r.Uploaded {
		filesString += fmt.Sprintf("  - %s (uploaded)\n", file)
	}
	for _, file := range r.Deleted {
		filesString += fmt.Sprintf("  - %s (deleted)\n", file)
	}
	for _, file := range r.Conflicts {
		filesString += fmt.Sprintf("  - %s (conflict copy)\n", file)
	}
	return
}

// sync runs one synchronization pass. When manual is set (the user asked for it), the outcome is
// always reported with a toast, even when nothing was updated or the network was unavailable.
func (n *NetworkConnectionReconciler) sync(ctx context.Context, manual bool) {
	var (
		reports       map[string]*remoteReport
		nUpdatedFiles int
		err           error
	)
	checkNetworkCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err = checkNetwork(checkNetworkCtx); err != nil {
		log.Println("Network connection failed", err)
		if errors.Is(err, networkConnectionFailedErr) {
			if manual {
				n.toastsChan <- "Sync failed: the network connection is not available"
			}
			return
		}
		n.toastsChan <- fmt.Sprintf("Failed to sync: %s\n%s", err.Error(), generateFilesString(nil))
		return
	}
	reports, err = n.syncRemotes(ctx)
	if err != nil {
		log.Println("An error occurred during synchronization", err)
	}
	for _, report := range reports {
		nUpdatedFiles += report.count()
	}
	switch {
	case err != nil:
		// Partial progress is reported along with the error: a remote that failed does not undo what
		// the other remotes did.
		n.toastsChan <- fmt.Sprintf("Sync failed: %s\n%s", err.Error(), generateFilesString(reports))
	case nUpdatedFiles > 0:
		n.toastsChan <- fmt.Sprintf("Synced %d files:\n%s", nUpdatedFiles, generateFilesString(reports))
	case manual:
		// A manual sync must always say something, even when it found nothing to do.
		n.toastsChan <- "Sync finished: no new files"
	default:
		log.Println("No files updated")
	}
	if err == nil || nUpdatedFiles > 0 {
		// Whatever was downloaded must show up in the library, even when another remote failed.
		n.rescanBooks()
	}
	if err != nil {
		log.Println("Sync failed")
		return
	}
	log.Println("Sync successful")
}

func (n *NetworkConnectionReconciler) syncRemotes(ctx context.Context) (reports map[string]*remoteReport, err error) {
	reports = make(map[string]*remoteReport)
	log.Println("Running sync")
	for i := range n.config.Remotes {
		r := &n.config.Remotes[i]
		if err = ctx.Err(); err != nil {
			log.Println("The context has been canceled. Interrupting...")
			err = ctx.Err()
			return
		}
		client, transport := newWebDAVClient(r)
		// 10 Mb/s * 4 min * 60 s/min * 1/8 B/b = 300 MB per file/book max with a 10 Mbps connection(?)
		client.SetTimeout(time.Minute * 4)
		report := &remoteReport{}
		reports[r.String()] = report
		if r.TwoWay {
			err = syncTwoWay(client, ctx, r, snapshotPath(n.config.configPath, r), report)
		} else {
			report.Downloaded, err = n.syncFolder(client, ctx, r.RemoteFolder, r.LocalPath)
		}
		if err != nil {
			// gowebdav only reports the status code of a rejected request; the server explains itself
			// in the response body, which describe recovers from the transport.
			err = transport.describe(err)
			log.Println("error syncing folder", r.String(), err)
			return reports, fmt.Errorf("error syncing folder %s: %w", r.String(), err)
		}
		log.Println("Synced remote", r.String())
	}
	return
}

func (n *NetworkConnectionReconciler) syncFolder(client *gowebdav.Client, ctx context.Context, remotePath, localPath string) (updatedFiles []string, err error) {
	var remoteFiles []os.FileInfo
	updatedFiles = []string{}
	remoteFiles, err = client.ReadDir(remotePath)
	if err != nil {
		return
	}

	if ensureDirExists(localPath) != nil {
		return
	}
	localFileMap := make(map[string]string)
	for _, file := range remoteFiles {
		if ctx.Err() != nil {
			log.Println("The context has been canceled. Interrupting...")
			err = ctx.Err()
			return
		}
		remoteFilePath := path.Join(remotePath, file.Name())
		localFilePath := path.Join(localPath, file.Name())
		log.Println("Checking file", remoteFilePath, localFilePath)
		if file.IsDir() {
			log.Println(remoteFilePath, "is a dir. Executing recursion...", localFilePath)
			if ensureDirExists(localFilePath) != nil {
				return
			}
			var updatedFilesRec []string
			localFileMap[localFilePath] = localFilePath
			updatedFilesRec, err = n.syncFolder(client, ctx, remoteFilePath, localFilePath)
			updatedFiles = append(updatedFiles, updatedFilesRec...)
			if err != nil {
				return
			}
		} else {
			localFileMap[localFilePath] = localFilePath
			if shouldDownloadFile(localFilePath, file.ModTime(), file.Size()) {
				if err = downloadFile(client, remoteFilePath, localFilePath); err != nil {
					return
				}
				updatedFiles = append(updatedFiles, localFilePath)
			} else {
				log.Println("Skipping file", remoteFilePath)
			}
		}
	}
	err = removeRemotelyDeletedFiles(localFileMap, localPath)
	return updatedFiles, err
}

func (n *NetworkConnectionReconciler) updateNow() {
	// Check the latest version on GitHub
	cli := github.NewClient(nil)
	release, _, err := cli.Repositories.GetLatestRelease(context.Background(),
		n.config.RepoOwner, n.config.RepoName)
	// If we can't get the latest release, don't update
	if err != nil {
		log.Println("Failed to get latest release", err)
		return
	}
	// get the latest updated version stored in the config
	version, err := os.ReadFile(path.Join(n.config.configPath, "version.txt"))
	if err != nil && !os.IsNotExist(err) {
		log.Println("Failed to read version file", err)
		return
	}
	if os.IsNotExist(err) {
		log.Println("Version file not found, updating to latest release")
	} else {
		log.Println("Current version:", string(version), "Latest version:", *release.TagName)
	}
	if string(version) == *release.TagName {
		log.Println("Already up to date")
		return
	}
	// Download the latest release
	asset := *release.Assets[0]
	resp, err := http.Get(*asset.BrowserDownloadURL)
	if err != nil {
		log.Println("Failed to download latest release", err)
		return
	}
	//nolint:errcheck
	defer resp.Body.Close()

	// Save the latest release to a file
	file, err := os.Create(path.Join(n.config.configPath, "nextcloud-kobo.tar.gz"))
	if err != nil {
		log.Println("Failed to create release file", err)
		return
	}
	//nolint:errcheck
	defer file.Close()

	_, err = io.Copy(file, resp.Body)
	if err != nil {
		log.Println("Failed to write release file:", err)
		return
	}
	// Write the latest release to a file
	versionFile, err := os.Create(path.Join(n.config.configPath, "version.txt"))
	if err != nil {
		log.Println("Failed to create version file", err)
		return
	}
	_, err = versionFile.Write([]byte(*release.TagName))
	if err != nil {
		log.Println("Failed to write version file", err)
		return
	}
	log.Println("Auto update successful")
	n.toastsChan <- "An update for Nextcloud-Kobo is available"
	os.Exit(0) // Exit to restart the application
}

func checkNetwork(ctx context.Context) error {
	// Wait for the network to be fully connected
	for i := 0; i < 10; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Check if a web request to google is successful
		client := &http.Client{
			Timeout: 5 * time.Second,
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "https://www.google.com", nil)
		if err != nil {
			log.Println("Fatal error", err)
			return err
		}
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == 200 {
			log.Printf("HTTP request #%d/10 successful\n", i+1)
			//nolint:errcheck
			resp.Body.Close()
			return nil
		}
		log.Printf("HTTP request #%d/10 failed: %v\n", i+1, err)
		time.Sleep(time.Second)
	}
	return fmt.Errorf("network connection failed")
}

// generateFilesString renders what the sync did for each remote, for the toast and the logs.
func generateFilesString(reports map[string]*remoteReport) (filesString string) {
	for remote, report := range reports {
		if report == nil || report.count() == 0 {
			continue
		}
		filesString += fmt.Sprintf("Remote: %s\n", remote)
		filesString += report.String()
	}
	return
}

// partSuffix is appended to the local file path to build the temporary path used while a file is
// being downloaded. Temporary files are renamed into place once the download completes, so a
// canceled sync or a crash never leaves a truncated file at the final path. Stale temporary files
// are removed by the next sync pass.
const partSuffix = ".part"

func downloadFile(client *gowebdav.Client, remoteFilePath, localFilePath string) error {
	log.Printf("Downloading file %s to %s\n", remoteFilePath, localFilePath)
	remoteFileReader, err := client.ReadStream(remoteFilePath) // Assuming ReadStream returns an io.ReadCloser
	if err != nil {
		return fmt.Errorf("error reading remote file %s: %w", remoteFilePath, err)
	}
	//nolint:errcheck
	defer remoteFileReader.Close()

	return writeLocalFile(path.Clean(localFilePath), remoteFileReader)
}

// writeLocalFile streams r to a temporary file next to localFilePath and renames it into place.
func writeLocalFile(localFilePath string, r io.Reader) (err error) {
	tempFilePath := localFilePath + partSuffix
	localFileWriter, err := os.Create(path.Clean(tempFilePath))
	if err != nil {
		return fmt.Errorf("error creating local file %s: %w", tempFilePath, err)
	}
	if _, err = io.Copy(localFileWriter, r); err != nil {
		//nolint:errcheck
		localFileWriter.Close()
		//nolint:errcheck
		os.Remove(tempFilePath)
		return fmt.Errorf("error writing to local file %s: %w", tempFilePath, err)
	}
	if err = localFileWriter.Close(); err != nil {
		//nolint:errcheck
		os.Remove(tempFilePath)
		return fmt.Errorf("error closing local file %s: %w", tempFilePath, err)
	}
	if err = os.Rename(tempFilePath, localFilePath); err != nil {
		//nolint:errcheck
		os.Remove(tempFilePath)
		return fmt.Errorf("error renaming %s to %s: %w", tempFilePath, localFilePath, err)
	}
	log.Println("Downloaded file", localFilePath)
	return nil
}

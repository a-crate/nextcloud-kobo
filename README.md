# Nextcloud Sync Daemon for Kobo eReaders

![Go Version](https://img.shields.io/badge/go-1.23%2B-blue)
![License](https://img.shields.io/github/license/aleskandro/nextcloud-kobo?)
![Build Status](https://github.com/aleskandro/nextcloud-kobo/actions/workflows/build.yaml/badge.svg)
![GitHub Downloads (all assets, latest release)](https://img.shields.io/github/downloads/aleskandro/nextcloud-kobo/latest/total?)

## Overview

**Nextcloud Sync Daemon for Kobo** is a Golang-based software designed to run on Kobo eReaders, allowing users to
synchronize a list of Nextcloud remote endpoints and folders back to a folder on the Kobo filesystem. This daemon is
automatically activated every time the Kobo device connects to the internet, ensuring that your files are always
up-to-date.

Note: This software has been tested only on the *Kobo Elipsa 2e*. While it may work on other Kobo devices, compatibility
is not guaranteed.

## Features

- **Automatic Synchronization**: Syncs specified folders from Nextcloud to a designated folder on your Kobo eReader. This relies on Nextcloud's [shares-as-WebDAV](https://docs.nextcloud.com/server/20/user_manual/en/files/access_webdav.html#accessing-public-shares-over-webdav) feature.
- **Support for Multiple Remotes**: Manage and sync multiple Nextcloud endpoints and folders.
- **Daemon Mode**: Runs quietly in the background as a daemon process.
- **Efficient Syncing**: Downloads only updated or new files to minimize data usage and speed up synchronization.
- **Manual Sync**: Trigger a sync on demand from the NickelMenu entry (optional) or from the command line.
- **Two-Way Sync (optional)**: When enabled per remote, files added, changed or deleted on the Kobo are uploaded to Nextcloud
too, and deletions are synchronized in both directions. Off by default.

## Installation

To install the Nextcloud Sync Daemon on your Kobo eReader, follow these steps:

### Prerequisites

## Dependencies
 
- [NickelDBus](https://github.com/shermp/NickelDBus)

### Steps

1. **Download the KoboRoot.tgz**: Go to the [releases page](https://github.com/aleskandro/nextcloud-kobo/releases) and
   download the latest release with your Kobo device.

2. **Transfer the binary to your Kobo**: Connect your Kobo eReader to your computer via USB and copy the downloaded
   file to the Kobo's internal storage at `(/mnt/onboard).kobo/KoboRoot.tgz`.

3. **Configure the daemon**:
   The daemon reads the configuration from `(/mnt/onboard).adds/nextcloud-kobo/config.yaml`.
   Here is an example configuration:

```yaml
autoUpdate: true # Automatically update the daemon from the GitHub release page
remotes:
- url: https://nextcloud.jdoe.com/s/abc123
  local_path: share1/
- url: https://nextcloud.jdoe.com/
  username: john # Do not set if using a share link
  password: doe
  remote_folder: /my-remote-folder/ # Do not set if using a share link
  local_path: share2/
- url: https://nextcloud.jdoe.com/s/abc123
  password: doe
  local_path: share3/
- url: https://nextcloud.jdoe.com/s/abc123
  local_path: /mnt/sd/books # Outside /mnt/onboard/nextcloud: requires abs_path (see below)
  abs_path: true
```

4. **Reboot your Kobo**: Safely eject your Kobo device from your computer and reboot it to apply the changes.

5. If the configuration is correct, you will get a message in the UI when the synchronization is complete.

## Usage

Once installed and configured, the Nextcloud Sync Daemon will automatically sync the specified folders every time your
Kobo eReader connects to the internet.

### Manual Sync

Besides the automatic sync that runs every time the device connects to the internet, a sync can be
triggered manually:

- If [NickelMenu](https://github.com/pgaskin/NickelMenu) is installed, a **Nextcloud sync** item is
  added to the main menu. Tapping it asks the running daemon to sync immediately.
- From a shell (telnet or SSH), or from any other launcher such as KFMon, run:

  ```
  /usr/local/nextcloud-kobo/nextcloud-kobo -request-sync
  ```

The request is forwarded to the running daemon, which cancels any sync in progress and starts a fresh
one, so a manual sync always picks up the latest changes in your Nextcloud folders. The result is reported
with a toast, like for automatic syncs. NickelMenu is optional: the daemon itself only depends on
NickelDBus.

The D-Bus system bus on the Kobo only lets root own names that are explicitly allowed by a policy
file, so the package installs `/etc/dbus-1/system.d/com-github-aleskandro-nextcloudkobo.conf` (the same
approach NickelDBus uses). The policy is read when the D-Bus daemon starts, so a reboot is required
after installing or updating before manual sync requests are accepted.

### Logs

Logs are generated in the `/mnt/onboard/.adds/nextcloud-kobo/nextcloud-kobo.log` directory on your Kobo device. 

## Configuration

The `config.yaml` file is the core configuration file for this daemon.

### Configuration Options

- **auto_update**: If set to `true`, the daemon will automatically update from the GitHub release page after the first run.
- **repo_owner**: defaults to `aleskandro` and used as the source for the repo owner of the automatic updates (override if forking).
- **repo_name**: defaults to `nextcloud-kobo` and used as the source for the repo name of the automatic updates (override if forking).
- **remotes**: a list of Nextcloud remotes to sync with the Kobo device.

## Uninstallation

To uninstall the Nextcloud Sync Daemon, create an empty file named `UNINSTALL` in the `/mnt/onboard/.adds/nextcloud-kobo/` folder.

#### Remote Options

- **URL**: The Nextcloud share link for the folder you want to sync or the nextcloud URL for user-password authentication.
- **userName**: Your Nextcloud username. Leave empty if you are using a share link.
- **password**: Your Nextcloud password or the share link password.
- **remoteFolder**: The folder on the Nextcloud server that you want to sync. Leave empty if you are using a share link.
- **localPath**: The path on your Kobo device where the files will be synchronized. By default it is a relative path that
  will be created in the `/mnt/onboard/nextcloud` directory.
- **absPath**: Set to `true` to treat `localPath` as an absolute path on the device instead (for example
  `/mnt/sd/books` or `/mnt/onboard/Books`), so folders outside `/mnt/onboard/nextcloud` can be synced. The path must
  start with `/` (`~` is not expanded). Because the sync deletes every local file that no longer exists on the
  remote, the target should be a dedicated folder, and any mount point it lives on (such as an SD card) must already
  be mounted when the sync runs. `/`, `/mnt` and `/mnt/onboard` are rejected, since syncing into them would delete the
  Kobo system files.
- **two_way**: Set to `true` to also synchronize changes made on the Kobo back to Nextcloud (see below). Defaults to `false`.

### Two-Way Sync

By default the synchronization is one-way: files are downloaded from Nextcloud to the Kobo, and files deleted on the
server are deleted on the device. Setting `two_way: true` on a remote makes the synchronization bidirectional:

- Files added or modified on the Kobo (for instance books copied into the folder over USB or with another application) are
uploaded to Nextcloud on the next sync.
- Files deleted on the Kobo are deleted on the server, and files deleted on the server are deleted on the Kobo.
- Conflicts, where a file changed on both sides since the last sync, are resolved by keeping the version with the newer
modification time. When both modification times are within two seconds of each other, or when one of them looks like it
was produced by a device with a wrong clock, both versions are kept: the one from the Kobo is uploaded as
`name (conflict).ext` and the one from the server keeps the original name.

Two-way sync relies on a per-remote snapshot stored in `/mnt/onboard/.adds/nextcloud-kobo/state/`, saved as
each change is applied, to tell a file that was deleted from one that was never there. An interrupted sync
resumes from the changes it already applied instead of replaying them. The first
synchronization after enabling `two_way` records the current content of both sides as the starting point without
transferring the files that already exist on both. Files that exist only on the Kobo are uploaded and files that exist
only on the server are downloaded, as usual.

Notes:

- The remote must allow uploads: with a share link, the share must have uploading enabled. A remote that rejects
uploads fails the sync of that remote without deleting anything.
- A sync is aborted before anything is deleted when listing either side fails (for instance when the network drops),
so a transient error never causes deletions.
- Temporary files (`*.part` on the device, `*.nkpart` on the server) and hidden files (whose name starts
  with a dot) are never synchronized.
- Modification times on the device are compared with a two second tolerance, the resolution of the Kobo
  user storage, so that a timestamp truncated by the filesystem is not mistaken for a modification.

## Contributing

We welcome contributions! To contribute to the project:

1. Fork the repository.
2. Create a new branch for your feature or bugfix.
3. Commit your changes and push them to your fork.
4. Open a pull request detailing your changes.

Please make sure to update tests as appropriate and adhere to the code style.

### Requirements

- [Docker](https://docs.docker.com/get-docker/) or [Podman](https://podman.io/getting-started/installation)
- [Go](https://golang.org/doc/install)
- [Make](https://www.gnu.org/software/make/)

### Running Tests

To run the tests, execute the following command:

```bash
make static
make test
```

### Building

To build the project, execute the following command:

```bash
make koboroot
```

The output KoboRoot.tgz file will be located in the `_artifacts` directory.

## License

This project is licensed under the Apache License - see the [LICENSE](LICENSE) file for details.

## Support

If you encounter any issues or have questions, please open an issue on this GitHub repository.

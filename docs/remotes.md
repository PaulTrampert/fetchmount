# Setting up remotes and profiles

A **remote** is a storage service and how to reach it: an SFTP server and its key, a OneDrive account. A **profile** pairs a folder on a remote with a local folder, and has its own daemon (`cloudfsd@<profile>`). Both are set up with `cloudfs`. The `rclone` program isn't needed: cloud-fs uses rclone's code as a library, including its set-up questions and its browser sign-in.

**From the app:** the cloud-fs window (the tray icon, *Open cloud-fs…* in its menu, or *cloud-fs* in the app launcher) does the same without a terminal: *Add Folder…* for OneDrive, Google Drive, Nextcloud, ownCloud, WebDAV, SFTP, SMB and FTP, and each folder's menu to edit its connection, sign in again, start, stop or remove it. A folder added there gets a remote of its own, named after it (marked `description = Set up by the cloud-fs app`), which is deleted with it. Remotes made with the commands below show up there too, and are left alone when a folder is removed. Everything else (other services, several folders sharing one remote) is done with the commands.

## Quick start

```sh
# An SFTP server, with a key:
cloudfs remote add nas sftp host=nas.lan user=me key_file=~/.ssh/id_ed25519

# OneDrive: opens a browser to sign in, then asks which drive.
cloudfs remote add od onedrive

# A profile: it starts at once, and at every login.
cloudfs init docs --local ~/Cloud/Docs --remote od:Documents
```

`cloudfs init` checks that the remote is reachable, then starts the profile's daemon and returns once the folder is mounted. If the remote isn't set up yet, it offers to copy it from rclone's config (if rclone has one of that name) or to set it up there and then.

## Where remotes are kept

cloud-fs keeps its remotes in a file of its own, in rclone's format:

1. `--rclone-config FILE`, if given;
2. otherwise `$CLOUDFS_REMOTES`, if set;
3. otherwise `~/.config/cloudfs/remotes.conf`.

It is separate from rclone's `rclone.conf`, so cloud-fs and rclone never change each other's remotes. It holds passwords and OAuth tokens, so it is created readable by you only. Passwords in it are *obscured* (as rclone does), which hides them from a glance, not from someone who can read the file.

The daemon runs as a systemd user service, which doesn't see variables set in your shell. If you set `$CLOUDFS_REMOTES`, set it for the service too, in `~/.config/environment.d/cloudfs.conf`:

```
CLOUDFS_REMOTES=/path/to/remotes.conf
```

Leave the file unencrypted: the daemon starts unattended and can't ask for a password. To protect it, use disk encryption.

## Adding a remote

```sh
cloudfs remote add                       # asks everything, starting with the name and type
cloudfs remote add NAME TYPE key=value…  # asks only what the settings don't answer
```

`cloudfs remote types` lists the types; `cloudfs remote types TYPE` lists a type's settings (`--advanced` for all of them). Settings are given in plain text, passwords included; cloud-fs obscures them before saving. If an `add` fails or is interrupted, nothing is left half made.

Answers to the set-up questions can be given as settings too (the question's name is shown when it can't be asked), which lets a script set up an OAuth remote without questions, for instance `config_is_local=false`.

### SFTP, SMB, WebDAV, FTP

These take a host, a user and a password or key:

```sh
cloudfs remote add nas  sftp   host=nas.lan user=me key_file=~/.ssh/id_ed25519
cloudfs remote add work smb    host=fs.example.com user=me pass=…
cloudfs remote add dav  webdav url=https://dav.example.com/remote.php/dav/files/me vendor=nextcloud user=me pass=…
```

### OneDrive

```sh
cloudfs remote add od onedrive
```

A browser opens to sign in to Microsoft. Afterwards cloud-fs asks which kind of account it is and which drive to use.

What's different about OneDrive:

- **Names OneDrive won't take are refused when you make them.** That's a name that is a Windows device name up to its first dot (`CON`, `aux.txt`, `com1.log`, `lpt9`), or a name containing `_vti_`. So is a path longer than OneDrive allows: 364 characters below the drive's top on a personal OneDrive (Microsoft's 400 counts a prefix you don't see), less the profile's folder. The app saving the file gets "Invalid argument" or "File name too long", and the daemon's log (`cloudfs log`) says why. Characters OneDrive doesn't allow, such as `:` or `?`, are fine: they're stored as look-alike characters, as rclone does.
- **Uploads are conditional.** If someone changes a file on OneDrive while your change to it is uploading, OneDrive refuses the upload and you get a conflict copy instead of a lost edit.
- **Big uploads resume.** If the connection drops during an upload, the next try carries on from where it stopped, as long as the daemon keeps running.
- **When OneDrive is full,** the file waiting to upload shows an error and the app says *Storage full*. Uploads wait, and are tried again every 15 minutes, or at once with *Sync Now* after you've made space.
- **When OneDrive asks to slow down** (it does when many changes go up at once), the app says *Syncing slowed down*. Nothing is wrong; syncing goes on at the pace OneDrive allows.

### Google Drive

Google Drive needs an **OAuth client of your own**. rclone's shared one is being retired. A client ID for cloud-fs as a whole would need Google's paid yearly security review, because it needs full Drive access to sync. A client of your own works for you alone and costs nothing. Making one takes a few minutes:

1. Go to the [Google Cloud console](https://console.cloud.google.com/) and create a project (any name).
2. Under *APIs & Services → Library*, find **Google Drive API** and enable it.
3. Under *Google Auth Platform* (*OAuth consent screen* on older consoles), configure it: any app name, your email as the support and contact address, and **External** as the audience.
4. Under *Clients*, **create a client** of type **Desktop app**. Copy its client ID and client secret.
5. Under *Audience*, **Publish app** (to *In production*). Don't skip this: while an app is in *Testing*, Google expires its sign-ins after 7 days, and the daemon would stop syncing every week. You don't need to submit it for verification.

Then:

```sh
cloudfs remote add gd drive client_id=…apps.googleusercontent.com client_secret=…
```

When you sign in, Google warns that it hasn't verified the app, because the app is yours and unreviewed. Choose *Advanced → Go to (your app name)*. Only you see this warning.

#### Google Docs, Sheets and Slides

Google's own documents have no file to download: they exist only in Google's web apps. In the synced folder each one is a small read-only link file named after the document, with an extension that says what it is: `.gdoc`, `.gsheet`, `.gslides` or `.gdraw`. Forms, Sites and other kinds that can't be exported aren't shown. Opening one opens the document in your browser (`cloudfs open-link FILE` does the same; `--print` shows the address). They take no download and work offline.

- Renaming a link renames the document on Drive. The extension stays: a rename that drops or changes it is refused.
- Moving it moves the document. Deleting it moves the document to Drive's trash.
- It can't be written. Copying it elsewhere copies the link, not the document.

To leave Google's documents out of a profile instead, set `gdocs_mode` in its section of `~/.config/cloudfs/config.toml` and restart it:

```toml
[profiles.gdrive]
gdocs_mode = "skip"   # "link" (the default) or "skip"
```

This replaces the remote's own `skip_gdocs`, `show_all_gdocs` and `export_formats` settings: cloud-fs sets them itself, from `gdocs_mode`.

### On a machine without a browser

Answer **no** to *Use web browser to automatically authenticate*. cloud-fs shows a command to run on a machine that has a browser and cloud-fs (or rclone; `rclone authorize` gives the same result):

```sh
cloudfs remote authorize "onedrive"
```

It opens the browser there and prints a code. Paste the code back into the machine being set up.

## Copying remotes from rclone

```sh
cloudfs remote import            # every remote in rclone's config
cloudfs remote import od gd      # just these
cloudfs remote import --from other.conf --replace od
```

rclone's config is `$RCLONE_CONFIG` or `~/.config/rclone/rclone.conf`. An encrypted file asks for its password, or takes it from `$RCLONE_CONFIG_PASS`. Remotes cloud-fs already has are skipped unless `--replace` is given.

After the copy, rclone and cloud-fs each keep their own settings and tokens. A few services (Box, for one) cancel the old token when a copy renews it. If one copy then fails to connect, sign it in again with `cloudfs remote reconnect NAME` (or `rclone config reconnect`).

## Managing remotes

| Command | Does |
|---|---|
| `cloudfs remote list` | Remotes, their types, and the profiles that use them |
| `cloudfs remote show NAME` | A remote's settings, with passwords, tokens and secrets hidden |
| `cloudfs remote edit NAME key=value…` | Changes those settings (an empty value removes one) |
| `cloudfs remote edit NAME` | Asks every question again, with the current values as defaults |
| `cloudfs remote reconnect NAME` | Signs in again (a revoked or expired OAuth token) |
| `cloudfs remote ls REMOTE:PATH` | Lists a folder on the remote (`--dirs`: folders only) |
| `cloudfs remote rename NAME NEW` | Renames it |
| `cloudfs remote delete NAME` | Deletes its settings (nothing on the remote is touched) |

A remote used by a profile can't be renamed or deleted: remove the profile first. After `edit` or `reconnect`, cloud-fs offers to restart the running profiles that use the remote, so they use the new settings at once (without a terminal, it prints the `cloudfs restart` command instead).

## Profiles

| Command | Does |
|---|---|
| `cloudfs init NAME --local DIR --remote REMOTE:PATH` | Adds a profile and starts it (`--no-start` doesn't). The local folder must be empty or not exist yet |
| `cloudfs profile list` | Profiles, whether each is running (or has failed), and whether it starts at login |
| `cloudfs start [NAME]` | Starts a profile's daemon, and at every login; returns once the folder is mounted |
| `cloudfs stop [NAME]` | Stops it, and at login: the folder is unmounted, and downloaded files stay in it as plain files |
| `cloudfs restart [NAME]` | Restarts it |
| `cloudfs enable [NAME]` / `disable [NAME]` | Starts it at login, or not, without starting or stopping it now |
| `cloudfs profile remove NAME` | Stops it for good, removes it from `config.toml` and deletes its database |

Each profile's daemon is a systemd user service, `cloudfsd@NAME`; these commands manage it for you. With a single profile, NAME can be left out; inside a profile's folder, it is that profile. A start that fails shows the end of the daemon's log, and so do `cloudfs info` and the other commands when they find the daemon has failed. To keep the folder working while not syncing for a while, use `cloudfs pause` and `cloudfs resume` instead of `stop`.

Without systemd, run the daemon yourself: `cloudfsd NAME`.

`profile remove` leaves the remote alone. In the local folder it keeps every downloaded file as a plain file, and removes the cloud-only placeholders (and folders that held only those). Files the remote deleted in the last few days, which cloud-fs keeps in case they're wanted, are moved to `.cloudfs-trash` in the folder. `--delete-files` deletes the whole folder instead; it asks first, unless `--yes` is given.

A profile with changes not yet sent to the remote isn't removed: they would be lost. Let them upload (`cloudfs info NAME` shows `pending_ops`), or give `--force`.

## Needs sign-in

When a remote refuses the saved sign-in (a revoked or expired token, a changed password, a key no longer accepted), the profile shows *needs sign-in* instead of offline: in `cloudfs info` and `cloudfs profile list`, the tray (attention icon, *Sign In Again…*), a notification, and the app's window. Nothing syncs meanwhile; downloaded files still open, and changes wait. The daemon tries again every few minutes. To fix it, sign in again from the window or the notification, or with `cloudfs remote reconnect NAME` (OAuth) or `cloudfs remote edit NAME pass=…`, then let cloud-fs restart the profile.

## For scripts: `--json`

`profile list`, `remote list`, `remote show` and `remote ls` take `--json`. `remote add NAME TYPE`, `remote edit NAME` and `remote reconnect NAME` take `--json` for a conversation over stdin and stdout, which the app uses: the first stdin line is `{"settings": {"key": "value", …}}` (so passwords never appear in the process list), then each output line is a JSON object with `type` `question` (answer with a line `{"answer": "…"}`), `notice`, `browser` (`url`: the sign-in page, opened already), and finally `done` or `error` (`message`). Closing stdin cancels; a cancelled `add` removes the half-made remote.

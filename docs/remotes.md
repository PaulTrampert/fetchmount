# Setting up remotes and profiles

A **remote** is a storage service and how to reach it: an SFTP server and its key, a OneDrive account. A **profile** pairs a folder on a remote with a local folder, and has its own daemon (`fetchmountd@<profile>`). Both are set up with `fetchmount`. The `rclone` program isn't needed: fetchmount uses rclone's code as a library, including its set-up questions and its browser sign-in.

**From the app:** the fetchmount window (the tray icon, *Open fetchmount…* in its menu, or *fetchmount* in the app launcher) does the same without a terminal: *Add Folder…* for OneDrive, Google Drive, Nextcloud, ownCloud, WebDAV, SFTP, SMB and FTP, and each folder's menu to edit its connection, sign in again, start, stop or remove it. A folder added there gets a remote of its own, named after it (marked `description = Set up by the fetchmount app`), which is deleted with it. Remotes made with the commands below show up there too, and are left alone when a folder is removed. Everything else (other services, several folders sharing one remote) is done with the commands.

## Quick start

```sh
# An SFTP server, with a key:
fetchmount remote add nas sftp host=nas.lan user=me key_file=~/.ssh/id_ed25519

# OneDrive: opens a browser to sign in, then asks which drive.
fetchmount remote add od onedrive

# A profile: it starts at once, and at every login.
fetchmount init docs --local ~/Cloud/Docs --remote od:Documents
```

`fetchmount init` checks that the remote is reachable, then starts the profile's daemon and returns once the folder is mounted. If the remote isn't set up yet, it offers to copy it from rclone's config (if rclone has one of that name) or to set it up there and then.

## Where remotes are kept

fetchmount keeps its remotes in a file of its own, in rclone's format:

1. `--rclone-config FILE`, if given;
2. otherwise `$FETCHMOUNT_REMOTES`, if set;
3. otherwise `~/.config/fetchmount/remotes.conf`.

It is separate from rclone's `rclone.conf`, so fetchmount and rclone never change each other's remotes. It holds passwords and OAuth tokens, so it is created readable by you only. Passwords in it are *obscured* (as rclone does), which hides them from a glance, not from someone who can read the file.

The daemon runs as a systemd user service, which doesn't see variables set in your shell. If you set `$FETCHMOUNT_REMOTES`, set it for the service too, in `~/.config/environment.d/fetchmount.conf`:

```
FETCHMOUNT_REMOTES=/path/to/remotes.conf
```

Leave the file unencrypted: the daemon starts unattended and can't ask for a password. To protect it, use disk encryption.

## Adding a remote

```sh
fetchmount remote add                       # asks everything, starting with the name and type
fetchmount remote add NAME TYPE key=value…  # asks only what the settings don't answer
```

`fetchmount remote types` lists the types; `fetchmount remote types TYPE` lists a type's settings (`--advanced` for all of them). Settings are given in plain text, passwords included; fetchmount obscures them before saving. If an `add` fails or is interrupted, nothing is left half made.

Answers to the set-up questions can be given as settings too (the question's name is shown when it can't be asked), which lets a script set up an OAuth remote without questions, for instance `config_is_local=false`.

### SFTP, SMB, WebDAV, FTP

These take a host, a user and a password or key:

```sh
fetchmount remote add nas  sftp   host=nas.lan user=me key_file=~/.ssh/id_ed25519
fetchmount remote add work smb    host=fs.example.com user=me pass=…
fetchmount remote add dav  webdav url=https://dav.example.com/remote.php/dav/files/me vendor=nextcloud user=me pass=…
```

### OneDrive

```sh
fetchmount remote add od onedrive
```

A browser opens to sign in to Microsoft. Afterwards fetchmount asks which kind of account it is and which drive to use.

What's different about OneDrive:

- **Names OneDrive won't take are refused when you make them.** That's a name that is a Windows device name up to its first dot (`CON`, `aux.txt`, `com1.log`, `lpt9`), or a name containing `_vti_`. So is a path longer than OneDrive allows: 364 characters below the drive's top on a personal OneDrive (Microsoft's 400 counts a prefix you don't see), less the profile's folder. The app saving the file gets "Invalid argument" or "File name too long", and the daemon's log (`fetchmount log`) says why. Characters OneDrive doesn't allow, such as `:` or `?`, are fine: they're stored as look-alike characters, as rclone does.
- **Uploads are conditional.** If someone changes a file on OneDrive while your change to it is uploading, OneDrive refuses the upload and you get a conflict copy instead of a lost edit.
- **Big uploads resume.** If the connection drops during an upload, the next try carries on from where it stopped, as long as the daemon keeps running.
- **When OneDrive is full,** the file waiting to upload shows an error and the app says *Storage full*. Uploads wait, and are tried again every 15 minutes, or at once with *Sync Now* after you've made space. Deletes, moves and new folders still go through, so deleting files to make space works while it is full.
- **When OneDrive asks to slow down** (it does when many changes go up at once), the app says *Syncing slowed down*. Nothing is wrong; syncing goes on at the pace OneDrive allows.
- **The Personal Vault opens only on OneDrive's website.** Only Microsoft's own apps can unlock it, so it is shown as a link with a padlock, *Personal Vault.glink*, instead of a folder. Opening it, or *View Online*, opens OneDrive's main page in your browser; click the Personal Vault there to unlock it. (OneDrive has no address that goes straight to its unlock prompt.) It can't be renamed, moved or deleted here, and nothing else can be called *Personal Vault* beside it. If a folder is shown this way although other programs can open it by now, `fetchmount refresh` checks it again.

### Google Drive

Google Drive needs an **OAuth client of your own**. rclone's shared one is being retired. A client ID for fetchmount as a whole would need Google's paid yearly security review, because it needs full Drive access to sync. A client of your own works for you alone and costs nothing. Making one takes a few minutes:

1. Go to the [Google Cloud console](https://console.cloud.google.com/) and create a project (any name).
2. Under *APIs & Services → Library*, find **Google Drive API** and enable it.
3. Under *Google Auth Platform* (*OAuth consent screen* on older consoles), configure it: any app name, your email as the support and contact address, and **External** as the audience.
4. Under *Clients*, **create a client** of type **Desktop app**. Copy its client ID and client secret.
5. Under *Audience*, **Publish app** (to *In production*). Don't skip this: while an app is in *Testing*, Google expires its sign-ins after 7 days, and the daemon would stop syncing every week. You don't need to submit it for verification.

Then:

```sh
fetchmount remote add gd drive client_id=…apps.googleusercontent.com client_secret=…
```

When you sign in, Google warns that it hasn't verified the app, because the app is yours and unreviewed. Choose *Advanced → Go to (your app name)*. Only you see this warning.

#### Google Docs, Sheets and Slides

Google's own documents have no file to download: they exist only in Google's web apps. In the synced folder each one is a small read-only link file named after the document, with an extension that says what it is: `.gdoc`, `.gsheet`, `.gslides` or `.gdraw`. Forms, Sites and other kinds that can't be exported aren't shown. Opening one opens the document in your browser (`fetchmount open-link FILE` does the same; `--print` shows the address). They take no download and work offline.

- Renaming a link renames the document on Drive. The extension stays: a rename that drops or changes it is refused.
- Moving it moves the document. Deleting it moves the document to Drive's trash.
- It can't be written. Copying it elsewhere copies the link, not the document.

To leave Google's documents out of a profile instead, set `gdocs_mode` in its section of `~/.config/fetchmount/config.toml` and restart it:

```toml
[profiles.gdrive]
gdocs_mode = "skip"   # "link" (the default) or "skip"
```

This replaces the remote's own `skip_gdocs`, `show_all_gdocs` and `export_formats` settings: fetchmount sets them itself, from `gdocs_mode`.

### View Online

On OneDrive, Google Drive, Dropbox, Box and pCloud, the file manager's context menu has *View Online* for a file or folder that is in the cloud: it opens the item in the service's website, in your browser. The app window and the tray icon's menu have it too, beside *Open Folder*, for the synced folder as a whole. `fetchmount open-online PATH` does the same (`--print` shows the address). It needs the network, since the address comes from the service. Files that aren't uploaded yet, and files that are never synced, don't have it.

- The website shows the item only if the browser is signed in to the same account as the remote.
- On Dropbox and pCloud, a file opens in its folder: with its preview on Dropbox, selected on pCloud.
- On Dropbox, it needs a remote with access to the whole Dropbox, as fetchmount's own setup gives. With your own Dropbox app limited to an *App folder*, the address is wrong: Dropbox gives such an app paths inside its folder only.
- A Dropbox remote that impersonates a team member, or shows only shared files or folders, doesn't have it, and nor does a Box remote with a fixed access token.

### On a machine without a browser

Answer **no** to *Use web browser to automatically authenticate*. fetchmount shows a command to run on a machine that has a browser and fetchmount (or rclone; `rclone authorize` gives the same result):

```sh
fetchmount remote authorize "onedrive"
```

It opens the browser there and prints a code. Paste the code back into the machine being set up.

## Copying remotes from rclone

```sh
fetchmount remote import            # every remote in rclone's config
fetchmount remote import od gd      # just these
fetchmount remote import --from other.conf --replace od
```

rclone's config is `$RCLONE_CONFIG` or `~/.config/rclone/rclone.conf`. An encrypted file asks for its password, or takes it from `$RCLONE_CONFIG_PASS`. Remotes fetchmount already has are skipped unless `--replace` is given.

After the copy, rclone and fetchmount each keep their own settings and tokens. A few services (Box, for one) cancel the old token when a copy renews it. If one copy then fails to connect, sign it in again with `fetchmount remote reconnect NAME` (or `rclone config reconnect`).

## Managing remotes

| Command | Does |
|---|---|
| `fetchmount remote list` | Remotes, their types, and the profiles that use them |
| `fetchmount remote show NAME` | A remote's settings, with passwords, tokens and secrets hidden |
| `fetchmount remote edit NAME key=value…` | Changes those settings (an empty value removes one) |
| `fetchmount remote edit NAME` | Asks every question again, with the current values as defaults |
| `fetchmount remote reconnect NAME` | Signs in again (a revoked or expired OAuth token) |
| `fetchmount remote ls REMOTE:PATH` | Lists a folder on the remote (`--dirs`: folders only) |
| `fetchmount remote rename NAME NEW` | Renames it |
| `fetchmount remote delete NAME` | Deletes its settings (nothing on the remote is touched) |

A remote used by a profile can't be renamed or deleted: remove the profile first. After `edit` or `reconnect`, fetchmount offers to restart the running profiles that use the remote, so they use the new settings at once (without a terminal, it prints the `fetchmount restart` command instead).

## Profiles

| Command | Does |
|---|---|
| `fetchmount init NAME --local DIR --remote REMOTE:PATH` | Adds a profile and starts it (`--no-start` doesn't). The local folder must be empty or not exist yet |
| `fetchmount profile list` | Profiles, whether each is running (or has failed), and whether it starts at login |
| `fetchmount start [NAME]` | Starts a profile's daemon, and at every login; returns once the folder is mounted |
| `fetchmount stop [NAME]` | Stops it, and at login: the folder is unmounted, and downloaded files stay in it as plain files |
| `fetchmount restart [NAME]` | Restarts it |
| `fetchmount enable [NAME]` / `disable [NAME]` | Starts it at login, or not, without starting or stopping it now |
| `fetchmount profile remove NAME` | Stops it for good, removes it from `config.toml` and deletes its database |

Each profile's daemon is a systemd user service, `fetchmountd@NAME`; these commands manage it for you. With a single profile, NAME can be left out; inside a profile's folder, it is that profile. A start that fails shows the end of the daemon's log, and so do `fetchmount info` and the other commands when they find the daemon has failed. To keep the folder working while not syncing for a while, use `fetchmount pause` and `fetchmount resume` instead of `stop`.

Without systemd, run the daemon yourself: `fetchmountd NAME`.

`profile remove` leaves the remote alone. In the local folder it keeps every downloaded file as a plain file, and removes the cloud-only placeholders (and folders that held only those). Files the remote deleted in the last few days, which fetchmount keeps in case they're wanted, are moved to `.fetchmount-trash` in the folder. `--delete-files` deletes the whole folder instead; it asks first, unless `--yes` is given.

A profile with changes not yet sent to the remote isn't removed: they would be lost. Let them upload (`fetchmount info NAME` shows `pending_ops`), or give `--force`.

## Needs sign-in

When a remote refuses the saved sign-in (a revoked or expired token, a changed password, a key no longer accepted), the profile shows *needs sign-in* instead of offline: in `fetchmount info` and `fetchmount profile list`, the tray (attention icon, *Sign In Again…*), a notification, and the app's window. Nothing syncs meanwhile; downloaded files still open, and changes wait. The daemon tries again every few minutes. To fix it, sign in again from the window or the notification, or with `fetchmount remote reconnect NAME` (OAuth) or `fetchmount remote edit NAME pass=…`, then let fetchmount restart the profile.

## For scripts: `--json`

`profile list`, `remote list`, `remote show` and `remote ls` take `--json`. `remote add NAME TYPE`, `remote edit NAME` and `remote reconnect NAME` take `--json` for a conversation over stdin and stdout, which the app uses: the first stdin line is `{"settings": {"key": "value", …}}` (so passwords never appear in the process list), then each output line is a JSON object with `type` `question` (answer with a line `{"answer": "…"}`), `notice`, `browser` (`url`: the sign-in page, opened already), and finally `done` or `error` (`message`). Closing stdin cancels; a cancelled `add` removes the half-made remote.

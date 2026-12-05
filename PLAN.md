# fetchmount: On-Demand Sync for Linux — Design & Implementation Plan

Status: **Proposal / Draft 2** · 2026-12-01

*Decided (2026-12-04):* the project is called **fetchmount**, written in full everywhere: the repository, the Go module, the commands (`fetchmount`, `fetchmountd`), D-Bus names (`org.fetchmount.*`), extended attributes (`user.fetchmount.*`), the config and state folders (`~/.config/fetchmount`, `~/.local/state/fetchmount`), the systemd unit (`fetchmountd@<profile>`), the icon file names and the desktop extensions. No short form, which would bring the ambiguity back. It was `cloud-fs` (the repository) and `cloudfs` (the commands) before, and "cloudfs" turned out to be widely used by other projects. The icons themselves didn't change. There is no automatic migration of an install made under the old name: the test VMs were moved over by hand (stop the units, `mv ~/.config/cloudfs ~/.config/fetchmount` and the state folder, in place). Two things made under the old name keep working because they live outside the install: link files starting with `[CloudFS Link]` still open (§11.1), and remotes the app set up as "Set up by the cloud-fs app" are still removed with their folder. The sandbox folders on the user's clouds that `cloud.sh` uses keep their old names.

---

## 1. Summary

`fetchmount` makes a remote store look like a local directory. The whole directory tree appears straight away as **stubs** (placeholders), and a file's content is downloaded only when something reads it. After that, the content stays local and syncs both ways. If the network goes down, nothing the user has already downloaded becomes unavailable or slow.

**Recommended approach, in one paragraph:**
Write one **Go daemon (`fetchmountd`)** that imports **rclone as a library** for every backend (OneDrive, Google Drive, SMB, SFTP, and 70+ others). The daemon shows the user's chosen directory through a **FUSE filesystem** so it can catch the first access from *any* program, whether that's `vim`, `cat`, `xdg-open`, LibreOffice or a file manager. All metadata comes from a **local SQLite database**, so `ls`, `stat` and `readdir` never touch the network. Downloaded content lives in a **local backing store**. A **persistent outbox** queues uploads and structural changes and sends them when the remote can be reached. The daemon offers a **D-Bus API** that the CLI, a tray/notification app and the **file manager plugins** (Dolphin overlay plugin, Nautilus/Nemo/Caja Python extensions) use for status badges and conflict alerts.

An alternative kernel mechanism, **fanotify pre-content events** (Linux ≥ 6.14), is designed in as a later, optional backend. The on-disk layout below is chosen so that switching to it later is possible (see §4). It depends on upstream kernel work that had not been merged as of late 2026 (§4, Option B), so it is not on the critical path.

---

## 2. Requirements → Design Mapping

| # | Requirement | How it's met |
|---|---|---|
| R1 | Local directory as local target | FUSE mount on that directory. Its original (shadowed) contents are used as the backing store (§6). |
| R2 | Remote directory as remote target | Any rclone remote path, e.g. `onedrive:Documents`, `gdrive:`, `mysmb:share/dir`, `myssh:/home/me`. |
| R3 | First run creates a recursive tree of stubs | Background recursive listing (`ListR` where the backend supports it) writes into the metadata DB. Stubs report the real size and mtime but use no disk blocks. |
| R4 | First access downloads the content | The first `read`/`write`/`mmap` of a stub blocks while the daemon downloads (hydrates) the file, then the call is served locally. |
| R4a | Remote updates sync to local | rclone `ChangeNotify` (Drive changes API, OneDrive delta, …) or polling. Hydrated files are re-downloaded in the background and swapped in atomically. |
| R5 | Writes sync to the remote | Writes go to the local copy. On `close`/`fsync` plus a debounce, an upload is queued in the persistent outbox. |
| R6 | Only downloaded files sync content | For stubs, the sync engine updates metadata only. It never downloads content for a file that hasn't been accessed (unless the user pins it). |
| R7 | Tree and stubs always stay in sync | Structural operations (create/mkdir/rename/delete) go both ways for every node, stub or not. |
| R8 | An unreachable remote never blocks access to synced files | The FUSE request path never waits on the network except when hydrating a stub, and that has a timeout and fails fast when offline. All metadata is local. Writes are queued. A connectivity state machine tracks whether the remote is up (§8). |
| R9 | Conflicts are shown in a desktop client | Conflicts are detected against a stored "base version". The daemon raises a freedesktop notification with actions, and the tray app lists unresolved conflicts (§9). |
| N1 | Status badges in Dolphin / GNOME Files / … | Dolphin `KOverlayIconPlugin`, plus nautilus/nemo/caja-python `InfoProvider` emblems, all fed by D-Bus and xattrs (§10). |
| N2 | Multiple backends | rclone library (§11). |
| N3 | Works from both terminal and desktop | FUSE works at the VFS layer, so it covers every program, not just ones that go through GIO/KIO. |

---

## 3. Prior Art & Why Not Just Use It

| Tool | What it does | Gap |
|---|---|---|
| `rclone mount --vfs-cache-mode full` | FUSE with on-demand caching for every rclone backend | The directory cache expires, so browsing offline doesn't work. There are no persistent stubs, no pinning or "keep local" semantics, no conflict detection (last writer wins), no status API or badges, and the cache is evicted by age/size rather than by user intent. |
| `rclone bisync` | Two-way sync | Downloads everything. Not on-demand. |
| `onedriver` (Go, FUSE) | On-demand OneDrive with an offline mode | OneDrive only. Closest prior art, worth studying for its offline and delta handling. |
| `abraunegg/onedrive` | Full OneDrive sync daemon | Not on-demand. OneDrive only. |
| Nextcloud desktop "VFS" on Linux | Suffix placeholder files (`foo.txt.nextcloud`) | The placeholder has a different name, so `vim foo.txt` doesn't work. This placeholder style is rejected. |

The aim is to **reuse rclone's backends** (the hard, high-volume part) and write our own VFS, state and sync layer.

---

## 4. Key Decision: How Do We Catch "First Access"?

This choice determines whether R4 and N3 can be met for terminal programs.

### Option A: FUSE filesystem (**recommended for v1**)
- The daemon serves every filesystem operation for the mount, so it sees `open`/`read` from any process.
- Doesn't need root (`fusermount3`). Mature libraries (`hanwen/go-fuse/v2`). Proven by rclone and onedriver.
- Downsides:
  - **Daemon crash or hang means the mount fails** (`ENOTCONN`). Mitigated by systemd restart, `auto_unmount`, and keeping the data in a real directory (§6).
  - Every I/O passes through userspace. Mitigated by large `max_read`/`max_write`, the kernel page cache (`keep_cache` for clean files), and optionally **FUSE passthrough** (Linux ≥ 6.9) for hydrated files, which currently needs `CAP_SYS_ADMIN`.
  - **Remote changes don't trigger inotify** on FUSE. Programs that watch files with inotify won't see remote updates. The daemon calls `notify_inval_inode`/`notify_inval_entry` so the kernel's caches stay correct.

### Option B: fanotify pre-content hooks (`FAN_PRE_ACCESS`, Linux ≥ 6.14) (**deferred backend, gated on upstream fixes**)
- Built for exactly this "hierarchical storage management" use case. Stubs are real sparse files on ext4/xfs/btrfs. The kernel pauses the accessing process until the daemon fills in the range.
- Advantages: native I/O speed, real inotify events, and no mount to break.
- Downsides: needs `CAP_SYS_ADMIN` (a small privileged helper, or a system service plus polkit), only works on filesystems that opt in (ext4, xfs, btrfs at merge time; not tmpfs, FUSE, NFS/SMB, overlayfs), and is new with less tooling. **If the daemon dies, stubs look like files full of zeros.** Mitigation: stubs are kept at mode `000` plus an xattr until they are hydrated.
- Distro reach: needs kernel ≥ 6.14 with `CONFIG_FANOTIFY_ACCESS_PERMISSIONS`. Rolling distros, Fedora and Ubuntu 25.04+ qualify. Debian 13 and RHEL 10 (both 6.12), Ubuntu 24.04 GA, WSL2 and older LTS releases do not.
- **Upstream blockers (status as of LSFMM+BPF 2026, [LWN](https://lwn.net/Articles/1075829/)):**
  - **No directory events.** Pre-content events fire only on file data access, not on lookup or `readdir`. Goldstein's directory patches are posted but stuck on deadlock problems. Without them, the whole remote tree has to be created as stub files and directories up front. FUSE (Option A) populates directories lazily from the DB.
  - **No page-fault hook.** The hook was merged and then reverted after deadlocks (an mmap'd stub used as the write buffer for another file). The stated direction is to hydrate the whole file at `mmap()` time. This is a permanent design choice, not a gap waiting to be fixed: mmap of a large stub means a full download before `mmap()` returns.
  - **Filesystem freeze deadlocks.** LVM snapshots, XFS scrub and suspend can deadlock with pending pre-content events. Fix not settled. This is a real risk on laptops.
  - **Events fire on every read**, including already-hydrated ranges (planned BPF filter not yet written). **Restartable permission events** (safe daemon restart) are posted but not merged.
- Because §6 keeps real files in the real directory, the same on-disk layout works for both A and B.

### Option C: shell, `xdg-open` or `LD_PRELOAD` interception (**rejected**)
- Misses static binaries, Flatpak sandboxes and direct syscalls, and is brittle.

**Decision:** Build the FUSE frontend behind an internal `Frontend` interface (operations: hydrate-request, write-notify, rename-notify, …). The sync engine, state DB and backends don't depend on which frontend is used.

---

## 5. Architecture

```
 ┌──────────── user space: apps ───────────────────────────────────────────┐
 │ vim, cat, LibreOffice, xdg-open, Dolphin, Nautilus, ...                 │
 └──────────────┬──────────────────────────────────────────────────────────┘
                │ syscalls on ~/Cloud/OneDrive/...
 ┌──────────────▼──────────────┐
 │ kernel VFS ──► FUSE         │
 └──────────────┬──────────────┘
                │ /dev/fuse
 ┌──────────────▼──────────────────────────── fetchmountd (Go, one per profile)─┐
 │  FUSE frontend ──► Node manager (per-inode state machine + locks)         │
 │                       │            │                │                     │
 │                 Metadata DB   Backing store    Hydrator (download pool)   │
 │                 (SQLite WAL)  (shadowed dir)        │                     │
 │                       │                             │                     │
 │  Sync engine ◄── Outbox (persistent op queue) ──► Uploader pool           │
 │      ▲  Remote watcher (ChangeNotify / poll)                              │
 │      │  Connectivity monitor (ONLINE / DEGRADED / OFFLINE)                │
 │      ▼                                                                    │
 │  Remote adapter ──► rclone fs.Fs (library) ──► OneDrive/Drive/SMB/SFTP/…  │
 │                                                                           │
 │  D-Bus service  org.fetchmount.Daemon  (status, actions, signals)            │
 └─────────┬───────────────────────┬──────────────────────────┬──────────────┘
           │                       │                          │
     fetchmount CLI          fetchmount-tray (SNI + notifications)   File manager plugins
                                                              (Dolphin C++, nautilus/
                                                               nemo/caja-python)
```

**Processes:**
- `fetchmountd`: one instance per *profile* (one local↔remote pair), run as a systemd **user** service `fetchmountd@<profile>.service`.
- `fetchmount`: CLI that talks to the daemons over D-Bus.
- `fetchmount-tray`: one per session. Watches every profile.
- File manager plugins: loaded inside the file manager process. They read status over D-Bus or xattrs.

---

## 6. On-Disk Layout

```
~/.config/fetchmount/
    config.toml                 # profiles
    remotes.conf                # remotes, in rclone's format (M5; $FETCHMOUNT_REMOTES overrides)
~/.local/state/fetchmount/<profile>/
    meta.db                     # SQLite (WAL): nodes, versions, outbox, conflicts
    daemon.log
<local target>/                 # e.g. ~/Cloud/OneDrive. FUSE is mounted ON TOP of this.
    (underneath the mount) real directory tree mirroring the remote:
      - hydrated files   → real files containing the content
      - stub files       → empty files, mode 000, xattr user.fetchmount.stub=1
      - .fetchmount/        → temporary downloads, upload staging, conflict copies
```

**Why use the shadowed directory as the backing store** (instead of `~/.cache/...`):
- Before mounting, the daemon opens the target directory with `O_PATH` and uses `openat()` on that fd to reach the files *underneath* its own mount.
- **If the daemon or mount is down, the user still has a normal directory containing every hydrated file**, with the same paths, readable by any tool. That's the strongest possible guarantee for R8. Stubs show as unreadable (mode 000), not as silently empty files.
- The same layout is what the fanotify frontend (Option B) needs.
- Cost: local names must be valid local filenames. rclone's encoding layer already handles invalid characters. Google Drive allows duplicate names in the same folder, so duplicates get suffixed names (`name (2).ext`) and the mapping is stored in the DB. *As built (M7b):* the listing names them: the first by item ID keeps the name, the others become `name (2).ext`, `name (3).ext`, … (skipping names already taken), with the remote name in `remote_name`. A path reaches only one of them, so a suffixed file is read by item ID (`service.IDOpener`; Drive's `files.get?alt=media`) and is read-only (mode 0444; writes EACCES, rename and delete EPERM): renaming it on Drive makes it an ordinary file. Duplicate folders, which can't be listed by ID, and duplicates on remotes that can't read by ID, are left out with a warning.
- Fallback if that turns out awkward: a content-addressed cache under `~/.local/state`. The node manager hides which one is used.

**Profile configuration.** Every setting is per *profile*, meaning per configured local↔remote instance. Two profiles that use the same backend type (for example two SMB shares) are set up independently:

```toml
[profiles.work-smb]
local  = "~/Cloud/WorkShare"
remote = "work-smb:projects"      # rclone remote name + path
poll_interval = "5m"              # default 5m; ignored by change-notify backends

[profiles.nas-smb]
local  = "~/Cloud/NAS"
remote = "nas:media"
poll_interval = "30m"

[profiles.onedrive]
local  = "~/Cloud/OneDrive"
remote = "onedrive:"
# no poll_interval: OneDrive supports change notifications, so it isn't polled
# full_reconcile_interval = "24h"  # optional safety net (§8.7); "0" disables it

[profiles.gdrive]
local  = "~/Cloud/GDrive"
remote = "gdrive:"
gdocs_mode = "link"               # default; native Docs/Sheets appear as .gdoc/.gsheet link files (§11.1)
cache.max_size = "20G"            # optional (M7a): free least recently used files over this
cache.min_free = "5G"             # optional (M7a): free disk space to keep
```

**Edits made while the daemon is down** (the user writes straight into the unmounted directory): on startup, a reconciliation pass compares each real file's (size, mtime, inode, ctime) with the DB. Differences are treated as local edits, with normal conflict checks.

---

## 7. Data Model (SQLite)

```sql
nodes(
  id            INTEGER PRIMARY KEY,   -- also the FUSE inode number
  parent_id     INTEGER, name TEXT,    -- local name; UNIQUE(parent_id, name)
  remote_name   TEXT,                  -- if it differs (encoding/dup-suffix)
  remote_id     TEXT,                  -- backend object ID when available (Drive/OneDrive)
  kind          TEXT,                  -- file | dir | symlink
  state         TEXT,                  -- see the state machine below
  pinned        INTEGER,               -- "always keep on this device"
  size, mtime, mode,                   -- what we report to stat()
  -- base version: the remote version the local content was derived from
  base_hash, base_etag, base_size, base_mtime,
  -- latest known remote version
  remote_hash, remote_etag, remote_size, remote_mtime,
  local_seq     INTEGER,               -- bumped on each local content change
  last_access   INTEGER                -- for LRU eviction
)
outbox(id, node_id, op, args_json, attempts, next_attempt_at, created_at)
       -- op: upload | mkdir | rename | delete | setmtime
conflicts(id, node_id, kind, local_copy_path, remote_version_json, created_at, resolved_at)
meta(key, value)                       -- change-notify page tokens, schema version, …
```

### File state machine

```
            open/read (online)                       remote changed
   STUB ─────────────────────► HYDRATING ──ok──► CLEAN ◄────────────── (re-fetch in bg)
    ▲  ▲                          │  fail/timeout     │ write
    │  └──────────────────────────┘ (back to STUB,    ▼
    │                                 EIO to caller) DIRTY ──close+debounce──► UPLOADING
    │ evict ("free up space")                         ▲                          │ ok
    └──────────────────────────────── CLEAN ◄─────────┼──────────────────────────┘
                                                      │ remote changed while DIRTY/UPLOADING
                                                      └──────────► CONFLICT
```

Directories don't need hydrating. They're always fully listed in the DB (R7).

---

## 8. Core Flows

### 8.1 First run (R3)
1. `fetchmount init <profile> --local ~/Cloud/OneDrive --remote onedrive:` writes the config, checks the remote is reachable, and creates the DB. *Since M5:* if the remote isn't set up, it offers to copy it from rclone's config or to set it up (`fetchmount remote add`, §11).
2. The daemon mounts **straight away** and starts a background recursive listing (`ListR` on supported backends, otherwise a parallel BFS over `List`). It writes nodes to the DB in batches and creates stub files in the backing store.
3. If something looks in a directory the walk hasn't reached yet, that directory is listed first (a priority bump), so browsing works while the first sync is still running.
4. When it finishes, it stores the change-notify start token, or a snapshot timestamp for polling backends.

### 8.2 Metadata operations (always local, R8)
- `lookup`, `getattr`, `readdir`, `statfs` and `getxattr` are answered **only from the DB**. They never make a network call.
- Stubs report the real `st_size` and remote mtime, with `st_blocks = 0`, so `du` shows actual local disk use.
- `statfs` reports the remote quota if known (cached), otherwise the local filesystem's numbers.

### 8.3 Hydration on first access (R4)
- `open()` on its own does **not** hydrate. Hydration starts on the first `read`, `write` (unless the file was opened with `O_TRUNC`), `mmap`, or `copy_file_range`. That keeps `open`-and-close probes cheap.
  - `open(O_TRUNC|O_WRONLY)` on a stub skips the download entirely: the file becomes DIRTY with empty content.
- Hydration path: download to `.fetchmount/tmp/<id>`, check the size and hash, `fsync`, `renameat` over the stub, then mark CLEAN and record the base version. Several readers of the same stub wait on a single download.
- **v1**: download the whole file before the first read returns. **v2**: range-based streaming (a sparse temp file plus a block bitmap). Reads wait only for the ranges they need, and the rest downloads in the background. This makes `head big.iso` fast.
- **Offline or timeout**: if the connectivity monitor says OFFLINE, a read of a stub fails **immediately** with `EIO` (configurable: `ENETDOWN`/`EHOSTDOWN`), and a rate-limited "File not available offline" notification is shown. If ONLINE, the hydration timeout is configurable (default 30 s without progress, *not* total time). Callers never hang indefinitely.

#### Protecting against unwanted hydration (important)
File indexers and thumbnailers will otherwise download the entire tree. Defences:
- Every FUSE request carries the caller's PID. The daemon reads `/proc/<pid>/comm` and cgroup (cached) and checks it against a **no-hydrate list** (`tracker-miner-fs-3`, `localsearch-*`, `baloo_file*`, `gnome-desktop-thumbnailer`, `ffmpegthumbnailer`, `kdeinit5`/`thumbnail.so` workers, …). Those callers get `EIO` on stubs.
- Install drop-in configs that exclude the mount from Baloo and Tracker/LocalSearch indexing.
- v3: serve thumbnails from backend thumbnail APIs (OneDrive and Drive provide them) by writing them to the freedesktop thumbnail cache.
- *Staging (decided 2026-12-02):* M3a/M3b start with the simplest safe setup: the mount is excluded from that desktop's indexer (Baloo in M3a, LocalSearch in M3b), and the no-hydrate list (shared by both desktops; only its entries are desktop-specific) covers thumbnailers and anything else not configured. After the first stable release (not in any current milestone): an "index downloaded files only" mode, where indexers are allowed and refused only on stubs. That mode needs more than the list. Downloading a file doesn't change its mtime, so an indexer that failed on the stub never comes back to it, and failed thumbnails stick in `~/.cache/thumbnails/fail/` the same way. After each download the daemon has to ask the indexer to re-index the file, and drop the failure marker.
- *As built (M3a):* the no-hydrate list matches glob patterns against a process's `comm` and argv[0] base name. A pattern containing `/` or a space matches the whole command line instead; `main:` limits a pattern to a process's main thread (FUSE reports the calling thread). Defaults: `baloo_file*`, `*/kio/thumbnail.so *` (KIO's thumbnail worker, which has no name of its own), `localsearch*`, `tracker-miner-fs*`, `tracker-extract*`, `*thumbnailer*`, and `main:dolphin`, because Ark's Extract action sniffs the content of every file right-clicked while the context menu is built, on the GUI thread. The GUI thread never downloads, so the window never freezes on one; Dolphin's worker threads (copies, KIO's in-process file worker) still do. Profiles add patterns with `no_hydrate`. A refused program is logged once, and every download on first read logs the program that caused it, which is how the Ark case was found. Baloo exclusion is `balooctl6 config add excludeFolders <mount>` at startup (idempotent); Fedora's Baloo indexes only the standard folders anyway.
- *As built (M3b):* LocalSearch exclusion adds the mount to `org.freedesktop.Tracker3.Miner.Files ignored-directories` (through `gsettings`; the key matches absolute paths as well as names) at startup. Nautilus downloaded files just by showing a folder: GIO sniffs the first 4 KiB of every file whose name doesn't settle its type, on a worker thread that also does Nautilus's copies, so the no-hydrate list can't single it out. GIO opens files for sniffing with `O_NOATIME`, as indexers and backup tools do (`rsync --open-noatime`, `tar --atime-preserve=system`), and opening a document doesn't. So **a read-only open with `O_NOATIME` is a probe and never downloads a stub** (EIO; GIO then goes by the name), whatever the program. Downloads now log the calling thread too. Known limits: Nemo, after its external thumbnailer is refused, falls back to loading the image in-process (cinnamon-desktop) on a pool thread, which downloads the images in any folder shown with thumbnails on; Caja and Nautilus don't. Image Viewer (Loupe) downloads the two images after the one opened, to page ahead; that's an app the user started, so it is allowed. A file downloaded after its thumbnail failed keeps the generic icon until the failure marker goes (the "index downloaded files only" work above).

### 8.4 Reads of hydrated files
- Served from the backing file. FUSE `keep_cache` is used while the file is CLEAN and unchanged. Optional passthrough mode (§4A).
- `last_access` is updated lazily for LRU purposes.

### 8.5 Local writes (R5)
- Writes go to the backing file. The first write moves the file to DIRTY and bumps `local_seq`.
- An upload is queued after `release` (last close) or `fsync`, plus a **debounce** (default 3 s, reset by further writes). Long-running writers that keep the file open (logs, databases) are also flushed after a maximum delay (default 60 s), using a snapshot copy.
- **Upload procedure**: reflink or copy a snapshot into `.fetchmount/upload/` so writes can continue → check the remote's current version still equals the base version (§9) → upload via rclone (chunked and resumable where supported) → record the new base version. If the file changed during upload, it is re-queued.
- **Editor save patterns** must be handled correctly:
  - vim: probe file `4913`, `.swp`/`.swo`, backup `file~`, write-new-then-rename.
  - gedit/GTK: `.goutputstream-XXXX` then rename. LibreOffice: `.~lock.file#`. Emacs: `#file#`, `.#file`.
  - **Ignore list** (configurable globs) for files that are never uploaded: they exist only locally and are marked `local-only`.
  - **Rename over an existing file** = a content update of the *target*. The target's `remote_id` and remote history (OneDrive/Drive versions) are kept, rather than becoming delete+create.

### 8.6 Structural operations (R7)
- `mkdir`, `create`, `rename`, `unlink`, `rmdir`, `utimens` update the DB and backing store **at once**, then add an outbox entry.
- The outbox is ordered per path, and consecutive operations are merged (create+write+rename → a single upload; create+delete → nothing).
- **A local delete always deletes on the remote**, whether the file is a stub or downloaded. There's no confirmation prompt. The remote's own trash/recycle bin is used where the backend has one (rclone's default for Drive and OneDrive), so recovery is possible there.
- **Unsyncing is a separate, explicit operation, not a delete.** *Free up space on this device* (context menu) or `fetchmount free <path>` turns downloaded files back into stubs and leaves the remote untouched (§8.8).
- Hard links: `EPERM`. Symlinks: stored as local-only by default. Optional rclone `--links`-style `.rclonelink` translation.
- Permissions: remotes usually don't store a mode. Dirs get `0755`/files `0644` (umask-adjusted). A local `chmod` (e.g. `+x`) is kept in the DB but not synced.

### 8.7 Remote changes (R4a, R7)
- **Backends with change notifications** (Drive, OneDrive, Dropbox, Box, …): driven **only** by `fs.ChangeNotifier`, with no interval polling. As an optional safety net, a profile can set `full_reconcile_interval` (default 24h, `0` disables) to run a full listing occasionally and catch any notifications that were missed.
- **Backends without notifications** (SMB, SFTP, WebDAV, S3, …): polled every `poll_interval`. The default is **5 minutes**, configured **per profile** (§6), so two SMB profiles can poll at different rates. Each poll diffs a recursive listing against the DB using size/mtime/hash. `fetchmount refresh <profile>` (also on the tray menu) triggers an immediate poll.
- Notification support is detected automatically when the profile starts. A `poll_interval` set on a notification-capable remote is ignored, and a warning is logged.
- For each changed node:
  - STUB: update metadata (size, mtime, name, parent). Content is never downloaded.
  - CLEAN: queue a background re-download, then swap atomically. Processes that already have it open keep the old content until they close it (the daemon keeps the old backing file around through an fd). `notify_inval_inode` invalidates the page cache.
  - DIRTY / UPLOADING: **conflict** (§9).
  - Remote delete: the stub is removed. A CLEAN file is removed (moved to `.fetchmount/trash` for 7 days). A DIRTY file is a delete/modify conflict.
  - Remote rename/move (detected via `remote_id` when the backend has stable IDs): the node is moved, keeping its hydration state.
  - Changes the daemon caused itself (our own uploads) are recognised and ignored by matching the hash or ETag.
- *As built (M2):* a listing is applied one directory at a time, in one short transaction. It never touches a path the outbox still has to change on the remote, nor local work (a file changed and not yet uploaded, never uploaded, or open for writing): conflicts for those are found by the outbox (§9). A listing taken before one of our own outbox ops finished is discarded and taken again (an outbox generation counter), so a file just uploaded can't look deleted on the remote. Our own uploads match by hash where both sides have one, otherwise by size and mtime within the backend's precision (SFTP: 1 s). rclone keeps no resumable change token, so a full listing also runs at every start-up. Remote renames are seen as delete + create (path-based) for now; `remote_id`-based move detection comes with the Drive/OneDrive work in M7. Deleted downloaded files go to `.fetchmount/trash`, emptied after 7 days.

### 8.8 Eviction ("free up space") and pinning
- `fetchmount free <path>` / context menu: CLEAN → STUB. Refused for DIRTY files and files currently open.
- `fetchmount pin <path>`: hydrates the whole subtree and keeps it hydrated; new remote files inside it are downloaded automatically. `unpin` undoes this.
- Optional `cache.max_size`: LRU eviction of unpinned, closed, CLEAN files.
- *Decided (M7a):* pinning is inherited from the nearest pinned or unpinned ancestor; freeing a file in a pinned folder unpins that file; `cache.min_free` keeps free disk space as well; only files not opened for 10 minutes are evicted, and `last_access` is written in batches. See §14.
- *As built (M7a):* each node has its own mark in `nodes.pinned`: 1 pinned, −1 unpinned, 0 inherit. Pinning a folder clears the marks below it; pinning or unpinning sets a mark only where it differs from the parent's, so the tree never holds redundant marks. Local-only files can't be pinned. Freeing replaces the file with a stub (journalled as a backing op, so a crash in the middle is replayed); it refuses, per file, files open or written to, files used within `keep_recent` (only for the size limit, not for an explicit free), local-only files, files with changes not uploaded or with an outbox op pending, and pinned files. `fetchmount free --unpin` (and the menus, which always unpin, as in other sync clients) unpins first. Use is tracked in memory: opens and closes from FUSE (probes with `O_NOATIME`, such as thumbnailers asking for status, don't count), written to `last_access` once a minute; a download counts as use. A keeper (`internal/space`) downloads cloud-only files under pinned folders in the background (two at a time; a failed file waits from 1 minute doubling to 1 hour; nothing while offline or paused) and every 30 s, or when something changes, frees least recently used files while over `cache.max_size` or under `cache.min_free`. Pinned downloads ignore `max_size` (pinned content wins, with a warning) but stop at `min_free`, so a full disk is never caused by pinning. The warning is in `GetProfileInfo`'s `space_warning`, with `local_size`, `pinned_size`, `pinned_missing`, `max_size` and `min_free`. `cache.keep_recent` (default 10m) is a setting, mostly for the e2e tests. Sizes are binary (`10M` is 10 MiB).

### 8.9 Connectivity and "never block" (R8)
- Connectivity monitor: `ONLINE` / `DEGRADED` (errors or slow) / `OFFLINE`. Driven by the results of real requests, plus cheap probes (`About`/`List` on the root) with exponential backoff. *As built (M1):* the probe lists the remote root, with `probe_timeout` (default 10 s); a probe still stuck in the backend counts as failed. Network changes come from rtnetlink (link/address/route events, no privileges or D-Bus needed) and only trigger an early probe, since NetworkManager's view can't be trusted (case 1 below). Going offline drops the rclone connection, because a connection that died mid-session can hang for minutes even after the network is back. The state is shown in the root's `user.fetchmount.connectivity` xattr.
- Rules that enforce R8:
  1. FUSE handler goroutines **never** make a network call except the hydration wait in §8.3, which has a timeout and fails fast when offline.
  2. The DB is local. SQLite runs in WAL mode with short transactions, and the network is never called while a DB transaction is open.
  3. Per-node locks are held only for local work. Uploads work from snapshots, so they never hold a lock that a reader or writer needs.
  4. The outbox retries with backoff and survives restarts. It never gives up on a change: one the remote keeps refusing stays queued, shown as the file's error, and is retried at most once an hour (at once on Sync Now or a restart).
- Tests check latency limits (e.g. p99 `stat`/`read` of a hydrated file < 5 ms) while a fault-injecting backend hangs every call.
- Failure modes the monitor must tell apart, each covered by an e2e phase ([test/e2e](test/e2e/README.md#faults)):

  | # | Failure | What the client sees | e2e phase |
  |---|---|---|---|
  | 1 | Remote silently unreachable (server dead, VPN down, firewall drops) | Connects and requests hang. **NetworkManager still says `connected`**, so D-Bus alone cannot detect this; probes and request results must. | ✅ `offline-restart` (link down, fresh connections) |
  | 2 | Connection dies mid-session | Calls on the open connection hang; rclone's sftp ignores ctx cancellation | ✅ `offline` (link down under an open session) |
  | 3 | Network completely down (no route, wifi off) | Connect fails at once with `ENETUNREACH`; NM/networkd report it | ✅ `nonet` (`nmcli device disconnect` + unreachable route) |
  | 4 | Server up, sshd stopped | Connect refused at once | ✅ `fault-refuse` (nftables reset on port 22, sessions killed) |
  | 5 | Server accepts TCP but never answers | Hangs | ✅ `fault-tarpit` (port 22 redirected to a listener that never answers) |

  The goal in every case: once the monitor knows the remote is down, stub reads fail at once instead of each waiting `hydrate_timeout`. The first read after reconnect must succeed. *As built (M1):* a request that fails, or gets no data for 2 s, triggers a probe; reads already waiting give up as soon as the monitor goes offline, so even the first read fails within about 2 s + `probe_timeout` (e2e: 0–5.1 s with a 3 s probe timeout, against a 10 s `hydrate_timeout`), and later ones fail in milliseconds. The e2e checks both, and that the first read after recovery succeeds with no retry.

### 8.10 Crash recovery
- Start-up order: open DB → reconcile backing store against DB (§6) → clean up `.fetchmount/tmp` → mount → resume outbox → resume remote watching from the stored token.
- systemd user unit with `Restart=on-failure`. Mount with `auto_unmount` so a crash leaves the real directory exposed rather than a dead mount.

---

## 9. Conflict Handling (R9)

**Detection.** Every node stores a **base version** (hash if the backend provides one, otherwise ETag, otherwise size+mtime). A conflict exists when:
- an upload is about to run and the remote's current version ≠ base (checked just before upload; where possible, a **conditional upload** such as OneDrive `If-Match` closes the race window), or
- a remote change arrives for a node that is DIRTY or UPLOADING, or
- a delete/modify or modify/delete pair crosses.

**Default resolution ("keep both", no data loss):**
1. The remote version is downloaded to the original path, which becomes CLEAN.
2. The local version is renamed to `name (conflict <hostname> 2026-11-30 1432).ext` and uploaded as a new file.
3. A `conflicts` row is added and the `ConflictDetected` D-Bus signal is sent.

Policies can be set per profile or per glob: `keep-both` (default), `prefer-local`, `prefer-remote`, `ask` (hold the upload until the user decides; the local file stays DIRTY and accessible).

*As built (M2):* conflicts are detected by the outbox, which asks the remote what it has just before each upload and each delete (deletes carry the version they expect to find). Three kinds: **both-changed** (keep both, as above; a new local file meeting a new remote file at the same path is the same case), **remote-deleted** (changed here, deleted there: the local version is uploaded again, into a recreated directory if needed) and **local-deleted** (deleted here, changed there: the delete is dropped and the file comes back). The change always wins over the delete, so no kind loses data. If the remote already has exactly the content being uploaded (an earlier attempt got through before a crash), the upload is done. A retry of an upload that may have written part of the file isn't checked, since it can't tell its own partial write from someone else's change. A conflict on a file open for writing waits for it to be closed. Only `keep-both` is implemented; the other policies are open. Resolving with *keep local* puts the conflict copy in place as an update of the remote file (keeping its identity), *keep remote* deletes the copy, and deleting a conflict copy by hand also resolves it. Until the tray's conflict view exists (M3a), a notification's default action shows the files through `org.freedesktop.FileManager1`.

*As built (M7b):* the race window is closed where the service can: a service with `service.ConditionalPutter` (OneDrive) uploads through a Graph upload session created with `If-Match` (the eTag of the item whose content hash is the base version), or with conflictBehavior `fail` for a new file. A refusal (`ErrChanged`) runs the check again at once, which makes it a conflict. The base is compared as a hash in rclone's form, converted from Graph's as rclone converts it, so versions from listings and from uploads never mix hash families (Stratosync's spurious conflicts came from that). Known limits: Graph checks `If-Match` when the session is created, not when it's committed, so a change made during a long upload still loses, as before; OneDrive personal makes a 0-byte placeholder when a session starts, so an empty file where a new one goes is taken for ours and replaced (on condition that it's still that empty item; nothing is lost); and on OneDrive for Business, upload URLs that aren't pre-authenticated (Microsoft is retiring them) need a SharePoint token, so those uploads go through rclone, unconditionally.

**Alerting:**
- A freedesktop notification (`org.freedesktop.Notifications`) with actions: *Keep mine*, *Keep theirs*, *Keep both*, *Show files*. Clicking it opens the tray app's conflict view.
- The tray icon turns into a warning icon while unresolved conflicts exist. The conflict list shows both versions, with *Open*, *Compare* (using a configurable diff tool such as `meld`/`kdiff3` for text) and *Resolve*.
- CLI: `fetchmount conflicts`, `fetchmount resolve <path> --keep local|remote|both`.

---

## 10. Desktop Integration

### 10.1 Daemon D-Bus API (`org.fetchmount.Daemon`, session bus)
```
Methods:  GetStatus(as paths) → a{s(su)}   # path → (state, flags); flags: 1 conflict, 2 pinned (M7a)
          Hydrate(as) · Free(as) · Pin(as, b) · Resolve(s path, s choice)
          ListConflicts() · GetProfileInfo() · Pause(b)
Signals:  StatusChanged(as paths)          # batched/coalesced, ≤ 10 Hz
          ConflictDetected(s path, s kind)
          ConnectivityChanged(s state)
```
*As built (M3a):* `GetStatus`, `Hydrate`, `ListConflicts`, `Resolve`, `Refresh`, `Pause(b)`, `GetActivity() → a(xssss)` (time, kind, path, to, error; newest first, the last 50) and `GetProfileInfo` (which now includes `syncing`, `errors` and `paused`). Signals: the three above plus `PauseChanged(b)` and `ActivityChanged()`, batched with `StatusChanged`. `Free` and `Pin` come with M7. The statuses gained `syncing` (a transfer is running) and `error` (the last transfer failed while online); precedence is dir > conflict > syncing > error > cloud-only > local-only > pending-upload > local. Pause is stored in the DB and survives restarts: the outbox, the remote watcher and background re-downloads stop, but opening a cloud-only file still downloads it, and resuming takes a full listing. `Refresh` while offline also probes the remote at once and restarts the probe backoff. For entries that come or go without the kernel knowing (remote changes, conflict copies), which raise no inotify event, the daemon also emits KIO's `org.kde.KDirNotify.FilesAdded(<folder URL>)` so Dolphin and other KIO directory views list the folder again. *M3b* makes the kernel raise the inotify events themselves (IN_CREATE, IN_DELETE), so every file manager and inotify watcher sees such entries: FUSE has no notification for that (`FUSE_NOTIFY_DELETE` drops the entry but raises no event on Linux 6.17), so the FUSE invalidator's own OS thread creates or deletes the entry through the mount, and the handlers answer that thread's requests without changing anything (Lookup hides a new entry and shows a gone one; Create/Mkdir return the existing node; Unlink/Rmdir succeed). Other threads are served as usual. KDirNotify stays as well. New CLI commands: `pause`, `resume`, `log`.

Status is **also** exposed as the xattr `user.fetchmount.status` on every path (served from the DB by FUSE), so any tool can check it: `getfattr -n user.fetchmount.status file`.

The mount root also has `user.fetchmount.profile`: the profile's state as a whole, one of `attention` (conflicts, or the sign-in was refused), `error` (failed transfers), `paused`, `offline`, `syncing` (transfers running or changes waiting) and `synced`, most urgent first. It mirrors the tray's icon logic for one profile, and `GetProfileInfo` has it as `state`. When it changes, the root is named in the next `StatusChanged`, so file managers can badge the folder itself (issue #18).

The mount root also has `user.fetchmount.folder-icons`: the icon names to try for the folder, best first, space-separated (`internal/foldericon`): the provider's branded folder (`folder-onedrive`, `folder-gdrive`, `folder-dropbox`, or `folder-owncloud`/`folder-nextcloud` for webdav by vendor), then `folder-cloud`, then `folder-remote`. File managers pick the first their icon theme has (issue #18).

### 10.2 Status badges
Badge set: *cloud-only (stub)*, *available locally*, *pinned*, *syncing*, *pending upload (offline)*, *conflict*, *error*, *online-only document*. **Ship our own `emblem-fetchmount-*` SVGs in `hicolor` for every state and use only those names.** Standard names aren't portable: Breeze has no `emblem-default` or `emblem-synchronizing`, and Dolphin silently drew no overlay for them (S0, [report](docs/spikes/S0-desktop.md)). The tray icon has the same problem (`folder-cloud` is missing from Adwaita).

| File manager | Mechanism | Language |
|---|---|---|
| **Dolphin** (KDE) | `KOverlayIconPlugin` (KF6 KIOWidgets); emits `overlaysChanged` on `StatusChanged`. Context menu via `KAbstractFileItemActionPlugin` or a simple service-menu `.desktop`. *S0: works on a FUSE mount, with live updates. Build with `find_package(Qt6)` before `include(KDEInstallDirs)` and `KDE_INSTALL_USE_QT_SYS_PATHS=ON`, or the plugin is installed where Qt never looks.* | C++/Qt6 (~300 LoC) |
| **GNOME Files** (Nautilus) | `nautilus-python`: `InfoProvider.update_file_info` → `add_emblem`, `MenuProvider` for actions; calls `invalidate_extension_info` on change. *S0: confirmed on Nautilus 49 / nautilus-python 4.1 over FUSE: badges show in grid and list view, update live, and menu items work.* | Python |
| **Nemo** / **Caja** | Same structure via `nemo-python` / `caja-python`. Shared code with the Nautilus extension. | Python |
| **Thunar**, others | Generic fallback: set gvfs `metadata::emblems` per file (supported by Thunar and other GIO-based file managers). Best-effort. | via daemon |

*As built (M3a, Dolphin):* `desktop/dolphin` builds two KF6 plugins. The overlay plugin reads the xattr, finds fetchmount mounts in `/proc/self/mountinfo` (fstype `fuse.fetchmount`, source `fetchmount:<profile>`), and repaints the files named by `StatusChanged` from any profile's daemon. The context menu plugin offers *Download Now* on cloud-only files, folders and files in error, and a *Resolve Conflict* submenu (Keep Mine / Keep Theirs / Keep Both, or Keep It / Delete It) on a file in conflict. Both log to the `fetchmount.dolphin` category (debug, off by default), which the VM scenarios assert on.

*As built (M3b, GNOME Files, Nemo, Caja):* `desktop/gtkfm/fetchmount_fm.py` is the shared core, installed in `/usr/share/fetchmount/fm`; `nautilus/`, `nemo/` and `caja/fetchmount.py` are thin wrappers for each one's python-extension directory (`get_file_items` takes a window in Nemo and Caja only). As in the Dolphin plugins: emblems from the xattr, mounts from `/proc/self/mountinfo`, repaints (`invalidate_extension_info`) on any daemon's `StatusChanged`, *Download Now* and a *Resolve Conflict* submenu; failed calls show a notification. D-Bus through GIO (`Gio.DBusConnection`), already loaded in the file manager. `FETCHMOUNT_FM_LOG=<file>` logs what it does. Unit and fake-daemon tests: `make test-fm`. Nautilus 49 draws the emblem at the icon's top-right corner and the actions just above *Properties*. Thunar's generic fallback is not built.

Context menu actions in every file manager: *Make available offline (pin)*, *Free up space*, *Download now*, *Resolve conflict…*, *View online* (where the backend supports links). An action is added to the menus (file manager and tray) only in the milestone that implements it in the daemon, never earlier as a placeholder or disabled item: pin and free arrive with M7a.

*As built (M7a):* `Pin(as, b)` and `Free(as paths, b unpin) → (t freed bytes, a(ss) kept: path, reason)`, so callers can say which files were kept and why (reasons `changed`, `open`, `pinned`, `local-only`, `recent`). The status `pinned` (a downloaded file under a pin; precedence after pending-upload, before local) has `emblem-fetchmount-pinned`, a filled green disc that inverts *local*'s ring. Folders keep the `dir` status; a pinned folder shows the same emblem through the new `user.fetchmount.pinned` xattr ("1"/"0", the effective pin), which also drives the menus' check state. Menus in Dolphin, GNOME Files, Nemo and Caja: *Always Keep on This Device* on anything that isn't local-only or in conflict (checked when every selected item is pinned; choosing it then unpins; GTK file managers have no checkable items, so the label gets "✓ ") and *Free Up Space* on downloaded files, pinned files and folders. Kept files are reported in a notification (GTK) or Dolphin's error line.

### 10.3 Tray / notifier (`fetchmount-tray`)
- A StatusNotifierItem (native in KDE; needs the AppIndicator extension in GNOME, so notifications must still work without it).
  - S0 findings: Fedora ships the GNOME AppIndicator extension **disabled** (Ubuntu enables it). With it enabled, left-click opens the menu and `Activate` never reaches the app, so **every tray action must be in the menu**. If `QSystemTrayIcon.isSystemTrayAvailable()` is false, show a one-time notification that suggests the extension.
- Notifications (§9): both desktops support `actions` and the `default` action. GNOME shows the buttons **only on hover** or when expanded, so the body text and `default` (open the conflict view) have to carry the message. After handling an action, the daemon calls `CloseNotification`, because Plasma keeps `resident` notifications on screen.
- Shows per-profile status (synced / syncing N / offline / conflicts), pause/resume, recent activity, and the conflict list.
- Implementation: Qt6 (PySide6 or C++) for good rendering on KDE and GNOME. The Go daemon has no GUI dependencies.
- *As built (M3a):* PySide6 widgets, with D-Bus through `dbus-python` on a GLib main loop, because PySide6's QtDBus can't unpack the API's structs and dictionaries. The icon shows the worst state across profiles (attention for conflicts, then error, offline, paused, syncing, idle). The menu has a status line per profile, Open Folder, Sync Now (hidden while paused or offline), Pause/Resume Syncing, *Resolve Conflicts (N)…*, Recent Activity (the last 10 transfers; each shows its file in the file manager) and Quit. A left click opens the conflict view if there are conflicts, otherwise the folder. The conflict view lists every profile's conflicts with Open Theirs, Open Mine, Compare (`FETCHMOUNT_DIFF`, else meld, kompare, kdiff3 or diffuse) and the resolve choices. The tray owns `org.fetchmount.Tray` (one instance) with `ShowConflicts()`, which a notification's default action calls; without the tray it falls back to the file manager. A conflict notification is closed when the conflict is resolved anywhere, and when the daemon stops. Installed by `make install` with an XDG autostart entry.
- *As built (M3b, GNOME):* unchanged code works with the AppIndicator extension (icon in the top bar, menu, conflict view). The conflict window now grows to fit its rows, which were wider than it with GNOME's font.

### 10.4 Terminal experience (N3)
- Ordinary tools work unchanged: `vim stub.txt` hydrates on the first read. `cp`, `rsync`, `grep -r` also work. A plain `grep -r` **hydrates everything it reads**, so the CLI offers `fetchmount grep`-style helpers or `--local-only` guidance.
- `fetchmount status [path…]` (like `git status`), `fetchmount ls -l` (with a state column), `fetchmount pin|free|hydrate|conflicts|resolve|log|pause`.
- *As built (M7a):* `fetchmount pin|unpin <path>…` and `fetchmount free [--unpin] <path>…`. `free` prints what it freed and, on stderr, each file it kept and why, and exits 1 if it kept any. `fetchmount info` shows `local size`, `pinned size`, `max size`, `min free` and any `space warning`.
- Set-up (M5): `fetchmount remote add|list|show|edit|reconnect|rename|delete|import|authorize|types`, `fetchmount init`, `fetchmount start|stop|restart`, `fetchmount profile list|remove` ([docs/remotes.md](docs/remotes.md)).
- Optional: a prompt segment and a shell completion script.

---

## 11. Backends via rclone

- **Import rclone as a Go library**: `github.com/rclone/rclone/fs` plus `backend/all` (or a curated subset to keep the binary smaller). *As built (M4):* `backend/all`; see §14. This gives each backend's auth, chunked/resumable uploads, rate limiting, retries and encoding.
- **Configuration**: profiles refer to remotes by name (`remote = "onedrive:Documents"`). Until M5 that was rclone's own config file (`$RCLONE_CONFIG`, else `~/.config/rclone/rclone.conf`). *As built (M5):* fetchmount keeps its own rclone-format file, `~/.config/fetchmount/remotes.conf`, or `$FETCHMOUNT_REMOTES` when set (`--rclone-config` overrides both), managed with `fetchmount remote …`. rclone's `fs/config` code is used as a library, so the `rclone` program isn't needed. `fetchmount remote import` copies existing rclone remotes. The M6 GUI uses the same code (`internal/remotecfg`). See §14, M5.
- **Capability detection** at start-up, per remote:
  | Capability | Used for | Fallback |
  |---|---|---|
  | `ChangeNotify` | push remote updates | polling |
  | `ListR` | fast first walk | parallel BFS |
  | Hashes (`fs.Hashes()`) | base version / verification | ETag via `fs.IDer`/`MimeTyper`, then size+mtime |
  | Stable object IDs (`fs.IDer`) | rename detection, conditional ops | path-based (rename = delete+create) |
  | Server-side move | cheap renames | copy+delete |
  | Trash | safe deletes | `.fetchmount/trash` locally only |
- **Backend notes**:
  - *Google Drive native documents* (Docs, Sheets, Slides, Drawings, Forms, …): handled as MIME-typed **link files** by default, like Google's own desktop client (§11.1).
  - *OneDrive / SharePoint*: case-insensitive. Creating `foo` when `Foo` exists returns `EEXIST`. Path/character limits are handled by rclone encoding.
  - *SMB / SFTP*: no change notifications, so use polling. Hashes on SFTP need `md5sum`/`sha1sum` on the server; otherwise use size+mtime. **Use rclone's `sftp` backend instead of sshfs.**

### 11.1 Google Drive native documents

Google-native files have no downloadable bytes; they only exist in Google's web apps. Google's own Drive client (on Windows) shows them as small `.gdoc`/`.gsheet` link files with a registered handler. fetchmount does the same on Linux: **MIME-typed link files plus a handler that opens the URL**.

*Changed after S0:* freedesktop `.desktop` link files were the original plan. They are **not used**, because Nautilus 49, `gio open` and GNOME's `xdg-open` never launch them (they open in a text editor, whatever the exec bit or `metadata::trusted`), and file managers show the filename rather than `Name=`. See the [S0 report](docs/spikes/S0-desktop.md) §3.

- **Naming:** `<title>.gdoc`, `<title>.gsheet`, `<title>.gslides`, `<title>.gdraw`, `<title>.gform` (other types: `.glink`). The extension shows the document kind.
- **MIME types and handler (shipped in the package):** a shared-mime-info XML that maps each glob to `application/x-fetchmount-gdoc`, `-gsheet`, … with `generic-icon` set to `x-office-document` / `-spreadsheet` / `-presentation` / …, plus a `NoDisplay=true` handler `fetchmount-open-link.desktop` (`Exec=fetchmount open-link %f`) registered as the default for those types. S0 confirmed this launches from Nautilus, Dolphin, `xdg-open`, `gio open` and `kioclient exec`, on FUSE and local paths, and shows the right document icon.
- **Contents:** generated by the daemon from metadata it already has, so it needs **no network** and the file always counts as downloaded and available offline:
  ```ini
  [fetchmount Link]
  Name=Quarterly Plan
  URL=https://docs.google.com/document/d/<id>/edit
  RemoteId=<id>
  ```
  `cat` shows the URL. Links made before the rename start with `[CloudFS Link]`, which `fetchmount open-link` still accepts, so copies of them outside the mount still open. `fetchmount open-link` reads `URL=` and calls `xdg-open`. (S0 tested the same content under a `[Desktop Entry]` header. The dedicated header keeps content sniffers from classifying the file as `application/x-desktop`; check this again in M7b.)
- **Size and stat:** the real size of the generated file, so there's none of rclone's "unknown size" problem. Mode is `0444`.
- **Writes:** read-only. Opening one for writing fails with `EACCES`, so these links are never uploaded over a Google Doc.
- **Structural operations follow the normal rules (§8.6):** renaming the link renames the document on Drive (the extension is removed from the new title). Moving it moves the document. **Deleting it moves the document to Drive's trash.** A remote rename or move regenerates the file.
- **Status badge:** a distinct "online-only document" emblem (§10.2).
- **Copies:** copying a link file *into* another mounted folder creates an ordinary file there; it doesn't duplicate the Google Doc. Copying one *out of* the mount gives a link that still opens wherever fetchmount is installed, and elsewhere it's a small text file that shows the URL.
- **Per-profile option** (only for Drive profiles):
  ```toml
  gdocs_mode = "link"            # default | "export" | "skip"
  gdocs_export_formats = "docx,xlsx,pptx,svg"   # used only when gdocs_mode = "export"
  ```
  With `export`, fetchmount shows read-only office-format snapshots that download on first access like any other stub. Saving over one is refused, so the user has to save it as a new file. With `skip`, native documents are hidden.

*As built (M7b):* rclone opens Drive remotes with the options `gdocs_mode` needs, set in the remote spec's connection string (`service.Registration.Options`): `skip_gdocs` for `skip`; for `link`, `export_formats = docx,xlsx,pptx,svg`, so rclone lists each document as an object of unknown size named after the export (`Plan.docx`). The remote's own settings, including the `skip_gdocs` M5's `fetchmount remote add` used to set, no longer matter. (rclone's `show_all_gdocs`, which lists documents under their plain title, was tried first: rclone then can't find one again by that name, so moves and deletes would fail.) The Drive extension implements `service.Linker`: such an object becomes a link entry named after its kind (`Plan.gdoc`, `.gsheet`, `.gslides`, `.gdraw`), whose content (the `[fetchmount Link]` text above) comes with the listing. Documents with none of those exports (Forms, Sites, …) aren't listed by rclone, so `.gform` and `.glink` aren't used. URLs are built from the file ID and the kind (`docs.google.com/document/d/<id>/edit`, …), with no extra API call; a shortcut's link opens its target. The node keeps its local name (`Plan.gdoc`), its remote name (`Plan.docx`, in `remote_name`), the end of the local name renames keep (`link_ext`) and the content (`link`); a rename to `New.gdoc` is a remote move to `New.docx`, which rclone turns into the title `New`. A link stub is "downloaded" from the database, at once after each listing and also offline, so it shows as local. Renames that drop or change the extension, or give it an ignored name, are refused with `EPERM`, as are `chmod` and renaming another file over a link; writes and truncation fail with `EACCES` (mode `0444`, and the daemon refuses even root). A link changed in the local folder while the daemon was down is restored, never uploaded. The handler is `fetchmount open-link`, which only opens `http(s)` addresses from files that start with the header. The MIME types (`desktop/links`) are subclasses of `text/plain`, so editors stay in *Open with*. *Checked:* on GNOME and Plasma, `.gdoc` files get `application/x-fetchmount-gdoc` and `fetchmount-open-link.desktop` as the default, while a copy without the extension sniffs as `text/plain` (`gio`, `file`, `kmimetypefinder`), not as a `.desktop` file. *Not built yet:* `gdocs_mode = "export"` is refused with a message for now; office-format snapshots need objects of unknown size to be supported first (#21). Status badges show a link as an ordinary downloaded file; §10.2's "online-only document" emblem isn't done (#22).

- **Alternative** if Go isn't wanted: run `rclone rcd` as a sidecar and call its HTTP RC API from Rust or Python. That's workable, but adds a process boundary, loses typed capability access, and makes streaming range reads clumsier.

---

## 12. Technology Stack

| Component | Choice | Notes |
|---|---|---|
| Daemon | **Go** | Same language as rclone; good concurrency fit |
| FUSE | `github.com/hanwen/go-fuse/v2` (`fs` package) | Supports invalidation notifications; check passthrough support |
| DB | SQLite (`modernc.org/sqlite`, pure Go) in WAL mode | Single file, crash-safe |
| IPC | D-Bus via `github.com/godbus/dbus/v5` | Standard on Linux desktops |
| CLI | Go (`cobra`), same module | |
| Tray | Qt6 (PySide6 for v1) | |
| Dolphin plugin | C++ / KF6 | Packaged separately |
| Nautilus/Nemo/Caja | Python extensions, shared core | |
| Licence | **MIT** | Chosen 2026-12-04 (#30). The linked Go modules are MIT, BSD, ISC, Apache-2.0, MPL-2.0, CC0 and one LGPL-3.0 (`cloudsoda/sddl`, from rclone's SMB backend), and the file-manager plugins load into GPL hosts: MIT is compatible with all of them. Release packages must still carry the dependencies' notices (licence texts, Apache NOTICE files) and, for the statically linked LGPL module, point to the source |
| Packaging | systemd user units; AUR PKGBUILD first (Arch), then deb/rpm; Flatpak not suitable for the daemon (FUSE + host paths) | M8 |
| Versioning and releases | `PaulTrampert/github-workflows`' `version.yml` and `check-pr-title.yml`; a manual *Release* workflow | Decided 2026-12-04 (#31). The version comes from the PR titles merged since the last `v*` tag: `(PATCH)` by default, `(MINOR)`/`(MAJOR)` where a title has them, one step per release; branch builds are `X.Y.Z-<branch>-<n>`, which each package format maps to its own. Alpha is `0.0.x` from `0.0.1`, with only `(PATCH)` titles allowed (the title check's settings); beta starts at `0.1.0` with one `(MINOR)` PR, after which breaking changes are `(MINOR)`; stable starts at `1.0.0` with one `(MAJOR)` PR. Every PR and push to `main` builds and packages as artifacts only. Releases are made by running the *Release* workflow on `main`, after the VM suites passed against it: it rebuilds through `ci.yml`, tags `v<version>` and attaches every file of the run's `release-*` artifacts (rules at the top of `ci.yml`). No release is a pre-release, because `/releases/latest` skips them and the pacman repository is served from `/releases/latest/download` |

---

## 13. Testing Strategy

- **Unit**: state machine transitions, outbox merging, conflict detection matrix, ignore-glob matching.
- **Integration (no cloud needed)**: rclone `local` and `memory` backends as the remote, plus a **fault-injection `fs.Fs` wrapper** (latency, hangs, errors, partitions, out-of-band remote mutation) for testing offline and conflict behaviour.
- **POSIX conformance**: `pjdfstest` and a subset of `xfstests generic/` against the mount. Known exclusions (hard links, ownership) are documented.
- **Real-world application scripts**: vim, neovim, nano, emacs, gedit, Kate, LibreOffice saves; `git clone` into the mount; `rsync`; `tar x`; large file copy; mmap readers.
- **Latency SLO tests for R8**: with a hung backend, check the p99 for metadata ops and hydrated-file I/O.
- **Backend smoke tests** (manual or nightly) against real OneDrive, Google Drive, an SMB container (Samba) and an SFTP container.
- **Crash tests**: kill -9 the daemon during hydration, upload and rename, then restart and verify no loss or duplication.
- **Desktop integration**: run in VMs, never on the developer's own session (§13.1).

### 13.1 Desktop test VMs

The badges, context menus, tray, notifications and Google-doc link files depend on the desktop environment, so they are tested in **Vagrant + VirtualBox** VMs with one VM per desktop. That keeps the host session clean and covers GNOME and KDE the same way.

- **Location:** `test/desktop/Vagrantfile`, a multi-machine file:
  - `fedora-gnome`: Fedora gets new GNOME (and Nautilus) releases first, which is where the emblem risk is (§15.4).
  - `plasma`: Fedora + `@kde-desktop-environment` (Plasma 6), for Dolphin and the KF6 overlay plugin. (KDE Neon/Arch have no maintained VirtualBox Vagrant box; Fedora gets new Plasma releases just as fast.)
  - Both use `bento/fedora-43`. Its Guest Additions don't load on the Fedora 43 kernel, so the synced folder uses rsync (`vagrant rsync <vm>`).
  - Later, if needed: a lighter VM for Nemo/Caja.
- **Provisioning:** installs `fetchmountd`/`fetchmount` from a build directory shared from the host, the file manager plugins, the tray app, a test remote (rclone `local` on a shared folder, or the Samba/SFTP containers) and the automation tools below. Logs in automatically to a graphical session. If the community base boxes for current GNOME/Plasma aren't good enough, we build our own (Packer or a provisioning script).
- **Wayland and X11:** both desktops default to Wayland, so that is the main target. X11 sessions are tested too where the distro still ships them.
- **Driving the desktop:** scenario scripts run in the guest over `vagrant ssh`:
  - **Input:** `ydotool` (Wayland) / `xdotool` (X11), or `VBoxManage controlvm <vm> keyboardputstring` from outside the guest when the compositor blocks in-guest input. ydotool's absolute move only resets to (0,0), so clicks reset and then move relatively. That needs flat pointer acceleration and GNOME hot corners turned off, and panel menus have to be driven by keyboard (S0 report, "Test-harness lessons").
  - **Assertions:** D-Bus signals and plugin logs where available (S0 used these for deterministic pass/fail); otherwise AT-SPI (`dogtail`/`pyatspi`) wherever possible, e.g. "this file's item has emblem X", "context menu has *Free up space*", "a notification with these actions appeared". These are repeatable regression tests.
  - **Screenshots:** `VBoxManage controlvm <vm> screenshotpng` from the host captures exactly what's on screen whatever the compositor allows. They're used for things AT-SPI can't see (is the overlay actually drawn?) and are kept as artefacts.
- **Scenario example:** mount → screenshot of stubs with cloud-only badges → `cat` a stub → wait for `StatusChanged` → check the badge is now "available locally" → make a remote change to a dirty file → check the conflict notification and the tray's warning state.
- **Output:** pass/fail per scenario plus a folder of screenshots per VM. A person reviews the screenshots for anything that needs judgment (theme fit, HiDPI scaling, whether it looks right for the platform) rather than clicking through by hand.
- *As built (M3a, `plasma`):* `provision/fetchmount.sh` installs the host's build (`make install`, `make install-dolphin`), and the remote is SFTP to a local user `remote` on the same VM, so `scenario/offline.sh` can cut it off with nftables without touching the session's network. `scenario/plasma.sh` checks the exit criteria with pass/fail output: badges and their live repaints (from the plugin log), browsing and opening the context menu downloading nothing, Download Now, remote additions and deletions showing up, the tray's icon and menu (driven over StatusNotifierItem and dbusmenu, as the panel does), Pause/Resume, offline, and a conflict resolved from the tray's conflict view (AT-SPI). Qt apps need `QT_LINUX_ACCESSIBILITY_ALWAYS_ON=1` to appear on the accessibility bus, and `QT_FORCE_STDERR_LOGGING=1` or Fedora's Qt logs to the journal. AT-SPI coordinates are window-relative on Wayland and popup menus aren't exposed, so Dolphin items are selected through AT-SPI and menus opened with the Menu key. `record.sh` records demos for PRs from back-to-back VirtualBox screenshots (its own recording garbles changing regions on VirtualBox 7.2), with `scenario/demo/` driving a pointer that glides.
- *As built (M3b, `fedora-gnome`):* `scenario/gnome.sh` checks the M3b exit criteria with the same checks as `plasma.sh`, plus browsing Documents (content sniffing) downloading nothing, the LocalSearch exclusion, the conflict copy appearing and the conflict submenu. Nautilus items are `table cell`s on the accessibility bus; its popover menu items have no names, so the menu is checked from the extension's log and driven with Shift+F10 and the arrow keys. The AppIndicator extension lists items as `<name>@<path>`. Provisioning runs as root without the vagrant user's `XDG_RUNTIME_DIR` (dconf otherwise left a root-owned `/run/user/1000/dconf`), and sets `MUTTER_DEBUG_DISABLE_HW_CURSORS=1` in `environment.d` so screenshots show the pointer. Nemo and Caja are installed too and were checked by hand (badges, repaints), not by a scenario.
- **Not covered by VMs:** real OneDrive/Google Drive accounts (§13 backend smoke tests) need a one-off interactive OAuth login to a test account.

---

## 14. Roadmap

| Milestone | Scope | Exit criteria |
|---|---|---|
| **S0: Desktop spike** (alongside M0) ✅ done 2026-12-01, [report](docs/spikes/S0-desktop.md) | Bring up the §13.1 VMs. In a throwaway FUSE mount (or `rclone mount`), check: Nautilus emblems through `nautilus-python` on the current GNOME; a minimal Dolphin `KOverlayIconPlugin`; whether Nautilus and Dolphin launch `.desktop` link files from inside a FUSE mount, and what's needed if not (gvfs `metadata::trusted`, exec bit); freedesktop notification actions on both desktops; SNI tray availability on GNOME. | A short written report with screenshots. Any finding that changes §10.2 or §11.1 is put into the plan before M3/M4 starts |
| **M0: Read-only prototype** ✅ done 2026-12-01, e2e: [test/e2e](test/e2e/README.md) | Config, DB, first-walk stubs, FUSE metadata from DB, whole-file hydration on read, `local` + `sftp` backends. *As built:* content is kept in a node-ID cache under the state dir (the shadowed-dir store is M1). The first walk is a parallel BFS over `List` (no `ListR` yet). Until M1's connectivity monitor exists, an offline stub read fails after `hydrate_timeout` (default 30 s) rather than immediately. | `vim`/`cat`/`xdg-open` on a stub opens the real content; `ls -R` works with the network unplugged |
| **M1: Writes & offline** ✅ done 2026-12-01, e2e: [test/e2e](test/e2e/README.md) | Writes, debounce, outbox, structural ops, editor save patterns, ignore list, connectivity monitor (all failure modes in §8.9), crash recovery, shadowed-dir backing store. *As built:* conflict detection is M2, so for now an upload replaces whatever the remote has. Uploads go through a reflinked or copied snapshot and use `Update` on existing objects (keeping their identity). Deletes made in the plain directory while the daemon is down aren't sent to the remote: the files come back as stubs (a missing file can't be told apart from one never created); edits and new files are. `utimes` and `chmod` are local only. `RENAME_EXCHANGE` and hard links are refused. `.fetchmount` is reserved at the root. | Edit offline → reconnect → changes appear on the remote; kill -9 safety tests pass; offline stub reads fail immediately in every §8.9 failure mode |
| **M2: Remote changes & conflicts** ✅ done 2026-12-01, e2e: [test/e2e](test/e2e/README.md) | ChangeNotify + polling, re-download of CLEAN files, conflict detection and keep-both, D-Bus API, notifications, `fetchmount` CLI. *As built:* see §8.7 and §9. Changed downloaded files keep their old content until the new version is downloaded, then are swapped atomically and the kernel's page cache is dropped. The D-Bus API has `GetStatus`, `Hydrate`, `ListConflicts`, `Resolve`, `Refresh` and `GetProfileInfo` plus the three signals; `Free`, `Pin` and `Pause` come with M3a/M7 (originally planned as M4). The bus name is `org.fetchmount.Daemon.<profile>` (one daemon per profile). New CLI commands: `conflicts`, `resolve`, `refresh`, `hydrate`, `info`. Without a session bus the daemon runs the same, without notifications. The e2e's second machine is another `fetchmountd` on the server VM. | Concurrent edit on two machines raises a notification and loses no data |
| **M3a: Desktop integration, shared + KDE** ✅ done 2026-12-02, scenario: `test/desktop/scenario/plasma.sh` | The parts both desktops use: our own `emblem-fetchmount-*` icon set (§10.2), the `fetchmount-tray` app (§10.3, including its GNOME behaviour: the AppIndicator check and every action in the menu), and any daemon/D-Bus additions they need. KDE: the Dolphin overlay plugin and context menu actions, Baloo indexer protection, and `plasma` VM scenarios (§13.1). *As built:* see §8.3, §10.1–10.3 and §13.1. Pause was implemented here (daemon, D-Bus, CLI, tray). The daemon gained `syncing` and `error` statuses, an activity log, the no-hydrate list and Baloo exclusion. | Badges update live in Dolphin; the tray shows status and conflicts on Plasma |
| **M3b: Desktop integration, GNOME** ✅ done 2026-12-02, scenario: `test/desktop/scenario/gnome.sh` | Nautilus extension (`nautilus-python`) with a shared core for Nemo/Caja, context menu actions, LocalSearch/Tracker indexer protection, `fedora-gnome` VM scenarios. Reuses M3a's icons, tray and daemon API. Nautilus watches folders with inotify too, so remote changes need a way to make it list a folder again (M3a uses KIO's KDirNotify for Dolphin). *As built:* see §8.3, §10.1–10.3 and §13.1. The mount raises real inotify events for remote changes, read-only `O_NOATIME` opens never download, and the extension core is shared by Nautilus, Nemo and Caja. | Badges update live in GNOME Files; the tray works on GNOME with the AppIndicator extension |
| **M4: All rclone backends** ✅ done 2026-12-03, e2e: [test/e2e](test/e2e/README.md) (`sftp`, `webdav`), cloud check: `test/e2e/cloud.sh` (OneDrive, Google Drive) | Compile in every rclone backend (`backend/all`) so any remote with a config section works, with no backend-specific code in fetchmount. The daemon writes refreshed OAuth tokens back to the rclone config file. Generic hardening wherever backends differ from `sftp`: missing hashes, coarse or no modtime precision, no `Move`/`DirMove`, case-insensitive names, objects of unknown size (Google Docs are left to M7: until then, Drive remotes need `skip_gdocs = true`). Check binary size and start-up time with every backend linked; trim to a curated set only if either is a real problem. e2e: another protocol backend on the VM (e.g. SMB or WebDAV) next to `sftp`, plus a manual run against a scratch folder on a real OneDrive and Google Drive. *As built:* `backend/all` is linked in. Each binary is 80 MB stripped (`make build` now strips; 116 MB with symbols, 31 MB with only `local` + `sftp`), and `fetchmount --help` starts in 15 ms instead of 6, so there is no curated subset. rclone saves refreshed OAuth tokens in the config file itself (it re-reads the file before each write and replaces it atomically), so nothing was needed for that. How a backend differs from POSIX comes from rclone's features as `remote.Traits`, stored in the DB (`remote_traits`) so it is known before the daemon connects. *Case-insensitive remotes:* creating, or renaming to, a name that differs only in case from another entry in the folder fails with `EEXIST` (names on the ignore list are exempt, since they never reach the remote); a change of case is an ordinary rename, and a remote move never deletes "the destination" when it is the source in another case (it goes through a temporary name if the backend can only copy). *Bucket-based remotes* (no empty directories, no `DirMove`): a directory with no files on the remote below it is kept when listings don't show it, and directories are moved one entry at a time (a move interrupted half way is finished when the outbox retries it). Objects of unknown size are left out of listings until M7. The e2e suite runs once per protocol: SFTP and WebDAV (`test/e2e/davserver`, a plain `x/net/webdav` server: no hashes, and the server sets modification times itself); the second machine stays on SFTP, so the conflict tests run across the two protocols. Real clouds are checked by hand with `test/e2e/cloud.sh` (in the e2e client VM, against remotes set up there). *Known limit, found with it:* OneDrive's change feed doesn't say where a deleted item was, so rclone drops the notification. A delete (or the old name of a move) made in the cloud arrives only when something else in that folder changes, or with the full listing (`full_reconcile_interval`, 24 h). Nothing is lost: a local edit of such a file becomes a remote-deleted conflict and is uploaded again. M7 fixes it by tracking the change feed by item ID. | A remote created with `rclone config` of any backend type works as a profile; the e2e suite passes on at least two protocol backends |
| **M5: Terminal setup** ✅ done 2026-12-03, e2e: [test/e2e](test/e2e/README.md) (`setup`, `profile-remove`), docs: [docs/remotes.md](docs/remotes.md) | `fetchmount remote add\|list\|show\|edit\|rename\|delete`, built on rclone's own config code (`fs/config`), so no `rclone` program is needed: an interactive wizard (rclone's question flow) and a non-interactive form (`fetchmount remote add NAME TYPE key=value…`), with OAuth through rclone's local browser flow and a headless option. fetchmount keeps its **own rclone config file**, `~/.config/fetchmount/remotes.conf` by default, or `$FETCHMOUNT_REMOTES` when set; `--rclone-config` still overrides both. `fetchmount remote import [--from FILE]` copies remotes from an existing `rclone.conf` (default: rclone's own default path). `fetchmount init` offers to create the remote if it doesn't exist. Matching `fetchmount profile list\|remove` (stop the unit, keep or delete local data). *Google Drive client ID (decided 2026-12-03):* bring your own. rclone's shared client ID is being retired during 2026 (found in M4), and a fetchmount-wide one would need Google's verification for the restricted `drive` scope, which includes a yearly paid security assessment (CASA); unverified, it would show every user the "unverified app" warning and share one cap of about 100 users. (`drive.file`, which needs no verification, only sees files the app created or opened, so it can't sync.) So `fetchmount remote add` asks for `client_id` and `client_secret` for Drive, and the docs give the steps: a Google Cloud project with the Drive API enabled, an External consent screen, a *Desktop app* OAuth client, and *Publish app* (in Testing, refresh tokens expire after 7 days, which a sync daemon can't live with). The user's own unverified app shows the warning only to them. A built-in client ID can come later if the project is ever verified. *As built:* see [docs/remotes.md](docs/remotes.md). `internal/remotecfg` drives rclone's configuration state machine through its non-interactive "continue" API (the one rclone's rc uses), one question at a time, through an `Asker`; the CLI's is a terminal prompter in rclone's style (numbered choices, yes/no, passwords without echo, typed twice), and M6 can plug in its own. Commands: `fetchmount remote add|list|show|edit|reconnect|rename|delete|import|authorize|types`, `fetchmount start|stop|restart` and `fetchmount profile list|remove`. Beyond the plan: `reconnect` (a new sign-in, for a revoked or expired token), `authorize` (the headless option: rclone's "run `rclone authorize`" text is reworded to `fetchmount remote authorize`, and the two give interchangeable results), and `types` (a type's settings, for the non-interactive form). *Non-interactive form:* the settings given also answer questions of the same name, including rclone's `config_*` ones (`config_is_local=false`), and only what they leave open is asked; without a terminal, answers are read line by line, and a question with no answer fails, naming the key to give. An `add` that fails or is interrupted (Ctrl-C included) removes the remote again. `edit NAME key=value…` only sets those values (rclone's `config update` would run the OAuth step again); `edit NAME` asks everything again, with the current values as defaults. Unknown keys are refused (a typo would otherwise be saved and ignored). *OAuth client IDs:* rclone's "use the shared client ID anyway?" question is always answered no, so every backend that asks it (Drive, Google Photos) goes on to ask for the user's own. For Drive, `client_id` and `client_secret` are required, with a pointer to the steps, and `skip_gdocs = true` is set unless given (until M7's link files). *The file:* created owner-only, in an owner-only directory, by the first command that writes it; listing doesn't create it. It is never encrypted: the daemon starts unattended. `import` decrypts an encrypted rclone config with rclone's code (asking for the password, or `$RCLONE_CONFIG_PASS`) and clears the key afterwards, so fetchmount's own file isn't saved with it. `show` hides passwords, tokens, secrets and keys, but not hosts and user names (rclone marks those sensitive for bug reports). A remote a profile uses can't be renamed or deleted (the profile's database records the remote spec). *Upgrading:* there is no automatic migration. A profile whose remote isn't in the new file makes `fetchmountd` fail at start-up with the commands to fix it (`fetchmount remote import NAME`), instead of looking offline forever; remotes defined in the environment (`RCLONE_CONFIG_<NAME>_TYPE`) and on-the-fly `:backend,…:` specs pass. *`profile remove`* refuses while changes haven't been sent to the remote (changed files and queued operations; `--force` overrides), checking again after the daemon stops; it disables and stops `fetchmountd@<profile>`, waits for the unmount, removes the profile's table from `config.toml` (comments and other profiles untouched) and its state directory. The local folder keeps every downloaded file as a plain file; stubs, folders that held only stubs, and `.fetchmount` are removed, and files in the local trash (deleted on the remote within 7 days) are moved to `.fetchmount-trash`. `--delete-files` deletes the folder instead, after asking (`--yes`). e2e: the `setup` phase creates the `srv` and `dav` remotes with `fetchmount remote add`, as does the second machine, and a new `profile-remove` phase removes a running profile through its real unit; the desktop VMs set up their remote with the CLI too, and `cloud.sh` imports the hand-made cloud remotes. *systemd (added at the user's request, after the OneDrive check: the unit's name was easy to get wrong, and nothing said whether the daemon came up):* `internal/units` drives the `fetchmountd@<profile>` user units through the systemd user manager's D-Bus API (go-systemd), not `systemctl`, so each start or stop job's result is known; M6's settings window uses the same package. `fetchmount init` now enables and starts the profile and returns once it is mounted (the unit is `Type=notify`; `--no-start` skips it). `fetchmount start|stop|restart [profile]` take the profile the way the other commands do (named, the folder you are in, or the only one): `start` also enables at login and `stop` also disables, so a stopped profile stays stopped (`pause` is for keeping the folder working without syncing). A start or stop that fails shows the end of the daemon's journal. `profile list` shows the unit's state (running, starting, restarting after a failure, failed, stopped) and whether it starts at login; without systemd it falls back to the mount. A command that finds the daemon not answering says why: failed, with its last log lines, or stopped, with `fetchmount start`. `remote edit` and `reconnect` offer to restart the running profiles that use the remote (without a terminal they print `fetchmount restart` instead). `profile remove` stops the unit through the same package, and clears a dead mount (one nothing serves, `ENOTCONN`) left by a daemon that died, which it used to give up on. Without a systemd user manager, every command says to run `fetchmountd <profile>` by hand. *Known limits:* `$FETCHMOUNT_REMOTES` must be set for the systemd user manager as well (`~/.config/environment.d/`); Baloo/LocalSearch exclusions of a removed profile's folder stay; after `import`, rclone and fetchmount hold copies of the same sign-in, which services that cancel a token when it is renewed (Box) don't allow: one copy then needs `reconnect`. *OneDrive via the browser* was checked by hand in the e2e client VM, with the headless path (`fetchmount remote authorize` on the host, the result pasted into the VM): `fetchmount init` and `systemctl --user enable --now` gave a working mount, and a file written there reached OneDrive and was deleted from it. *Found with it:* after its first upload, a OneDrive daemon died at once on `systemctl stop` (exit status 143) and left a dead mount. Several backends' uploads (OneDrive, S3, B2, Box, Swift, …) register clean-up functions with rclone's `atexit` package, and the first registration installs rclone's own SIGINT/SIGTERM handler, which exits the process. `fetchmountd` now turns that handler off at start-up (`remote.KeepSignals`), so its own shutdown, which unmounts, runs; an interrupted upload still cleans up its upload session when it returns its error. SFTP and WebDAV never register, which is why the e2e suite didn't show it; a unit test sends SIGTERM after a registration. | On a machine without `rclone` installed: `fetchmount remote add` (SFTP with a key, and OneDrive via the browser) followed by `fetchmount init` and `systemctl --user enable --now fetchmountd@<profile>` gives a working mount |
| **M6: GUI setup** ✅ done 2026-12-03, scenario: `test/desktop/scenario/window.sh`, docs: [docs/remotes.md](docs/remotes.md) | A main window (the app) that lists the profiles and lets the user add, edit and remove them, with any problem a profile has shown next to it. Remote types in scope: those configured by entering a host, user and password or key file (`sftp`, `smb`, `webdav`, `ftp`), plus OneDrive and Google Drive through the browser OAuth flow. Other OAuth backends whose rclone setup is only the token step (Dropbox, Box, pCloud, …) are added if they turn out to work unchanged; anything else is left to the CLI. Google Drive needs the user's own OAuth client ID, as in M5; the GUI asks for it and links to the same steps. *Decided (2026-12-03):* **One app, one instance.** The main window lives in the tray process (PySide6, Qt Widgets, like the tray: it takes Breeze and the colour scheme on Plasma, the primary target, and follows the system theme on GNOME; Kirigami was not chosen, since it adds QML to PySide6 and looks foreign on GNOME). It opens from the tray's left click (which used to open the conflicts or the folder), from a new *Open fetchmount* menu item (GNOME's AppIndicator never delivers the click), and from an app launcher entry, which calls `org.fetchmount.Tray.ShowWindow()` or starts the tray with the window shown. **The window** has one row per profile: provider, account or server, remote path, local folder and state. Problems show in the row with the action that fixes them: needs sign-in (*Sign in again*), daemon failed (*Start*, *Show log*), stopped (*Start*), offline, conflicts (*Resolve*, the existing conflict view) and transfer errors. **Adding** goes: choose a provider → server, where the provider has one (Nextcloud and ownCloud are `webdav` with `vendor` set and a URL; OneDrive's region; host and port) → authenticate (the OAuth browser flow with a waiting state and Cancel, or user and password or key file) → whatever rclone still asks after authenticating, shown by a generic question page (OneDrive's drive choice) → remote folder (browsing the remote) → local folder (default `~/Cloud/<Name>`) → the profile is started and mounted. The first page lists providers, not rclone types. **Remotes are hidden.** A profile made in the GUI gets its own remote, named after it, which is deleted with the profile. A remote shared by several profiles (made with the CLI) is edited for all of them, with a warning. **Editing** covers the connection (server, credentials, *Sign in again*), start/stop, start at login and pause. The remote path is not editable (the profile's database is bound to it: add another profile instead). The local folder is not editable for now: it is the backing store, so changing it means moving the downloaded files (deferred, not rejected; a same-filesystem `fetchmount profile move` is the likely form). **Removing** is `profile remove`: the GUI shows unsent changes and asks before removing anyway, and offers keep or delete the local files. **How the GUI reaches Go:** the `fetchmount` CLI, not a new service, since a profile being set up has no daemon to talk to. `fetchmount remote add|edit|reconnect --json` writes each `remotecfg.Question` as a JSON line and reads the answers from stdin (cancelling kills the process; `add` already removes a half-made remote). New or JSON forms for the rest: `remote ls REMOTE:path` (the folder picker), `profile list`, `start|stop`. Running profiles are read over D-Bus, as the tray does now. **Credential problems** are detected in the daemon (in scope for M6): an authentication failure (OAuth `invalid_grant`, a 401/403 the backend can't recover from) becomes its own *needs sign-in* state rather than offline, reported by `GetProfileInfo` and a signal, with no endless retry against a dead token; the tray, the CLI and the main window show it. **Packaging** moved to M8. *As built:* **Needs sign-in.** `internal/conn` has a fourth state, `auth` (*needs sign-in*), entered when a probe fails with an authentication error. rclone flattens those into strings, so `remote.IsAuthError` matches the ones each backend produces: oauthutil's "rclone config reconnect" advice, OAuth token errors 400/401, `ssh: unable to authenticate`, SMB's logon failure, HTTP 401, FTP 530. While in it the daemon behaves as offline (files already downloaded open, changes wait), but probes only every 5 minutes, and auth errors count against neither an upload's attempts nor a file's download failures. A refused 403 is not treated as sign-in: services use it for permissions and quotas too. `GetProfileInfo` reports `connectivity: auth` and `auth_error`. The daemon raises a resident notification, *Sign in to <profile> again*, whose action opens the window on that profile (`org.fetchmount.Tray.ShowWindow`), and closes it once a probe succeeds. `fetchmount info` and `profile list` say *needs sign-in* and name the command that fixes it; the tray shows the attention icon and a *Sign In Again…* item. **The CLI for the app.** `profile list --json` (one row per profile: unit state, at login, local and remote, the remote's type, vendor, host or URL and user, other profiles sharing the remote, pending changes and the daemon's info when running), `remote list|show --json`, `remote ls REMOTE:PATH [--dirs] [--json]` (the folder picker), and `enable|disable [profile]` (at login only; `start`/`stop` already set both). `remote add|edit|reconnect --json` hold a conversation over stdin and stdout: the first stdin line is `{"settings":{…}}`, so passwords never reach argv (other users can read `/proc/*/cmdline`); then one JSON line per question, notice, browser sign-in (`oauthutil.OpenURL` is wrapped to report the URL as well as open it) and the final `done` or `error`; answers come back as `{"answer":"…"}` lines and are checked as the terminal's are, so a bad one is asked again with the error. End of stdin cancels. `reconnect` takes only `config_*` answers. **The app.** The window is in the tray's process (`fetchmount-tray --show`, or `org.fetchmount.Tray.ShowWindow` on the running one; a D-Bus activation file starts the tray if it isn't running, so the launcher and the notification work either way). Autostart runs the tray without the window. The tray menu starts with *Open fetchmount…*; on Plasma a left click opens the window too. The window polls `profile list --json` every 5 s while shown and live state comes over D-Bus, as in the tray. Each row has an *Open Folder* button and a menu (Sync Now, Pause/Resume, Start/Stop, Start at Login, Show Log, Sign In Again…, Edit Connection…, Remove…); problems are part of the row (changed at the user's review, from banners under it): the folder's icon carries an emblem for the most urgent one (the file manager's error and conflict emblems), each is a line under the status in the theme's negative or neutral colour, and its action (*Sign In Again…*, *Start*, *Resolve Conflicts…*, *Show Activity*) is a button beside *Open Folder*. *Resolve Conflicts…* opens the conflict window on that folder's conflicts only; from the tray it still shows every folder's. Dialogs are window-modal but don't block the event loop, and every CLI process outlives the dialog that started it (a closed dialog no longer hears from it). **Adding:** eight providers, OneDrive (with its national clouds), Google Drive (asks for the user's client ID and secret, linking to the steps), Nextcloud and ownCloud (`webdav` with the vendor and the WebDAV URL built from the server and user), WebDAV, SFTP, SMB and FTP. Dropbox, Box and pCloud were not added: nobody has tried them against a real account yet, and anything else stays with the CLI, which the first page says. No service logos are shipped (trademarks; the licence isn't chosen): generic theme icons. The remote is created as soon as sign-in is done, under a free name made from the provider's (`OneDrive`, `OneDrive-2`, …) and marked with rclone's `description` option (*Set up by the fetchmount app*); listing its top folder checks the sign-in, and if that fails the remote is deleted again and the sign-in page shows the error. Cancel or closing deletes it too. On the last page the folder's name (default the provider's) and local folder (default `~/Cloud/<Name>`, which must be new or empty) are set; *Add Folder* renames the remote to the folder's name when free, then runs `fetchmount init`, which starts the daemon. **Editing** shows the provider's fields filled in from `remote show --json`; passwords show as *(unchanged)*, and only fields that differ are sent, then the running profiles that use the remote are restarted. *Sign In Again…* runs `remote reconnect --json` for OAuth, and opens the connection with the password focused for the others; saving it unchanged still restarts (the problem was fixed on the server side, say), instead of waiting minutes for the daemon's next try. Remotes the app doesn't know the provider of (S3, made with the CLI) have no *Edit Connection…*. **Removing** asks keep or delete the local files, warns about unsent changes (*Remove Anyway* adds `--force`), runs `profile remove`, then deletes the remote if the app made it and no other profile uses it. *Tests:* the window and every dialog run offscreen against a fake `fetchmount` (`desktop/tray/tests/fake_fetchmount.py`) that records its calls; a VM scenario (`test/desktop/scenario/window.sh`, both desktops) adds an SFTP folder through the window over AT-SPI, checks that it mounts, revokes the key to get *needs sign-in* and fixes it from the window, then removes the folder. The scenario passes on Plasma and GNOME (Wayland both). *Found with it:* Wayland only opens a menu for a window that has just had input, so the scenario presses Shift before opening the row's menu and chooses *Remove…* with the keyboard (Qt doesn't put an open menu on the accessibility bus); Qt trees count their hidden header in AT-SPI's child indexes, so `atspi.py select` selects a cell's row through the Table interface; rclone keeps SFTP connections open, so a revoked key only shows once they are dropped. In the VMs, long-lived GLib 2.86 processes (gnome-shell, xdg-desktop-portal-gtk, ibus-extension-gtk3, setroubleshoot's applet) leak a pidfd per D-Bus client and spin at 100% CPU once they reach 1024 files, which the scenarios' hundreds of short-lived clients bring about within a session; `apps.sh` restarts the helpers and reports the rest, and the Plasma image's setroubleshoot applet is no longer started. *OneDrive through the window* was checked by hand in the Plasma VM (the scenarios can't: it needs a real account): the add dialog's browser sign-in, then the folder mounted and synced. *Found with it:* the KDE package group brings no web browser, so the sign-in link opened in KWrite; the Plasma image now installs Firefox. | A user who never opens a terminal, with fetchmount installed by `make install`, adds a OneDrive profile and an SFTP profile from the GUI, and both mount and sync. A revoked sign-in shows as *needs sign-in* in the window and is fixed from it |
| **M7a: Space management** ✅ done 2026-12-03, e2e phases: `pin`, `free`, `lru`; scenarios: `test/desktop/scenario/plasma.sh`, `gnome.sh` | Pin/free and a size limit, independent of the backend. *Decided (2026-12-03), M7 split in two like M3, because the halves are tested in different places (this one in the e2e VMs, M7b only against the real services):* **Free:** `fetchmount free <path>…` turns downloaded files cloud-only again (a folder: everything below it). Refused for changed files not yet uploaded, open files, and pinned files unless `--unpin`. **Pin:** `fetchmount pin|unpin <path>…`. Pinning is inherited: a node follows its nearest pinned or unpinned ancestor, like OneDrive's *Always keep on this device*. A pinned folder is downloaded in full and kept so; new remote files in it are downloaded without being opened; pinning a cloud-only file downloads it; freeing a file inside a pinned folder unpins that file. D-Bus `Free(as)` and `Pin(as, b)`; a `pinned` status with its own `emblem-fetchmount-pinned`. Menus (Dolphin, Nautilus, Nemo, Caja): *Always Keep on This Device* (checkable) and *Free Up Space*; the app window shows each profile's local usage. **Size limit:** per profile `cache.max_size` (off when unset) and `cache.min_free` (free disk space to keep). Over either, the least recently used files are freed: only unpinned, closed, unchanged ones not opened for 10 minutes. `last_access` is written in batches (at most once a minute per file), never on the read path (§8.9). Pinned content larger than the limit wins over the limit with a warning; nothing is freed and downloaded again in a loop. *As built:* as decided, with these differences and details (§8.8, §10.1, §10.2, §10.4). **D-Bus** `Free(as paths, b unpin) → (t, a(ss))` returns the bytes freed and each kept file with its reason, which the CLI and the menus report; `GetStatus` has a pinned flag (2). **Folders** keep the `dir` status; the new xattr `user.fetchmount.pinned` (the effective pin) gives a pinned folder its emblem and the menus their check state. GTK file managers can't check a menu item, so the label gets "✓ ". The menus always unpin when freeing, as other sync clients do; pin and free aren't offered on files in conflict or local-only files. **Size limit:** `cache.keep_recent` (default 10m) is a setting, so the e2e phase can use 5 s; sizes are binary (`10M` = 10 MiB). Opens with `O_NOATIME` (probes) aren't use. Pinned downloads ignore `max_size` but stop at `min_free`. A file created here and uploaded has no recorded use until it is opened again, so it counts as least recently used. The size warning is logged when its cause changes, and shown in the app window as an info line in the folder's row, under a new line with the folder's local usage ("1.2 GiB on this device (300 MiB always kept), limit 10 GiB"). **Fixed on the way:** freshly created e2e client VMs failed provisioning (a backticked command in a comment inside an unquoted heredoc, since M5). **Known limits:** a freed file's pages leave the kernel's cache a moment after `Free` returns (the invalidator is asynchronous; until then reads are served from them, with the same content). Likewise the kernel tells the daemon a file was closed just after `close` returns, so freeing a file at once can still find it open. No GUI to set the limits yet: they are config keys. | e2e phases `pin` (whole folder downloaded, a file added on the remote arrives unopened, kept across a restart), `free` (changed and open files refused) and `lru` (10 MB limit, 30 MB read: local usage settles under it, pinned and open files are never freed); the pinned badge and the menu items in the Plasma and GNOME scenarios |
| **M7b: OneDrive and Google Drive** | *Decided (2026-12-03):* **Change feeds by item ID.** rclone's `ChangeNotify` only gives paths, so OneDrive's Graph `delta` and Drive's `changes.list` are read directly, through the backend's own authenticated HTTP client (sign-in and token refresh stay rclone's). Backend-specific code is allowed here, but kept behind interfaces, not in conditionals through the watcher: each service implements one `ChangeFeed` that turns its feed into a common change record (item ID, parent ID, name, deleted, version), and a backend without one gets the existing path-based adapter. The watcher only sees the common form. Only OneDrive and Google Drive get an implementation in M7b; the others are tracked as issues: Dropbox (#10), Box (#11), pCloud (#12), Huawei Drive and pixeldrain (#13), and Nextcloud/ownCloud through WebDAV `sync-collection` (#14), which would replace their polling. The feed's position is stored in `meta`, so start-up resumes from it instead of listing everything (the full listing stays for the first start and `full_reconcile_interval`). Deletes are found by `remote_id`; moves and renames move the node and keep it downloaded. Target: a delete, move or rename made in the cloud arrives within about a minute (the feed's check interval; measure before promising more). **Google Docs** as link files (§11.1): `gdocs_mode = link\|export\|skip`, default `link`, replacing M5's forced `skip_gdocs = true` and M4's exclusion of unknown-size objects; re-check content sniffing of the `[fetchmount Link]` header. **Drive names:** duplicates get ` (2)` suffixes stored in `remote_name` (§6); shortcuts are followed, as rclone does. **Conditional uploads (§9):** OneDrive sends `If-Match` with the base eTag, so a race between the check and the upload becomes a conflict; also behind an interface (an optional `ConditionalPutter`), not a type switch. Drive keeps M2's check just before uploading (v3 has no reliable precondition): a known limit. **Hardening:** throttling (429, `Retry-After`) shows as *throttled*, not offline; a full account (quota) is an error on the file and in the app's row, without endless retries; uploads over 4 GB resume; OneDrive's reserved names and path-length limit are refused with a clear error. Optional: *View Online* from the item ID (Drive `webViewLink`, OneDrive `webUrl`). *Checked against Stratosync's dev journal (2026-12-04; a Rust FUSE + rclone client, MIT/Apache-2.0, `docs/dev-journal/` in dmcbane/stratosync):* its OneDrive delta bugs came from tracking items by path (a rename arrives as the new path only, so stale rows stayed and reads looped; unrecognised `parentReference.path` shapes put items at the wrong place). fetchmount reads `parentReference.id` and follows moves by ID, so neither applies; a download that finds its file gone now lists the folder again at once instead of waiting for a listing. Its spurious conflicts came from four producers storing different hash families as the ETag; here feeds carry no versions and every version comes from rclone with one hash type, which must stay so (and `ConditionalPutter`'s base eTag must come from the same source as the check). Two lessons go into the hardening: rclone's own backoff on throttling (Drive answers 403 `rateLimitExceeded`) is silent, so the transfer watchdog must not take it for a stall (seen live: an upload cancelled as "no progress" while Drive throttled); and rclone's shared Drive client ID has tight per-minute quotas shared by all its users, which is one more reason for M5's own client ID. *As built (hardening):* **throttling** is a connectivity state, `throttled` (tray: *Syncing slowed down*, CLI: *slowed down*): set by a service's `ThrottledError`, rclone's retry-after errors, or rclone's 429 and 503 responses (its HTTP transport counts responses by status in `fshttp.DefaultMetrics`, which the daemon sets and polls every 2 s); it lasts until the asked wait, or at least a minute, is over. While throttled, a quiet transfer isn't stalled (the watchdogs wait on), and failing or hanging probes don't make the remote offline. Drive's 403 `rateLimitExceeded` is only seen this way through the change feed, as a 403 can't be told apart by status. **A full account** (`service.QuotaReporter`: OneDrive 507 `quotaLimitReached`, Drive `storageQuotaExceeded`) parks the upload for 15 minutes without counting it toward giving up, shows as the file's error and as *Storage full* in the app's row (`quota_full`), and *Sync Now* (which now also makes every waiting op due) tries again at once; the queue stays in order, so changes behind it wait too. **Uploads resume**: the OneDrive upload session is kept in memory by drive, root and path, with the content's hash, size and base, outliving the service (the daemon drops it when the remote goes offline, just when a resume is due), and the next try asks where to carry on. Live: 128 MiB cut off for 20 s carried on from 50 MiB and finished in 20 s instead of 67. Sessions don't survive a restart; the placeholder is replaced, above. **Names**: `Registration.CheckName` and `service.PathLimiter` feed two traits (`names`, `max_path`), kept with the others, so the mount refuses names and paths when they're made, offline too: EINVAL for a name, ENAMETOOLONG for a path (a folder rename counts its longest path inside). For OneDrive, measured on a personal account (2026-12-04): a Windows device name up to the first dot (CON, con.tar.gz, LPT9.log) or `_vti_` anywhere; .lock, desktop.ini and `~$` names are taken (rclone encodes the `~`), unlike Microsoft's list says. The path limit is 364 UTF-16 units below the drive's root, at any depth, not 400: the 400 counts a prefix the API doesn't show. On Business it is taken as 400, unmeasured. Also fixed on the way: a download that finds its file gone lists the folder again; `cloud.sh`'s `r_has` couldn't see files at the top (OneDrive can't list `dir/.`). *As built (M7b, 2026-12-04):* service extensions live in `internal/service`, one package per service, each registering itself (`Registration`: name, opener, settings keys, rclone options, name rules) and implementing only the optional interfaces it can (`ChangeFeed`, `ConditionalPutter`, `Linker`, `IDOpener`, `QuotaReporter`, `PathLimiter`), so services can be added in parallel without touching shared code. Feeds use the backend's authenticated client from rclone (`rcauth`); the rclone Fs is opened with a context that is never cancelled, because rclone's token source keeps it for every later refresh. Drive's change list is eventually consistent: an item the feed shows in a new folder before reporting it gone from the old one is followed by ID once its old folder no longer lists it. If the root's ID can't be looked up (throttled), the recorded one is used. Duplicate names: §6. Live (`cloud.sh`, sandbox folders): OneDrive runs pass, with remote deletes, moves and renames arriving in about 50–60 s, Docs links on Drive pass; Drive is otherwise not run routinely (the user doesn't sync it). Not checked live: the forced upload race and duplicate names (unit tests: a fake Graph server and the fake remote; rclone can't create duplicates), throttling and a full account (#16, Dev Proxy). Not built: *View Online* (skipped 2026-12-04, #20), `gdocs_mode = export` (#21), the online-only document emblem (#22), conditional uploads on Drive. | `cloud.sh` phases: remote delete, move and rename (with the time each took to arrive), opening and renaming a Google Doc link, the duplicate-name suffix, a forced upload race on OneDrive ending as a conflict; the remote test fake gets item IDs and a change feed for unit tests. Then daily use on both services (suspend and resume, days of token refresh, nothing stuck in the outbox) until the user says it feels good |
| **M8: Packaging** | AUR PKGBUILD first (Arch), then deb/rpm (§12): the daemon, CLI, tray/app, file manager plugins, icons and the systemd user unit. Moved out of M6 on 2026-12-03, to come after the real cloud services are polished in M7. *Decided (2026-12-03):* the binaries are built from `go.mod`/`go.sum`, so rclone and every other Go dependency are the versions fetchmount pins and tests, on every distro. Packages depend on the OS only for what is really the OS's (FUSE, systemd, D-Bus, Python/PySide6, KF6 for the Dolphin plugin). Distro rules that rebuild Go programs against the distro's packaged Go libraries (Fedora, Debian) are not a target: an official package there would need a bundling exception, and our own rpm/deb and the AUR package come first. | `fetchmount` installs from a package on Arch and on Fedora, and the M6 exit criterion holds with the package instead of `make install` |
| *Deferred (not scheduled), was M5:* Performance & alternative frontend | Range-based streaming hydration, FUSE passthrough, backend thumbnails; **fanotify HSM frontend** (privileged helper) only if the upstream gate in §15.8 is met. Dropped from the roadmap 2026-12-02 because the fanotify gate isn't expected to clear soon. The streaming, passthrough and thumbnail parts don't depend on it and can be scheduled on their own. | `head` of a 10 GB stub returns in < 1 s; native-speed I/O on hydrated files |

---

## 15. Risks & Open Questions

1. **The FUSE mount is a single point of failure.** Mitigated by the shadowed-dir backing store, `auto_unmount` and systemd restart. Still needs care with programs holding fds across a restart (they get `ENOTCONN`).
2. **Unwanted hydration** by indexers, thumbnailers, `grep -r`, backup tools. The process deny-list is a heuristic. *Should hydration by unknown background processes ask for confirmation above a size threshold?*
3. **Accuracy of change detection** on backends without hashes or change feeds (SMB): mtime granularity and clock skew can hide changes. *Decided:* poll every 5 min by default, configurable per profile; backends with change notifications are not polled (§8.7).
4. **Nautilus emblem support** changes between GNOME releases. *S0:* works on Nautilus 49 (grid and list view, live updates). Re-check on each new GNOME release in the `fedora-gnome` VM (§13.1).
5. **Google Drive quirks.** *Decided:* native documents appear as read-only link files by default, with export/skip as per-profile options (§11.1). Duplicate names get suffixes (§6). *Decided (M7b):* Drive shortcuts are followed, as rclone does by default. *S0:* GNOME doesn't launch `.desktop` files at all, so links are MIME-typed `.gdoc`/… files with a registered handler (§11.1).
6. **Delete propagation.** *Decided:* a local delete always deletes on the remote (using the remote's trash where it has one). Unsyncing is only the explicit "free up space" action, from the context menu or the CLI (§8.6, §8.8).
7. **Multiple profiles** sharing one tray, and nested or overlapping mounts (refuse at `init`).
8. **fanotify HSM maturity.** *Decided:* the fanotify frontend is gated on **upstream features, not a kernel version**. Do not start it until (a) directory pre-content events are merged and (b) the filesystem-freeze deadlock has a merged fix. Restartable permission events and an `mmap()`-time event are strongly wanted too. Re-check the state of fanotify each kernel cycle (LWN, linux-fsdevel). Once those land, a spike checks: the filesystem list, mmap behaviour, suspend/resume under load, the privilege model, and whether pre-content marks are usable in user namespaces (mount/sb watches were added in 6.16, but pre-content marks were not confirmed). Blockers as of 2026 are listed in §4, Option B.
9. **Resolved 2026-12-02: the mmap hang in `TestReadHydrates` was a test-only deadlock, not a daemon bug.** The test process mmapped a file on its own in-process FUSE mount. The page fault isn't a syscall, so the Go runtime can't stop the faulting thread. The READ handler serving that fault allocated its 128 KiB reply buffer, which started a GC, and the GC's stop-the-world waited for the faulting thread while the fault waited for the READ. The goroutine dump shows the handler in `gcStart` ("stopping the world"); that's why the kernel showed one request waiting while go-fuse's readers were idle. The daemon never faults in pages of its own mount (nothing in it mmaps), so only the test was affected. The test now does the mmap in a child process (`TestMmapHelper`), as a real program would; 100 runs pass where 20 used to hang. Rule for future tests: **never touch mmapped pages of the mount from the process serving it.**

---

## 16. Proposed Repository Layout

```
fetchmount/
  cmd/fetchmountd/            # daemon entrypoint
  cmd/fetchmount/             # CLI
  internal/frontend/fuse/  # FUSE frontend (go-fuse)
  internal/frontend/fanotify/   # (deferred, gated: §15.8)
  internal/node/           # node manager, state machine, locks
  internal/store/          # SQLite schema, migrations, queries
  internal/backing/        # shadowed-dir backing store, reconcile
  internal/sync/           # outbox, uploader, hydrator, remote watcher, conflicts
  internal/remote/         # rclone adapter, capability detection, fault-injection wrapper
  internal/conn/           # connectivity monitor
  internal/dbusapi/        # D-Bus service (as built; the plan said internal/dbus)
  internal/notify/         # desktop notifications
  internal/status/ internal/activity/ internal/pause/   # file status, transfer log, pause gate (M3a)
  internal/nohydrate/ internal/indexers/   # unwanted-download defences (§8.3)
  desktop/tray/            # PySide6 tray app
  desktop/dolphin/         # C++ KOverlayIconPlugin (CMake)
  desktop/nautilus/        # nautilus/nemo/caja python extensions
  packaging/systemd/       # fetchmountd@.service
  packaging/arch/          # PKGBUILD
  test/integration/ test/apps/ test/posix/
  test/desktop/            # Vagrantfile + per-DE provisioning and scenario scripts (§13.1)
  docs/
```

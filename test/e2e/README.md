# End-to-end tests

The M0, M1 and M2 exit criteria (PLAN.md §14) are checked here against a real server, with a real network cable to pull. Since M4 the whole suite runs once per protocol: **SFTP** (rclone `sftp`: MD5 hashes, modification times kept to the second) and **WebDAV** (rclone `webdav`, vendor `other`: no hashes, and the modification times are the server's own, set when a file is written, so fetchmount goes by size and the server's times). Everything runs in two headless VirtualBox VMs (`bento/fedora-43`), never on the developer's machine:

| VM | Role |
|---|---|
| `server` (`192.168.77.10`) | `sshd`, and `davserver` (built from `davserver/`, a plain `golang.org/x/net/webdav` server) on port 8080 serving the same `~remote/data`, as the `fetchmount-dav` system service running as `remote`. User `remote` owns `~/data`. Before every run, `run.sh` recreates it with `provision/fixture.sh`: ~1,000 files, including 64 MiB and 32 MiB random files, a deep tree of small files, an empty directory, names with spaces and Unicode, a `Work/` directory for the write tests, a `Shared/` one for the remote-change and conflict tests and a `Space/` one for pinning, freeing and the size limit. It also writes the manifests `manifest.sha256` and `manifest.tree` (everything except `Work/`, `Shared/` and `Space/`) and `space.sha256`. For M2 it is also **the second machine**: user `vagrant` runs its own `fetchmountd@peer` on the same data, over SFTP to localhost, mounted at `~/Cloud` (`peer.sh`). |
| `client` (`192.168.77.11`) | Runs `fetchmountd@e2e` as a systemd user service, mounting `srv:data` (rclone `sftp`) or `dav:` (rclone `webdav`, the same data) at `~/Cloud`, with `poll_interval` 5 s. It uses the binaries from the host's `bin/`. The VM is headless, so `fakenotifyd` (a stand-in notification server, built from `fakenotifyd/`) owns `org.freedesktop.Notifications` on the session bus and records every notification; `busctl` "clicks" their buttons. |

The VMs share a VirtualBox internal network on adapter 2. `vagrant ssh` uses the NAT adapter, which no fault touches.

## Running

```sh
make e2e                 # build, compile the FUSE tests, bring the VMs up, run everything on every protocol
make e2e E2E_PROTOCOLS=webdav       # just one
test/e2e/run.sh [sftp|webdav]       # re-run against the current bin/ (VMs are reused; default sftp)
cd test/e2e && vagrant destroy -f   # clean up
```

VMs made before M2 need `vagrant reload server` (the server now gets `/e2e` and the binaries too; `vagrant rsync` only knows the folders a VM was brought up with) and `vagrant provision server` (FUSE, linger). The internal network's profile has a gateway that nobody answers on, with a lower metric than the NAT route on the server; `provision/server.sh` drops that route so `dnf` can reach the mirrors.

VMs made before M4 need `vagrant provision` (the WebDAV server).

Since M5 the remotes under test (`srv`, `dav`) are set up by the `setup` phase with `fetchmount remote add`, in fetchmount's own `~/.config/fetchmount/remotes.conf`; provisioning no longer writes `~/.config/rclone/rclone.conf`, which only holds remotes set up by hand for `cloud.sh` (it imports them into `remotes.conf` with `fetchmount remote import` the first time).

Output goes to `artifacts/<protocol>/e2e.log` (PASS/FAIL per check), `daemon.log` (the daemon's journal), `peer-daemon.log` (the second machine's), `sshd.log` (the server's SSH logins, with a line marking the start of each step) and `ssh-logins.txt` (those logins counted per step and by key: the daemon's, which the CLI shares, the test's own and the second machine's). The test's own `ssh` and `scp` use `~/.ssh/e2e_test_key`, not the daemon's `~/.ssh/e2e_key`, so that the two can be told apart.

## Faults

Each failure mode in PLAN.md §8.9 is produced for real:

| §8.9 | Fault | How |
|---|---|---|
| 1 | Remote silently unreachable | The client's adapter-2 link is set down (`VBoxManage controlvm … setlinkstate2 off`), then the daemon restarts, so its new connections go nowhere. |
| 2 | Connection dies mid-session | The same link-down, while the daemon has an SFTP session open. |
| 3 | No network at all | Inside the client: `nmcli device disconnect enp0s8` plus an `unreachable` route for the subnet, so connecting fails at once. |
| 4 | Server up, nothing listening | On the server (`provision/fault.sh refuse`): an nftables rule resets connections from the client to the protocol's port (22 or 8080), and the client's sessions are killed (the SFTP sessions; for WebDAV, the server itself, which systemd restarts). |
| 5 | Server accepts but never answers | On the server (`provision/fault.sh tarpit`): connections from the client to the protocol's port are redirected to a listener that accepts and never writes, and the client's sessions are killed. |

For every fault, `fault_checks` in `scenario.sh` checks that the first stub read fails with `EIO` within `probe_timeout` + 3 s (well under `hydrate_timeout`), that the root's `user.fetchmount.connectivity` xattr says `offline`, that later stub reads fail in under a second, and that hydrated files, writes and listings still work. After the fault is cleared, `recovered_checks` checks that the monitor says `online` again, that the first stub read succeeds without a retry, and that the write made during the fault reaches the server.

## Phases (`scenario.sh`)

| Phase | Network | Checks |
|---|---|---|
| `fuse-tests` | — | The FUSE package's mount tests (`go test -tags fuse`) against an in-memory remote with fault injection: tree/stat from the DB, hydration on read (not on open), mmap, offline and hung-remote latency, browsing before the walk finishes, writes and structural changes reaching the remote, editor save sequences, offline writes, POSIX errors. |
| `setup` | up | `fetchmount remote add` for both remotes (non-interactive form; the file is owner-only), `fetchmount init --no-start` (checks the remote is reachable), then `fetchmount start` (returns once mounted, `Type=notify`). `probe_timeout` 3 s, `hydrate_timeout` 10 s, `upload_delay` 1 s. |
| `online` | up | Tree, sizes and count match the server; every file starts cloud-only, with `du` ≈ 0. `open()`+`close()` doesn't download. **`cat`, `vim` and `xdg-open` on stubs open the real content.** 64 MiB sha256 matches. Status flips to `local`. (`xdg-open` runs headless with `DISPLAY` set and a stand-in handler, `viewer.sh`, registered for `text/plain`. MIME detection and handler lookup are the real ones.) |
| `writes` | up | A new file, new directories, an append to a stub, **a real `vim` save**, a gedit-style atomic save, a rename, a delete and a 16 MiB file all reach the server; editor temporaries (swap, backup, `4913`, `.goutputstream-*`) never do; the server's `Work/` ends up identical to the local one. |
| `parallel-reads` | up | 400 stubs read 32 at a time (#109) all succeed with the server's content, and the profile stays `synced`. Over SFTP, `run.sh` then checks the server's journal for that step: the daemon logged in fewer than 10 times (sshd's default `MaxStartups` start) and sshd dropped no connection. |
| `offline` | **link down** (§8.9 case 2) | **`ls -R` is identical to the online listing and fast**. Hydrated files (incl. 64 MiB) are readable and `vim` works. `fault_checks`. Then **edits offline**: create, overwrite a stub (no download needed), `vim` save, `mkdir`, move, delete, all at local speed and pending upload. |
| `offline-restart` | **link down** (§8.9 case 1) | The daemon restarts and mounts without the network. Listing, hydrated files and the pending offline edits are all still there. `fault_checks`. |
| `reconnect` | up | The monitor says online; the first stub read succeeds. **Every offline edit appears on the server** and `Work/` matches. `grep -r` over a subtree. |
| `nonet` | **no route** (§8.9 case 3) | `fault_checks`, then the network comes back: `recovered_checks`. |
| `fault-refuse`, `recovered-refuse` | **refused** (§8.9 case 4) | `fault_checks`; `recovered_checks` after `run.sh` clears the fault. |
| `fault-tarpit`, `recovered-tarpit` | **never answers** (§8.9 case 5) | The same. |
| `crash` | up | `kill -9`: systemd restarts the daemon, it clears the dead mount and the content survives. |
| `crash-upload` | up | `kill -9` with a change still in its debounce, during a 128 MiB upload, and during a download. Each time the daemon comes back, the change or upload completes with the right content, and the download works. |
| `final-tree` | up | No loss or duplication: the server's `Work/` is exactly the local `Work/`, and nothing is left pending. |
| `remote-changes` | up | Changes made on the server over SSH (another client): a downloaded file's new content shows through the mount within a poll (the kernel's page cache is dropped) and the file stays local; a new tree appears cloud-only; deletes of downloaded files and stubs, a rename, and a changed stub's new size all show. `fetchmount refresh` returns once a change is applied; `fetchmount info`, `fetchmount hydrate`. |
| `pin` | up | M7a: `fetchmount pin` on a folder downloads all of it without opening anything; pinning shows in `user.fetchmount.pinned` below the folder only, and as the `pinned` status once downloaded. A file added on the remote arrives downloaded, and so does one added while the daemon was stopped; after the restart everything is still pinned and downloaded. `fetchmount free` refuses pinned files without `--unpin`. Unpinning one file in the folder leaves it downloaded (`local`) and the rest pinned. |
| `free` | up | M7a: `fetchmount free` on a folder makes its downloaded files cloud-only (no disk blocks, local usage down, the server untouched) but keeps a file with a change not uploaded (syncing paused) and a file held open, says so and exits 1. The open file still reads; once closed it can be freed; freed files download again when read; once resumed, the change is uploaded and the file can be freed. |
| `lru` | up | M7a: with `cache.max_size = "10M"` (and `keep_recent` 5 s), 30 MiB are read: local usage settles under 10 MiB, the least recently used files are freed, pinned files and a file held open are not, and the last file read stays. The limit is then removed again. |
| `peer setup` | up | The second machine starts on the same remote. It always uses SFTP, so on the WebDAV run the two machines reach the same data over different protocols. |
| `conflict-prep`, `conflict-offline` | **link down** | The client downloads `Shared/doc.txt` and `keep.txt`, then offline edits both and deletes `plan.txt`. Meanwhile (`peer edit`) the second machine edits `doc.txt` and `plan.txt` and deletes `keep.txt`, through its mount. |
| `conflict-hold` | **link down** | Waits until the daemon has been offline for 8 s, so that a probe is stuck on the dead connection when the link comes back; `conflict` then checks that the daemon is online within 15 s all the same (#167). |
| `conflict` | up | **The M2 exit criterion.** `doc.txt` (both changed): the client's version becomes `doc (conflict e2e-client <date> <time>).txt`, the other machine's stays at `doc.txt`, both on the server; both report `conflict`. `keep.txt` (changed here, deleted there) is uploaded again; `plan.txt` (deleted here, changed there) comes back. A notification with Keep mine / Keep theirs / Keep both was raised; `fetchmount conflicts` lists all three. `peer after-conflict`: the second machine sees both versions too. |
| `resolve` | up | Clicking *Keep mine* in the notification puts the client's version in place, here and on the server, and removes the copy (`peer after-resolve`: on the second machine too); `fetchmount resolve --keep remote|both` settle the others. |
| `profile-remove` | up | M5: a second profile (`e2e-rm`, on `srv:rmtest`) is started by `fetchmount init` (mounted, enabled at login); `fetchmount restart`, `stop` (unmounted, disabled) and `start` work, and `profile list` follows. Pointed at a remote that isn't set up, `fetchmount start` fails with the daemon's own reason, and `fetchmount info` and `profile list` show it failing. Then a file is downloaded and a change made while paused. `fetchmount profile remove` refuses while the change isn't uploaded (and leaves the profile running); after `resume`, with the daemon killed so that a dead mount is left behind, it clears that mount, stops and disables the unit, unmounts, keeps the downloaded and uploaded files as plain files, removes the cloud-only ones, `.fetchmount` and the database, and leaves the other profile and the remote alone. |
| `stop` | up | Clean unmount on stop. Afterwards the plain directory holds the downloaded files, and stubs can't be read by mistake. |

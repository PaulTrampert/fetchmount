# End-to-end tests

The M0 exit criteria (PLAN.md §14) are checked here against a real SFTP server, with a real network cable to pull. Everything runs in two headless VirtualBox VMs (`bento/fedora-43`), never on the developer's machine:

| VM | Role |
|---|---|
| `server` (`192.168.77.10`) | `sshd`. User `remote` owns `~/data`, a fixture tree with ~1,000 files: a 64 MiB random file, a deep tree of small files, an empty directory, and names with spaces and Unicode. Provisioning also writes the manifests `manifest.sha256` and `manifest.tree`. |
| `client` (`192.168.77.11`) | Runs `cloudfsd@e2e` as a systemd user service, mounting `srv:data` (rclone `sftp`) at `~/Cloud`. It uses the binaries from the host's `bin/`. |

The VMs share a VirtualBox internal network on adapter 2. To unplug the network, `run.sh` sets the client's adapter-2 link down (`VBoxManage controlvm … setlinkstate2 off`). The NAT adapter that `vagrant ssh` uses stays up.

## Running

```sh
make e2e                 # build, compile the FUSE tests, bring the VMs up, run everything
test/e2e/run.sh          # re-run against the current bin/ (VMs are reused)
cd test/e2e && vagrant destroy -f   # clean up
```

Output goes to `artifacts/e2e.log` (PASS/FAIL per check) and `artifacts/daemon.log` (the daemon's journal).

## Phases (`scenario.sh`)

| Phase | Network | Checks |
|---|---|---|
| `fuse-tests` | — | The FUSE package's mount tests (`go test -tags fuse`) against an in-memory remote with fault injection: tree/stat from the DB, hydration on read (not on open), mmap, read-only errors, offline and hung-remote latency, browsing before the walk finishes. |
| `setup` | up | `cloudfs init` (checks the remote is reachable), then `systemctl --user start` (returns once mounted, `Type=notify`). |
| `online` | up | Tree, sizes and count match the server; every file starts cloud-only, with `du` ≈ 0. `open()`+`close()` doesn't download. **`cat`, `vim` and `xdg-open` on stubs open the real content.** 64 MiB sha256 matches. Status flips to `local`. (`xdg-open` runs headless with `DISPLAY` set and a stand-in handler, `viewer.sh`, registered for `text/plain`. MIME sniffing and handler lookup are the real ones. Graphical sessions are covered by the desktop VMs, §13.1.) |
| `offline` | **down** | **`ls -R` is identical to the online listing and fast**. Hydrated files (incl. 64 MiB) are readable and `vim` works. A stub read fails with `EIO` within the hydrate timeout (10 s here). |
| `offline-restart` | **down** | The daemon restarts and mounts without the network. Listing and hydrated files are still there. |
| `reconnect` | up | Stubs hydrate again. `grep -r` over a subtree. |
| `crash` | up | `kill -9`: systemd restarts the daemon, it clears the dead mount and the content survives. |
| `stop` | up | Clean unmount on stop. |

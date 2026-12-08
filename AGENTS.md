# Agent notes for fetchmount

On-demand sync of rclone remotes into a local directory, served through a FUSE mount (`fetchmountd`, one daemon per profile), with a CLI (`fetchmount`), a tray app and file-manager extensions. **The work is defined by GitHub milestones and issues**: read the issue you're working on before starting. PLAN.md is the architecture and requirements reference (how the pieces work and why). Its roadmap (§14) is historical: don't plan from it or add to it.

## Layout

- `cmd/fetchmountd`, `cmd/fetchmount`: daemon and CLI.
- `internal/`: `frontend/fuse` (the mount), `node` (local tree, state machine), `store` (SQLite), `outbox` (changes going to the remote), `watch`/`walker` (remote listings), `hydrate` (downloads), `remote` (rclone adapter; `remotetest` is an in-memory fake with fault injection), `conn` (connectivity monitor), `dbusapi`, `daemon` (wires it together).
- `desktop/`: tray (PySide6), Dolphin plugins (C++/KF6), Nautilus/Nemo/Caja extensions (Python), icons.
- `test/e2e/`: VM tests of the daemon (SFTP and WebDAV). `test/desktop/`: Plasma and GNOME VM scenarios.

## Commands

```sh
scripts/install-deps.sh [TARGET…]   # the distribution's packages for make targets (scripts/deps.txt), and Go
make build            # bin/fetchmountd, bin/fetchmount (stripped; every rclone backend is linked in)
make vet              # go vet, with and without -tags fuse
make test             # unit tests: no FUSE mounts, no network; safe on the host
make test-tray        # tray tests on a private session bus
make test-fm          # file-manager extension tests
make e2e              # VMs: FUSE tests + full scenario per protocol (E2E_PROTOCOLS="sftp webdav")
test/e2e/run.sh webdav   # re-run one protocol against the current bin/
```

FUSE mount tests (`-tags fuse`) run **only inside the e2e VM**, never on the host.

Each git worktree gets its own VMs and e2e network (`test/vm_instance.rb`), so worktrees can run the VM suites side by side. Run `vagrant destroy -f` in `test/e2e` and `test/desktop` before removing a worktree, or its VMs are left behind.

## Running long tests: check for hangs

The VM suites take tens of minutes, so run them in the background. **While one runs, check on it every few minutes. Don't just wait for the completion notice.** A hung run looks exactly like a slow one until you look.

- Is the output still growing? Compare the output file's or `test/e2e/artifacts/<protocol>/e2e.log`'s mtime with `date`, and `tail` it to see which phase or provisioning step it's in.
- Is anything in the VM working? Run `vagrant ssh <vm> -c 'ps -o etime,pcpu,cmd -C <prog>'`. A process at 0% CPU for minutes is waiting on something.
- If it's stuck, find the cause, tell the user, fix it, then re-run. Don't let a hung run use up its timeouts.

Known hangs:
- **No network access in a VM:** `dnf` sits at 0% CPU, or nothing outside answers. The internal network's profile has a default route via `192.168.77.1` (nothing answers there) that outranks NAT. Deleting the route doesn't last: NetworkManager restores it when the interface comes back up. So both provision scripts relabel the profile (Vagrant writes it with a `/tmp` SELinux label, so NetworkManager can't save it) and set `ipv4.never-default`. Check with `ip route | grep default`: only `10.0.2.2` should be there. If VirtualBox NAT itself stalls, `vagrant reload <vm> --no-provision`.
- **Failed provisioning still counts as done:** run `vagrant provision <vm>` again, or every phase fails.
- **`vagrant rsync`** only syncs the folders a VM was brought up with. New `synced_folder` entries need `vagrant reload`.
- **Go process hung in a FUSE test:** send SIGQUIT (`timeout -s QUIT …`) and read the goroutine dump. Never touch mmapped pages of a mount from the process serving it (GC stop-the-world deadlock); mmap from a child process.
- **Hung mount:** `echo 1 > /sys/fs/fuse/connections/<minor>/abort`, then `umount -l`. Inside `vagrant ssh -c`, use `pkill -x`, never `pkill -f` (it matches the ssh command itself).
- **Desktop VMs slow, a session process at 100% CPU:** GLib 2.86 programs (gnome-shell, xdg-desktop-portal-gtk, ibus-extension-gtk3, seapplet) leak a pidfd per D-Bus client and spin once at 1024 files (`ls -l /proc/<pid>/fd | grep -c pidfd`). `test/desktop/scenario/apps.sh` restarts the helpers; for gnome-shell, `sudo systemctl restart gdm`. Never kill gnome-shell or plasmashell from a script.
- **In `scenario.sh`:** `eventually N test "$(cmd)" = x` expands `$(cmd)` once, before the first try. Use the helper functions (`file_is`, `status_is`, …), which re-read on every try.

## Credentials

- **Real cloud remotes** (e.g. `od`, `gd` for `test/e2e/cloud.sh`) exist only in the e2e client VM: set up by hand in `~/.config/rclone/rclone.conf`, and copied by `cloud.sh` into fetchmount's own `~/.config/fetchmount/remotes.conf`. Both hold OAuth access and refresh tokens. **Never read, print, copy out of the VM or commit either file or any token.** That includes `cat`, `grep` without redaction, logs, PR text and memory notes.
- To check a remote's settings, list only the section names (`grep '^\['`), or redact (`sed -E 's/(token|client_secret|pass|key) = .*/\1 = <redacted>/'`).
- Test scripts touch only the remotes they create (`srv`, `dav`, `self`), through `fetchmount remote add|edit|delete`, which keep every other section and the file owner-only. Never `rm` either file or `~/.config/fetchmount` as a whole in the client VM. Keep it that way. `cloud.sh` works with a token's expiry time and a digest of it, never the token itself.

## Conventions

- **Work on a branch and open a PR per issue or fix.** Don't push to `main` unless asked.
- **PR titles start with the version bump**, which the PR title check enforces and the release workflow reads. During the alpha that is always `(PATCH)`, as in `(PATCH) Fix the tray's offline icon`. README.md, Versioning, says when `(MINOR)` and `(MAJOR)` start.
- **Label every issue** with the label that fits its kind (`bug`, `enhancement`, `documentation`, …). If none of the existing labels (`gh label list`) fits, ask before creating one.
- **Record dependencies between issues as GitHub blockers**, not only in the text: when an issue can't start until another is done, mark it "blocked by" that issue. `/implement-unblocked` (`.claude/commands/`) picks up only issues with no open blocker. From the CLI: `gh api graphql -f query='mutation($i:ID!,$b:ID!){addBlockedBy(input:{issueId:$i,blockingIssueId:$b}){issue{number}}}' -f i=<blocked issue's node ID> -f b=<blocker's node ID>`; `gh issue view <n> --json id` gives a node ID.
- **Record decisions on the issue or PR:** what was decided, what differs from the issue, known limits. Follow-up work gets its own issue. Update PLAN.md only when the architecture or requirements it describes change.
- **No placeholder UI:** a menu or tray action is added only in the milestone whose daemon support backs it. No disabled or "coming soon" items.
- **Status follows sync-client conventions** (OneDrive, Dropbox, …); only the branding (mark, brand colour) must be distinct. The project is MIT-licensed, so assets must be original or under a licence compatible with MIT.
- **PR media:** on the orphan `pr-media` branch, linked from the PR. Screenshots in any image format (PNG, GIF, JPG). Recordings as an animated GIF or WebM.
- **Screenshots of UI changes:** a PR that changes anything visible (tray, app window, file-manager icons, emblems or menus) shows it in its own body: before and after, or only after when the change adds something with no meaningful before state. Take them from the desktop VMs (`test/desktop/shot.sh`, `record.sh`). An interactive change (a menu, a dialog, anything that responds to the user) also gets a recording of the behaviour. A link to another PR's screenshot doesn't count.
- **README screenshots stay current.** The screenshots and the demo GIF in README.md (`docs/media/`) must match the app. A PR that changes something they show (a menu, a dialog, a label, an emblem, a step) retakes them in the same PR, from the desktop VMs. Crop each screenshot to what it shows, with enough around it to find it on the screen. `test/desktop/scenario/demo/readme.sh` drives the demo GIF.
- **Comments and docs:** explain why. Keep the existing style: plain sentences, no marketing tone.

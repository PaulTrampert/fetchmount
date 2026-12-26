"""What the tray shows, worked out from the daemons' state (PLAN.md §10.3).

Pure functions over plain data, so they can be tested without a desktop.
"""

from __future__ import annotations

import os
import time
from dataclasses import dataclass, field
from urllib.parse import urlsplit

# Tray icon names (desktop/icons/hicolor/scalable/status).
ICON_IDLE = "fetchmount-tray-idle"
ICON_SYNCING = "fetchmount-tray-syncing"
ICON_PAUSED = "fetchmount-tray-paused"
ICON_OFFLINE = "fetchmount-tray-offline"
ICON_ATTENTION = "fetchmount-tray-attention"
ICON_ERROR = "fetchmount-tray-error"


@dataclass
class Conflict:
    id: int
    kind: str  # both-changed | remote-deleted | local-deleted
    path: str
    copy_path: str
    created: int  # unix seconds


@dataclass
class Event:
    time: int
    kind: str  # download | upload | delete | move | mkdir
    path: str
    to: str
    error: str


# Whether something is on this device, or always kept there: all of it,
# part of it (a folder), or none of it.
YES, PARTLY, NO = "Yes", "Partly", "No"


@dataclass
class Usage:
    """One GetUsage entry (PLAN.md §10.1): a file, or a folder with
    everything below it. Sizes are bytes; last_access is unix seconds, 0
    when no use was recorded."""

    path: str
    dir: bool
    size: int  # full cloud size
    local: int  # downloaded
    pinned: int  # part of local that is pinned
    freeable: int  # part of local that Free would release
    pinned_missing: int  # pinned, not downloaded yet
    files: int
    local_files: int
    last_access: int

    @classmethod
    def of(cls, t) -> "Usage":
        """From the D-Bus struct (sbtttttuux)."""
        return cls(str(t[0]), bool(t[1]), *(int(v) for v in t[2:]))

    @property
    def name(self) -> str:
        return os.path.basename(self.path.rstrip("/")) or self.path

    def local_state(self) -> str:
        """YES when every file below is downloaded, "" for an empty
        folder."""
        if self.files == 0:
            return "" if self.dir else NO
        if self.local_files >= self.files:
            return YES
        return PARTLY if self.local_files else NO

    def pin_state(self, pinned: bool) -> str:
        """pinned: the item itself is pinned, or a folder above it is
        (GetStatus). A folder that isn't, with pinned files below it, is
        PARTLY: its new files won't be kept."""
        if pinned:
            return YES
        return PARTLY if self.dir and (self.pinned or self.pinned_missing) else NO


# Why Free kept a file (node.Kept* in the daemon), as the file managers
# say it.
KEPT_REASONS = {
    "changed": "has changes not uploaded yet",
    "open": "is open in a program",
    "pinned": "is always kept on this device",
    "local-only": "is never synced",
}


def kept_text(kept: list[tuple[str, str]]) -> str:
    """The files Free kept, one per line, at most five."""
    lines = [f"{os.path.basename(p)} {KEPT_REASONS.get(why, why)}" for p, why in kept[:5]]
    if len(kept) > 5:
        lines.append(f"and {len(kept) - 5} more")
    return "\n".join(lines)


def last_used_text(t: int, now: float | None = None) -> str:
    """When something was last used: "unknown" when no use was recorded
    (a cloud-only file, or a use before the daemon kept track), never
    "never"."""
    return ago(t, now) if t else "unknown"


@dataclass
class Profile:
    """One running daemon, as last read over D-Bus."""

    bus_name: str
    name: str = ""
    local: str = ""
    connectivity: str = "online"
    syncing: int = 0
    pending: int = 0
    conflicts: int = 0
    errors: int = 0
    paused: bool = False
    quota_full: bool = False  # uploads wait: the remote's account is full
    local_size: int = 0  # bytes of downloaded content
    pinned_size: int = 0  # of which always kept on this device
    max_size: int = 0  # cache.max_size, 0 if none
    space_warning: str = ""  # why the size limits can't be kept
    view_online: bool = False  # the top-level folder has a web page (daemons.py)
    conflict_list: list[Conflict] = field(default_factory=list)
    events: list[Event] = field(default_factory=list)

    def update(self, info: dict) -> None:
        self.name = str(info.get("name", self.name))
        self.local = str(info.get("local", self.local))
        self.connectivity = str(info.get("connectivity", self.connectivity))
        self.syncing = int(info.get("syncing", 0))
        self.pending = int(info.get("pending_ops", 0))
        self.conflicts = int(info.get("conflicts", 0))
        self.errors = int(info.get("errors", 0))
        self.paused = bool(info.get("paused", False))
        self.quota_full = bool(info.get("quota_full", False))
        self.local_size = int(info.get("local_size", 0))
        self.pinned_size = int(info.get("pinned_size", 0))
        self.max_size = int(info.get("max_size", 0))
        self.space_warning = str(info.get("space_warning", ""))

    @property
    def offline(self) -> bool:
        """Nothing syncs: the remote can't be reached, or refused the sign-in."""
        return self.connectivity in ("offline", "auth")

    @property
    def throttled(self) -> bool:
        """The remote asked to slow down (HTTP 429/503): syncing carries on,
        at the pace it allows."""
        return self.connectivity == "throttled"

    @property
    def needs_signin(self) -> bool:
        """The remote refused the saved sign-in (or password): the user has
        to sign in again."""
        return self.connectivity == "auth"


def is_web_url(url: str) -> bool:
    """Whether url is an http(s) address with a host: nothing else a
    service might answer is opened (as in the file managers' menus)."""
    try:
        u = urlsplit(url)
        return u.scheme in ("http", "https") and bool(u.hostname)
    except ValueError:
        return False


def plural(n: int, one: str, many: str | None = None) -> str:
    return f"{n} {one if n == 1 else (many or one + 's')}"


def profile_status(p: Profile) -> str:
    """A one-line summary, e.g. "Syncing 2 files · 1 conflict"."""
    if p.needs_signin:
        main = "Needs sign-in"
        if p.pending:
            main += f", {plural(p.pending, 'change')} waiting"
    elif p.paused:
        main = "Paused"
        if p.pending:
            main += f", {plural(p.pending, 'change')} waiting"
    elif p.offline:
        main = "Offline"
        if p.pending:
            main += f", {plural(p.pending, 'change')} waiting"
    elif p.quota_full:
        main = "Storage full"
        if p.pending:
            main += f", {plural(p.pending, 'change')} waiting"
    elif p.throttled and (p.syncing or p.pending):
        main = "Syncing slowed down"
        if p.pending:
            main += f", {plural(p.pending, 'change')} waiting"
    elif p.syncing:
        main = f"Syncing {plural(p.syncing, 'file')}"
    elif p.pending:
        main = f"{plural(p.pending, 'change')} to upload"
    else:
        main = "Up to date"
    extra = []
    if p.conflicts:
        extra.append(plural(p.conflicts, "conflict"))
    if p.errors:
        extra.append(plural(p.errors, "error"))
    return " · ".join([main] + extra)


def size_text(n: int) -> str:
    """A byte count for people, in binary units as the daemon's settings
    are ("1.5 GiB")."""
    if n < 1024:
        return plural(n, "byte")
    v, units = float(n), "KMGTP"
    i = -1
    while v >= 1024 and i < len(units) - 1:
        v /= 1024
        i += 1
    num = f"{v:.1f}".removesuffix(".0") if v < 100 else f"{v:.0f}"
    return f"{num} {units[i]}iB"


def usage_text(local_size: int, pinned_size: int = 0, max_size: int = 0) -> str:
    """How much space a folder's downloaded files take, e.g. "1.2 GiB on
    this device (300 MiB always kept), limit 10 GiB"."""
    out = f"{size_text(local_size)} on this device"
    if pinned_size:
        out += f" ({size_text(pinned_size)} always kept)"
    if max_size:
        out += f", limit {size_text(max_size)}"
    return out


def tray_icon(profiles: list[Profile]) -> str:
    """The tray icon for all profiles together: the most urgent state wins."""
    if not profiles:
        return ICON_OFFLINE
    if any(p.conflicts or p.needs_signin for p in profiles):
        return ICON_ATTENTION
    if any(p.errors for p in profiles):
        return ICON_ERROR
    if all(p.paused for p in profiles):
        return ICON_PAUSED
    if any(p.offline and not p.paused for p in profiles):
        return ICON_OFFLINE
    if any((p.syncing or p.pending) and not p.paused for p in profiles):
        return ICON_SYNCING
    return ICON_IDLE


def tooltip(profiles: list[Profile]) -> str:
    if not profiles:
        return "fetchmount: no folders are being synced"
    return "\n".join(f"{p.name}: {profile_status(p)}" for p in profiles)


def ago(t: int, now: float | None = None) -> str:
    """How long ago unix time t was, briefly."""
    d = max(0, int((now if now is not None else time.time()) - t))
    if d < 60:
        return "just now"
    if d < 3600:
        return f"{d // 60} min ago"
    if d < 86400:
        return plural(d // 3600, "hour") + " ago"
    return plural(d // 86400, "day") + " ago"


_DONE = {"download": "Downloaded", "upload": "Uploaded", "delete": "Deleted", "move": "Moved", "mkdir": "Created"}
_FAILED = {"download": "Download", "upload": "Upload", "delete": "Delete", "move": "Move", "mkdir": "Folder creation"}


def event_text(e: Event, root: str = "") -> str:
    """e.g. "Uploaded report.txt" or "Upload failed: report.txt"."""

    def short(p: str) -> str:
        if root and p.startswith(root.rstrip("/") + "/"):
            return p[len(root.rstrip("/")) + 1 :]
        return os.path.basename(p) or p

    what = short(e.path)
    if e.kind == "move" and e.to:
        what += " → " + short(e.to)
    if e.error:
        return f"{_FAILED.get(e.kind, e.kind)} failed: {what}"
    return f"{_DONE.get(e.kind, e.kind)} {what}"


@dataclass
class Choice:
    keep: str  # what Resolve takes: local | remote | both
    label: str


def choices(kind: str) -> list[Choice]:
    """A conflict's choices; the labels match the daemon's notification."""
    if kind == "both-changed":
        return [Choice("local", "Keep Mine"), Choice("remote", "Keep Theirs"), Choice("both", "Keep Both")]
    if kind == "remote-deleted":
        return [Choice("local", "Keep It"), Choice("remote", "Delete It")]
    if kind == "local-deleted":
        return [Choice("remote", "Keep It"), Choice("local", "Delete It")]
    return []


def conflict_text(c: Conflict, profile: str) -> str:
    """What happened, in the words of the daemon's notification."""
    name = os.path.basename(c.path)
    if c.kind == "both-changed":
        return (f"{name} was changed here and on {profile}. Both versions were kept: "
                f"yours is “{os.path.basename(c.copy_path)}”.")
    if c.kind == "remote-deleted":
        return f"{name} was deleted on {profile}, but you had changed it. Your version was kept."
    if c.kind == "local-deleted":
        return f"You deleted {name}, but it was changed on {profile}. The changed version was kept."
    return name


# -- the app's window (PLAN.md §14, M6) -----------------------------------


def bus_name(profile: str) -> str:
    """The bus name of a profile's daemon (internal/dbusapi.BusName)."""
    out = []
    for i, c in enumerate(profile.encode()):
        ch = chr(c)
        if ch.isascii() and (ch.isalpha() or (ch.isdigit() and i > 0)):
            out.append(ch)
        else:
            out.append(f"_{c:02x}")
    return "org.fetchmount.Daemon." + "".join(out)


def home_path(p: str) -> str:
    """p with the home directory shown as ~."""
    home = os.path.expanduser("~").rstrip("/")
    if home and (p == home or p.startswith(home + "/")):
        return "~" + p[len(home):]
    return p


@dataclass
class Problem:
    kind: str  # signin | failed | stopped | offline | throttled | full | conflicts | errors | space
    severity: str  # error | warning | info
    text: str
    actions: list[str] = field(default_factory=list)  # see window.ACTIONS


@dataclass
class Folder:
    """One profile, as `fetchmount profile list --json` describes it, with its
    running daemon's live state (None while it isn't running)."""

    row: dict
    live: Profile | None = None

    @property
    def name(self) -> str:
        return str(self.row.get("name", ""))

    @property
    def remote_name(self) -> str:
        return str(self.row.get("remote_name", ""))

    @property
    def running(self) -> bool:
        return self.live is not None

    @property
    def remote_path(self) -> str:
        """The folder on the remote, "/" for its top."""
        spec = str(self.row.get("remote", ""))
        _, _, p = spec.partition(":")
        return "/" + p.strip("/")

    def account(self, label: str = "") -> str:
        """The service and account, e.g. "Nextcloud · me@cloud.example.com"."""
        user, server = str(self.row.get("user") or ""), str(self.row.get("server") or "")
        if "://" in server:
            server = server.split("://", 1)[1].split("/", 1)[0]
        who = f"{user}@{server}" if user and server else (server or user)
        return " · ".join(x for x in (label or self.row.get("remote_type") or self.remote_name, who) if x)

    @property
    def conflicts(self) -> int:
        """Conflicts waiting for the user to choose a version."""
        return self.live.conflicts if self.live is not None else 0

    def usage(self) -> str:
        """The local space the folder takes ("" while it isn't running)."""
        if self.live is not None:
            return usage_text(self.live.local_size, self.live.pinned_size, self.live.max_size)
        info = self.row.get("daemon")
        if info:
            return usage_text(int(info.get("local_size", 0)), int(info.get("pinned_size", 0)),
                              int(info.get("max_size", 0)))
        return ""

    def status(self) -> str:
        """A one-line summary of where the profile stands."""
        if self.live is not None:
            return profile_status(self.live)
        st = str(self.row.get("state", "stopped"))
        if self.row.get("failing"):
            return "Stopped after an error" if st.startswith("failed") else "Restarting after an error"
        if self.row.get("daemon") is not None:
            # Running, but the tray hasn't read it yet.
            return "Running"
        return {"running": "Running", "starting": "Starting…", "stopping": "Stopping…"}.get(st, "Stopped")

    def problems(self, label: str = "") -> list[Problem]:
        """What needs the user's attention, most urgent first, each with the
        actions that deal with it. label names the service (OneDrive)."""
        out: list[Problem] = []
        st = str(self.row.get("state", "stopped"))
        info = self.row.get("daemon") or {}
        live = self.live
        connectivity = live.connectivity if live else str(info.get("connectivity", ""))
        if self.row.get("failing"):
            out.append(Problem("failed", "error",
                               "The folder isn't synced or mounted. Show Log, in the menu, says why.",
                               ["start", "log"]))
        elif live is None and self.row.get("daemon") is None and st in ("stopped", "inactive"):
            out.append(Problem("stopped", "info", "The folder isn't synced or mounted until it is started.", ["start"]))
        if connectivity == "auth":
            out.append(Problem("signin", "error",
                               f"{self.account(label) or self.remote_name} no longer accepts the saved sign-in. "
                               "Nothing syncs until you sign in again; downloaded files still open.",
                               ["signin"]))
        elif connectivity == "offline" and not (live and live.paused):
            out.append(Problem("offline", "warning",
                               "Can't reach the remote right now. Downloaded files still open, and changes "
                               "upload once it's back.", []))
        elif connectivity == "throttled" and not (live and live.paused):
            out.append(Problem("throttled", "info",
                               f"{label or 'The remote'} asked to slow down for a while. Syncing carries on "
                               "at the pace it allows.", []))
        if live is not None:
            if live.quota_full:
                out.append(Problem("full", "error",
                                   f"{self.account(label) or label or 'The remote'} is full. Uploads wait until "
                                   "there's space; Sync Now tries again.", ["sync"]))
            if live.conflicts:
                out.append(Problem("conflicts", "warning",
                                   f"{plural(live.conflicts, 'file')} changed both here and on the remote: "
                                   "choose which version to keep.", ["resolve"]))
            if live.errors:
                out.append(Problem("errors", "warning",
                                   f"{plural(live.errors, 'file')} failed to sync.", ["activity"]))
            if live.space_warning:
                # Nothing to press: it clears once there is room (or the
                # limit is raised in the settings).
                out.append(Problem("space", "info", "Over the space limit: " + live.space_warning + ".", []))
        return out


def folders(rows: list[dict], live: dict[str, Profile]) -> list[Folder]:
    """Combines `profile list --json` rows with the running daemons (by bus
    name)."""
    out = []
    for r in rows:
        name = str(r.get("name", ""))
        p = live.get(bus_name(name))
        out.append(Folder(r, p))
    return out

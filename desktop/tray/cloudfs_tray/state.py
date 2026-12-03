"""What the tray shows, worked out from the daemons' state (PLAN.md §10.3).

Pure functions over plain data, so they can be tested without a desktop.
"""

from __future__ import annotations

import os
import time
from dataclasses import dataclass, field

# Tray icon names (desktop/icons/hicolor/scalable/status).
ICON_IDLE = "cloudfs-tray-idle"
ICON_SYNCING = "cloudfs-tray-syncing"
ICON_PAUSED = "cloudfs-tray-paused"
ICON_OFFLINE = "cloudfs-tray-offline"
ICON_ATTENTION = "cloudfs-tray-attention"
ICON_ERROR = "cloudfs-tray-error"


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

    @property
    def offline(self) -> bool:
        """Nothing syncs: the remote can't be reached, or refused the sign-in."""
        return self.connectivity in ("offline", "auth")

    @property
    def needs_signin(self) -> bool:
        """The remote refused the saved sign-in (or password): the user has
        to sign in again."""
        return self.connectivity == "auth"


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
        return "cloud-fs: no folders are being synced"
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

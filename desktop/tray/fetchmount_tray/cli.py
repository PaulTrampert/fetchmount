"""Running the fetchmount CLI from the app (PLAN.md §14, M6).

Setting up remotes and profiles goes through the CLI, so there is one
implementation of rclone's set-up flow and of profile handling: a profile
being set up has no daemon to ask. Commands run as QProcesses, so the window
never blocks on one.

`Conversation` speaks the JSON-lines protocol of `fetchmount remote
add|reconnect|edit --json` (cmd/fetchmount/jsonio.go): the settings go in on the
first line (never as arguments: other processes can read those), then
questions come out and answers go in.
"""

from __future__ import annotations

import json
import logging
import os
import shutil
from typing import Callable

from PySide6.QtCore import QObject, QProcess, QTimer, Signal
from shiboken6 import Shiboken

log = logging.getLogger("fetchmount-tray")


def program() -> str:
    """The fetchmount CLI: $FETCHMOUNT_CLI, else fetchmount on PATH."""
    if os.environ.get("FETCHMOUNT_CLI"):
        return os.environ["FETCHMOUNT_CLI"]
    return shutil.which("fetchmount") or "fetchmount"


def error_text(stderr: str, stdout: str = "") -> str:
    """What to show for a failed command: its error line(s), without
    cobra's "Error: " prefix."""
    for line in reversed(stdout.strip().splitlines()):
        if line.startswith("{"):
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if m.get("type") == "error":
                return m.get("message", "")
    text = stderr.strip()
    if text.startswith("Error: "):
        text = text[len("Error: "):]
    return text.replace("\nError: ", "\n") or "The command failed."


# Commands running. They have no Qt parent: a dialog that started one may be
# deleted before it ends, and the command is then left to finish on its own
# (deleting a QProcess kills it; deleting it from its own signal crashes).
_running: set[QObject] = set()


def _keep(obj: QObject) -> None:
    _running.add(obj)


def _release(obj: QObject) -> None:
    # Not from inside the object's own signal: once control is back in the
    # event loop.
    QTimer.singleShot(0, lambda: _running.discard(obj))


def alive(owner: QObject | None) -> bool:
    """Whether owner (a widget that started a command) still exists."""
    return owner is None or Shiboken.isValid(owner)


class Run(QObject):
    """One command. `finished(ok, stdout, stderr)` when it ends; not emitted
    if its owner has been deleted meanwhile."""

    finished = Signal(bool, str, str)

    def __init__(self, args: list[str], owner: QObject | None = None):
        super().__init__()
        self.owner = owner
        self.args = args
        self.proc = QProcess(self)
        self.proc.finished.connect(self._done)
        self.proc.errorOccurred.connect(self._error)
        self._ended = False

    def start(self) -> "Run":
        log.debug("running fetchmount %s", " ".join(self.args))
        _keep(self)
        self.proc.start(program(), self.args)
        self.proc.closeWriteChannel()
        return self

    def _done(self, code: int, status: QProcess.ExitStatus) -> None:
        if self._ended:
            return
        self._ended = True
        out = bytes(self.proc.readAllStandardOutput()).decode(errors="replace")
        err = bytes(self.proc.readAllStandardError()).decode(errors="replace")
        ok = status == QProcess.ExitStatus.NormalExit and code == 0
        if not ok:
            log.info("fetchmount %s failed: %s", " ".join(self.args), err.strip())
        self._emit(ok, out, err)

    def _error(self, e: QProcess.ProcessError) -> None:
        if e == QProcess.ProcessError.FailedToStart and not self._ended:
            self._ended = True
            self._emit(False, "", f"Can't run {program()}: is fetchmount installed?")

    def _emit(self, ok: bool, out: str, err: str) -> None:
        _release(self)
        if alive(self.owner):
            self.finished.emit(ok, out, err)


def run(args: list[str], done: Callable[[bool, str, str], None], owner: QObject | None = None) -> Run:
    """Run fetchmount with args; done(ok, stdout, stderr) is called at the end,
    unless owner (the widget that asked) has been deleted by then."""
    r = Run(args, owner)
    r.finished.connect(done)
    return r.start()


class Conversation(QObject):
    """A `remote add|reconnect|edit --json` run, given its settings.

    Signals: question(dict) to answer with answer(); notice(str); browser(url)
    once the sign-in page is open; done(); failed(message). cancel() ends the
    command (add then removes the half-made remote)."""

    question = Signal(dict)
    notice = Signal(str)
    browser = Signal(str)
    done = Signal()
    failed = Signal(str)

    def __init__(self, args: list[str], settings: dict[str, str] | None = None, owner: QObject | None = None):
        super().__init__()
        self.owner = owner
        self.args = args
        self.settings = settings or {}
        self.proc = QProcess(self)
        self.proc.readyReadStandardOutput.connect(self._read)
        self.proc.finished.connect(self._finished)
        self.proc.errorOccurred.connect(self._error)
        self._buf = b""
        self._ended = False
        self._stderr = b""
        self.proc.readyReadStandardError.connect(self._read_err)

    def start(self) -> "Conversation":
        log.debug("running fetchmount %s (settings: %s)", " ".join(self.args), ", ".join(sorted(self.settings)))
        _keep(self)
        self.proc.start(program(), self.args)
        self.proc.write((json.dumps({"settings": self.settings}) + "\n").encode())
        return self

    def answer(self, value: str) -> None:
        self.proc.write((json.dumps({"answer": value}) + "\n").encode())

    def cancel(self) -> None:
        if self.proc.state() != QProcess.ProcessState.NotRunning:
            self._ended = True
            self.proc.terminate()  # SIGTERM: the CLI cleans up, then exits
            if not self.proc.waitForFinished(5000):
                self.proc.kill()

    @property
    def running(self) -> bool:
        return self.proc.state() != QProcess.ProcessState.NotRunning

    def _read_err(self) -> None:
        self._stderr += bytes(self.proc.readAllStandardError())

    def _read(self) -> None:
        self._buf += bytes(self.proc.readAllStandardOutput())
        while b"\n" in self._buf:
            line, self._buf = self._buf.split(b"\n", 1)
            self._handle(line.decode(errors="replace").strip())

    def _handle(self, line: str) -> None:
        if not line.startswith("{") or not alive(self.owner):
            return
        try:
            m = json.loads(line)
        except ValueError:
            log.warning("fetchmount: not a protocol line: %s", line)
            return
        t = m.get("type")
        if t == "question":
            self.question.emit(m)
        elif t == "notice":
            self.notice.emit(m.get("text", ""))
        elif t == "browser":
            self.browser.emit(m.get("url", ""))
        elif t == "done" and not self._ended:
            self._ended = True
            self.done.emit()
        elif t == "error" and not self._ended:
            self._ended = True
            self.failed.emit(m.get("message", "") or "The set-up failed.")

    def _finished(self, code: int, status: QProcess.ExitStatus) -> None:
        self._read()
        _release(self)
        if self._ended or not alive(self.owner):
            return
        self._ended = True
        if code == 0 and status == QProcess.ExitStatus.NormalExit:
            self.done.emit()
        else:
            self.failed.emit(error_text(self._stderr.decode(errors="replace")))

    def _error(self, e: QProcess.ProcessError) -> None:
        if e == QProcess.ProcessError.FailedToStart and not self._ended:
            self._ended = True
            _release(self)
            if alive(self.owner):
                self.failed.emit(f"Can't run {program()}: is fetchmount installed?")

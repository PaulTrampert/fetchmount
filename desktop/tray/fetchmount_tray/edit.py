"""Changing and removing a folder (PLAN.md §14, M6): sign in again, edit the
connection, remove. All through the fetchmount CLI.

A profile's remote path and local folder can't be changed here: the
profile's database is bound to the remote path, and the local folder holds
the downloaded files (moving it is deferred).
"""

from __future__ import annotations

import json
import os

from PySide6.QtCore import Qt
from PySide6.QtGui import QIcon
from PySide6.QtWidgets import (QButtonGroup, QDialog, QDialogButtonBox, QLabel, QPushButton, QRadioButton,
                               QStackedWidget, QVBoxLayout, QWidget)

from . import cli, providers, state
from .providers import Provider
from .questions import FieldsForm, QuestionForm, Waiting
from .state import Folder


def restart_users(win, remote: str, then=None) -> None:
    """Restart the running profiles that use remote, so they use its new
    settings or sign-in at once."""
    names = [str(r["name"]) for r in win.rows
             if r.get("remote_name") == remote and (r.get("active") in ("active", "activating") or r.get("daemon"))]
    if not names:
        if then:
            then()
        win.reload()
        return
    left = len(names)

    def done(name: str, ok: bool, err: str) -> None:
        nonlocal left
        left -= 1
        if not ok:
            win.error(f"Restarting {name} failed", cli.error_text(err))
        if left == 0:
            if then:
                then()
            win.reload()

    for n in names:
        cli.run(["restart", n], lambda ok, out, err, n=n: done(n, ok, err), win)


def sign_in_again(win, f: Folder, prov: Provider | None) -> None:
    if prov is not None and prov.oauth:
        win.open_dialog(SignInDialog(win, f, prov))
    elif prov is not None:
        win.open_dialog(EditDialog(win, f, prov, focus="pass"))
    else:
        win.error("Sign in again with the command line",
                  f"{f.remote_name} was set up with the command line. Sign in again with:\n\n"
                  f"fetchmount remote reconnect {f.remote_name}")


class SignInDialog(QDialog):
    """A new browser sign-in for an OAuth remote (`remote reconnect --json`)."""

    def __init__(self, win, f: Folder, prov: Provider):
        super().__init__(win)
        self.win, self.f, self.prov = win, f, prov
        self.setObjectName("signin-dialog")
        self.setWindowTitle(f"Sign In to {prov.label} Again — fetchmount")
        self.resize(520, 360)
        lay = QVBoxLayout(self)
        self.stack = QStackedWidget()
        lay.addWidget(self.stack, 1)
        self.waiting = Waiting()
        self.stack.addWidget(self.waiting)
        self.question_box = QWidget()
        self.qlay = QVBoxLayout(self.question_box)
        self.stack.addWidget(self.question_box)
        self.error = QLabel()
        self.error.setObjectName("error")
        self.error.setWordWrap(True)
        self.error.setStyleSheet("color: #da4453;")
        self.error.hide()
        lay.addWidget(self.error)
        self.buttons = QDialogButtonBox(QDialogButtonBox.StandardButton.Cancel)
        self.ok = self.buttons.addButton("Next", QDialogButtonBox.ButtonRole.AcceptRole)
        self.ok.setObjectName("next")
        self.ok.hide()
        self.buttons.rejected.connect(self.reject)
        self.ok.clicked.connect(self._answer)
        lay.addWidget(self.buttons)
        self.question: QuestionForm | None = None
        self.waiting.busy(f"Opening {prov.label}'s sign-in page…")
        shared = [n for n in f.row.get("shared_with") or []]
        if shared:
            self.waiting.busy(f"Opening {prov.label}'s sign-in page… (also used by {', '.join(shared)})")
        self.conv = cli.Conversation(["remote", "reconnect", f.remote_name, "--json"], {"config_is_local": "true"}, self)
        self.conv.browser.connect(lambda url: self.waiting.browser(prov.label, url))
        self.conv.question.connect(self._question)
        self.conv.notice.connect(self._error)
        self.conv.done.connect(self._done)
        self.conv.failed.connect(self._failed)
        self.conv.start()

    def _error(self, text: str) -> None:
        self.error.setText(text)
        self.error.setVisible(bool(text))

    def _question(self, q: dict) -> None:
        while self.qlay.count():
            w = self.qlay.takeAt(0).widget()
            if w:
                w.deleteLater()
        self.question = QuestionForm(q)
        self.qlay.addWidget(self.question)
        self.stack.setCurrentWidget(self.question_box)
        self.ok.show()

    def _answer(self) -> None:
        if self.question is None:
            return
        self.conv.answer(self.question.value())
        self.ok.hide()
        self.waiting.busy("Signing in…")
        self.stack.setCurrentWidget(self.waiting)

    def _done(self) -> None:
        self.waiting.busy(f"Signed in. Restarting {self.f.name}…")
        self.stack.setCurrentWidget(self.waiting)
        restart_users(self.win, self.f.remote_name, then=self.accept)

    def _failed(self, msg: str) -> None:
        self.stack.setCurrentWidget(self.waiting)
        self.waiting.busy("")
        self._error(f"Signing in failed: {msg}")

    def done(self, r: int) -> None:
        if self.conv.running:
            self.conv.cancel()
        super().done(r)


class EditDialog(QDialog):
    """A remote's connection settings: the provider's fields, filled in."""

    def __init__(self, win, f: Folder, prov: Provider, focus: str = ""):
        super().__init__(win)
        self.win, self.f, self.prov, self.focus_key = win, f, prov, focus
        self.setObjectName("edit-dialog")
        self.setWindowTitle(f"Connection of {f.name} — fetchmount")
        self.resize(560, 420)
        self.loaded: dict[str, str] = {}
        self.form: FieldsForm | None = None
        self.lay = QVBoxLayout(self)
        head = QLabel(f"<h3>{prov.label} connection</h3>")
        head.setTextFormat(Qt.TextFormat.RichText)
        self.lay.addWidget(head)
        self.note = QLabel(f"Folder on the remote: {f.remote_path} · on this computer: "
                           f"{state.home_path(str(f.row.get('local', '')))}. These can't be changed: "
                           "add another folder instead.")
        self.note.setWordWrap(True)
        self.note.setEnabled(False)
        self.lay.addWidget(self.note)
        shared = list(f.row.get("shared_with") or [])
        if shared:
            w = QLabel(f"This connection is also used by {', '.join(shared)}: changes apply to "
                       f"{'it' if len(shared) == 1 else 'them'} too.")
            w.setObjectName("shared")
            w.setWordWrap(True)
            self.lay.addWidget(w)
        self.form_box = QVBoxLayout()
        self.lay.addLayout(self.form_box, 1)
        self.error = QLabel()
        self.error.setObjectName("error")
        self.error.setWordWrap(True)
        self.error.setStyleSheet("color: #da4453;")
        self.error.hide()
        self.lay.addWidget(self.error)
        self.buttons = QDialogButtonBox(QDialogButtonBox.StandardButton.Save | QDialogButtonBox.StandardButton.Cancel)
        self.buttons.button(QDialogButtonBox.StandardButton.Save).setObjectName("save")
        self.buttons.button(QDialogButtonBox.StandardButton.Save).setEnabled(False)
        self.buttons.accepted.connect(self.save)
        self.buttons.rejected.connect(self.reject)
        self.lay.addWidget(self.buttons)
        self.secrets: set[str] = set()
        cli.run(["remote", "show", f.remote_name, "--json"], self._shown, self)

    def _shown(self, ok: bool, out: str, err: str) -> None:
        if not ok:
            self._error(cli.error_text(err))
            return
        try:
            v = json.loads(out)
        except ValueError:
            self._error("fetchmount printed something unexpected.")
            return
        self.loaded = dict(v.get("settings") or {})
        self.secrets = set(v.get("secrets") or [])
        self.form = FieldsForm(self.prov.fields, self.loaded, self.secrets)
        self.form_box.addWidget(self.form)
        self.buttons.button(QDialogButtonBox.StandardButton.Save).setEnabled(True)
        if self.focus_key:
            self.form.focus(self.focus_key)

    def _error(self, text: str) -> None:
        self.error.setText(text)
        self.error.setVisible(bool(text))

    def changes(self) -> dict[str, str]:
        """The settings that differ from the remote's (an empty value removes
        one; an empty password keeps it)."""
        values = self.form.values()
        out = {}
        for fl in self.prov.fields:
            new = values.get(fl.key, "")
            if fl.kind == "password":
                if new:
                    out[fl.key] = new
                continue
            if fl.key == "url" and new:
                new = providers.webdav_url(self.prov.preset.get("vendor", "other"), new, values.get("user", ""))
            old = self.loaded.get(fl.key, fl.default if fl.kind != "check" else "false")
            if fl.kind == "file":
                old = os.path.expanduser(old) if old else ""  # the form shows ~ expanded
            if new.strip() != old:
                out[fl.key] = new.strip()
        return out

    def save(self) -> None:
        if self.form is None:
            return
        missing = [fl for fl in self.prov.missing(self.form.values())
                   if not (fl.kind == "password" and fl.key in self.secrets)]
        if missing:
            self._error(f"{missing[0].label} is needed.")
            self.form.focus(missing[0].key)
            return
        changes = self.changes()
        if not changes:
            if self.focus_key:
                # Opened to sign in again, saved as it was: the server side
                # was fixed, say. Restart now rather than wait for the
                # daemon's next try (minutes, after a refused sign-in).
                self.buttons.setEnabled(False)
                restart_users(self.win, self.f.remote_name, then=self.accept)
            else:
                self.accept()
            return
        self.buttons.setEnabled(False)
        conv = cli.Conversation(["remote", "edit", self.f.remote_name, "--json"], changes, self)
        conv.done.connect(lambda: restart_users(self.win, self.f.remote_name, then=self.accept))
        conv.failed.connect(lambda m: (self.buttons.setEnabled(True), self._error(m)))
        conv.start()


class RemoveDialog(QDialog):
    """`fetchmount profile remove`, keeping or deleting the local files."""

    def __init__(self, win, f: Folder):
        super().__init__(win)
        self.win, self.f = win, f
        self.setObjectName("remove-dialog")
        self.setWindowTitle(f"Remove {f.name}? — fetchmount")
        lay = QVBoxLayout(self)
        local = state.home_path(str(f.row.get("local", "")))
        text = QLabel(f"<p><b>Stop syncing {f.name}?</b></p><p>Nothing on the remote is touched.</p>")
        text.setTextFormat(Qt.TextFormat.RichText)
        text.setWordWrap(True)
        lay.addWidget(text)
        self.keep = QRadioButton(f"Keep the downloaded files in {local} (files only in the cloud are removed)")
        self.keep.setObjectName("keep-files")
        self.delete = QRadioButton(f"Delete {local} and everything in it")
        self.delete.setObjectName("delete-files")
        self.keep.setChecked(True)
        group = QButtonGroup(self)
        group.addButton(self.keep)
        group.addButton(self.delete)
        lay.addWidget(self.keep)
        lay.addWidget(self.delete)
        self.pending = int(f.row.get("pending") or 0)
        if f.live is not None:
            self.pending = max(self.pending, f.live.pending)
        if self.pending:
            w = QLabel(f"⚠ {state.plural(self.pending, 'change')} on this computer "
                       f"{'hasn' if self.pending == 1 else 'haven'}'t been uploaded yet and will be lost.")
            w.setObjectName("pending-warning")
            w.setWordWrap(True)
            lay.addWidget(w)
        self.error = QLabel()
        self.error.setObjectName("error")
        self.error.setWordWrap(True)
        self.error.setStyleSheet("color: #da4453;")
        self.error.hide()
        lay.addWidget(self.error)
        self.buttons = QDialogButtonBox(QDialogButtonBox.StandardButton.Cancel)
        self.remove = QPushButton(QIcon.fromTheme("edit-delete"), "Remove Anyway" if self.pending else "Remove")
        self.remove.setObjectName("remove")
        self.buttons.addButton(self.remove, QDialogButtonBox.ButtonRole.DestructiveRole)
        self.remove.clicked.connect(self.go)
        self.buttons.rejected.connect(self.reject)
        lay.addWidget(self.buttons)
        self.description = ""
        if f.remote_name:
            cli.run(["remote", "show", f.remote_name, "--json"], self._shown, self)

    def _shown(self, ok: bool, out: str, err: str) -> None:
        if ok:
            try:
                self.description = (json.loads(out).get("settings") or {}).get("description", "")
            except ValueError:
                pass

    def go(self) -> None:
        args = ["profile", "remove", self.f.name]
        if self.delete.isChecked():
            args += ["--delete-files", "--yes"]
        if self.pending:
            args.append("--force")
        self.buttons.setEnabled(False)
        self.remove.setText("Removing…")
        self.win.busy.add(self.f.name)
        self.win.render()
        cli.run(args, self._removed, self.win)

    def _removed(self, ok: bool, out: str, err: str) -> None:
        self.win.busy.discard(self.f.name)
        if not ok:
            self.buttons.setEnabled(True)
            self.remove.setText("Remove Anyway" if self.pending else "Remove")
            self.error.setText(cli.error_text(err))
            self.error.show()
            self.win.reload()
            return
        # The remote the app made for this profile goes too; one set up with
        # the CLI, or used by another profile, stays.
        if self.description in providers.APP_DESCRIPTIONS and not self.f.row.get("shared_with"):
            cli.run(["remote", "delete", self.f.remote_name], lambda *_: self.win.reload(), self.win)
        self.win.reload()
        self.accept()

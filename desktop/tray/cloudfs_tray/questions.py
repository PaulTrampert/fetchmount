"""Widgets shared by the set-up dialogs (PLAN.md §14, M6): rclone's questions
(whatever a backend still asks after signing in, such as OneDrive's choice
of drive), a "waiting for the browser" view, a form for a provider's fields,
and a picker for folders on a remote."""

from __future__ import annotations

import json
import os

from PySide6.QtCore import Qt, QUrl, Signal
from PySide6.QtGui import QDesktopServices, QIcon
from PySide6.QtWidgets import (QCheckBox, QComboBox, QFileDialog, QFormLayout, QHBoxLayout, QLabel, QLineEdit,
                               QPushButton, QSpinBox, QTreeWidget, QTreeWidgetItem, QVBoxLayout, QWidget)

from . import cli
from .providers import Field

# rclone's questions are named config_*; their help is the question.
# What a few common ones mean, in plainer words.
FRIENDLY = {
    "config_driveid": "Which drive should this folder sync?",
    "config_type": "What kind of OneDrive is it?",
    "config_drive_ok": "Use this drive?",
    "config_change_team_drive": "Sync a shared drive instead of My Drive?",
}


def is_confirm(q: dict) -> bool:
    return bool(q.get("confirm"))


class QuestionForm(QWidget):
    """One of rclone's questions. value() is the answer to send."""

    def __init__(self, q: dict, parent: QWidget | None = None):
        super().__init__(parent)
        self.q = q
        self.setObjectName("question")
        lay = QVBoxLayout(self)
        lay.setContentsMargins(0, 0, 0, 0)
        help_text = q.get("help", "").strip()
        title = FRIENDLY.get(q.get("name", ""))
        if title:
            t = QLabel(f"<b>{title}</b>")
            t.setTextFormat(Qt.TextFormat.RichText)
            lay.addWidget(t)
        if help_text and help_text != title:
            h = QLabel(help_text)
            h.setObjectName("question-help")
            h.setWordWrap(True)
            h.setTextInteractionFlags(Qt.TextInteractionFlag.TextBrowserInteraction)
            h.setOpenExternalLinks(True)
            lay.addWidget(h)
        if q.get("error"):
            e = QLabel(q["error"])
            e.setObjectName("question-error")
            e.setWordWrap(True)
            e.setStyleSheet("color: #da4453;")
            lay.addWidget(e)
        default = str(q.get("default", ""))
        examples = q.get("examples") or []
        if is_confirm(q):
            self.input = QCheckBox("Yes")
            self.input.setChecked(default == "true")
        elif examples:
            self.input = QComboBox()
            self.input.setEditable(not q.get("exclusive"))
            for ex in examples:
                label = ex.get("help") or ex["value"]
                if ex.get("help") and ex["help"] != ex["value"] and q.get("exclusive") is False:
                    label = f"{ex['help']} ({ex['value']})"
                self.input.addItem(label.split("\n")[0], ex["value"])
            i = self.input.findData(default)
            if i >= 0:
                self.input.setCurrentIndex(i)
            elif default and self.input.isEditable():
                self.input.setEditText(default)
        else:
            self.input = QLineEdit(default if not q.get("password") else "")
            if q.get("password"):
                self.input.setEchoMode(QLineEdit.EchoMode.Password)
        self.input.setObjectName("answer")
        self.input.setAccessibleName(title or q.get("name", "answer"))
        lay.addWidget(self.input)
        lay.addStretch(1)

    def value(self) -> str:
        w = self.input
        if isinstance(w, QCheckBox):
            return "true" if w.isChecked() else "false"
        if isinstance(w, QComboBox):
            if w.isEditable() and w.currentText() != w.itemText(w.currentIndex()):
                return w.currentText()
            return str(w.currentData())
        return w.text()


class Waiting(QWidget):
    """Waiting for something: the browser sign-in, or the CLI."""

    def __init__(self, parent: QWidget | None = None):
        super().__init__(parent)
        self.setObjectName("waiting")
        lay = QVBoxLayout(self)
        lay.addStretch(1)
        self.text = QLabel()
        self.text.setObjectName("waiting-text")
        self.text.setWordWrap(True)
        self.text.setAlignment(Qt.AlignmentFlag.AlignCenter)
        self.text.setTextFormat(Qt.TextFormat.RichText)
        self.text.setOpenExternalLinks(True)
        lay.addWidget(self.text)
        self.again = QPushButton(QIcon.fromTheme("internet-web-browser"), "Open the Browser Again")
        self.again.setObjectName("browser-again")
        self.again.hide()
        lay.addWidget(self.again, 0, Qt.AlignmentFlag.AlignHCenter)
        lay.addStretch(1)
        self._url = ""
        self.again.clicked.connect(lambda: QDesktopServices.openUrl(QUrl(self._url)))

    def busy(self, text: str) -> None:
        self.text.setText(text)
        self.again.hide()

    def browser(self, service: str, url: str) -> None:
        self._url = url
        self.text.setText(f"<p><b>Sign in to {service} in your web browser.</b></p>"
                          "<p>A sign-in page has opened. Once you've signed in and allowed access, "
                          "come back here.</p>"
                          f"<p>If no page opened, <a href=\"{url}\">open it here</a>.</p>")
        self.again.show()


class FieldsForm(QWidget):
    """A provider's fields (providers.Field) as a form."""

    changed = Signal()

    def __init__(self, fields: list[Field], values: dict[str, str] | None = None,
                 secrets_set: set[str] | None = None, parent: QWidget | None = None):
        super().__init__(parent)
        self.fields = fields
        self.widgets: dict[str, QWidget] = {}
        form = QFormLayout(self)
        values = values or {}
        for f in fields:
            v = values.get(f.key, f.default)
            if f.kind == "choice":
                w = QComboBox()
                for value, label in f.choices:
                    w.addItem(label, value)
                i = w.findData(v)
                w.setCurrentIndex(max(i, 0))
                w.currentIndexChanged.connect(self.changed)
            elif f.kind == "check":
                w = QCheckBox()
                w.setChecked(v == "true")
                w.toggled.connect(self.changed)
            elif f.kind == "number":
                w = QSpinBox()
                w.setRange(1, 65535)
                w.setValue(int(v) if str(v).isdigit() else int(f.default or 1))
                w.valueChanged.connect(self.changed)
            elif f.kind == "file":
                w = QWidget()
                h = QHBoxLayout(w)
                h.setContentsMargins(0, 0, 0, 0)
                edit = QLineEdit(v)
                edit.setPlaceholderText(f.placeholder)
                edit.setAccessibleName(f.label)
                edit.textChanged.connect(self.changed)
                h.addWidget(edit, 1)
                pick = QPushButton(QIcon.fromTheme("document-open"), "Choose…")
                pick.clicked.connect(lambda _=False, e=edit: self._pick(e))
                h.addWidget(pick)
                w.edit = edit  # type: ignore[attr-defined]
            else:
                w = QLineEdit("" if f.kind == "password" else v)
                w.setPlaceholderText("(unchanged)" if f.kind == "password" and f.key in (secrets_set or set())
                                     else f.placeholder)
                if f.kind == "password":
                    w.setEchoMode(QLineEdit.EchoMode.Password)
                w.textChanged.connect(self.changed)
            w.setObjectName(f"field:{f.key}")
            if f.kind != "file":  # the text box inside has the name
                w.setAccessibleName(f.label)
            self.widgets[f.key] = w
            label = f.label + ("" if f.required or f.kind not in ("text", "password", "file") else " (optional)")
            form.addRow(label, w)
            if f.help:
                h = QLabel(f.help)
                h.setWordWrap(True)
                h.setTextFormat(Qt.TextFormat.RichText)
                h.setOpenExternalLinks(True)
                h.setEnabled(False)  # secondary text
                h.setTextInteractionFlags(Qt.TextInteractionFlag.TextBrowserInteraction)
                form.addRow("", h)

    def _pick(self, edit: QLineEdit) -> None:
        start = os.path.expanduser(edit.text() or "~/.ssh")
        path, _ = QFileDialog.getOpenFileName(self, "Choose a Key File", start)
        if path:
            edit.setText(path)

    def values(self) -> dict[str, str]:
        out = {}
        for f in self.fields:
            w = self.widgets[f.key]
            if isinstance(w, QComboBox):
                out[f.key] = str(w.currentData())
            elif isinstance(w, QCheckBox):
                out[f.key] = "true" if w.isChecked() else "false"
            elif isinstance(w, QSpinBox):
                out[f.key] = str(w.value())
            elif hasattr(w, "edit"):
                out[f.key] = os.path.expanduser(w.edit.text().strip()) if w.edit.text().strip() else ""
            else:
                out[f.key] = w.text()
        return out

    def focus(self, key: str) -> None:
        w = self.widgets.get(key)
        if w is not None:
            (getattr(w, "edit", None) or w).setFocus()


class RemoteFolders(QTreeWidget):
    """The folders on a remote, listed as they are opened. path() is the
    chosen one, relative to the remote's top ("" for the top)."""

    loaded = Signal(bool, str)  # the top was listed (ok, error)

    def __init__(self, remote: str, top_label: str, parent: QWidget | None = None):
        super().__init__(parent)
        self.remote = remote
        self.setObjectName("remote-folders")
        self.setHeaderHidden(True)
        self.setAccessibleName("Folders on the remote")
        self.top = QTreeWidgetItem([top_label])
        self.top.setIcon(0, QIcon.fromTheme("folder-cloud", QIcon.fromTheme("folder")))
        self.top.setData(0, Qt.ItemDataRole.UserRole, "")
        self.addTopLevelItem(self.top)
        self.setCurrentItem(self.top)
        self.itemExpanded.connect(self._expand)
        self._list(self.top, first=True)

    def _list(self, item: QTreeWidgetItem, first: bool = False) -> None:
        path = item.data(0, Qt.ItemDataRole.UserRole)
        item.setData(0, Qt.ItemDataRole.UserRole + 1, "listing")
        loading = QTreeWidgetItem(["Loading…"])
        loading.setDisabled(True)
        item.addChild(loading)

        def done(ok: bool, out: str, err: str) -> None:
            item.takeChildren()
            item.setData(0, Qt.ItemDataRole.UserRole + 1, "listed" if ok else "")
            if not ok:
                bad = QTreeWidgetItem([f"Can't list it: {cli.error_text(err)}"])
                bad.setDisabled(True)
                item.addChild(bad)
                if first:
                    self.loaded.emit(False, cli.error_text(err))
                return
            try:
                entries = json.loads(out) or []
            except ValueError:
                entries = []
            for e in entries:
                child = QTreeWidgetItem([e["name"]])
                child.setIcon(0, QIcon.fromTheme("folder"))
                child.setData(0, Qt.ItemDataRole.UserRole, f"{path}/{e['name']}".lstrip("/"))
                child.setChildIndicatorPolicy(QTreeWidgetItem.ChildIndicatorPolicy.ShowIndicator)
                item.addChild(child)
            if not entries:
                item.setChildIndicatorPolicy(QTreeWidgetItem.ChildIndicatorPolicy.DontShowIndicator)
            item.setExpanded(True)
            if first:
                self.loaded.emit(True, "")

        cli.run(["remote", "ls", f"{self.remote}:{path}", "--json", "--dirs"], done, self)

    def _expand(self, item: QTreeWidgetItem) -> None:
        if not item.data(0, Qt.ItemDataRole.UserRole + 1):
            self._list(item)

    def path(self) -> str:
        sel = self.selectedItems()  # what accessibility tools set
        item = (sel[0] if sel else None) or self.currentItem() or self.top
        p = item.data(0, Qt.ItemDataRole.UserRole)
        return p if isinstance(p, str) else ""

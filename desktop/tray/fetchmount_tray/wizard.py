"""Adding a folder (PLAN.md §14, M6): choose a service → its server, if it has
one → sign in → whatever rclone still asks → the folder on the remote → the
folder on this computer. The remote is made with `fetchmount remote add --json`
(rclone's own flow, OAuth in the browser included) and the profile with
`fetchmount init`, which also starts it.

The remote is named after the profile, and carries providers.APP_DESCRIPTION
so that removing the profile removes it too. If the dialog is closed before
the end, the remote it made is deleted again.
"""

from __future__ import annotations

import json
import os

from PySide6.QtCore import Qt
from PySide6.QtGui import QIcon
from PySide6.QtWidgets import (QDialog, QFileDialog, QFormLayout, QHBoxLayout, QLabel, QLineEdit, QListWidget,
                               QListWidgetItem, QPushButton, QStackedWidget, QVBoxLayout, QWidget)

from . import cli, providers, state
from .providers import Provider
from .questions import FieldsForm, QuestionForm, RemoteFolders, Waiting


def local_problem(path: str, others: list[str]) -> str:
    """Why path can't be a new profile's folder ("" if it can): it must be
    new or empty (its files would be taken for the remote's), and not
    inside or around another profile's folder."""
    if not path:
        return "Choose a folder."
    if not os.path.isabs(path):
        return "The folder must be a full path."
    p = os.path.normpath(path)
    for o in others:
        o = os.path.normpath(o)
        if p == o or p.startswith(o.rstrip("/") + "/") or o.startswith(p.rstrip("/") + "/"):
            return f"{state.home_path(o)} is already synced: choose a folder outside it."
    if os.path.exists(p):
        if not os.path.isdir(p):
            return f"{state.home_path(p)} is a file."
        if os.listdir(p):
            return f"{state.home_path(p)} isn't empty: choose a new or empty folder."
    return ""


class Page(QWidget):
    """A page with a heading."""

    def __init__(self, title: str, name: str, parent: QWidget | None = None):
        super().__init__(parent)
        self.setObjectName(name)
        self.lay = QVBoxLayout(self)
        self.heading = QLabel(f"<h3>{title}</h3>")
        self.heading.setTextFormat(Qt.TextFormat.RichText)
        self.lay.addWidget(self.heading)

    def set_title(self, title: str) -> None:
        self.heading.setText(f"<h3>{title}</h3>")


class AddDialog(QDialog):
    def __init__(self, win, parent: QWidget | None = None):
        super().__init__(parent or win)
        self.win = win
        self.setObjectName("add-dialog")
        self.setWindowTitle("Add a Synced Folder — fetchmount")
        self.resize(620, 520)
        self.provider: Provider | None = None
        self.remote = ""  # the remote made so far ("" until it exists)
        self.conv: cli.Conversation | None = None
        self.taken_remotes: set[str] = set()
        self.history: list[QWidget] = []
        self.finished_ok = False
        self.initing = False  # fetchmount init is running: the dialog can't close
        self.deleting = 0  # remote deletions still running
        self.remotes_known = False  # remote list --json has answered
        self.make_when_known = False
        self.closed = False
        self._local_edited = False

        outer = QVBoxLayout(self)
        self.stack = QStackedWidget()
        outer.addWidget(self.stack, 1)
        self.error = QLabel()
        self.error.setObjectName("error")
        self.error.setWordWrap(True)
        self.error.setTextInteractionFlags(Qt.TextInteractionFlag.TextSelectableByMouse)
        self.error.setStyleSheet("color: #da4453;")
        self.error.hide()
        outer.addWidget(self.error)
        buttons = QHBoxLayout()
        outer.addLayout(buttons)
        self.back = QPushButton(QIcon.fromTheme("go-previous"), "Back")
        self.back.setObjectName("back")
        self.back.clicked.connect(self.go_back)
        buttons.addWidget(self.back)
        buttons.addStretch(1)
        self.cancel = QPushButton("Cancel")
        self.cancel.setObjectName("cancel")
        self.cancel.clicked.connect(self.reject)
        buttons.addWidget(self.cancel)
        self.next = QPushButton(QIcon.fromTheme("go-next"), "Next")
        self.next.setObjectName("next")
        self.next.setDefault(True)
        self.next.clicked.connect(self.go_next)
        buttons.addWidget(self.next)

        self._build_provider_page()
        self.server_page = Page("", "server-page")
        self.signin_page = Page("", "signin-page")
        self.waiting_page = Page("", "waiting-page")
        self.waiting = Waiting()
        self.waiting_page.lay.addWidget(self.waiting)
        self.question_page = Page("A Few More Questions", "question-page")
        self.question: QuestionForm | None = None
        self.folder_page = Page("Folder to Sync", "folder-page")
        self.folders: RemoteFolders | None = None
        self._build_local_page()
        for p in (self.server_page, self.signin_page, self.waiting_page, self.question_page, self.folder_page,
                  self.local_page):
            self.stack.addWidget(p)
        self.show_page(self.provider_page, record=False)
        cli.run(["remote", "list", "--json"], self._got_remotes, self)

    # -- pages -------------------------------------------------------------

    def _build_provider_page(self) -> None:
        self.provider_page = Page("Where Are Your Files?", "provider-page")
        self.list = QListWidget()
        self.list.setObjectName("providers")
        self.list.setAccessibleName("Services")
        for p in providers.PROVIDERS:
            item = QListWidgetItem(QIcon.fromTheme(p.icon, QIcon.fromTheme("fetchmount")), f"{p.label}\n{p.description}")
            item.setData(Qt.ItemDataRole.UserRole, p.id)
            item.setData(Qt.ItemDataRole.AccessibleTextRole, p.label)
            self.list.addItem(item)
        self.list.setIconSize(self.list.iconSize() * 2)
        self.list.setSpacing(2)
        self.list.itemDoubleClicked.connect(lambda _: self.go_next())
        self.list.currentRowChanged.connect(lambda _: self._update_buttons())
        # Selecting (accessibility tools do) makes the item current too.
        self.list.itemSelectionChanged.connect(
            lambda: self.list.selectedItems() and self.list.setCurrentItem(self.list.selectedItems()[0]))
        self.provider_page.lay.addWidget(self.list)
        more = QLabel("Other services and protocols (S3, Dropbox, and every other rclone remote) can be set up "
                      "with the command line: <tt>fetchmount remote add</tt>, then <tt>fetchmount init</tt>.")
        more.setWordWrap(True)
        more.setTextFormat(Qt.TextFormat.RichText)
        more.setEnabled(False)
        self.provider_page.lay.addWidget(more)
        self.stack.addWidget(self.provider_page)

    def _build_local_page(self) -> None:
        self.local_page = Page("Folder on This Computer", "local-page")
        form = QFormLayout()
        self.local_page.lay.addLayout(form)
        self.name = QLineEdit()
        self.name.setObjectName("name")
        self.name.setAccessibleName("Name")
        self.name.textEdited.connect(self._name_edited)
        form.addRow("Name", self.name)
        row = QWidget()
        h = QHBoxLayout(row)
        h.setContentsMargins(0, 0, 0, 0)
        self.local = QLineEdit()
        self.local.setObjectName("local")
        self.local.setAccessibleName("Local folder")
        self.local.textEdited.connect(self._local_edited_now)
        h.addWidget(self.local, 1)
        pick = QPushButton(QIcon.fromTheme("document-open-folder", QIcon.fromTheme("folder-open")), "Choose…")
        pick.clicked.connect(self._pick_local)
        h.addWidget(pick)
        form.addRow("Folder", row)
        note = QLabel("A new or empty folder. Everything on the remote shows up in it straight away; files "
                      "download when you open them, and changes you make there are uploaded.")
        note.setWordWrap(True)
        note.setEnabled(False)
        self.local_page.lay.addWidget(note)
        self.local_page.lay.addStretch(1)

    def show_page(self, page: QWidget, record: bool = True) -> None:
        cur = self.stack.currentWidget()
        if record and cur is not None and cur is not page and cur not in (self.waiting_page,):
            self.history.append(cur)
        self.stack.setCurrentWidget(page)
        self.set_error("")
        self._update_buttons()

    def set_error(self, text: str) -> None:
        self.error.setText(text)
        self.error.setVisible(bool(text))

    def _update_buttons(self) -> None:
        page = self.stack.currentWidget()
        waiting = page is self.waiting_page
        self.next.setVisible(not waiting)
        self.next.setText("Add Folder" if page is self.local_page else "Next")
        self.next.setEnabled(not (page is self.provider_page and self.list.currentRow() < 0)
                             and not self.deleting)
        # Once the remote exists, going back past the folder pages would
        # mean making it again.
        self.back.setEnabled(bool(self.history) and not waiting and
                             (not self.remote or page is self.local_page) and page is not self.question_page)

    def go_back(self) -> None:
        if self.history:
            page = self.history.pop()
            self.stack.setCurrentWidget(page)
            self.set_error("")
            self._update_buttons()

    def go_next(self) -> None:
        page = self.stack.currentWidget()
        if page is self.provider_page:
            item = self.list.currentItem()
            if item is None:
                return
            self.choose(providers.BY_ID[item.data(Qt.ItemDataRole.UserRole)])
        elif page is self.server_page:
            missing = self.provider.missing(self.server_form.values(), self.provider.server)
            if missing:
                self.set_error(f"{missing[0].label} is needed.")
                self.server_form.focus(missing[0].key)
                return
            self.show_page(self.signin_page)
        elif page is self.signin_page:
            missing = self.provider.missing(self.signin_form.values(), self.provider.auth)
            if missing:
                self.set_error(f"{missing[0].label} is needed.")
                self.signin_form.focus(missing[0].key)
                return
            self.make_remote()
        elif page is self.question_page and self.question is not None and self.conv is not None:
            answer = self.question.value()
            self.waiting.busy("Setting up the connection…")
            self.show_page(self.waiting_page, record=False)
            self.conv.answer(answer)
        elif page is self.folder_page:
            self._prepare_local_page()
            self.show_page(self.local_page)
            self.name.setFocus()
        elif page is self.local_page:
            self.finish()

    def choose(self, p: Provider) -> None:
        self.provider = p
        self._clear(self.server_page)
        self._clear(self.signin_page)
        self.server_form = FieldsForm(p.server)
        self.server_page.set_title(f"{p.label}: Server" if p.rclone_type != "onedrive" else "OneDrive: Account Type")
        self.server_page.lay.addWidget(self.server_form)
        self.server_page.lay.addStretch(1)
        self.signin_form = FieldsForm(p.auth)
        self.signin_page.set_title(f"Sign In to {p.label}")
        if p.oauth:
            text = QLabel(f"Next opens {p.label}'s sign-in page in your web browser. Sign in there and allow "
                          "fetchmount to access your files; then come back here.")
            text.setWordWrap(True)
            self.signin_page.lay.addWidget(text)
        self.signin_page.lay.addWidget(self.signin_form)
        self.signin_page.lay.addStretch(1)
        self.show_page(self.server_page if p.server else self.signin_page)

    @staticmethod
    def _clear(page: Page) -> None:
        while page.lay.count() > 1:
            item = page.lay.takeAt(1)
            if item.widget() is not None:
                item.widget().deleteLater()

    # -- the remote ----------------------------------------------------------

    def _got_remotes(self, ok: bool, out: str, err: str) -> None:
        if ok:
            try:
                self.taken_remotes = {r["name"] for r in json.loads(out) or []}
            except ValueError:
                pass
        self.remotes_known = True
        if self.make_when_known and not self.closed:
            self.make_when_known = False
            self.make_remote()

    def taken_names(self) -> set[str]:
        return self.taken_remotes | {str(r.get("name")) for r in self.win.rows} | \
            {str(r.get("remote_name")) for r in self.win.rows}

    def make_remote(self) -> None:
        p = self.provider
        if not self.remotes_known:
            # The new remote's name must not clash with one set up with the
            # CLI: wait for the list.
            self.make_when_known = True
            self.waiting.busy(f"Connecting to {p.label}…")
            self.show_page(self.waiting_page)
            return
        values = {**self.server_form.values(), **self.signin_form.values()}
        settings = p.settings(values)
        settings["description"] = providers.APP_DESCRIPTION
        if p.oauth:
            settings["config_is_local"] = "true"  # sign in with this computer's browser
        name = providers.unique_name(p.label, self.taken_names())
        self.remote = name
        self.waiting.busy(f"Connecting to {p.label}…")
        self.show_page(self.waiting_page)
        conv = cli.Conversation(["remote", "add", name, p.rclone_type, "--json"], settings, self)
        conv.question.connect(self._question)
        conv.notice.connect(lambda t: self.set_error(t))
        conv.browser.connect(lambda url: self.waiting.browser(p.label, url))
        conv.done.connect(self._remote_made)
        conv.failed.connect(self._remote_failed)
        self.conv = conv.start()

    def _question(self, q: dict) -> None:
        self._clear(self.question_page)
        self.question = QuestionForm(q)
        self.question_page.lay.addWidget(self.question)
        self.show_page(self.question_page, record=False)
        self.question.input.setFocus()

    def _remote_failed(self, msg: str) -> None:
        self.conv = None
        self.remote = ""  # the CLI removed it
        page = self.signin_page
        self.stack.setCurrentWidget(page)
        self._update_buttons()
        self.set_error(f"Couldn't set up the connection: {msg}")

    def _remote_made(self) -> None:
        self.conv = None
        self.waiting.busy("Looking at the folders…")
        self._clear(self.folder_page)
        text = QLabel(f"Choose the folder on {self.provider.label} to sync. Its top is the whole account.")
        text.setWordWrap(True)
        self.folder_page.lay.addWidget(text)
        self.folders = RemoteFolders(self.remote, f"{self.provider.label} (everything)")
        self.folders.loaded.connect(self._listed)
        self.folder_page.lay.addWidget(self.folders, 1)

    def _listed(self, ok: bool, err: str) -> None:
        if ok:
            self.show_page(self.folder_page)
            self.folders.setFocus()
            return
        # Signed in but can't list: wrong server path, or credentials the
        # server only checks now. Start again from the sign-in page.
        self._delete_remote()
        self.history = [h for h in self.history if h is not self.signin_page]
        self.stack.setCurrentWidget(self.signin_page)
        self._update_buttons()
        self.set_error(f"Couldn't open {self.provider.label}: {err}")

    def _delete_remote(self) -> None:
        """Delete the remote made so far. Next waits for it, so a new
        attempt can't race it for the name."""
        if not self.remote:
            return
        self.deleting += 1

        def done(*_):
            if self.closed:
                return
            self.deleting -= 1
            self._update_buttons()

        cli.run(["remote", "delete", self.remote], done, self.win)
        self.remote = ""
        self._update_buttons()

    # -- the profile ---------------------------------------------------------

    def _name_edited(self, text: str) -> None:
        if not self._local_edited:
            self.local.setText(os.path.join(os.path.expanduser("~/Cloud"), text) if text else "")

    def _local_edited_now(self, _: str) -> None:
        self._local_edited = True

    def _pick_local(self) -> None:
        start = self.local.text() or os.path.expanduser("~")
        while start and not os.path.isdir(start):
            start = os.path.dirname(start)
        d = QFileDialog.getExistingDirectory(self, "Choose a Folder", start)
        if d:
            self.local.setText(d)
            self._local_edited = True

    def _prepare_local_page(self) -> None:
        if not self.name.text():
            taken = {str(r.get("name")) for r in self.win.rows}
            self.name.setText(providers.unique_name(self.provider.label, taken))
            self._name_edited(self.name.text())

    def finish(self) -> None:
        name = self.name.text().strip()
        local = os.path.expanduser(self.local.text().strip())
        if not providers.valid_name(name):
            self.set_error("The name can have letters, digits, '.', '_' and '-' (no spaces), "
                           "and starts with a letter or digit.")
            return
        if name in {str(r.get("name")) for r in self.win.rows}:
            self.set_error(f"There is already a folder called {name}.")
            return
        problem = local_problem(local, [str(r.get("local", "")) for r in self.win.rows])
        if problem:
            self.set_error(problem)
            return
        remote_path = self.folders.path() if self.folders else ""
        self.waiting.busy(f"Setting up {name}…")
        self.show_page(self.waiting_page)
        self.cancel.setEnabled(False)
        self.initing = True

        def init(*_):
            cli.run(["init", name, "--local", local, "--remote", f"{self.remote}:{remote_path}"], self._inited, self)

        if name != self.remote:
            if name in self.taken_remotes:
                self.cancel.setEnabled(True)
                self.initing = False
                self.show_page(self.local_page, record=False)
                self.set_error(f"A remote called {name} already exists (set up with the command line): "
                               "choose another name.")
                return

            def renamed(ok: bool, out: str, err: str) -> None:
                if not ok:
                    self.cancel.setEnabled(True)
                    self.initing = False
                    self.show_page(self.local_page, record=False)
                    self.set_error(cli.error_text(err))
                    return
                self.remote = name
                init()

            cli.run(["remote", "rename", self.remote, name], renamed, self)
        else:
            init()

    def _inited(self, ok: bool, out: str, err: str) -> None:
        self.cancel.setEnabled(True)
        self.initing = False
        if ok:
            self.finished_ok = True
            self.win.reload()
            self.accept()
            return
        msg = cli.error_text(err)
        if "The profile is set up" in msg:
            # Added, but it didn't start: the window shows it, with its log.
            self.finished_ok = True
            self.win.reload()
            self.accept()
            self.win.error("The folder was added but didn't start", msg)
            return
        self.show_page(self.local_page, record=False)
        self.set_error(msg)

    # -- closing -------------------------------------------------------------

    def done(self, r: int) -> None:
        if self.initing:
            return  # init is using the remote; it ends soon
        self.closed = True
        if self.conv is not None:
            self.conv.cancel()  # the CLI removes the half-made remote
            self.conv = None
            self.remote = ""
        if not self.finished_ok:
            self._delete_remote()
        super().done(r)

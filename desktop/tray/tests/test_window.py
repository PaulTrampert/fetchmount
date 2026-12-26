"""The app's window against a fake fetchmount CLI (fake_fetchmount.py) and the fake
daemon, on a private session bus, without a display. Run through
run_tests.sh."""

import json
import os
import sys
import tempfile
import unittest

import dbus
import dbus.mainloop.glib

dbus.mainloop.glib.DBusGMainLoop(set_as_default=True)

from PySide6.QtGui import QAction, QFontDatabase, QGuiApplication  # noqa: E402
from PySide6.QtWidgets import (QApplication, QCheckBox, QComboBox, QLabel, QLineEdit, QMessageBox,  # noqa: E402
                               QPlainTextEdit, QPushButton, QTreeWidget, QWidget)

from fetchmount_tray import providers  # noqa: E402
from fetchmount_tray.conflicts import ConflictWindow  # noqa: E402
from fetchmount_tray.daemons import Daemons  # noqa: E402
from fetchmount_tray.window import MainWindow  # noqa: E402
from test_tray import Fake, Online, until  # noqa: E402

app = QApplication.instance() or QApplication(sys.argv[:1])
HERE = os.path.dirname(os.path.abspath(__file__))

# What `fetchmount about --json` prints (internal/about), cut down: the
# Nemo extension isn't installed, and the daemon of work is an older build.
ABOUT = {
    "name": "fetchmount", "description": "fetchmount makes a folder on a remote store look like a local folder.",
    "version": "0.0.4", "commit": "abc1234", "url": "https://github.com/PaulTrampert/fetchmount",
    "bugs_url": "https://github.com/PaulTrampert/fetchmount/issues", "license": "MIT",
    "copyright": "Copyright (c) 2026 Paul Trampert", "license_text": "MIT License\n\nCopyright (c) 2026 Paul Trampert\n",
    "third_party": [{"path": "github.com/rclone/rclone", "version": "v1.73.0", "license": "MIT"},
                    {"path": "github.com/hanwen/go-fuse/v2", "version": "v2.11.0", "license": "BSD-3-Clause"},
                    {"path": "golang.org/x/sys", "version": "v0.49.0", "license": "BSD-3-Clause"}],
    "components": {"version": "0.0.4", "commit": "abc1234", "components": [
        {"name": "fetchmount", "title": "Command-line tool", "installed": True, "path": "/usr/bin/fetchmount",
         "version": "0.0.4", "commit": "abc1234", "mismatch": False},
        {"name": "nemo", "title": "Nemo extension", "installed": False, "mismatch": False}],
        "daemons": [{"profile": "work", "version": "0.0.3", "commit": "0000000", "mismatch": True}]},
    "config_file": "/home/u/.config/fetchmount/config.toml", "config_dir": "/home/u/.config/fetchmount",
    "remotes_file": "/home/u/.config/fetchmount/remotes.conf", "data_dir": "/home/u/.local/state/fetchmount",
    "profiles": [{"name": "gone", "configured": False, "state": "running"},
                 {"name": "home", "configured": True, "state": "failed (exit-code)"},
                 {"name": "work", "configured": True, "state": "running"}],
    "text": "fetchmount 0.0.4 (abc1234)\n…the text form…\n",
}

SFTP_ROW = {"name": "nas", "local": "/tmp/Nas", "remote": "nas:media", "remote_name": "nas", "remote_type": "sftp",
            "server": "nas.lan", "user": "me", "state": "stopped", "failing": False, "at_login": False,
            "systemd": True, "pending": 0}


class WindowTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.state_path = os.path.join(self.dir, "state.json")
        self.write({})
        os.environ["FAKE_FETCHMOUNT_STATE"] = self.state_path
        os.environ["FETCHMOUNT_CLI"] = os.path.join(HERE, "fake_fetchmount.py")
        self.daemons = Daemons(dbus.SessionBus())
        self.win = MainWindow(self.daemons, ConflictWindow(self.daemons))
        self.addCleanup(self.win.close)

    def write(self, st):
        with open(self.state_path, "w") as f:
            json.dump(st, f)

    def calls(self):
        with open(self.state_path) as f:
            return json.load(f).get("calls", [])

    def args(self):
        return [" ".join(c["args"]) for c in self.calls()]

    def load(self, **st):
        self.write(st)
        self.win.present()
        until("listed", lambda: self.win.loaded and self.win._listing is None)

    def row(self, name):
        return self.win.scroll.widget().findChild(QWidget, f"folder:{name}")

    def button(self, parent, name):
        b = parent.findChild(QPushButton, name)
        self.assertIsNotNone(b, f"no button {name}")
        return b

    def test_empty(self):
        self.load(rows=[])
        self.assertIsNotNone(self.win.scroll.widget().findChild(QLabel, "empty"))

    def test_stopped_and_failed(self):
        self.load(rows=[SFTP_ROW, dict(SFTP_ROW, name="bad", local="/tmp/Bad", failing=True, state="failed (exit-code)")])
        nas = self.row("nas")
        self.assertIsNotNone(nas.findChild(QWidget, "problem-stopped"))
        self.assertIn("me@nas.lan", nas.findChild(QLabel, "where").text())
        bad = self.row("bad")
        self.assertEqual(bad.findChild(QLabel, "status").text(), "Stopped after an error")
        self.assertIsNotNone(bad.findChild(QWidget, "problem-failed"))
        self.button(bad, "action:start").click()
        until("start called", lambda: "start bad" in self.args())

    def test_needs_signin_live(self):
        fake = Fake("od", "/tmp/OneDrive")
        self.addCleanup(fake.stop)
        fake.do("connectivity auth")
        row = dict(SFTP_ROW, name="od", local="/tmp/OneDrive", remote="od:", remote_name="od", remote_type="onedrive",
                   state="running", active="active")
        self.load(rows=[row], shows={"od": {"name": "od", "type": "onedrive", "settings": {}, "secrets": ["token"]}},
                  scripts={"reconnect": [{"type": "browser", "url": "http://127.0.0.1:53682/auth"},
                                         {"type": "question", "name": "config_driveid", "examples": [
                                             {"value": "d1", "help": "OneDrive (personal)"}], "exclusive": True}]})
        until("banner", lambda: self.row("od") and self.row("od").findChild(QWidget, "problem-signin"))
        self.button(self.row("od"), "action:signin").click()
        dlg = self.win.dialog
        until("question", lambda: dlg.findChild(QWidget, "question") is not None)
        self.assertIn("Which drive", dlg.findChild(QWidget, "question").findChild(QLabel).text())
        dlg.findChild(QPushButton, "next").click()
        until("restarted", lambda: "restart od" in self.args())
        rec = next(c for c in self.calls() if c["args"][:2] == ["remote", "reconnect"])
        self.assertEqual(rec["settings"], {"config_is_local": "true"})
        self.assertEqual(rec["answers"], ["d1"])

    def test_view_online(self):
        # Only on the folder whose service has a web page for it.
        web = Online(self, "/tmp/Drive")
        drive, work = Fake("drive", "/tmp/Drive"), Fake("work", "/tmp/Work")
        self.addCleanup(drive.stop)
        self.addCleanup(work.stop)
        rows = [dict(SFTP_ROW, name=n, local=f"/tmp/{n.title()}", state="running", active="active")
                for n in ("drive", "work", "nas")]
        self.load(rows=rows)
        until("offered", lambda: self.row("drive").findChild(QPushButton, "view-online"))
        until("work is read", lambda: "/tmp/Work" in web.reads and self.row("work").findChild(QPushButton, "space"))
        for name in ("work", "nas"):
            self.assertIsNone(self.row(name).findChild(QPushButton, "view-online"))
        drive.do("web / https://web.example/root")
        self.button(self.row("drive"), "view-online").click()
        until("opened", lambda: web.opened == ["https://web.example/root"])

        # A failure is shown over the window.
        drive.do("web / file:///etc/passwd")
        self.button(self.row("drive"), "view-online").click()
        until("error shown", lambda: self.win.findChildren(QMessageBox))
        box = self.win.findChildren(QMessageBox)[0]
        self.assertEqual(box.text(), "not a web address: file:///etc/passwd")
        self.assertEqual(len(web.opened), 1)
        box.close()

    def test_conflicts(self):
        # A conflict is a line of the folder's row, with a button that opens the
        # conflict window on that folder's conflicts only.
        work, other = Fake("work", "/tmp/Work"), Fake("other", "/tmp/Other")
        self.addCleanup(work.stop)
        self.addCleanup(other.stop)
        work.do("conflict both-changed d/a.txt d/a (conflict).txt")
        other.do("conflict local-deleted b.txt")
        rows = [dict(SFTP_ROW, name=n, local=f"/tmp/{n.title()}", state="running", active="active")
                for n in ("work", "other", "nas")]
        self.load(rows=rows)
        until("marked", lambda: self.row("work") is not None and self.row("work").findChild(QPushButton, "action:resolve"))
        self.assertIsNotNone(self.row("work").findChild(QWidget, "problem-conflicts"))
        # The folder's local usage, from the daemon (the fake's 1 KiB).
        self.assertEqual(self.row("work").findChild(QLabel, "usage").text(), "1 KiB on this device")
        self.assertIsNone(self.row("nas").findChild(QLabel, "usage"))
        self.assertIsNone(self.row("nas").findChild(QPushButton, "action:resolve"))
        self.button(self.row("work"), "action:resolve").click()
        cw = self.win.conflicts
        until("scoped", lambda: cw.isVisible() and cw.summary.text() == "1 unresolved conflict in work")
        self.assertEqual(cw.windowTitle(), "Sync Conflicts in work — fetchmount")
        cw.present()  # from the tray: every folder
        until("all", lambda: cw.summary.text() == "2 unresolved conflicts")
        cw.close()

    def test_space_view(self):
        # A running folder's usage line opens its space view; a stopped
        # folder has neither. Opened again, the same window is shown.
        work = Fake("work", "/tmp/Work")
        self.addCleanup(work.stop)
        work.do("usage / 1 2048 1024 0 1024 0 2 1 0")
        rows = [dict(SFTP_ROW, name="work", local="/tmp/Work", state="running", active="active"), SFTP_ROW]
        self.load(rows=rows)
        until("usage", lambda: self.row("work") is not None and self.row("work").findChild(QPushButton, "space"))
        self.assertEqual(self.daemons.profiles["org.fetchmount.Daemon.work"].local, "/tmp/Work")
        self.assertIsNone(self.row("nas").findChild(QPushButton, "space"))
        self.button(self.row("work"), "space").click()
        w = self.win.spaces["org.fetchmount.Daemon.work"]
        self.addCleanup(w.close)
        until("shown", lambda: w.isVisible() and "/tmp/Work" in w.items)
        self.assertEqual(w.windowTitle(), "What's Using Space in work — fetchmount")
        self.button(self.row("work"), "space").click()
        self.assertIs(self.win.spaces["org.fetchmount.Daemon.work"], w)

    def test_space_link_waits_for_the_folder(self):
        # A daemon's first GetProfileInfo hasn't arrived: its folder isn't
        # known, so the view couldn't ask about it. The link comes with it.
        from fetchmount_tray import state
        live = state.Profile(bus_name="org.fetchmount.Daemon.slow", name="slow")
        row = dict(SFTP_ROW, name="slow", local="/tmp/Slow", state="running", active="active")
        self.daemons.profiles[live.bus_name] = live
        self.addCleanup(self.daemons.profiles.pop, live.bus_name, None)
        self.load(rows=[row])
        until("listed", lambda: self.row("slow") is not None)
        self.assertIsNotNone(self.row("slow").findChild(QLabel, "usage"))
        self.assertIsNone(self.row("slow").findChild(QPushButton, "space"))
        live.local = "/tmp/Slow"
        self.win.render()
        self.assertIsNotNone(self.row("slow").findChild(QPushButton, "space"))

    def reload(self, **st):
        self.write(st)
        self.win.reload()
        until("listed again", lambda: self.win._listing is None)

    def test_unshown_change_keeps_rows(self):
        # The daemon's details the row doesn't show (here connectivity
        # flipping to degraded, and its file count) don't rebuild the rows:
        # a rebuild closes an open menu (#48).
        row = dict(SFTP_ROW, state="running", active="active",
                   daemon={"connectivity": "online", "files": 10, "local_size": 1024})
        self.load(rows=[row])
        before = self.win._rows[0]
        self.reload(rows=[dict(row, daemon=dict(row["daemon"], connectivity="degraded", files=11))])
        self.assertIs(self.win._rows[0], before)
        # What it does show still does.
        self.reload(rows=[dict(row, daemon=dict(row["daemon"], local_size=2048))])
        self.assertIsNot(self.win._rows[0], before)
        self.assertEqual(self.row("nas").findChild(QLabel, "usage").text(), "2 KiB on this device")

    def test_open_menu_defers_rebuild(self):
        # With a row's menu open, a change waits until the menu closes.
        self.load(rows=[SFTP_ROW])
        row = self.win._rows[0]
        row.more_menu.popup(row.mapToGlobal(row.rect().center()))
        until("menu open", row.more_menu.isVisible)
        self.reload(rows=[dict(SFTP_ROW, failing=True, state="failed (exit-code)")])
        self.assertIs(self.win._rows[0], row)
        self.assertTrue(row.more_menu.isVisible())
        row.more_menu.hide()
        until("rebuilt", lambda: self.win._rows[0] is not row)
        self.assertEqual(self.row("nas").findChild(QLabel, "status").text(), "Stopped after an error")

    def test_add_sftp(self):
        local = os.path.join(self.dir, "Cloud", "Nas")
        self.load(rows=[], remotes=[{"name": "SFTP-SSH", "type": "sftp", "used_by": []}],
                  ls={"SFTP-SSH-2:": [{"name": "media", "dir": True}]})
        self.win.add()
        d = self.win.dialog
        names = [d.list.item(i).data(0x0100) for i in range(d.list.count())]
        d.list.setCurrentRow(names.index("sftp"))
        d.findChild(QPushButton, "next").click()
        self.assertEqual(d.stack.currentWidget().objectName(), "server-page")
        d.findChild(QPushButton, "next").click()  # no host yet
        self.assertIn("Server is needed", d.error.text())
        d.server_form.widgets["host"].setText("nas.lan")
        d.findChild(QPushButton, "next").click()
        d.signin_form.widgets["user"].setText("me")
        d.signin_form.widgets["pass"].setText("hunter2")
        d.findChild(QPushButton, "next").click()
        until("folders", lambda: d.stack.currentWidget().objectName() == "folder-page")
        add = next(c for c in self.calls() if c["args"][:2] == ["remote", "add"])
        # The remote is named so as not to clash; the password never goes in
        # the arguments.
        self.assertEqual(add["args"], ["remote", "add", "SFTP-SSH-2", "sftp", "--json"])
        self.assertEqual(add["settings"], {"host": "nas.lan", "port": "22", "user": "me", "pass": "hunter2",
                                           "description": providers.APP_DESCRIPTION})
        until("listed", lambda: d.folders.top.childCount() == 1)
        d.folders.setCurrentItem(d.folders.top.child(0))
        d.findChild(QPushButton, "next").click()
        self.assertEqual(d.name.text(), "SFTP-SSH")
        d.name.setText("Nas")
        d._name_edited("Nas")
        d.local.setText(local)
        d.findChild(QPushButton, "next").click()
        until("init", lambda: any(a.startswith("init ") for a in self.args()))
        self.assertIn("remote rename SFTP-SSH-2 Nas", self.args())
        self.assertIn(f"init Nas --local {local} --remote Nas:media", self.args())
        until("closed", lambda: self.win.dialog is None)
        self.assertNotIn("remote delete Nas", self.args())

    def test_add_onedrive_then_cancel(self):
        self.load(rows=[], remotes=[], ls={"OneDrive:": []},
                  scripts={"add": [{"type": "browser", "url": "http://127.0.0.1:53682/auth"},
                                   {"type": "question", "name": "config_type", "examples": [
                                       {"value": "onedrive", "help": "OneDrive Personal or Business"},
                                       {"value": "sharepoint", "help": "Root Sharepoint site"}],
                                    "exclusive": True}]})
        self.win.add()
        d = self.win.dialog
        d.list.setCurrentRow(0)
        d.findChild(QPushButton, "next").click()
        region = d.server_form.widgets["region"]
        region.setCurrentIndex(region.findData("us"))
        d.findChild(QPushButton, "next").click()  # server → sign-in page
        d.findChild(QPushButton, "next").click()  # opens the browser
        until("question", lambda: d.stack.currentWidget().objectName() == "question-page")
        combo = d.question.findChild(QComboBox, "answer")
        combo.setCurrentIndex(1)
        d.findChild(QPushButton, "next").click()
        until("folders", lambda: d.stack.currentWidget().objectName() == "folder-page")
        add = next(c for c in self.calls() if c["args"][:2] == ["remote", "add"])
        self.assertEqual(add["settings"], {"region": "us", "config_is_local": "true",
                                           "description": providers.APP_DESCRIPTION})
        self.assertEqual(add["answers"], ["sharepoint"])
        d.findChild(QPushButton, "cancel").click()
        until("remote removed", lambda: "remote delete OneDrive" in self.args())

    def test_add_wrong_password(self):
        self.load(rows=[], remotes=[], ls={})
        self.win.add()
        d = self.win.dialog
        names = [d.list.item(i).data(0x0100) for i in range(d.list.count())]
        d.list.setCurrentRow(names.index("nextcloud"))
        d.findChild(QPushButton, "next").click()
        d.server_form.widgets["url"].setText("cloud.example.com")
        d.findChild(QPushButton, "next").click()
        d.signin_form.widgets["user"].setText("me")
        d.signin_form.widgets["pass"].setText("wrong")
        d.findChild(QPushButton, "next").click()
        until("back at sign-in", lambda: d.stack.currentWidget().objectName() == "signin-page" and d.error.isVisible())
        self.assertIn("unable to authenticate", d.error.text())
        until("remote removed", lambda: "remote delete Nextcloud" in self.args())
        add = next(c for c in self.calls() if c["args"][:2] == ["remote", "add"])
        self.assertEqual(add["settings"]["url"], "https://cloud.example.com/remote.php/dav/files/me/")
        self.assertEqual(add["settings"]["vendor"], "nextcloud")

    def test_reset_folder_icon(self):
        # Running or stopped, the row's menu offers it; it runs the CLI.
        self.load(rows=[SFTP_ROW])
        row = self.win._rows[0]
        labels = [a.text() for a in row.more_menu.actions()]
        self.assertIn("Reset Folder Icon", labels)
        self.assertEqual(labels.index("Reset Folder Icon"), labels.index("Show Log") + 1)
        next(a for a in row.more_menu.actions() if a.text() == "Reset Folder Icon").trigger()
        until("reset called", lambda: "folder-icon reset nas" in self.args())

    def test_diagnostics(self):
        # The About window's Diagnostics tab shows the CLI's report,
        # read-only, read only once the tab is opened; Copy then copies it.
        report = "fetchmount diagnostics, 2026-12-06 10:30:00 -05:00\n\n== System ==\nLinux kernel  6.17.1"
        d = self.open_about(about=ABOUT, diagnostics=report)
        until("read", lambda: d.tabs.count() == 5)
        self.assertNotIn("diagnostics", self.args())
        copy = d.findChild(QPushButton, "copy")
        d.tabs.setCurrentWidget(d.diagnostics)
        text = d.findChild(QPlainTextEdit, "report")
        self.assertTrue(text.isReadOnly())
        self.assertEqual(text.font().family(), QFontDatabase.systemFont(QFontDatabase.SystemFont.FixedFont).family())
        until("report shown", lambda: d.report_loaded)
        self.assertEqual(self.args().count("diagnostics"), 1)
        self.assertEqual(text.toPlainText(), report)
        self.assertTrue(copy.isEnabled())
        copy.click()
        self.assertEqual(app.clipboard().text(), report + "\n")
        # Back on About, Copy copies the about text again; the report
        # isn't read twice.
        d.tabs.setCurrentIndex(0)
        copy.click()
        self.assertEqual(app.clipboard().text(), ABOUT["text"])
        d.tabs.setCurrentWidget(d.diagnostics)
        self.assertEqual(self.args().count("diagnostics"), 1)

    def test_diagnostics_failed(self):
        # Neither command works: the report's tab is still there, with the
        # error, and nothing to copy.
        d = self.open_about(fail={"about": "no", "diagnostics": "unknown command \"diagnostics\""})
        until("about failed", lambda: "Can't read" in d.loading.text())
        self.assertEqual([d.tabs.tabText(i) for i in range(d.tabs.count())], ["About", "Diagnostics"])
        d.tabs.setCurrentWidget(d.diagnostics)
        text = d.findChild(QPlainTextEdit, "report")
        until("failed", lambda: "unknown command" in text.toPlainText())
        self.assertIn("fetchmount diagnostics failed", text.toPlainText())
        self.assertFalse(d.findChild(QPushButton, "copy").isEnabled())

    def test_no_separate_diagnostics_menu(self):
        # The window has one menu, the main one, with About only.
        self.load(rows=[])
        self.assertEqual([a.text() for a in self.win.main_menu.actions()], ["About fetchmount"])
        self.assertFalse(hasattr(self.win, "app_menu"))

    def test_edit_and_remove(self):
        show = {"name": "nas", "type": "sftp", "settings": {"host": "nas.lan", "user": "me", "key_file": "~/.ssh/k",
                                                             "description": providers.APP_DESCRIPTION},
                "secrets": ["pass"]}
        self.load(rows=[dict(SFTP_ROW, pending=2)], shows={"nas": show})
        self.win.act(self.win.folders()[0], providers.BY_ID["sftp"], "edit")
        d = self.win.dialog
        until("form", lambda: d.form is not None)
        self.assertEqual(d.form.widgets["pass"].placeholderText(), "(unchanged)")
        d.form.widgets["host"].setText("nas2.lan")
        d.buttons.button(d.buttons.StandardButton.Save).click()
        until("edited", lambda: any(c["args"][:2] == ["remote", "edit"] for c in self.calls()))
        edit = next(c for c in self.calls() if c["args"][:2] == ["remote", "edit"])
        self.assertEqual(edit["settings"], {"host": "nas2.lan"})
        until("closed", lambda: self.win.dialog is None)

        self.win.act(self.win.folders()[0], providers.BY_ID["sftp"], "remove")
        d = self.win.dialog
        self.assertIn("2 changes", d.findChild(QLabel, "pending-warning").text())
        until("description read", lambda: d.description == providers.APP_DESCRIPTION)
        d.findChild(QPushButton, "remove").click()
        until("removed", lambda: "remote delete nas" in self.args())
        self.assertIn("profile remove nas --force", self.args())

    def test_remove_from_before_the_rename(self):
        # Remotes the app made while the project was called cloud-fs carry
        # the old description; removing the folder still removes them.
        show = {"name": "nas", "type": "sftp", "settings": {"host": "nas.lan", "description": "Set up by the cloud-fs app"},
                "secrets": []}
        self.load(rows=[SFTP_ROW], shows={"nas": show})
        self.win.act(self.win.folders()[0], providers.BY_ID["sftp"], "remove")
        d = self.win.dialog
        until("description read", lambda: d.description == "Set up by the cloud-fs app")
        d.findChild(QPushButton, "remove").click()
        until("removed", lambda: "remote delete nas" in self.args())

    def open_about(self, **st):
        self.load(rows=[], **st)
        self.win.main_menu.findChild(QAction, "about").trigger()
        d = self.win.dialog
        self.assertEqual(d.objectName(), "about")
        return d

    def test_about(self):
        d = self.open_about(about=ABOUT, licenses="fetchmount\n==========\n\nMIT License\n…third-party texts…\n")
        until("read", lambda: d.tabs.count() == 5)
        self.assertEqual([d.tabs.tabText(i) for i in range(5)],
                         ["About", "Components", "This Computer", "Diagnostics", "Licenses"])
        self.assertIsNotNone(d.findChild(QLabel, "hero").pixmap())
        self.assertFalse(d.findChild(QLabel, "hero").pixmap().isNull())
        self.assertIn("Version 0.0.4 (abc1234)", d.findChild(QLabel, "version").text())
        self.assertIn("https://github.com/PaulTrampert/fetchmount/issues", d.findChild(QLabel, "links").text())
        # The older daemon stands out on the first tab, and in the list.
        self.assertIn("Daemon of work", d.findChild(QLabel, "mismatch").text())
        comps = d.findChild(QTreeWidget, "components")
        rows = {comps.topLevelItem(i).text(0): comps.topLevelItem(i) for i in range(comps.topLevelItemCount())}
        self.assertEqual(rows["Command-line tool"].text(1), "0.0.4")
        self.assertEqual(rows["Nemo extension"].text(1), "Not installed")
        self.assertTrue(rows["Nemo extension"].isDisabled())
        old = rows["Daemon of work (running)"]
        self.assertEqual(old.text(1), "0.0.3")
        self.assertIn("another version", old.toolTip(1))
        self.assertNotEqual(old.foreground(1).color(), rows["Command-line tool"].foreground(1).color())
        self.assertEqual(rows["Command-line tool"].toolTip(1), "")
        # This computer: the directories and the profiles' daemons.
        self.assertEqual(d.findChild(QLabel, "data-dir").text(), "/home/u/.local/state/fetchmount")
        profiles = d.findChild(QTreeWidget, "profiles")
        self.assertEqual([(profiles.topLevelItem(i).text(0), profiles.topLevelItem(i).text(1))
                          for i in range(profiles.topLevelItemCount())], [("gone", "Running, not in the config"), ("home", "Failed (exit-code)"),
                                                            ("work", "Running")])
        # Licenses: the summary names what's included; the texts are read
        # once the tab is opened.
        self.assertIn("rclone, go-fuse and 1 other Go module", d.findChild(QLabel, "licenses-summary").text())
        texts = d.findChild(QPlainTextEdit, "license-texts")
        self.assertTrue(texts.toPlainText().startswith("MIT License"))
        self.assertNotIn("about --licenses", self.args())
        d.tabs.setCurrentIndex(4)
        until("licenses read", lambda: "third-party texts" in texts.toPlainText())
        self.assertEqual(self.args().count("about --licenses"), 1)
        # Copy copies the current tab's text: here the license texts, on
        # the About tab the command's text form.
        d.findChild(QPushButton, "copy").click()
        self.assertEqual(QGuiApplication.clipboard().text(), texts.toPlainText())
        d.tabs.setCurrentIndex(0)
        d.findChild(QPushButton, "copy").click()
        self.assertEqual(QGuiApplication.clipboard().text(), ABOUT["text"])

    def test_about_fails(self):
        d = self.open_about(fail={"about": "unknown command \"about\" for \"fetchmount\""})
        until("error shown", lambda: "Can't read" in d.loading.text())
        self.assertIn("unknown command", d.loading.text())
        self.assertFalse(d.findChild(QPushButton, "copy").isEnabled())


if __name__ == "__main__":
    unittest.main()

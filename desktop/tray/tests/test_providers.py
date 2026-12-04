import unittest

from fetchmount_tray import providers, state
from fetchmount_tray.state import Folder, Profile


class ProvidersTest(unittest.TestCase):
    def test_settings(self):
        nc = providers.BY_ID["nextcloud"]
        self.assertEqual(nc.settings({"url": "cloud.example.com", "user": "me x", "pass": " p "}),
                         {"vendor": "nextcloud", "url": "https://cloud.example.com/remote.php/dav/files/me%20x/",
                          "user": "me x", "pass": " p "})
        # An address with the WebDAV path already is kept.
        self.assertEqual(providers.webdav_url("nextcloud", "https://c.ex/remote.php/dav/files/a/", "b"),
                         "https://c.ex/remote.php/dav/files/a/")
        self.assertEqual(providers.webdav_url("owncloud", "https://c.ex/", "a"), "https://c.ex/remote.php/webdav/")
        self.assertEqual(providers.webdav_url("other", "dav.ex/files", "a"), "https://dav.ex/files")
        sftp = providers.BY_ID["sftp"]
        self.assertEqual([f.key for f in sftp.missing({"host": "h"})], ["user"])
        self.assertEqual(sftp.settings({"host": "h", "port": "22", "user": "u", "pass": "", "key_file": ""}),
                         {"host": "h", "port": "22", "user": "u"})

    def test_for_remote(self):
        self.assertEqual(providers.for_remote("webdav", "nextcloud").id, "nextcloud")
        self.assertEqual(providers.for_remote("webdav", "sharepoint").id, "webdav")
        self.assertEqual(providers.for_remote("drive").id, "gdrive")
        self.assertIsNone(providers.for_remote("s3"))

    def test_names(self):
        self.assertEqual(providers.unique_name("SFTP (SSH)", set()), "SFTP-SSH")
        self.assertEqual(providers.unique_name("OneDrive", {"OneDrive", "OneDrive-2"}), "OneDrive-3")
        self.assertEqual(providers.unique_name("Windows share (SMB)", set()), "Windows-share-SMB")
        self.assertEqual(providers.unique_name("ÄÖ", set()), "Cloud")
        self.assertTrue(providers.valid_name("a.b_c-1"))
        for bad in ("", "-a", "a b", "é"):
            self.assertFalse(providers.valid_name(bad), bad)


ROW = {"name": "work", "local": "/home/u/Cloud", "remote": "srv:docs/x", "remote_name": "srv",
       "remote_type": "sftp", "server": "nas.lan", "user": "me", "state": "stopped", "systemd": True}


class FolderTest(unittest.TestCase):
    def kinds(self, f):
        return [p.kind for p in f.problems()]

    def test_problems(self):
        self.assertEqual(self.kinds(Folder(ROW)), ["stopped"])
        self.assertEqual(Folder(ROW).status(), "Stopped")
        failed = Folder(dict(ROW, failing=True, state="failed (exit-code)"))
        self.assertEqual(self.kinds(failed), ["failed"])
        self.assertEqual(failed.problems()[0].actions, ["start", "log"])
        live = Profile(bus_name=state.bus_name("work"), name="work", connectivity="auth", conflicts=1, errors=2)
        f = Folder(dict(ROW, state="running"), live)
        self.assertEqual(self.kinds(f), ["signin", "conflicts", "errors"])
        self.assertEqual(f.conflicts, 1)
        self.assertEqual(f.status(), "Needs sign-in · 1 conflict · 2 errors")
        # Running, but the tray hasn't read the daemon yet: the CLI's view.
        f = Folder(dict(ROW, state="running", daemon={"connectivity": "offline"}))
        self.assertEqual(self.kinds(f), ["offline"])
        # Throttled: said, as information; nothing to do about it.
        live = Profile(bus_name="x", name="work", connectivity="throttled", pending=2)
        f = Folder(dict(ROW, state="running"), live)
        self.assertEqual(self.kinds(f), ["throttled"])
        self.assertEqual(f.problems()[0].severity, "info")
        self.assertEqual(f.status(), "Syncing slowed down, 2 changes waiting")
        # Full: an error, with Sync Now to try again once there's space.
        live = Profile(bus_name="x", name="work", quota_full=True, pending=1)
        f = Folder(dict(ROW, state="running"), live)
        self.assertEqual(self.kinds(f), ["full"])
        self.assertEqual(f.problems()[0].actions, ["sync"])
        # Paused and offline: being paused explains it.
        live = Profile(bus_name="x", name="work", connectivity="offline", paused=True)
        self.assertEqual(self.kinds(Folder(dict(ROW, state="running"), live)), [])

    def test_display(self):
        f = Folder(ROW)
        self.assertEqual(f.remote_path, "/docs/x")
        self.assertEqual(f.account("SFTP (SSH)"), "SFTP (SSH) · me@nas.lan")
        f = Folder(dict(ROW, user="", server="https://cloud.ex/remote.php/dav/files/me/"))
        self.assertEqual(f.account("Nextcloud"), "Nextcloud · cloud.ex")

    def test_folders_by_bus_name(self):
        live = Profile(bus_name=state.bus_name("my-work"), name="my-work")
        fs = state.folders([dict(ROW, name="my-work"), dict(ROW, name="other")], {live.bus_name: live})
        self.assertIs(fs[0].live, live)
        self.assertIsNone(fs[1].live)

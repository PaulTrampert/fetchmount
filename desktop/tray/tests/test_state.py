import unittest

from fetchmount_tray import state
from fetchmount_tray.state import Event, Profile, Usage


def prof(**kw):
    p = Profile(bus_name="org.fetchmount.Daemon.work", name="work", local="/home/u/Cloud")
    for k, v in kw.items():
        setattr(p, k, v)
    return p


class StateTest(unittest.TestCase):
    def test_profile_status(self):
        cases = [
            (prof(), "Up to date"),
            (prof(syncing=1), "Syncing 1 file"),
            (prof(syncing=3, pending=5), "Syncing 3 files"),
            (prof(pending=2), "2 changes to upload"),
            (prof(paused=True, pending=1), "Paused, 1 change waiting"),
            (prof(connectivity="offline", pending=4), "Offline, 4 changes waiting"),
            (prof(connectivity="offline"), "Offline"),
            (prof(conflicts=2, errors=1), "Up to date · 2 conflicts · 1 error"),
            (prof(paused=True, connectivity="offline"), "Paused"),
            (prof(connectivity="auth", pending=1), "Needs sign-in, 1 change waiting"),
            (prof(connectivity="auth", paused=True), "Needs sign-in"),
            (prof(connectivity="throttled", syncing=1, pending=3), "Syncing slowed down, 3 changes waiting"),
            (prof(connectivity="throttled"), "Up to date"),
            (prof(quota_full=True, pending=2, errors=1), "Storage full, 2 changes waiting · 1 error"),
        ]
        for p, want in cases:
            self.assertEqual(state.profile_status(p), want)

    def test_usage(self):
        self.assertEqual(state.size_text(0), "0 bytes")
        self.assertEqual(state.size_text(1), "1 byte")
        self.assertEqual(state.size_text(3 << 29), "1.5 GiB")
        self.assertEqual(state.size_text(10 << 20), "10 MiB")
        self.assertEqual(state.size_text(300 << 20), "300 MiB")
        self.assertEqual(state.usage_text(5 << 20), "5 MiB on this device")
        self.assertEqual(state.usage_text(5 << 20, 1 << 20, 10 << 30),
                         "5 MiB on this device (1 MiB always kept), limit 10 GiB")
        p = prof()
        p.update({"local_size": 2048, "space_warning": "downloaded files exceed cache.max_size (1 KiB) by 1 KiB"})
        f = state.Folder({"name": "work"}, p)
        self.assertEqual(f.usage(), "2 KiB on this device")
        self.assertEqual([x.kind for x in f.problems()], ["space"])
        self.assertEqual(state.Folder({"name": "w", "daemon": {"local_size": 1024}}).usage(), "1 KiB on this device")
        self.assertEqual(state.Folder({"name": "w"}).usage(), "")

    def test_tray_icon(self):
        self.assertEqual(state.tray_icon([]), state.ICON_OFFLINE)
        self.assertEqual(state.tray_icon([prof()]), state.ICON_IDLE)
        self.assertEqual(state.tray_icon([prof(syncing=1)]), state.ICON_SYNCING)
        self.assertEqual(state.tray_icon([prof(pending=1, paused=True)]), state.ICON_PAUSED)
        self.assertEqual(state.tray_icon([prof(paused=True), prof()]), state.ICON_IDLE)
        self.assertEqual(state.tray_icon([prof(connectivity="offline"), prof(syncing=2)]), state.ICON_OFFLINE)
        self.assertEqual(state.tray_icon([prof(errors=1, syncing=1)]), state.ICON_ERROR)
        self.assertEqual(state.tray_icon([prof(errors=1), prof(conflicts=1)]), state.ICON_ATTENTION)

    def test_needs_signin(self):
        p = prof(connectivity="auth")
        self.assertTrue(p.needs_signin)
        self.assertTrue(p.offline)  # nothing syncs: no Sync Now
        self.assertEqual(state.tray_icon([prof(), p]), state.ICON_ATTENTION)

    def test_event_text(self):
        root = "/home/u/Cloud"
        self.assertEqual(state.event_text(Event(0, "upload", root + "/d/a.txt", "", ""), root), "Uploaded d/a.txt")
        self.assertEqual(state.event_text(Event(0, "download", "/x/b.bin", "", "")), "Downloaded b.bin")
        self.assertEqual(state.event_text(Event(0, "move", root + "/a", root + "/b/a", ""), root), "Moved a → b/a")
        self.assertEqual(state.event_text(Event(0, "upload", root + "/a", "", "quota"), root), "Upload failed: a")

    def test_ago(self):
        self.assertEqual(state.ago(1000, now=1030), "just now")
        self.assertEqual(state.ago(1000, now=1000 + 125), "2 min ago")
        self.assertEqual(state.ago(1000, now=1000 + 3600), "1 hour ago")
        self.assertEqual(state.ago(1000, now=1000 + 3 * 86400), "3 days ago")

    def test_choices_match_daemon(self):
        # The daemon's Resolve takes local | remote | both.
        for kind in ("both-changed", "remote-deleted", "local-deleted"):
            keeps = [c.keep for c in state.choices(kind)]
            self.assertTrue(keeps and set(keeps) <= {"local", "remote", "both"}, kind)
        self.assertEqual([c.label for c in state.choices("both-changed")], ["Keep Mine", "Keep Theirs", "Keep Both"])
        self.assertEqual(state.choices("unknown"), [])

    def test_usage_states(self):
        def u(**kw):
            base = dict(path="/c/x", dir=True, size=100, local=0, pinned=0, freeable=0, pinned_missing=0, files=4,
                        local_files=0, last_access=0)
            return Usage(**{**base, **kw})

        self.assertEqual(Usage.of(("/c/a.txt", True, 1, 2, 3, 4, 5, 6, 7, 8)),
                         Usage("/c/a.txt", True, 1, 2, 3, 4, 5, 6, 7, 8))
        self.assertEqual(u(path="/c/d/").name, "d")
        self.assertEqual(u().local_state(), state.NO)
        self.assertEqual(u(local_files=2).local_state(), state.PARTLY)
        self.assertEqual(u(local_files=4).local_state(), state.YES)
        self.assertEqual(u(files=0).local_state(), "")  # an empty folder
        self.assertEqual(u(dir=False, files=1, local_files=1).local_state(), state.YES)
        # Pinned: itself or through a folder above (GetStatus); partly when
        # only some files below are.
        self.assertEqual(u().pin_state(True), state.YES)
        self.assertEqual(u(pinned=10).pin_state(False), state.PARTLY)
        self.assertEqual(u(pinned_missing=10).pin_state(False), state.PARTLY)
        self.assertEqual(u().pin_state(False), state.NO)
        self.assertEqual(u(dir=False, pinned=10).pin_state(False), state.NO)

    def test_kept_text(self):
        kept = [(f"/c/f{i}", "changed") for i in range(6)] + [("/c/g", "weird")]
        lines = state.kept_text(kept).split("\n")
        self.assertEqual(lines[0], "f0 has changes not uploaded yet")
        self.assertEqual(lines[-1], "and 2 more")
        self.assertEqual(state.kept_text([("/c/o", "open")]), "o is open in a program")

    def test_last_used(self):
        self.assertEqual(state.last_used_text(0), "unknown")
        self.assertEqual(state.last_used_text(1000, now=1000 + 7200), "2 hours ago")


class WebUrlTest(unittest.TestCase):
    def test_only_web_addresses(self):
        for u in ("https://onedrive.live.com/?id=1", "http://drive.example/x", "HTTPS://drive.example/"):
            self.assertTrue(state.is_web_url(u), u)
        for u in ("", "file:///etc/passwd", "javascript:alert(1)", "/tmp/x", "https://", "https:///x", "http://[x"):
            self.assertFalse(state.is_web_url(u), u)


if __name__ == "__main__":
    unittest.main()

import unittest

from cloudfs_tray import state
from cloudfs_tray.state import Event, Profile


def prof(**kw):
    p = Profile(bus_name="org.cloudfs.Daemon.work", name="work", local="/home/u/Cloud")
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
        ]
        for p, want in cases:
            self.assertEqual(state.profile_status(p), want)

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


if __name__ == "__main__":
    unittest.main()

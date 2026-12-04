# S0 spike: Nautilus emblems + context menu via nautilus-python (API 4.x).
# Status comes from ~/spike-status.json (basename -> state); the file is
# polled once a second and changed entries are refreshed with
# invalidate_extension_info(), the same path fetchmountd's StatusChanged will use.
import json, os, time, urllib.parse
from gi.repository import GObject, GLib, Nautilus

STATUS = os.path.expanduser("~/spike-status.json")
LOG = os.path.expanduser("~/nautilus-spike.log")
EMBLEMS = {"cloud": "emblem-fetchmount-cloud", "local": "emblem-default",
           "syncing": "emblem-synchronizing", "conflict": "emblem-important",
           "online-doc": "emblem-fetchmount-online"}

def log(*a):
    with open(LOG, "a") as f:
        print(time.strftime("%T"), *a, file=f)

class FetchmountSpike(GObject.GObject, Nautilus.InfoProvider, Nautilus.MenuProvider):
    def __init__(self):
        super().__init__()
        self.status, self.mtime, self.seen = {}, 0, {}
        self._reload()
        GLib.timeout_add_seconds(1, self._poll)
        log("extension loaded, nautilus-python", Nautilus.__name__)

    def _reload(self):
        try:
            st = os.stat(STATUS)
            if st.st_mtime != self.mtime:
                self.mtime = st.st_mtime
                with open(STATUS) as f:
                    old, self.status = self.status, json.load(f)
                return {k for k in set(old) | set(self.status) if old.get(k) != self.status.get(k)}
        except (OSError, ValueError) as e:
            log("status read failed", e)
        return set()

    def _poll(self):
        changed = self._reload()
        for uri, fi in list(self.seen.items()):
            if fi.get_name() in changed:
                log("invalidate", uri)
                fi.invalidate_extension_info()
        return True

    def update_file_info(self, fi):
        if fi.get_uri_scheme() != "file":
            return
        path = urllib.parse.unquote(fi.get_uri()[7:])
        if "/Cloud" not in path and "/LocalCtl" not in path:
            return
        self.seen[fi.get_uri()] = fi
        state = self.status.get(fi.get_name())
        if state in EMBLEMS:
            fi.add_emblem(EMBLEMS[state])
            fi.add_string_attribute("fetchmount_status", state)
        log("update_file_info", path, state)

    def get_file_items(self, files):
        if not files or "/Cloud" not in files[0].get_uri():
            return []
        items = []
        for name, label in (("pin", "Make available offline"), ("free", "Free up space")):
            it = Nautilus.MenuItem(name=f"FetchmountSpike::{name}", label=label)
            it.connect("activate", lambda _i, n=name, fs=files: log("menu", n, [f.get_name() for f in fs]))
            items.append(it)
        return items

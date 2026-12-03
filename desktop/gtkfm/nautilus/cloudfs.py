# cloud-fs badges and menu actions in GNOME Files (nautilus-python 4).
# The work is done by cloudfs_fm, installed with cloud-fs.
import sys

sys.path.insert(0, "/usr/share/cloudfs/fm")

from gi.repository import GObject, Nautilus  # noqa: E402

import cloudfs_fm  # noqa: E402


class CloudfsExtension(GObject.GObject, Nautilus.InfoProvider, Nautilus.MenuProvider):
    def __init__(self):
        super().__init__()
        self.core = cloudfs_fm.Core(Nautilus, "CloudfsExtension")

    def update_file_info(self, file):
        self.core.update_file_info(file)

    def get_file_items(self, files):
        return self.core.menu_items(files)

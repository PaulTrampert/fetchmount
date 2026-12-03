# cloud-fs badges and menu actions in Nemo (nemo-python).
# The work is done by cloudfs_fm, installed with cloud-fs.
import sys

sys.path.insert(0, "/usr/share/cloudfs/fm")

from gi.repository import GObject, Nemo  # noqa: E402

import cloudfs_fm  # noqa: E402


class CloudfsExtension(GObject.GObject, Nemo.InfoProvider, Nemo.MenuProvider):
    def __init__(self):
        super().__init__()
        self.core = cloudfs_fm.Core(Nemo, "CloudfsExtension")

    def update_file_info(self, file):
        self.core.update_file_info(file)

    def get_file_items(self, window, files):
        return self.core.menu_items(files)

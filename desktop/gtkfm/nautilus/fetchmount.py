# fetchmount badges and menu actions in GNOME Files (nautilus-python 4).
# The work is done by fetchmount_fm, installed with fetchmount.
import sys

# The version and commit this extension was installed as: make writes them
# in (the Makefile's VERSION and COMMIT), and `fetchmount components` reads
# them from the installed file. Keep each on one line.
VERSION = "dev"
COMMIT = ""

sys.path.insert(0, "/usr/share/fetchmount/fm")

from gi.repository import GObject, Nautilus  # noqa: E402

import fetchmount_fm  # noqa: E402


class FetchmountExtension(GObject.GObject, Nautilus.InfoProvider, Nautilus.MenuProvider):
    def __init__(self):
        super().__init__()
        self.core = fetchmount_fm.Core(Nautilus, "FetchmountExtension")

    def update_file_info(self, file):
        self.core.update_file_info(file)

    def get_file_items(self, files):
        return self.core.menu_items(files)

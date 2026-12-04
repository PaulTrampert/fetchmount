# fetchmount badges and menu actions in Nemo (nemo-python).
# The work is done by fetchmount_fm, installed with fetchmount.
import sys

sys.path.insert(0, "/usr/share/fetchmount/fm")

from gi.repository import GObject, Nemo  # noqa: E402

import fetchmount_fm  # noqa: E402


class FetchmountExtension(GObject.GObject, Nemo.InfoProvider, Nemo.MenuProvider):
    def __init__(self):
        super().__init__()
        self.core = fetchmount_fm.Core(Nemo, "FetchmountExtension")

    def update_file_info(self, file):
        self.core.update_file_info(file)

    def get_file_items(self, window, files):
        return self.core.menu_items(files)

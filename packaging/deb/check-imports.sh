#!/bin/bash
# After `apt install ./*.deb`: checks that the packages' dependencies cover
# what the installed Python code imports. Each module of the tray, and each
# file manager extension with its file manager's bindings, is imported from
# where the packages put it. The tray's SVGs are drawn too, since a missing
# Qt image plugin only shows as a null pixmap (#148). No display or session
# bus needed.
set -euo pipefail
export QT_QPA_PLATFORM=${QT_QPA_PLATFORM:-offscreen}

python3 -I - <<'EOF'
import importlib, pkgutil, sys
sys.path.insert(0, "/usr/share/fetchmount/tray")
import fetchmount_tray
mods = [m.name for m in pkgutil.iter_modules(fetchmount_tray.__path__, "fetchmount_tray.")]
for m in mods:
    importlib.import_module(m)
from PySide6.QtGui import QIcon, QImageReader
from PySide6.QtWidgets import QApplication
QApplication([])
print("tray: imported", len(mods), "modules")

# Without Qt's SVG plugins every icon and the About window's hero come out
# null, and nothing fails: draw the hero as the About window does.
formats = {bytes(f).decode() for f in QImageReader.supportedImageFormats()}
if "svg" not in formats:
    sys.exit("tray: Qt has no SVG image plugin; formats: " + " ".join(sorted(formats)))
from fetchmount_tray import about
hero = about.hero_path()
if hero is None:
    sys.exit("tray: " + about.HERO_NAME + " is not installed next to the tray's modules")
if QIcon(str(hero)).pixmap(about.HERO_SIZE).isNull():
    sys.exit("tray: " + str(hero) + " draws as a null pixmap")
print("tray: drew", hero)
EOF

for fm in nautilus nemo caja; do
  python3 -I - "$fm" <<'EOF'
import importlib.util, sys, warnings
fm = sys.argv[1]
# The file manager picks the bindings' version; outside it, gi takes the
# newest and warns that none was asked for.
warnings.simplefilter("ignore")
# Loaded as a named module, as the file manager does: GObject needs one to
# register the extension's type.
spec = importlib.util.spec_from_file_location(f"{fm}_fetchmount", f"/usr/share/{fm}-python/extensions/fetchmount.py")
spec.loader.exec_module(importlib.util.module_from_spec(spec))
print(f"{fm}: extension imported")
EOF
done

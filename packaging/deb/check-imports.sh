#!/bin/bash
# After `apt install ./*.deb`: checks that the packages' dependencies cover
# what the installed Python code imports. Each module of the tray, and each
# file manager extension with its file manager's bindings, is imported from
# where the packages put it. No display or session bus needed.
set -euo pipefail
export QT_QPA_PLATFORM=${QT_QPA_PLATFORM:-offscreen}

python3 -I - <<'EOF'
import importlib, pkgutil, sys
sys.path.insert(0, "/usr/share/fetchmount/tray")
import fetchmount_tray
mods = [m.name for m in pkgutil.iter_modules(fetchmount_tray.__path__, "fetchmount_tray.")]
for m in mods:
    importlib.import_module(m)
from PySide6.QtWidgets import QApplication
QApplication([])
print("tray: imported", len(mods), "modules")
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

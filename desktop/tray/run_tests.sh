#!/bin/bash
# Tray tests: pure logic, then the tray against the fake daemon on a
# private session bus, without a display. Needs bin/fakedaemon (make tools).
set -euo pipefail
cd "$(dirname "$0")"
export FAKEDAEMON=${FAKEDAEMON:-$(cd ../.. && pwd)/bin/fakedaemon}
export QT_QPA_PLATFORM=offscreen
python3 -m unittest tests/test_state.py tests/test_providers.py
dbus-run-session -- python3 -m unittest tests/test_tray.py
cd tests && PYTHONPATH=.. dbus-run-session -- python3 -m unittest test_window.py test_space.py

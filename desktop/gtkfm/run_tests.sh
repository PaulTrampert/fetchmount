#!/bin/bash
# The file manager extensions' core against the fake daemon on a private
# session bus. Needs bin/fakedaemon (make e2e-tools) and PyGObject.
set -euo pipefail
cd "$(dirname "$0")"
export FAKEDAEMON=${FAKEDAEMON:-$(cd ../.. && pwd)/bin/fakedaemon}
export PYTHONPATH=.
dbus-run-session -- python3 -W ignore::DeprecationWarning -m unittest -v tests/test_core.py

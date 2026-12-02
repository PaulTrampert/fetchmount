#!/bin/bash
# Start a program in the graphical session, detached, logging to ~/logs/<name>.log:
#   launch.sh <name> <command> [args…]
name=$1; shift
mkdir -p ~/logs
# Qt apps: on the accessibility bus, and logging to the file, not journald.
export QT_LINUX_ACCESSIBILITY_ALWAYS_ON=1 QT_FORCE_STDERR_LOGGING=1
export QT_MESSAGE_PATTERN="%{category}: %{message}"
exec setsid insession "$@" > ~/logs/"$name".log 2>&1 < /dev/null &

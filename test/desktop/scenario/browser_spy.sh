#!/bin/bash
# A stand-in web browser for the scenarios: records each address it is
# given in ~/logs/browser.log, and says so in a notification, so a
# recording shows where the browser would have gone. view_online.sh makes
# it the default browser while it runs.
mkdir -p ~/logs
echo "$(date +%T) $*" >> ~/logs/browser.log
notify-send -a "Web browser" -i internet-web-browser "The browser opens" "$*" 2> /dev/null || true

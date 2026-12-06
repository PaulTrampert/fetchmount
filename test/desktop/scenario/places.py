#!/usr/bin/python3
"""A profile's entry in KDE's Places (~/.local/share/user-places.xbel), for
the Plasma scenario (issue #87):

    places.py show <profile>                 print "title | path | icon", or exit 1
    places.py edit <profile> <title> <icon>  rename it and change its icon, as the user would
    places.py delete <profile>               remove it, as the user would

The entry is the bookmark whose fetchmountProfile metadata names the
profile. Edits are made in the text: KDE matches the "bookmark:icon" tag by
its prefix, which an XML library would rewrite.
"""

import os
import re
import sys
from urllib.parse import unquote, urlparse

XBEL = os.path.expanduser("~/.local/share/user-places.xbel")


def entry(text, profile):
    for m in re.finditer(r"<bookmark [^>]*>.*?</bookmark>\s*", text, re.S):
        if f"<fetchmountProfile>{profile}</fetchmountProfile>" in m.group(0):
            return m
    return None


def main():
    op, profile = sys.argv[1], sys.argv[2]
    try:
        with open(XBEL) as f:
            text = f.read()
    except FileNotFoundError:
        sys.exit(1)
    m = entry(text, profile)
    if m is None:
        sys.exit(1)
    b = m.group(0)
    if op == "show":
        href = re.search(r'href="([^"]*)"', b).group(1)
        title = re.search(r"<title>(.*?)</title>", b, re.S).group(1)
        icon = re.search(r'<bookmark:icon name="([^"]*)"', b).group(1)
        print(f"{title} | {unquote(urlparse(href).path)} | {icon}")
        return
    if op == "edit":
        b = re.sub(r"<title>.*?</title>", f"<title>{sys.argv[3]}</title>", b, flags=re.S)
        b = re.sub(r'<bookmark:icon name="[^"]*"', f'<bookmark:icon name="{sys.argv[4]}"', b)
    elif op == "delete":
        b = ""
    else:
        sys.exit(f"unknown command {op}")
    with open(XBEL + ".tmp", "w") as f:
        f.write(text[: m.start()] + b + text[m.end() :])
    os.replace(XBEL + ".tmp", XBEL)


if __name__ == "__main__":
    main()

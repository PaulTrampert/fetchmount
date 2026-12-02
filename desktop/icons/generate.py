#!/usr/bin/env python3
"""Writes the cloud-fs icon set (hicolor/scalable) from one brand colour.

    desktop/icons/generate.py [scheme] [outdir]

The app and tray mark is a small cloud resting on a drive slab. File badges
are white rings with a coloured glyph: a dashed empty ring is "not on this
disk yet", a filled dot is "here", and a filled red disc is an error.

The brand colour only marks cloud-fs itself and "here"; it must stay clear of
the colours that carry meaning in the badges (amber, orange, red, the
syncing blue and the offline grey). "petrol-green" tries a success green on
the "here" dot instead.
"""

import pathlib
import sys

# brand: the slab and "here"; light: the cloud on the slab; muted: cloud-only;
# here (optional): the "here" dot and ring, when it isn't the brand colour.
SCHEMES = {
    "petrol": ("#2f6f8f", "#86b6cf", "#6f8a99"),
    "petrol-green": ("#2f6f8f", "#86b6cf", "#6f8a99", "#26a269"),
    "teal": ("#14868c", "#6cc6c9", "#6a9496"),
    "berry": ("#b03a83", "#e48bc0", "#9a7189"),
    "cocoa": ("#9a6a45", "#d2a985", "#8f7a6a"),
}
DEFAULT = "petrol"

PENDING = "#b07800"
SYNCING = "#2a6fd6"
CONFLICT = "#e66100"
ERROR = "#c01c28"
LOCAL_ONLY = "#77767b"
GREY, GREY_LIGHT = "#8b8a91", "#b4b3b9"
WHITE = "#fff"


def stroke(d, colour, width=1.7):
    return (f'<path fill="none" stroke="{colour}" stroke-width="{width}" '
            f'stroke-linecap="round" stroke-linejoin="round" d="{d}"/>')


GLYPHS = {
    "none": lambda c: "",
    "dot": lambda c: f'<circle cx="8" cy="8" r="3" fill="{c}"/>',
    "minus": lambda c: stroke("M5 8h6", c),
    "up": lambda c: stroke("M8 11.6V5M5.4 7.4 8 4.8l2.6 2.6", c),
    "sync": lambda c: stroke("M11.1 6.6A3.3 3.3 0 0 0 5 6.9M4.9 9.4A3.3 3.3 0 0 0 11 9.1", c, 1.4)
    + f'<path fill="{c}" d="M3.4 5.6l1.6 2.4 1.9-2.1zM12.6 10.4 11 8 9.1 10.1z"/>',
    "bang": lambda c: stroke("M8 4.4v4.3", c, 2) + f'<circle cx="8" cy="11.3" r="1.1" fill="{c}"/>',
    "x": lambda c: stroke("M5.6 5.6l4.8 4.8M10.4 5.6l-4.8 4.8", c),
    "slash": lambda c: stroke("M5.2 5.2l5.6 5.6", c, 1.9),
    "pause": lambda c: stroke("M6.4 5.2v5.6M9.6 5.2v5.6", c, 1.9),
}


def ring(colour, glyph, dashed=False):
    dash = ' stroke-dasharray="2.5 1.6"' if dashed else ""
    return (f'<circle cx="8" cy="8" r="7.5" fill="{WHITE}"/>'
            f'<circle cx="8" cy="8" r="6.3" fill="{WHITE}" stroke="{colour}" stroke-width="1.7"{dash}/>'
            + GLYPHS[glyph](colour))


def disc(colour, glyph):
    return (f'<circle cx="8" cy="8" r="7.25" fill="{colour}" stroke="{WHITE}" stroke-width="1.2"/>'
            + GLYPHS[glyph](WHITE))


def mark(slab, cloud):
    return (f'<path fill="{cloud}" d="M4.4 9.6A2.7 2.7 0 0 1 4.3 4.3 3.8 3.8 0 0 1 11.5 4.9 2.5 2.5 0 0 1 11.7 9.6z"/>'
            f'<rect x="1.2" y="9" width="13.6" height="5.6" rx="1.7" fill="{slab}"/>'
            f'<path d="M3.6 11.8h5" stroke="{WHITE}" stroke-width="1.1" stroke-linecap="round"/>'
            f'<circle cx="11.9" cy="11.8" r=".95" fill="{WHITE}"/>')


def corner(badge):
    """A badge shrunk into the bottom-right corner of a tray icon."""
    return f'<g transform="translate(12.2 12.2) scale(.5) translate(-8 -8)">{badge}</g>'


def svg(body):
    return f'<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 16 16">{body}</svg>\n'


def icons(brand, light, muted, here=None):
    on, off = mark(brand, light), mark(GREY, GREY_LIGHT)
    return {
        "apps/cloudfs.svg": on,
        "status/cloudfs-tray-idle.svg": on,
        "status/cloudfs-tray-syncing.svg": on + corner(ring(SYNCING, "sync")),
        "status/cloudfs-tray-attention.svg": on + corner(ring(CONFLICT, "bang")),
        "status/cloudfs-tray-error.svg": on + corner(disc(ERROR, "x")),
        "status/cloudfs-tray-offline.svg": off + corner(ring(GREY, "slash")),
        "status/cloudfs-tray-paused.svg": off + corner(ring(GREY, "pause")),
        "emblems/emblem-cloudfs-cloud-only.svg": ring(muted, "none", dashed=True),
        "emblems/emblem-cloudfs-local.svg": ring(here or brand, "dot"),
        "emblems/emblem-cloudfs-local-only.svg": ring(LOCAL_ONLY, "minus"),
        "emblems/emblem-cloudfs-pending-upload.svg": ring(PENDING, "up"),
        "emblems/emblem-cloudfs-syncing.svg": ring(SYNCING, "sync"),
        "emblems/emblem-cloudfs-conflict.svg": ring(CONFLICT, "bang"),
        "emblems/emblem-cloudfs-error.svg": disc(ERROR, "x"),
    }


def main():
    scheme = sys.argv[1] if len(sys.argv) > 1 else DEFAULT
    here = pathlib.Path(__file__).resolve().parent
    out = pathlib.Path(sys.argv[2]) if len(sys.argv) > 2 else here / "hicolor" / "scalable"
    for rel, body in icons(*SCHEMES[scheme]).items():
        p = out / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(svg(body))


if __name__ == "__main__":
    main()

"""The services the app's window can set up (PLAN.md §14, M6), and how each
maps to an rclone remote.

The list shows services, not rclone's backend types: Nextcloud and ownCloud
are rclone's webdav with a vendor, and picking one fills in what the user
would otherwise have to know (the vendor, the WebDAV path on the server).
Anything else is set up with the CLI (`fetchmount remote add`).

Pure data and functions, so they can be tested without a desktop.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from urllib.parse import quote

# Every remote the app creates carries this rclone description, so that
# removing the profile also removes the remote it made (and never one set
# up with the CLI).
APP_DESCRIPTION = "Set up by the fetchmount app"
# What remotes the app made before the project was renamed fetchmount carry.
APP_DESCRIPTIONS = (APP_DESCRIPTION, "Set up by the cloud-fs app")

DRIVE_HELP_URL = "https://github.com/PaulTrampert/fetchmount/blob/main/docs/remotes.md#google-drive"


@dataclass
class Field:
    key: str  # the rclone setting (or a pseudo-key, see Provider.settings)
    label: str
    kind: str = "text"  # text | password | number | choice | file | check
    required: bool = False
    default: str = ""
    placeholder: str = ""
    help: str = ""
    choices: list[tuple[str, str]] = field(default_factory=list)  # (value, label)


@dataclass
class Provider:
    id: str
    label: str
    rclone_type: str
    description: str
    icon: str  # a theme icon name (generic: no service logos are shipped)
    oauth: bool = False  # signs in through the browser
    preset: dict[str, str] = field(default_factory=dict)
    server: list[Field] = field(default_factory=list)  # the "server" step
    auth: list[Field] = field(default_factory=list)  # the "sign in" step

    @property
    def fields(self) -> list[Field]:
        return self.server + self.auth

    def settings(self, values: dict[str, str]) -> dict[str, str]:
        """The rclone settings for the values entered in the form. Empty
        values are left out (rclone's default applies)."""
        out = dict(self.preset)
        for f in self.fields:
            v = values.get(f.key, "").strip() if f.kind != "password" else values.get(f.key, "")
            if v != "":
                out[f.key] = v
        if self.rclone_type == "webdav" and "url" in out:
            out["url"] = webdav_url(self.preset.get("vendor", "other"), out["url"], out.get("user", ""))
        return out

    def missing(self, values: dict[str, str], fields: list[Field] | None = None) -> list[Field]:
        """The required fields left empty."""
        return [f for f in (fields if fields is not None else self.fields)
                if f.required and not values.get(f.key, "").strip()]


def webdav_url(vendor: str, url: str, user: str) -> str:
    """The WebDAV address for a server address as the user knows it
    (https://cloud.example.com): Nextcloud's and ownCloud's file paths are
    added unless the address already has one."""
    url = url.strip()
    if "://" not in url:
        url = "https://" + url
    if "/remote.php/" in url:
        return url
    base = url.rstrip("/")
    if vendor == "nextcloud":
        return f"{base}/remote.php/dav/files/{quote(user, safe='')}/"
    if vendor == "owncloud":
        return f"{base}/remote.php/webdav/"
    return url


def _host(placeholder: str, port: int) -> list[Field]:
    return [Field("host", "Server", required=True, placeholder=placeholder),
            Field("port", "Port", kind="number", default=str(port), placeholder=str(port))]


PROVIDERS: list[Provider] = [
    Provider("onedrive", "OneDrive", "onedrive", "Microsoft OneDrive, personal or work and school (incl. SharePoint)",
             "folder-cloud", oauth=True,
             server=[Field("region", "Microsoft cloud", kind="choice", default="global", choices=[
                 ("global", "Microsoft 365 / OneDrive (worldwide)"),
                 ("us", "Microsoft Cloud for US Government"),
                 ("de", "Microsoft Cloud Germany (deprecated)"),
                 ("cn", "Azure and Office 365 operated by 21Vianet (China)"),
             ])]),
    Provider("gdrive", "Google Drive", "drive", "Google Drive, with an OAuth client of your own",
             "folder-cloud", oauth=True,
             auth=[Field("client_id", "OAuth client ID", required=True,
                         placeholder="1234567890-abc.apps.googleusercontent.com"),
                   Field("client_secret", "OAuth client secret", kind="password", required=True,
                         help="Google Drive needs an OAuth client of your own: a Google Cloud project with the "
                              f"Drive API, set up in a few minutes. <a href=\"{DRIVE_HELP_URL}\">How to make one</a>")]),
    Provider("nextcloud", "Nextcloud", "webdav", "A Nextcloud server, your own or a provider's",
             "folder-cloud", preset={"vendor": "nextcloud"},
             server=[Field("url", "Server address", required=True, placeholder="https://cloud.example.com")],
             auth=[Field("user", "User name", required=True),
                   Field("pass", "Password", kind="password", required=True,
                         help="If your account uses two-factor authentication, create an app password in "
                              "Nextcloud's security settings and use it here.")]),
    Provider("owncloud", "ownCloud", "webdav", "An ownCloud 10 server", "folder-cloud",
             preset={"vendor": "owncloud"},
             server=[Field("url", "Server address", required=True, placeholder="https://cloud.example.com")],
             auth=[Field("user", "User name", required=True),
                   Field("pass", "Password", kind="password", required=True)]),
    Provider("webdav", "WebDAV", "webdav", "Any WebDAV server", "network-server", preset={"vendor": "other"},
             server=[Field("url", "WebDAV address", required=True, placeholder="https://dav.example.com/files/")],
             auth=[Field("user", "User name"), Field("pass", "Password", kind="password")]),
    Provider("sftp", "SFTP (SSH)", "sftp", "A computer you can reach over SSH", "network-server",
             server=_host("nas.local", 22),
             auth=[Field("user", "User name", required=True),
                   Field("pass", "Password", kind="password", help="Leave empty to use a key file or your SSH agent."),
                   Field("key_file", "Key file", kind="file", placeholder="~/.ssh/id_ed25519")]),
    Provider("smb", "Windows share (SMB)", "smb", "A Windows or Samba file share", "network-server",
             server=_host("fileserver.local", 445),
             auth=[Field("user", "User name"), Field("pass", "Password", kind="password"),
                   Field("domain", "Domain", placeholder="WORKGROUP")]),
    Provider("ftp", "FTP", "ftp", "An FTP server", "network-server",
             server=_host("ftp.example.com", 21) + [Field("explicit_tls", "Use TLS (FTPS)", kind="check")],
             auth=[Field("user", "User name"), Field("pass", "Password", kind="password")]),
]

BY_ID = {p.id: p for p in PROVIDERS}


def for_remote(rclone_type: str, vendor: str = "") -> Provider | None:
    """The provider an existing remote was set up as, if it is one of ours."""
    if rclone_type == "webdav":
        return BY_ID.get({"nextcloud": "nextcloud", "owncloud": "owncloud"}.get(vendor, "webdav"))
    for p in PROVIDERS:
        if p.rclone_type == rclone_type:
            return p
    return None


def unique_name(base: str, taken: set[str]) -> str:
    """A profile (and remote) name from a label: letters, digits, '.', '_'
    and '-' only, not in taken."""
    name = "".join(c if c.isascii() and (c.isalnum() or c in "._-") else "-" for c in base).strip("-._")
    while "--" in name:
        name = name.replace("--", "-")
    if not name or not name[0].isalnum():
        name = "Cloud" + name
    if name not in taken:
        return name
    n = 2
    while f"{name}-{n}" in taken:
        n += 1
    return f"{name}-{n}"


def valid_name(name: str) -> bool:
    """Whether name can be a profile name (internal/config's profileNameRE)."""
    return bool(name) and name[0].isascii() and name[0].isalnum() and \
        all(c.isascii() and (c.isalnum() or c in "._-") for c in name)

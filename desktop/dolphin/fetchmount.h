// Shared helpers for the Dolphin plugins (PLAN.md §10.2): which paths are
// in a fetchmount mount, their status, and how to reach their daemon.
#pragma once

#include <QDBusMessage>
#include <QElapsedTimer>
#include <QFile>
#include <QHash>
#include <QLoggingCategory>
#include <QString>
#include <QStringList>
#include <QUrl>
#include <QVector>

#include <sys/xattr.h>

#include <cerrno>
#include <optional>

// Off by default; QT_LOGGING_RULES="fetchmount.dolphin.debug=true" turns it on
// (the desktop test scenarios assert on it).
inline const QLoggingCategory &fetchmountLog()
{
    static const QLoggingCategory category("fetchmount.dolphin", QtWarningMsg);
    return category;
}

#ifndef FETCHMOUNT_VERSION
#define FETCHMOUNT_VERSION "dev"
#endif
#ifndef FETCHMOUNT_COMMIT
#define FETCHMOUNT_COMMIT ""
#endif

namespace fetchmount
{

// The version and commit the plugin was built as (CMakeLists.txt), which
// `fetchmount components` reads from the installed .so: it looks for the
// "@(#)fetchmount " prefix (what(1)'s convention) and takes the version
// and commit after it, up to the terminating NUL. No code reads it: used
// keeps the compiler from dropping it, and retain the linker (with
// --gc-sections).
[[gnu::used, gnu::retain]] static const char versionStamp[] = "@(#)fetchmount " FETCHMOUNT_VERSION " " FETCHMOUNT_COMMIT;

inline const QString Iface = QStringLiteral("org.fetchmount.Daemon");
inline const QString ObjectPath = QStringLiteral("/org/fetchmount/Daemon");

struct Mount {
    QString root;    // mount point
    QString profile; // from the source "fetchmount:<profile>"
};

// unescape decodes the octal escapes of /proc/self/mountinfo (\040 …).
inline QString unescape(const QByteArray &s)
{
    QByteArray out;
    for (int i = 0; i < s.size(); ++i) {
        if (s[i] == '\\' && i + 3 < s.size()) {
            bool ok = false;
            const int c = s.mid(i + 1, 3).toInt(&ok, 8);
            if (ok) {
                out.append(char(c));
                i += 3;
                continue;
            }
        }
        out.append(s[i]);
    }
    return QString::fromUtf8(out);
}

// parseMountinfo returns the fetchmount mounts listed in mountinfo text.
inline QVector<Mount> parseMountinfo(const QByteArray &text)
{
    QVector<Mount> out;
    for (const QByteArray &line : text.split('\n')) {
        // id parent dev root mountpoint opts [optional…] - fstype source superopts
        const int sep = line.indexOf(" - ");
        if (sep < 0) {
            continue;
        }
        const QList<QByteArray> left = line.left(sep).split(' ');
        const QList<QByteArray> right = line.mid(sep + 3).split(' ');
        if (left.size() < 5 || right.size() < 2 || right[0] != "fuse.fetchmount") {
            continue;
        }
        const QString source = unescape(right[1]);
        const QLatin1String prefix("fetchmount:");
        if (!source.startsWith(prefix)) {
            continue;
        }
        out.append({unescape(left[4]), source.mid(prefix.size())});
    }
    return out;
}

// Mounts caches the fetchmount mounts of this process's mount namespace.
class Mounts
{
public:
    static Mounts &instance()
    {
        static Mounts m;
        return m;
    }

    // find returns the mount path is in (or is the root of).
    std::optional<Mount> find(const QString &path)
    {
        if (!m_age.isValid() || m_age.elapsed() > 2000) {
            reload();
        }
        for (const Mount &m : std::as_const(m_mounts)) {
            if (path == m.root || path.startsWith(m.root + QLatin1Char('/'))) {
                return m;
            }
        }
        return std::nullopt;
    }

private:
    void reload()
    {
        QFile f(QStringLiteral("/proc/self/mountinfo"));
        if (f.open(QIODevice::ReadOnly)) {
            m_mounts = parseMountinfo(f.readAll());
        }
        m_age.start();
    }
    QVector<Mount> m_mounts;
    QElapsedTimer m_age;
};

// retryEintr calls f until it fails with something other than EINTR. A
// signal delivered to Dolphin while getxattr waits on the mount interrupts
// the FUSE request, and the call fails with EINTR although nothing is wrong
// with the file (#115); taken as "no value", that drops the file's overlay
// until the next refresh. Python (PEP 475) and Go retry the same way.
template<typename F>
inline ssize_t retryEintr(F f)
{
    ssize_t n;
    do {
        n = f();
    } while (n < 0 && errno == EINTR);
    return n;
}

// readXattr reads path's xattr name into buf, retrying on EINTR.
inline ssize_t readXattr(const QString &path, const char *name, char *buf, size_t size)
{
    const QByteArray p = QFile::encodeName(path);
    return retryEintr([&] {
        return getxattr(p.constData(), name, buf, size);
    });
}

// status returns path's user.fetchmount.status xattr ("" if none).
inline QString status(const QString &path)
{
    char buf[64];
    const ssize_t n = readXattr(path, "user.fetchmount.status", buf, sizeof buf);
    return n > 0 ? QString::fromLatin1(buf, int(n)) : QString();
}

// pinned reports whether path is pinned, i.e. kept on this device (the
// user.fetchmount.pinned xattr: pinned itself or through a folder above it).
inline bool pinned(const QString &path)
{
    char buf[8];
    const ssize_t n = readXattr(path, "user.fetchmount.pinned", buf, sizeof buf);
    return n == 1 && buf[0] == '1';
}

// viewableOnline reports whether path can be shown in the service's web
// interface (the user.fetchmount.view-online xattr: the service has one,
// and the item is in the cloud).
inline bool viewableOnline(const QString &path)
{
    char buf[8];
    const ssize_t n = readXattr(path, "user.fetchmount.view-online", buf, sizeof buf);
    return n == 1 && buf[0] == '1';
}

// isWebUrl reports whether s is an http(s) address with a host: nothing
// else is opened, so the daemon's answer can't make the desktop open
// something else.
inline bool isWebUrl(const QString &s)
{
    const QUrl u(s, QUrl::StrictMode);
    return u.isValid() && (u.scheme() == QLatin1String("https") || u.scheme() == QLatin1String("http")) && !u.host().isEmpty();
}

// profileState returns the profile's state from its mount root's
// user.fetchmount.profile xattr ("" if none).
inline QString profileState(const QString &root)
{
    char buf[32];
    const ssize_t n = readXattr(root, "user.fetchmount.profile", buf, sizeof buf);
    return n > 0 ? QString::fromLatin1(buf, int(n)) : QString();
}

// folderEmblem returns the mount root's overlay icon for the profile's
// state, or "" for none.
inline QString folderEmblem(const QString &state)
{
    static const QStringList shown{
        QStringLiteral("attention"),
        QStringLiteral("error"),
        QStringLiteral("paused"),
        QStringLiteral("offline"),
        QStringLiteral("syncing"),
        QStringLiteral("synced"),
    };
    return shown.contains(state) ? QStringLiteral("emblem-fetchmount-folder-") + state : QString();
}

// emblem returns the overlay icon for a status, or "" for none. A folder
// ("dir") has none unless it is pinned.
inline QString emblem(const QString &status, bool isPinned = false)
{
    if (status == QLatin1String("dir") && isPinned) {
        return QStringLiteral("emblem-fetchmount-pinned");
    }
    static const QStringList shown{
        QStringLiteral("cloud-only"),
        QStringLiteral("local"),
        QStringLiteral("pinned"),
        QStringLiteral("pending-upload"),
        QStringLiteral("syncing"),
        QStringLiteral("conflict"),
        QStringLiteral("error"),
        QStringLiteral("local-only"),
        QStringLiteral("online"),
        QStringLiteral("locked"),
    };
    return shown.contains(status) ? QStringLiteral("emblem-fetchmount-") + status : QString();
}

// busName is the daemon's bus name for a profile; it must match
// dbusapi.BusName in the Go daemon.
inline QString busName(const QString &profile)
{
    const QByteArray p = profile.toUtf8();
    QString out = Iface + QLatin1Char('.');
    for (int i = 0; i < p.size(); ++i) {
        const char c = p[i];
        const bool ok = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9' && i > 0);
        if (ok) {
            out.append(QLatin1Char(c));
        } else {
            out.append(QStringLiteral("_%1").arg(uint(uchar(c)), 2, 16, QLatin1Char('0')));
        }
    }
    return out;
}

// call builds a method call to profile's daemon.
inline QDBusMessage call(const QString &profile, const QString &method)
{
    return QDBusMessage::createMethodCall(busName(profile), ObjectPath, Iface, method);
}

// emblemFor returns path's overlay icon. A mount root shows the
// profile's state.
inline QString emblemFor(const QString &path)
{
    const auto mount = Mounts::instance().find(path);
    if (mount && path == mount->root) {
        return folderEmblem(profileState(path));
    }
    const QString st = status(path);
    return emblem(st, st == QLatin1String("dir") && pinned(path));
}

} // namespace fetchmount

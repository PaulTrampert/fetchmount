#include "fetchmount.h"

#include <QTemporaryFile>
#include <QTest>

class FetchmountTest : public QObject
{
    Q_OBJECT
private Q_SLOTS:
    void mountinfo()
    {
        const QByteArray text =
            "22 1 0:21 / /proc rw,nosuid shared:5 - proc proc rw\n"
            "98 30 0:45 / /home/u/Cloud rw,nosuid,nodev,relatime shared:50 - fuse.fetchmount fetchmount:work rw,user_id=1000\n"
            "99 30 0:46 / /home/u/My\\040Files rw - fuse.fetchmount fetchmount:my-nas rw\n"
            "100 30 0:47 / /home/u/rclone rw - fuse.rclone gdrive: rw\n"
            "101 30 0:48 / /home/u/odd rw - fuse.fetchmount other rw\n";
        const auto m = fetchmount::parseMountinfo(text);
        QCOMPARE(m.size(), 2);
        QCOMPARE(m[0].root, QStringLiteral("/home/u/Cloud"));
        QCOMPARE(m[0].profile, QStringLiteral("work"));
        QCOMPARE(m[1].root, QStringLiteral("/home/u/My Files"));
        QCOMPARE(m[1].profile, QStringLiteral("my-nas"));
    }

    void busName()
    {
        // The same cases as dbusapi.TestBusName in the Go daemon.
        QCOMPARE(fetchmount::busName(QStringLiteral("work")), QStringLiteral("org.fetchmount.Daemon.work"));
        QCOMPARE(fetchmount::busName(QStringLiteral("work-1")), QStringLiteral("org.fetchmount.Daemon.work_2d1"));
        QCOMPARE(fetchmount::busName(QStringLiteral("a.b_c")), QStringLiteral("org.fetchmount.Daemon.a_2eb_5fc"));
        QCOMPARE(fetchmount::busName(QStringLiteral("2nd")), QStringLiteral("org.fetchmount.Daemon._32nd"));
    }

    void emblems()
    {
        QCOMPARE(fetchmount::emblem(QStringLiteral("cloud-only")), QStringLiteral("emblem-fetchmount-cloud-only"));
        QCOMPARE(fetchmount::emblem(QStringLiteral("pending-upload")), QStringLiteral("emblem-fetchmount-pending-upload"));
        QCOMPARE(fetchmount::emblem(QStringLiteral("pinned")), QStringLiteral("emblem-fetchmount-pinned"));
        QCOMPARE(fetchmount::emblem(QStringLiteral("online")), QStringLiteral("emblem-fetchmount-online"));
        QCOMPARE(fetchmount::emblem(QStringLiteral("locked")), QStringLiteral("emblem-fetchmount-locked"));
        QCOMPARE(fetchmount::emblem(QStringLiteral("locked"), true), QStringLiteral("emblem-fetchmount-locked"));
        QCOMPARE(fetchmount::emblem(QStringLiteral("dir")), QString());
        QCOMPARE(fetchmount::emblem(QStringLiteral("dir"), true), QStringLiteral("emblem-fetchmount-pinned"));
        QCOMPARE(fetchmount::emblem(QStringLiteral("something-new")), QString());
    }

    void folderEmblems()
    {
        for (const char *st : {"attention", "error", "paused", "offline", "syncing", "synced"}) {
            QCOMPARE(fetchmount::folderEmblem(QLatin1String(st)), QStringLiteral("emblem-fetchmount-folder-") + QLatin1String(st));
        }
        QCOMPARE(fetchmount::folderEmblem(QString()), QString());
        QCOMPARE(fetchmount::folderEmblem(QStringLiteral("something-new")), QString());
    }

    void webUrls()
    {
        QVERIFY(fetchmount::isWebUrl(QStringLiteral("https://onedrive.live.com/?id=1")));
        QVERIFY(fetchmount::isWebUrl(QStringLiteral("https://drive.google.com/file/d/F1/view?usp=drivesdk")));
        for (const char *u : {"file:///etc/passwd", "https://", "javascript:alert(1)", "", "/tmp/x"}) {
            QVERIFY2(!fetchmount::isWebUrl(QLatin1String(u)), u);
        }
    }

    // Outside a mount, nothing has the xattr.
    void viewableOnline()
    {
        QTemporaryFile f;
        QVERIFY(f.open());
        QVERIFY(!fetchmount::viewableOnline(f.fileName()));
        QVERIFY(!fetchmount::viewableOnline(QStringLiteral("/nonexistent/x")));
    }

    // An EINTR is retried; any other failure is returned as it is.
    void retryEintr()
    {
        int calls = 0;
        auto interrupted = [&](int times, int lastErrno, ssize_t result) {
            calls = 0;
            return fetchmount::retryEintr([&]() -> ssize_t {
                if (++calls <= times) {
                    errno = EINTR;
                    return -1;
                }
                errno = lastErrno;
                return result;
            });
        };
        QCOMPARE(interrupted(0, 0, 6), ssize_t(6));
        QCOMPARE(calls, 1);
        QCOMPARE(interrupted(3, 0, 6), ssize_t(6));
        QCOMPARE(calls, 4);
        QCOMPARE(interrupted(2, ENODATA, -1), ssize_t(-1));
        QCOMPARE(calls, 3);
        QCOMPARE(errno, ENODATA);
        // Only a failure is retried: errno is stale after a success.
        QCOMPARE(interrupted(1, EINTR, 0), ssize_t(0));
        QCOMPARE(calls, 2);
    }

    // The helpers read the xattrs from a real file (no mount needed: any
    // file system with user xattrs will do).
    void readXattrs()
    {
        QTemporaryFile f;
        QVERIFY(f.open());
        const QByteArray p = QFile::encodeName(f.fileName());
        if (setxattr(p.constData(), "user.fetchmount.status", "local", 5, 0) != 0) {
            QSKIP("no user xattrs on this file system");
        }
        QVERIFY(setxattr(p.constData(), "user.fetchmount.pinned", "1", 1, 0) == 0);
        QCOMPARE(fetchmount::status(f.fileName()), QStringLiteral("local"));
        QVERIFY(fetchmount::pinned(f.fileName()));
        QCOMPARE(fetchmount::profileState(f.fileName()), QString());
    }
};

QTEST_GUILESS_MAIN(FetchmountTest)
#include "fetchmount_test.moc"

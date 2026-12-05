#include "fetchmount.h"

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
};

QTEST_GUILESS_MAIN(FetchmountTest)
#include "fetchmount_test.moc"

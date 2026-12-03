#include "cloudfs.h"

#include <QTest>

class CloudfsTest : public QObject
{
    Q_OBJECT
private Q_SLOTS:
    void mountinfo()
    {
        const QByteArray text =
            "22 1 0:21 / /proc rw,nosuid shared:5 - proc proc rw\n"
            "98 30 0:45 / /home/u/Cloud rw,nosuid,nodev,relatime shared:50 - fuse.cloudfs cloudfs:work rw,user_id=1000\n"
            "99 30 0:46 / /home/u/My\\040Files rw - fuse.cloudfs cloudfs:my-nas rw\n"
            "100 30 0:47 / /home/u/rclone rw - fuse.rclone gdrive: rw\n"
            "101 30 0:48 / /home/u/odd rw - fuse.cloudfs other rw\n";
        const auto m = cloudfs::parseMountinfo(text);
        QCOMPARE(m.size(), 2);
        QCOMPARE(m[0].root, QStringLiteral("/home/u/Cloud"));
        QCOMPARE(m[0].profile, QStringLiteral("work"));
        QCOMPARE(m[1].root, QStringLiteral("/home/u/My Files"));
        QCOMPARE(m[1].profile, QStringLiteral("my-nas"));
    }

    void busName()
    {
        // The same cases as dbusapi.TestBusName in the Go daemon.
        QCOMPARE(cloudfs::busName(QStringLiteral("work")), QStringLiteral("org.cloudfs.Daemon.work"));
        QCOMPARE(cloudfs::busName(QStringLiteral("work-1")), QStringLiteral("org.cloudfs.Daemon.work_2d1"));
        QCOMPARE(cloudfs::busName(QStringLiteral("a.b_c")), QStringLiteral("org.cloudfs.Daemon.a_2eb_5fc"));
        QCOMPARE(cloudfs::busName(QStringLiteral("2nd")), QStringLiteral("org.cloudfs.Daemon._32nd"));
    }

    void emblems()
    {
        QCOMPARE(cloudfs::emblem(QStringLiteral("cloud-only")), QStringLiteral("emblem-cloudfs-cloud-only"));
        QCOMPARE(cloudfs::emblem(QStringLiteral("pending-upload")), QStringLiteral("emblem-cloudfs-pending-upload"));
        QCOMPARE(cloudfs::emblem(QStringLiteral("pinned")), QStringLiteral("emblem-cloudfs-pinned"));
        QCOMPARE(cloudfs::emblem(QStringLiteral("dir")), QString());
        QCOMPARE(cloudfs::emblem(QStringLiteral("dir"), true), QStringLiteral("emblem-cloudfs-pinned"));
        QCOMPARE(cloudfs::emblem(QStringLiteral("something-new")), QString());
    }
};

QTEST_GUILESS_MAIN(CloudfsTest)
#include "cloudfs_test.moc"

#include "places.h"

#include <QFile>
#include <QStandardPaths>
#include <QTest>

using namespace fetchmount::places;

// Each check reads the file again through a new model: what Dolphin sees.
class PlacesTest : public QObject
{
    Q_OBJECT

    const QString path = QStringLiteral("/home/u/Work");

    static QString file()
    {
        return QStandardPaths::writableLocation(QStandardPaths::GenericDataLocation) + QStringLiteral("/user-places.xbel");
    }

    // entry returns the profile's bookmark, through a new model.
    static KBookmark entry(const QString &profile)
    {
        KFilePlacesModel model;
        const QModelIndex i = find(model, profile);
        return i.isValid() ? model.bookmarkForIndex(i) : KBookmark();
    }

    static Result syncNew(const QString &profile, const QString &path, const QString &icon, bool add)
    {
        KFilePlacesModel model;
        return sync(model, profile, path, icon, add);
    }

private Q_SLOTS:
    void initTestCase()
    {
        // ~/.qttest/share: the user's own places are never touched.
        QStandardPaths::setTestModeEnabled(true);
    }

    void init()
    {
        QFile::remove(file());
    }

    void addsWithNameAndIcon()
    {
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true), Result::Added);
        const KBookmark b = entry(QStringLiteral("work"));
        QVERIFY(!b.isNull());
        QCOMPARE(b.fullText(), QStringLiteral("work"));
        QCOMPARE(b.url(), QUrl::fromLocalFile(path));
        QCOMPARE(b.icon(), QStringLiteral("folder-cloud"));
        // Then it is there.
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true), Result::Present);
    }

    void plainFolderWithoutAnIcon()
    {
        QCOMPARE(syncNew(QStringLiteral("work"), path, QString(), true), Result::Added);
        QCOMPARE(entry(QStringLiteral("work")).icon(), QStringLiteral("folder"));
    }

    void notAddedWithoutAdd()
    {
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), false), Result::Absent);
        QVERIFY(entry(QStringLiteral("work")).isNull());
    }

    void userEntryForTheSameFolder()
    {
        // The user's own place for the folder stays theirs; ours is added
        // after it.
        {
            KFilePlacesModel model;
            model.addPlace(QStringLiteral("Mine"), QUrl::fromLocalFile(path), QStringLiteral("folder-red"));
        }
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true), Result::Added);
        QCOMPARE(entry(QStringLiteral("work")).fullText(), QStringLiteral("work"));
        KFilePlacesModel model;
        int mine = 0;
        for (int row = 0; row < model.rowCount(); ++row) {
            const KBookmark b = model.bookmarkForIndex(model.index(row, 0));
            if (b.fullText() == QLatin1String("Mine")) {
                ++mine;
                QCOMPARE(b.metaDataItem(ProfileKey), QString());
                QCOMPARE(b.icon(), QStringLiteral("folder-red"));
            }
        }
        QCOMPARE(mine, 1);
    }

    void twoProfiles()
    {
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true), Result::Added);
        QCOMPARE(syncNew(QStringLiteral("home"), QStringLiteral("/home/u/Home"), QStringLiteral("folder-onedrive"), true), Result::Added);
        QCOMPARE(entry(QStringLiteral("work")).url(), QUrl::fromLocalFile(path));
        QCOMPARE(entry(QStringLiteral("home")).icon(), QStringLiteral("folder-onedrive"));
    }

    void iconFollowsTheTheme()
    {
        syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true);
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-onedrive"), false), Result::Present);
        QCOMPARE(entry(QStringLiteral("work")).icon(), QStringLiteral("folder-onedrive"));
        QCOMPARE(entry(QStringLiteral("work")).metaDataItem(IconKey), QStringLiteral("folder-onedrive"));
    }

    void keepsTheUsersChanges()
    {
        syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true);
        {
            KFilePlacesModel model;
            const QModelIndex i = find(model, QStringLiteral("work"));
            model.editPlace(i, QStringLiteral("Work files"), QUrl::fromLocalFile(path), QStringLiteral("folder-red"));
        }
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-onedrive"), true), Result::Present);
        const KBookmark b = entry(QStringLiteral("work"));
        QCOMPARE(b.fullText(), QStringLiteral("Work files"));
        QCOMPARE(b.icon(), QStringLiteral("folder-red"));
    }

    void hiddenIsStillThere()
    {
        syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true);
        {
            KFilePlacesModel model;
            model.setPlaceHidden(find(model, QStringLiteral("work")), true);
        }
        QCOMPARE(syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true), Result::Present);
        KFilePlacesModel model;
        QVERIFY(model.isHidden(find(model, QStringLiteral("work"))));
    }

    void removes()
    {
        syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true);
        syncNew(QStringLiteral("home"), QStringLiteral("/home/u/Home"), QStringLiteral("folder-cloud"), true);
        {
            KFilePlacesModel model;
            QVERIFY(remove(model, QStringLiteral("work"), path));
        }
        QVERIFY(entry(QStringLiteral("work")).isNull());
        QVERIFY(!entry(QStringLiteral("home")).isNull());
        KFilePlacesModel model;
        QVERIFY(!remove(model, QStringLiteral("work"), path));
    }

    void keepsAnEntryPointedElsewhere()
    {
        syncNew(QStringLiteral("work"), path, QStringLiteral("folder-cloud"), true);
        const QUrl other = QUrl::fromLocalFile(QStringLiteral("/home/u/Other"));
        {
            KFilePlacesModel model;
            const QModelIndex i = find(model, QStringLiteral("work"));
            model.editPlace(i, QStringLiteral("work"), other, QStringLiteral("folder-cloud"));
            QVERIFY(remove(model, QStringLiteral("work"), path));
        }
        QVERIFY(entry(QStringLiteral("work")).isNull());
        KFilePlacesModel model;
        bool kept = false;
        for (int row = 0; row < model.rowCount(); ++row) {
            kept = kept || model.bookmarkForIndex(model.index(row, 0)).url() == other;
        }
        QVERIFY(kept);
    }
};

QTEST_GUILESS_MAIN(PlacesTest)
#include "places_test.moc"

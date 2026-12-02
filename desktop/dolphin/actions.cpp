// Dolphin context menu actions for cloud-fs mounts (PLAN.md §10.2).
//
// Only actions the daemon implements are offered: Download now (Hydrate)
// and, on a file in conflict, the conflict's choices (Resolve). Pin and
// Free up space come with M4.
#include "cloudfs.h"

#include <KAbstractFileItemActionPlugin>
#include <KFileItemListProperties>
#include <KLocalizedString>
#include <KPluginFactory>

#include <QAction>
#include <QApplication>
#include <QDBusArgument>
#include <QDBusConnection>
#include <QDBusMetaType>
#include <QDBusPendingCallWatcher>
#include <QDBusPendingReply>
#include <QIcon>
#include <QMenu>
#include <QPointer>
#include <QUrl>

#include <climits>

namespace
{

struct Conflict {
    qint64 id = 0;
    QString kind, path, copyPath;
    qint64 created = 0;
};

// Only received; qDBusRegisterMetaType needs both directions.
QDBusArgument &operator<<(QDBusArgument &arg, const Conflict &c)
{
    arg.beginStructure();
    arg << c.id << c.kind << c.path << c.copyPath << c.created;
    arg.endStructure();
    return arg;
}

const QDBusArgument &operator>>(const QDBusArgument &arg, Conflict &c)
{
    arg.beginStructure();
    arg >> c.id >> c.kind >> c.path >> c.copyPath >> c.created;
    arg.endStructure();
    return arg;
}

// One choice of a conflict: what to pass to Resolve, and its label. The
// labels match the daemon's notification.
struct Choice {
    QString keep, label;
};

QVector<Choice> choicesFor(const QString &kind)
{
    if (kind == QLatin1String("both-changed")) {
        return {{QStringLiteral("local"), i18n("Keep Mine")},
                {QStringLiteral("remote"), i18n("Keep Theirs")},
                {QStringLiteral("both"), i18n("Keep Both")}};
    }
    if (kind == QLatin1String("remote-deleted")) {
        return {{QStringLiteral("local"), i18n("Keep It")}, {QStringLiteral("remote"), i18n("Delete It")}};
    }
    if (kind == QLatin1String("local-deleted")) {
        return {{QStringLiteral("remote"), i18n("Keep It")}, {QStringLiteral("local"), i18n("Delete It")}};
    }
    return {};
}

} // namespace

Q_DECLARE_METATYPE(Conflict)

class CloudfsActions : public KAbstractFileItemActionPlugin
{
    Q_OBJECT

public:
    CloudfsActions(QObject *parent, const QVariantList &)
        : KAbstractFileItemActionPlugin(parent)
    {
        qDBusRegisterMetaType<Conflict>();
        qDBusRegisterMetaType<QList<Conflict>>();
    }

    QList<QAction *> actions(const KFileItemListProperties &props, QWidget *parentWidget) override
    {
        QStringList paths;
        QString profile;
        bool download = false;
        QString onlyStatus;
        for (const QUrl &url : props.urlList()) {
            if (!url.isLocalFile()) {
                return {};
            }
            const QString p = url.toLocalFile();
            const auto mount = cloudfs::Mounts::instance().find(p);
            // Everything selected must be in the same mount: one daemon.
            if (!mount || (!profile.isEmpty() && mount->profile != profile)) {
                return {};
            }
            profile = mount->profile;
            paths << p;
            const QString st = cloudfs::status(p);
            // An error hides whether the file is downloaded; Hydrate
            // does nothing for one that is.
            if (st == QLatin1String("cloud-only") || st == QLatin1String("dir") || st == QLatin1String("error")) {
                download = true;
            }
            onlyStatus = st;
        }
        if (paths.isEmpty()) {
            return {};
        }

        QList<QAction *> out;
        if (download) {
            auto *a = new QAction(QIcon::fromTheme(QStringLiteral("emblem-cloudfs-local")), i18n("Download Now"), parentWidget);
            connect(a, &QAction::triggered, this, [this, profile, paths] {
                qCDebug(cloudfsLog) << "download" << paths;
                QDBusMessage m = cloudfs::call(profile, QStringLiteral("Hydrate"));
                m << paths;
                send(m, i18n("Downloading failed"));
            });
            out << a;
        }
        if (paths.size() == 1 && onlyStatus == QLatin1String("conflict")) {
            if (QAction *a = conflictMenu(profile, paths.first(), parentWidget)) {
                out << a;
            }
        }
        if (cloudfsLog().isDebugEnabled()) {
            QStringList names;
            for (const QAction *a : std::as_const(out)) {
                names << a->text();
                if (a->menu()) {
                    for (const QAction *sub : a->menu()->actions()) {
                        names << a->text() + QStringLiteral(" > ") + sub->text();
                    }
                }
            }
            qCDebug(cloudfsLog) << "actions" << paths << names;
        }
        return out;
    }

private:
    // conflictMenu returns a "Resolve Conflict" submenu for path.
    QAction *conflictMenu(const QString &profile, const QString &path, QWidget *parentWidget)
    {
        // The menu is being built: a short blocking call to a local daemon.
        const QDBusMessage reply = QDBusConnection::sessionBus().call(cloudfs::call(profile, QStringLiteral("ListConflicts")), QDBus::Block, 2000);
        if (reply.type() != QDBusMessage::ReplyMessage || reply.arguments().isEmpty()) {
            return nullptr;
        }
        const auto conflicts = qdbus_cast<QList<Conflict>>(reply.arguments().first());
        for (const Conflict &c : conflicts) {
            if (c.path != path && c.copyPath != path) {
                continue;
            }
            const auto choices = choicesFor(c.kind);
            if (choices.isEmpty()) {
                return nullptr;
            }
            auto *menu = new QMenu(i18n("Resolve Conflict"), parentWidget);
            menu->setIcon(QIcon::fromTheme(QStringLiteral("emblem-cloudfs-conflict")));
            for (const Choice &ch : choices) {
                QAction *a = menu->addAction(ch.label);
                connect(a, &QAction::triggered, this, [this, profile, path, keep = ch.keep] {
                    qCDebug(cloudfsLog) << "resolve" << path << keep;
                    QDBusMessage m = cloudfs::call(profile, QStringLiteral("Resolve"));
                    m << path << keep;
                    send(m, i18n("Resolving the conflict failed"));
                });
            }
            return menu->menuAction();
        }
        return nullptr;
    }

    // send calls the daemon without blocking Dolphin; a download may take
    // long, so there's no timeout. Failures are reported through error().
    void send(const QDBusMessage &m, const QString &what)
    {
        QPointer<CloudfsActions> self(this);
        auto *w = new QDBusPendingCallWatcher(QDBusConnection::sessionBus().asyncCall(m, INT_MAX), qApp);
        connect(w, &QDBusPendingCallWatcher::finished, qApp, [self, what](QDBusPendingCallWatcher *w) {
            w->deleteLater();
            if (w->isError()) {
                qCWarning(cloudfsLog) << what << w->error().message();
            }
            if (w->isError() && self) {
                Q_EMIT self->error(what + QStringLiteral(": ") + w->error().message());
            }
        });
    }
};

K_PLUGIN_CLASS_WITH_JSON(CloudfsActions, "actions.json")

#include "actions.moc"

// Dolphin context menu actions for fetchmount mounts (PLAN.md §10.2).
//
// Download Now (Hydrate), Always Keep on This Device (Pin, checkable),
// Free Up Space (Free), View Online (WebURL, on one item the service's web
// interface can show) and, on a file in conflict, the conflict's choices
// (Resolve).
#include "fetchmount.h"

#include <KAbstractFileItemActionPlugin>
#include <KIO/OpenUrlJob>
#include <KFileItem>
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
#include <functional>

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

// A file Free kept on this device, and why (node.Kept* in the daemon).
struct Kept {
    QString path, reason;
};

QDBusArgument &operator<<(QDBusArgument &arg, const Kept &k)
{
    arg.beginStructure();
    arg << k.path << k.reason;
    arg.endStructure();
    return arg;
}

const QDBusArgument &operator>>(const QDBusArgument &arg, Kept &k)
{
    arg.beginStructure();
    arg >> k.path >> k.reason;
    arg.endStructure();
    return arg;
}

// keptText explains the files Free kept, as the GTK extensions do.
QString keptText(const QList<Kept> &kept)
{
    QStringList lines;
    for (const Kept &k : kept.mid(0, 5)) {
        const QString name = k.path.section(QLatin1Char('/'), -1);
        if (k.reason == QLatin1String("changed")) {
            lines << i18n("%1 has changes not uploaded yet", name);
        } else if (k.reason == QLatin1String("open")) {
            lines << i18n("%1 is open in a program", name);
        } else if (k.reason == QLatin1String("pinned")) {
            lines << i18n("%1 is always kept on this device", name);
        } else if (k.reason == QLatin1String("local-only")) {
            lines << i18n("%1 is never synced", name);
        } else {
            lines << name + QStringLiteral(" (") + k.reason + QLatin1Char(')');
        }
    }
    if (kept.size() > 5) {
        lines << i18n("and %1 more", kept.size() - 5);
    }
    return lines.join(QStringLiteral("; "));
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
Q_DECLARE_METATYPE(Kept)

class FetchmountActions : public KAbstractFileItemActionPlugin
{
    Q_OBJECT

public:
    FetchmountActions(QObject *parent, const QVariantList &)
        : KAbstractFileItemActionPlugin(parent)
    {
        qDBusRegisterMetaType<Conflict>();
        qDBusRegisterMetaType<QList<Conflict>>();
        qDBusRegisterMetaType<Kept>();
        qDBusRegisterMetaType<QList<Kept>>();
    }

    QList<QAction *> actions(const KFileItemListProperties &props, QWidget *parentWidget) override
    {
        if (fetchmountLog().isDebugEnabled()) {
            // The icons Dolphin shows for the items, in a mount or not:
            // the scenarios check the top-level folder's, mounted and with
            // the daemon stopped (AT-SPI doesn't expose icons).
            QStringList icons;
            for (const KFileItem &item : props.items()) {
                icons << item.localPath() + QLatin1Char('=') + item.iconName();
            }
            qCDebug(fetchmountLog) << "icons" << icons;
        }
        QStringList paths;
        QString profile;
        bool download = false, freeable = false, pinnable = true, allPinned = true;
        QString onlyStatus;
        for (const QUrl &url : props.urlList()) {
            if (!url.isLocalFile()) {
                return {};
            }
            const QString p = url.toLocalFile();
            const auto mount = fetchmount::Mounts::instance().find(p);
            // Everything selected must be in the same mount: one daemon.
            if (!mount || (!profile.isEmpty() && mount->profile != profile)) {
                return {};
            }
            profile = mount->profile;
            paths << p;
            const QString st = fetchmount::status(p);
            // An error hides whether the file is downloaded; Hydrate
            // does nothing for one that is.
            if (st == QLatin1String("cloud-only") || st == QLatin1String("dir") || st == QLatin1String("error")) {
                download = true;
            }
            // A file in conflict gets only the conflict's choices.
            if (st == QLatin1String("local") || st == QLatin1String("pinned") || st == QLatin1String("dir") || st == QLatin1String("error")) {
                freeable = true;
            }
            if (st.isEmpty() || st == QLatin1String("local-only") || st == QLatin1String("conflict")) {
                pinnable = false;
            }
            allPinned = allPinned && fetchmount::pinned(p);
            onlyStatus = st;
        }
        if (paths.isEmpty()) {
            return {};
        }

        QList<QAction *> out;
        if (download) {
            auto *a = new QAction(QIcon::fromTheme(QStringLiteral("emblem-fetchmount-local")), i18n("Download Now"), parentWidget);
            connect(a, &QAction::triggered, this, [this, profile, paths] {
                qCDebug(fetchmountLog) << "download" << paths;
                QDBusMessage m = fetchmount::call(profile, QStringLiteral("Hydrate"));
                m << paths;
                send(m, i18n("Downloading failed"));
            });
            out << a;
        }
        if (pinnable) {
            auto *a = new QAction(QIcon::fromTheme(QStringLiteral("emblem-fetchmount-pinned")), i18n("Always Keep on This Device"), parentWidget);
            a->setCheckable(true);
            a->setChecked(allPinned);
            connect(a, &QAction::triggered, this, [this, profile, paths, allPinned] {
                qCDebug(fetchmountLog) << "pin" << paths << !allPinned;
                QDBusMessage m = fetchmount::call(profile, QStringLiteral("Pin"));
                m << paths << !allPinned;
                send(m, i18n("Changing what is kept on this device failed"));
            });
            out << a;
        }
        if (freeable) {
            auto *a = new QAction(QIcon::fromTheme(QStringLiteral("emblem-fetchmount-cloud-only")), i18n("Free Up Space"), parentWidget);
            connect(a, &QAction::triggered, this, [this, profile, paths] {
                qCDebug(fetchmountLog) << "free" << paths;
                // From a menu, freeing a pinned file unpins it (as in other
                // sync clients); the CLI asks for --unpin.
                QDBusMessage m = fetchmount::call(profile, QStringLiteral("Free"));
                m << paths << true;
                send(m, i18n("Freeing up space failed"), [this](const QDBusMessage &reply) {
                    if (reply.arguments().size() < 2) {
                        return;
                    }
                    const auto kept = qdbus_cast<QList<Kept>>(reply.arguments().at(1));
                    if (!kept.isEmpty()) {
                        qCDebug(fetchmountLog) << "kept" << kept.size();
                        Q_EMIT error(i18n("Some files were kept on this device: %1", keptText(kept)));
                    }
                });
            });
            out << a;
        }
        if (paths.size() == 1 && fetchmount::viewOnline(paths.first())) {
            auto *a = new QAction(QIcon::fromTheme(QStringLiteral("internet-web-browser")), i18n("View Online"), parentWidget);
            connect(a, &QAction::triggered, this, [this, profile, path = paths.first()] {
                qCDebug(fetchmountLog) << "view online" << path;
                QDBusMessage m = fetchmount::call(profile, QStringLiteral("WebURL"));
                m << path;
                const QString what = i18n("Opening the web view failed");
                send(m, what, [this, what](const QDBusMessage &reply) {
                    const QString url = reply.arguments().value(0).toString();
                    if (!fetchmount::webAddress(url)) {
                        Q_EMIT error(what + QStringLiteral(": ") + url);
                        return;
                    }
                    qCDebug(fetchmountLog) << "open" << url;
                    // Given as a web page, so KIO starts the browser at
                    // once instead of downloading the address to find
                    // out what it is.
                    auto *job = new KIO::OpenUrlJob(QUrl(url), QStringLiteral("text/html"));
                    QPointer<FetchmountActions> self(this);
                    connect(job, &KJob::result, qApp, [self, what](KJob *job) {
                        if (job->error() && self) {
                            Q_EMIT self->error(what + QStringLiteral(": ") + job->errorString());
                        }
                    });
                    job->start();
                });
            });
            out << a;
        }
        if (paths.size() == 1 && onlyStatus == QLatin1String("conflict")) {
            if (QAction *a = conflictMenu(profile, paths.first(), parentWidget)) {
                out << a;
            }
        }
        if (fetchmountLog().isDebugEnabled()) {
            QStringList names;
            for (const QAction *a : std::as_const(out)) {
                names << a->text() + (a->isChecked() ? QStringLiteral(" (checked)") : QString());
                if (a->menu()) {
                    for (const QAction *sub : a->menu()->actions()) {
                        names << a->text() + QStringLiteral(" > ") + sub->text();
                    }
                }
            }
            qCDebug(fetchmountLog) << "actions" << paths << names;
        }
        return out;
    }

private:
    // conflictMenu returns a "Resolve Conflict" submenu for path.
    QAction *conflictMenu(const QString &profile, const QString &path, QWidget *parentWidget)
    {
        // The menu is being built: a short blocking call to a local daemon.
        const QDBusMessage reply = QDBusConnection::sessionBus().call(fetchmount::call(profile, QStringLiteral("ListConflicts")), QDBus::Block, 2000);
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
            menu->setIcon(QIcon::fromTheme(QStringLiteral("emblem-fetchmount-conflict")));
            for (const Choice &ch : choices) {
                QAction *a = menu->addAction(ch.label);
                connect(a, &QAction::triggered, this, [this, profile, path, keep = ch.keep] {
                    qCDebug(fetchmountLog) << "resolve" << path << keep;
                    QDBusMessage m = fetchmount::call(profile, QStringLiteral("Resolve"));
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
    void send(const QDBusMessage &m, const QString &what, std::function<void(const QDBusMessage &)> then = {})
    {
        QPointer<FetchmountActions> self(this);
        auto *w = new QDBusPendingCallWatcher(QDBusConnection::sessionBus().asyncCall(m, INT_MAX), qApp);
        connect(w, &QDBusPendingCallWatcher::finished, qApp, [self, what, then](QDBusPendingCallWatcher *w) {
            w->deleteLater();
            if (w->isError()) {
                qCWarning(fetchmountLog) << what << w->error().message();
            }
            if (w->isError() && self) {
                Q_EMIT self->error(what + QStringLiteral(": ") + w->error().message());
            }
            if (!w->isError() && then && self) {
                then(w->reply());
            }
        });
    }
};

K_PLUGIN_CLASS_WITH_JSON(FetchmountActions, "actions.json")

#include "actions.moc"

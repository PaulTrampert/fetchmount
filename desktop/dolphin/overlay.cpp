// Dolphin status badges for cloud-fs mounts (PLAN.md §10.2).
//
// getOverlays reads the user.cloudfs.status xattr, which the daemon serves
// from its DB without touching the network. Badges are repainted when the
// daemon's StatusChanged signal names a file Dolphin has asked about; the
// signal is received from every profile's daemon at once.
#include "cloudfs.h"

#include <KOverlayIconPlugin>

#include <QDBusConnection>
#include <QHash>
#include <QUrl>

class CloudfsOverlay : public KOverlayIconPlugin
{
    Q_OBJECT
    Q_PLUGIN_METADATA(IID "org.cloudfs.overlayiconplugin" FILE "overlay.json")

public:
    CloudfsOverlay()
    {
        QDBusConnection::sessionBus().connect(QString(), cloudfs::ObjectPath, cloudfs::Iface, QStringLiteral("StatusChanged"), this,
                                              SLOT(statusChanged(QStringList)));
    }

    QStringList getOverlays(const QUrl &url) override
    {
        if (!url.isLocalFile()) {
            return {};
        }
        const QString path = url.toLocalFile();
        const auto mount = cloudfs::Mounts::instance().find(path);
        if (!mount || path == mount->root) {
            return {};
        }
        // Remembered for repainting. Dolphin never says when it forgets an
        // item, so the map is bounded by dropping everything now and then;
        // items still shown are asked for again on their next repaint.
        if (m_urls.size() > 100000) {
            m_urls.clear();
        }
        m_urls.insert(path, url);
        const QString e = cloudfs::emblem(cloudfs::status(path));
        qCDebug(cloudfsLog) << "overlay" << path << e;
        return e.isEmpty() ? QStringList{} : QStringList{e};
    }

private Q_SLOTS:
    void statusChanged(const QStringList &paths)
    {
        for (const QString &p : paths) {
            const auto it = m_urls.constFind(p);
            if (it == m_urls.cend()) {
                continue;
            }
            const QString e = cloudfs::emblem(cloudfs::status(p));
            qCDebug(cloudfsLog) << "repaint" << p << e;
            Q_EMIT overlaysChanged(it.value(), e.isEmpty() ? QStringList{} : QStringList{e});
        }
    }

private:
    QHash<QString, QUrl> m_urls;
};

#include "overlay.moc"

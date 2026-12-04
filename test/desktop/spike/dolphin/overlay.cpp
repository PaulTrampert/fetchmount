// S0 spike: minimal Dolphin KOverlayIconPlugin (KF6).
// Status comes from ~/spike-status.json (basename -> state). A
// QFileSystemWatcher emits overlaysChanged() for changed entries, the same
// path fetchmountd's StatusChanged D-Bus signal will drive.
#include <KOverlayIconPlugin>
#include <QDir>
#include <QFile>
#include <QFileInfo>
#include <QFileSystemWatcher>
#include <QHash>
#include <QJsonDocument>
#include <QJsonObject>
#include <QSet>
#include <QTextStream>
#include <QDateTime>

static void spikeLog(const QString &s) {
    QFile f(QDir::homePath() + QStringLiteral("/dolphin-spike.log"));
    if (f.open(QIODevice::Append | QIODevice::Text))
        QTextStream(&f) << QDateTime::currentDateTime().toString(Qt::ISODate) << ' ' << s << '\n';
}

class FetchmountSpikeOverlay : public KOverlayIconPlugin {
    Q_OBJECT
    Q_PLUGIN_METADATA(IID "org.fetchmount.spike.overlayiconplugin" FILE "overlay.json")
public:
    FetchmountSpikeOverlay() {
        m_path = QDir::homePath() + QStringLiteral("/spike-status.json");
        reload();
        m_watch.addPath(m_path);
        connect(&m_watch, &QFileSystemWatcher::fileChanged, this, [this] {
            const auto old = m_status;
            reload();
            if (!m_watch.files().contains(m_path)) m_watch.addPath(m_path); // editors replace the file
            for (auto it = m_urls.cbegin(); it != m_urls.cend(); ++it) {
                const QString name = QFileInfo(it.key()).fileName();
                if (old.value(name) != m_status.value(name)) {
                    spikeLog(QStringLiteral("overlaysChanged ") + it.key());
                    Q_EMIT overlaysChanged(it.value(), overlaysFor(name));
                }
            }
        });
        spikeLog(QStringLiteral("plugin loaded"));
    }

    QStringList getOverlays(const QUrl &url) override {
        if (!url.isLocalFile()) return {};
        const QString p = url.toLocalFile();
        if (!p.contains(QStringLiteral("/Cloud")) && !p.contains(QStringLiteral("/LocalCtl"))) return {};
        m_urls.insert(p, url);
        const QString name = QFileInfo(p).fileName();
        spikeLog(QStringLiteral("getOverlays ") + p + QStringLiteral(" -> ") + m_status.value(name));
        return overlaysFor(name);
    }

private:
    QStringList overlaysFor(const QString &name) const {
        static const QHash<QString, QString> map{
            {QStringLiteral("cloud"), QStringLiteral("emblem-fetchmount-cloud")},
            {QStringLiteral("local"), QStringLiteral("emblem-default")},
            {QStringLiteral("syncing"), QStringLiteral("emblem-synchronizing")},
            {QStringLiteral("conflict"), QStringLiteral("emblem-important")},
            {QStringLiteral("online-doc"), QStringLiteral("emblem-fetchmount-online")}};
        const QString e = map.value(m_status.value(name));
        return e.isEmpty() ? QStringList{} : QStringList{e};
    }
    void reload() {
        QFile f(m_path);
        if (!f.open(QIODevice::ReadOnly)) return;
        m_status.clear();
        const auto obj = QJsonDocument::fromJson(f.readAll()).object();
        for (auto it = obj.begin(); it != obj.end(); ++it) m_status.insert(it.key(), it.value().toString());
    }
    QString m_path;
    QHash<QString, QString> m_status;
    QHash<QString, QUrl> m_urls;
    QFileSystemWatcher m_watch;
};

#include "overlay.moc"

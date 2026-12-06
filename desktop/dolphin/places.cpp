// fetchmount-places: keeps a profile's folder in KDE's Places panel (issue
// #87; see places.h). The daemon runs it when it starts and when KDE's icon
// theme changes, `fetchmount profile remove` when the profile goes:
//
//   fetchmount-places sync --profile NAME --path DIR [--icon ICON] [--add]
//   fetchmount-places remove --profile NAME --path DIR
//
// sync prints added, present or absent (places::Result); remove prints
// removed or absent.
#include "places.h"

#include <QCommandLineParser>
#include <QCoreApplication>
#include <QLockFile>
#include <QStandardPaths>
#include <QTextStream>

int main(int argc, char **argv)
{
    QCoreApplication app(argc, argv);
    app.setApplicationName(QStringLiteral("fetchmount-places"));

    QCommandLineParser parser;
    parser.setApplicationDescription(QStringLiteral("Keep a fetchmount profile's folder in KDE's Places panel."));
    parser.addHelpOption();
    parser.addPositionalArgument(QStringLiteral("command"), QStringLiteral("sync or remove"));
    const QCommandLineOption profile(QStringLiteral("profile"), QStringLiteral("The profile's name."), QStringLiteral("name"));
    const QCommandLineOption path(QStringLiteral("path"), QStringLiteral("The profile's folder."), QStringLiteral("dir"));
    const QCommandLineOption icon(QStringLiteral("icon"), QStringLiteral("The folder's icon (sync)."), QStringLiteral("name"));
    const QCommandLineOption add(QStringLiteral("add"), QStringLiteral("Add the entry if there is none (sync)."));
    parser.addOptions({profile, path, icon, add});
    parser.process(app);

    QTextStream out(stdout);
    QTextStream err(stderr);
    const QStringList args = parser.positionalArguments();
    const QString command = args.value(0);
    if (args.size() != 1 || (command != QLatin1String("sync") && command != QLatin1String("remove")) || parser.value(profile).isEmpty()
        || parser.value(path).isEmpty()) {
        err << "usage: fetchmount-places sync|remove --profile NAME --path DIR [--icon ICON] [--add]\n";
        return 2;
    }

    // One profile's daemon at a time: each reads the file, changes it and
    // writes it whole, so two at once (every daemon starts at login) would
    // lose one's entry.
    QString runtime = QStandardPaths::writableLocation(QStandardPaths::RuntimeLocation);
    if (runtime.isEmpty()) {
        runtime = QStandardPaths::writableLocation(QStandardPaths::TempLocation);
    }
    QLockFile lock(runtime + QStringLiteral("/fetchmount-places.lock"));
    if (!lock.tryLock(20000)) {
        err << "fetchmount-places: another one is still running\n";
        return 1;
    }

    KFilePlacesModel model;
    if (command == QLatin1String("sync")) {
        const auto r = fetchmount::places::sync(model, parser.value(profile), parser.value(path), parser.value(icon), parser.isSet(add));
        out << fetchmount::places::resultName(r) << '\n';
    } else {
        const bool had = fetchmount::places::remove(model, parser.value(profile), parser.value(path));
        out << (had ? "removed" : "absent") << '\n';
    }
    return 0;
}

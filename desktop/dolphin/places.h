// A profile's folder in KDE's Places panel (issue #87), kept by
// fetchmount-places through KFilePlacesModel: KDE's own code writes
// ~/.local/share/user-places.xbel, and open Dolphin windows and file dialogs
// reload it when it changes.
//
// On KIO 6.32 and later, Dolphin doesn't read the mount root's .directory
// while it is mounted (issue #82), so the folder shows a plain icon in its
// parent; a place has an icon of its own, shown on every KIO version.
#pragma once

#include <KBookmark>
#include <KFilePlacesModel>

#include <QString>
#include <QUrl>

namespace fetchmount::places
{

// Metadata of the entry: the profile it belongs to (how we tell it is ours),
// and the icon we last gave it (how we tell the user hasn't changed it).
inline const QString ProfileKey = QStringLiteral("fetchmountProfile");
inline const QString IconKey = QStringLiteral("fetchmountIcon");

// iconFor is the place's icon: the folder icon the daemon resolved for the
// remote (the one in the root's .directory), or a plain folder if the icon
// theme has none of its names.
inline QString iconFor(const QString &icon)
{
    return icon.isEmpty() ? QStringLiteral("folder") : icon;
}

// find returns profile's entry, hidden or not, or an invalid index.
inline QModelIndex find(const KFilePlacesModel &model, const QString &profile)
{
    for (int row = 0; row < model.rowCount(); ++row) {
        const QModelIndex index = model.index(row, 0);
        const KBookmark b = model.bookmarkForIndex(index);
        if (!b.isNull() && b.metaDataItem(ProfileKey) == profile) {
            return index;
        }
    }
    return {};
}

enum class Result {
    Added,   // there was no entry: one was added
    Present, // the entry is there (its icon brought up to date if still ours)
    Absent,  // there is none, and none was added
};

inline const char *resultName(Result r)
{
    switch (r) {
    case Result::Added:
        return "added";
    case Result::Present:
        return "present";
    case Result::Absent:
        break;
    }
    return "absent";
}

// sync keeps profile's entry: it is added, for path with the profile's name
// and icon, only if add (the daemon asks for that until the entry has been
// there once, so an entry the user removed stays removed). An entry that is
// there gets icon if its icon is still the one we set; a name or icon the
// user chose is kept.
inline Result sync(KFilePlacesModel &model, const QString &profile, const QString &path, const QString &icon, bool add)
{
    const QString name = iconFor(icon);
    const QModelIndex index = find(model, profile);
    if (index.isValid()) {
        KBookmark b = model.bookmarkForIndex(index);
        if (b.icon() == b.metaDataItem(IconKey) && b.icon() != name) {
            // b shares its element with the model's bookmark: editPlace
            // saves the new marker with the icon.
            b.setMetaDataItem(IconKey, name);
            model.editPlace(index, b.fullText(), b.url(), name, b.metaDataItem(QStringLiteral("OnlyInApp")));
        }
        return Result::Present;
    }
    if (!add) {
        return Result::Absent;
    }
    const QUrl url = QUrl::fromLocalFile(path);
    model.addPlace(profile, url, name);
    // addPlace appends to the file, and a group keeps the file's order: the
    // last unmarked entry for url is the new one, after any the user made.
    for (int row = model.rowCount() - 1; row >= 0; --row) {
        KBookmark b = model.bookmarkForIndex(model.index(row, 0));
        if (!b.isNull() && b.url() == url && b.metaDataItem(ProfileKey).isEmpty()) {
            b.setMetaDataItem(ProfileKey, profile);
            b.setMetaDataItem(IconKey, name);
            model.refresh(); // saves the file
            return Result::Added;
        }
    }
    return Result::Absent;
}

// remove takes profile's entry away (the profile is being removed). One
// the user pointed at another folder is theirs now: it stays, unmarked.
// It reports whether there was an entry.
inline bool remove(KFilePlacesModel &model, const QString &profile, const QString &path)
{
    const QModelIndex index = find(model, profile);
    if (!index.isValid()) {
        return false;
    }
    KBookmark b = model.bookmarkForIndex(index);
    if (b.url() != QUrl::fromLocalFile(path)) {
        b.setMetaDataItem(ProfileKey, QString());
        b.setMetaDataItem(IconKey, QString());
        model.refresh();
        return true;
    }
    model.removePlace(index);
    return true;
}

} // namespace fetchmount::places

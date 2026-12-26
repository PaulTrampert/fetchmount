package onedrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/rclone/rclone/backend/onedrive/api"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// OneDrive's Personal Vault (#158) is a folder at the top of a personal
// account's drive that only Microsoft's own apps and website open, after
// an extra check. To Graph it is a shortcut: a placeholder in the user's
// drive whose remoteItem is in a drive of its own, and whose listing is
// always refused.
//
// Everything here comes from one look at a real Vault (2026-12-14, the
// findings on #51); Microsoft documents none of it. So nothing is assumed
// to hold: a folder is the Vault only once Graph has refused to list it
// the way it did then, and an address is only built from an answer shaped
// as that one was. Anything else is an error, as before.
var _ service.LockedFolders = (*Service)(nil)

// lockedCode is Graph's inner error code for listing the Vault
// ("invalidRequest: invalidResourceId: ObjectHandle is Invalid").
const lockedCode = "invalidResourceId"

// personal is rclone's drive_type of a personal account.
const personal = "personal"

// Locked implements service.LockedFolders. The Vault's drive is one of
// SharePoint's ("b!…"), while a personal account's own is a number in hex.
//
// #51 also saw the Vault's creator, "SharePoint App", but as
// createdBy.application; rclone gives createdBy.user only, so its
// metadata can't be relied on for that. The drive alone isn't enough: an
// ordinary folder shared by someone else may well be in such a drive too.
// Those can be listed, so the refusal tells them apart.
func (s *Service) Locked(id string, err error) bool {
	drive, _, ok := strings.Cut(id, "#")
	if !ok || s.driveType != personal || !strings.HasPrefix(drive, "b!") || strings.EqualFold(drive, s.driveID) {
		return false
	}
	var ae *api.Error
	return errors.As(err, &ae) && strings.EqualFold(ae.ErrorInfo.InnerError.Code, lockedCode)
}

// lockedItem is what Graph says of the Vault, asked for by path.
// sharepointIds isn't in rclone's api.Item.
type lockedItem struct {
	Name       string `json:"name"`
	RemoteItem *struct {
		SharepointIDs struct {
			ListID           string `json:"listId"`
			ListItemUniqueID string `json:"listItemUniqueId"`
			SiteURL          string `json:"siteUrl"`
		} `json:"sharepointIds"`
	} `json:"remoteItem"`
}

// errNoLockedURL wraps every reason not to build an address.
var errNoLockedURL = errors.New("onedrive: can't tell this folder's web address; open it from onedrive.live.com")

// LockedURL implements service.LockedFolders. The item is asked for by
// path, since Graph refuses the ID rclone gives the Vault. The whole item
// is asked for, as in the listing that #51 saw: whether $select keeps
// remoteItem.sharepointIds isn't known.
func (s *Service) LockedURL(ctx context.Context, p string) (string, error) {
	full := strings.Trim(strings.Trim(s.rootPath, "/")+"/"+s.enc.FromStandardPath(p), "/")
	if s.rootFolder != "" || full == "" || strings.Contains(full, "/") {
		return "", fmt.Errorf("%w (it isn't at the top of the drive)", errNoLockedURL)
	}
	var it lockedItem
	if err := s.get(ctx, "/root:/"+url.PathEscape(full), &it); err != nil {
		return "", err
	}
	return lockedURL(s.driveID, &it)
}

var (
	// cidRE is a personal account's drive ID, and guidRE SharePoint's IDs.
	cidRE  = regexp.MustCompile(`^[0-9a-f]+$`)
	guidRE = regexp.MustCompile(`^[0-9a-fA-F-]{32,36}$`)
)

// lockedURL builds the address OneDrive's website shows once the Vault is
// open: the only one of those #51 tried that opens it. (The usual folder
// address opens an empty placeholder, and siteUrl refuses access.) The
// item must be in the account's own SharePoint site, which is where the
// Vault is; a folder shared by someone else is in theirs.
func lockedURL(driveID string, it *lockedItem) (string, error) {
	cid := strings.ToLower(driveID)
	switch {
	case !cidRE.MatchString(cid):
		return "", fmt.Errorf("%w (the drive isn't a personal account's)", errNoLockedURL)
	case it.Name == "" || strings.Contains(it.Name, "/") || it.RemoteItem == nil:
		return "", fmt.Errorf("%w (it isn't a shortcut)", errNoLockedURL)
	}
	ids := it.RemoteItem.SharepointIDs
	if !guidRE.MatchString(ids.ListID) || !guidRE.MatchString(ids.ListItemUniqueID) {
		return "", fmt.Errorf("%w (OneDrive didn't give its SharePoint IDs)", errNoLockedURL)
	}
	site, err := url.Parse(ids.SiteURL)
	if err != nil || !strings.EqualFold(strings.TrimRight(site.Path, "/"), "/personal/"+cid) {
		return "", fmt.Errorf("%w (it is in another account)", errNoLockedURL)
	}

	const web = "https://onedrive.live.com"
	home := "/personal/" + cid
	type mountPoint struct {
		WebAbsoluteURL string `json:"webAbsoluteUrl"`
		ListFullURL    string `json:"listFullUrl"`
		RootFolder     string `json:"rootFolder"`
	}
	type remoteFolder struct {
		ListID   string `json:"listId"`
		SiteURL  string `json:"siteUrl"`
		UniqueID string `json:"uniqueId"`
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		MP  mountPoint   `json:"mp"`
		RSF remoteFolder `json:"rsf"`
	}{
		mountPoint{WebAbsoluteURL: web + home, ListFullURL: web + home + "/Documents", RootFolder: home + "/Documents/" + it.Name},
		remoteFolder{ListID: ids.ListID, SiteURL: web + home, UniqueID: ids.ListItemUniqueID},
	}); err != nil {
		return "", err
	}
	// Spaces as %20: "+" means a space only in form data.
	q := strings.ReplaceAll(url.QueryEscape(strings.TrimSpace(b.String())), "+", "%20")
	return web + "/my?remoteItem=" + q, nil
}

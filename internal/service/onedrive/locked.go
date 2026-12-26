package onedrive

import (
	"context"
	"errors"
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
// How it is recognised comes from one look at a real Vault (2026-12-14, the
// findings on #51); Microsoft documents none of it. So nothing is assumed
// to hold: a folder is the Vault only once Graph has refused to list it
// the way it did then. Anything else is an error, as before.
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

// LockedURL implements service.LockedFolders: the page of the top of the
// account's OneDrive, where the Vault is, whatever folder the profile
// syncs. No address opens the Vault itself: on the website, clicking it
// shows the extra sign-in over the page, without a new address, and the
// one the page has once the Vault is open only says that it is locked in a
// browser where it isn't (#158).
func (s *Service) LockedURL(ctx context.Context) (string, error) {
	var it api.Item
	if err := s.get(ctx, "/root?$select=webUrl", &it); err != nil {
		return "", err
	}
	if it.WebURL == "" {
		return "", errors.New("onedrive: the drive has no web address")
	}
	return it.WebURL, nil
}

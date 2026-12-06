package daemon

import (
	"context"
	"testing"
)

// FolderMetadataChanged touches the store under the mount, once mounted;
// ResetFolderIcon does too, after the CLI cleared the GVfs icon.
func TestFolderMetadataChanged(t *testing.T) {
	ctx := context.Background()
	d := &desktop{log: quietLog()}
	if err := d.FolderMetadataChanged(ctx); err == nil {
		t.Error("touched before the mount")
	}
	touched, resets := 0, 0
	touch := func() error { touched++; return nil }
	reset := func() error { resets++; return nil }
	d.touchRoot.Store(&touch)
	d.resetIcon.Store(&reset)
	if err := d.FolderMetadataChanged(ctx); err != nil || touched != 1 {
		t.Errorf("FolderMetadataChanged: %v, touched %d times", err, touched)
	}
	if err := d.ResetFolderIcon(ctx); err != nil || resets != 1 || touched != 2 {
		t.Errorf("ResetFolderIcon: %v, reset %d, touched %d times", err, resets, touched)
	}
}

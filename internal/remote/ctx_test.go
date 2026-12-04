package remote

import (
	"context"
	"testing"

	"github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// openedWith is the context the ctxprobe backend was last opened with.
var openedWith context.Context

func init() {
	fs.Register(&fs.RegInfo{
		Name: "ctxprobe",
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			openedWith = ctx
			return local.NewFs(ctx, name, root, m)
		},
	})
}

// rclone's OAuth backends renew their token with the context they were
// opened with: it must outlive the call that opened the remote.
func TestOpenContextOutlivesTheCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := Open(ctx, ":ctxprobe:"+t.TempDir(), service.Env{}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if openedWith == nil || openedWith.Err() != nil {
		t.Fatalf("the backend's context ended with the call: %v", openedWith.Err())
	}
}

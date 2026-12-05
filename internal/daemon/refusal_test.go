package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	odapi "github.com/rclone/rclone/backend/onedrive/api"

	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
)

// A folder the remote refuses to list (OneDrive's Personal Vault) is the
// remote answering, so the profile stays online; a network error while
// listing it still makes the profile degraded (issue #49).
func TestRefusedListingKeepsOnline(t *testing.T) {
	bus := dbustest.Bus(t)
	r := remotetest.New()
	r.AddFile("doc.txt", "v0")
	r.AddFile("vault/secret.txt", "s")
	m := newMachine(t, "laptop", r, bus)
	waitFor(t, "online", func() bool { return m.mon.State() == conn.Online })

	var mu sync.Mutex
	var seen []conn.State
	m.mon.Subscribe(func(s conn.State) { mu.Lock(); seen = append(seen, s); mu.Unlock() })
	states := func() []conn.State { mu.Lock(); defer mu.Unlock(); return append([]conn.State(nil), seen...) }

	var vaultErr atomic.Pointer[error]
	setErr := func(err error) { vaultErr.Store(&err) }
	r.SetFault(func(ctx context.Context, op, p string) error {
		if e := vaultErr.Load(); e != nil && op == remotetest.OpList && p == "vault" {
			return *e
		}
		return nil
	})

	// What rclone's OneDrive backend returns for the vault.
	refusal := &odapi.Error{}
	refusal.ErrorInfo.Code = "invalidRequest"
	refusal.ErrorInfo.InnerError.Code = "invalidResourceId"
	refusal.ErrorInfo.Message = "ObjectHandle is Invalid"
	setErr(fmt.Errorf("couldn't list files: %w", refusal))
	ctx := context.Background()
	// Whether Refresh fails doesn't matter here: since #50 a listing skips
	// a folder it can't list and carries on. What matters is that the
	// folder was tried and the profile stayed online.
	for range 3 {
		m.watch.Refresh(ctx)
	}
	if r.Calls(remotetest.OpList, "vault") == 0 {
		t.Fatal("the vault was never listed")
	}
	if st := states(); len(st) != 0 || m.mon.State() != conn.Online {
		t.Errorf("after refused listings: %v, changes %v", m.mon.State(), st)
	}

	setErr(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)})
	m.watch.Refresh(ctx)
	waitFor(t, "degraded", func() bool {
		st := states()
		return len(st) > 0 && st[0] == conn.Degraded
	})
}

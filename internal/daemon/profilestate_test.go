package daemon

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
)

func TestProfileStateOrder(t *testing.T) {
	for _, tc := range []struct {
		f    profileFacts
		want string
	}{
		{profileFacts{}, ProfileSynced},
		{profileFacts{conn: conn.Degraded}, ProfileSynced},
		{profileFacts{conn: conn.Throttled}, ProfileSynced},
		{profileFacts{pending: 1}, ProfileSyncing},
		{profileFacts{syncing: 1, conn: conn.Throttled}, ProfileSyncing},
		{profileFacts{pending: 1, conn: conn.Offline}, ProfileOffline},
		{profileFacts{pending: 1, conn: conn.Offline, paused: true}, ProfilePaused},
		{profileFacts{paused: true, errors: 2}, ProfileError},
		{profileFacts{errors: 2, conflicts: 1}, ProfileAttention},
		// A refused sign-in needs the user, like a conflict.
		{profileFacts{conn: conn.AuthFailed, paused: true}, ProfileAttention},
	} {
		if got := profileState(tc.f); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.f, got, tc.want)
		}
	}
}

// The profile's state follows pause, connectivity and conflicts, and each
// change names the mount root in StatusChanged (issue #59).
func TestProfileStateChanges(t *testing.T) {
	bus := dbustest.Bus(t)
	r := remotetest.New()
	r.AddFile("doc.txt", "v0")
	m := newMachine(t, "laptop", r, bus)
	ctx := context.Background()

	cc := dbustest.Conn(t, bus)
	cc.AddMatchSignal(dbus.WithMatchInterface(dbusapi.Iface), dbus.WithMatchMember("StatusChanged"))
	sigs := make(chan *dbus.Signal, 100)
	cc.Signal(sigs)

	state := func() string {
		st, err := m.desk.ProfileState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	// expect waits for the state, and for a StatusChanged naming the root.
	expect := func(want string) {
		t.Helper()
		waitFor(t, "state "+want, func() bool { return state() == want })
		timeout := time.After(5 * time.Second)
		for {
			select {
			case s := <-sigs:
				if slices.Contains(s.Body[0].([]string), m.root) {
					if info, err := m.api.Info(ctx); err != nil || info["state"] != want {
						t.Errorf("GetProfileInfo state = %v, %v; want %s", info["state"], err, want)
					}
					return
				}
			case <-timeout:
				t.Fatalf("no StatusChanged for the root on becoming %s", want)
			}
		}
	}
	waitFor(t, "synced", func() bool { return state() == ProfileSynced })

	if err := m.api.Pause(ctx, true); err != nil {
		t.Fatal(err)
	}
	expect(ProfilePaused)
	if err := m.api.Pause(ctx, false); err != nil {
		t.Fatal(err)
	}
	expect(ProfileSynced)

	// Offline outranks the change waiting to upload.
	m.read("doc.txt")
	m.offline(t, true)
	expect(ProfileOffline)
	m.write(t, "doc.txt", "mine")
	time.Sleep(50 * time.Millisecond)
	if st := state(); st != ProfileOffline {
		t.Errorf("offline with a change waiting: %s", st)
	}

	// Changed on the remote meanwhile: a conflict once back online.
	r.SetFile("doc.txt", "theirs", time.Now())
	m.offline(t, false)
	expect(ProfileAttention)
	m.settled(t)
	if err := m.api.Resolve(ctx, "doc.txt", "local"); err != nil {
		t.Fatal(err)
	}
	m.settled(t)
	expect(ProfileSynced)
}

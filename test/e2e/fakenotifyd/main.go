// Command fakenotifyd is a stand-in desktop notification server for the
// headless e2e VM. It owns org.freedesktop.Notifications on the session
// bus and appends every notification to a file, one JSON object a line.
// A button click is simulated with:
//
//	busctl --user call org.freedesktop.Notifications /org/freedesktop/Notifications \
//	    org.fetchmount.Test.Notifications Invoke us <id> <action>
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/notify/notifytest"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: fakenotifyd <log file>")
		os.Exit(2)
	}
	f, err := os.OpenFile(os.Args[1], os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	srv, err := notifytest.Serve(conn)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	enc := json.NewEncoder(f)
	srv.OnNote = func(n *notifytest.Notification) {
		enc.Encode(n)
	}
	select {}
}

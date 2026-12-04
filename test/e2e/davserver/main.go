// Command davserver is the e2e test's WebDAV server (test/e2e/README.md):
// a plain WebDAV server over a directory, with no hashes and no way to set
// modification times, so fetchmount falls back to sizes and the server's own
// times. It runs as the `remote` user on the server VM.
//
//	davserver -addr :8080 -root /home/remote/data
package main

import (
	"flag"
	"log"
	"net/http"

	"golang.org/x/net/webdav"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	root := flag.String("root", ".", "directory to serve")
	verbose := flag.Bool("v", false, "log every request")
	flag.Parse()
	h := &webdav.Handler{
		FileSystem: webdav.Dir(*root),
		LockSystem: webdav.NewMemLS(),
		Logger: func(r *http.Request, err error) {
			if *verbose || err != nil {
				log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			}
		},
	}
	log.Printf("serving %s on %s", *root, *addr)
	log.Fatal(http.ListenAndServe(*addr, h))
}

// Package version holds the version the binaries were built as.
package version

// Version is set at build time by make, with
// -ldflags '-X github.com/PaulTrampert/fetchmount/internal/version.Version=...',
// to the Makefile's VERSION: `git describe` locally, the version job's
// output in CI. A build without the flag (plain `go build`, `go test`)
// says dev.
var Version = "dev"

// Commit is the git short hash the binaries were built from, set by make
// the same way from its COMMIT (git rev-parse --short HEAD). A release's
// Version names no commit, and two builds of a branch can share one, so
// bug reports need both. Empty when unknown: built without make, or from
// a source tarball with no COMMIT given.
var Commit = ""

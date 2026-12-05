// Package version holds the version the binaries were built as.
package version

// Version is set at build time by make, with
// -ldflags '-X github.com/PaulTrampert/fetchmount/internal/version.Version=...',
// to the Makefile's VERSION: `git describe` locally, the version job's
// output in CI. A build without the flag (plain `go build`, `go test`)
// says dev.
var Version = "dev"

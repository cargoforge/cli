// Package version holds the CLI's version, set at build time:
//
//	go build -ldflags "-X github.com/cargoforge/cli/internal/version.Version=1.0.0"
package version

// Version is "dev" in a build without the ldflags above.
var Version = "dev"

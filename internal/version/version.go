// Package version holds the build version, set at link time:
//
//	go build -ldflags "-X github.com/Kanchi11/haven/internal/version.Version=v0.1.0"
package version

// Version is "dev" unless overridden by the build.
var Version = "dev"

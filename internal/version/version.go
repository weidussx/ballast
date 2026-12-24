// Package version holds build metadata set with -ldflags at release time.
package version

// Version and Commit are overwritten by scripts/build-release-binaries.sh.
var (
	Version = "dev"
	Commit  = "unknown"
)

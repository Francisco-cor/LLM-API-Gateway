// Package version exposes build metadata injected with -ldflags at release
// time. The defaults are intentionally harmless for local builds and tests.
package version

var (
	// Version is the release tag, for example "v1.2.0". Overridden with
	// -X github.com/Francisco-cor/LLM-API-Gateway/internal/version.Version=...
	Version = "dev"
	// Commit is the git revision the binary was built from.
	Commit = "unknown"
)

// String returns a human-readable build identifier.
func String() string {
	if Commit == "" || Commit == "unknown" {
		return Version
	}
	return Version + " (" + Commit + ")"
}

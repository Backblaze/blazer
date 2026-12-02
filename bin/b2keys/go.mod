module github.com/Backblaze/blazer/bin/b2keys

go 1.26.10

// Deliberate release exception: stays at v0.10.1 because go.sum cannot hold
// hashes for an unpublished version. Bump it in a follow-up commit on main
// after the root v0.11.0 tag exists; see RELEASE.md for b2keys tagging.
require (
	github.com/Backblaze/blazer v0.10.1
	github.com/google/subcommands v1.2.0
)

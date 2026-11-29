module github.com/Backblaze/blazer/bin/b2keys

go 1.26.10

// Deliberate release exception: this stays at v0.10.1 until the v0.11.0 tag is
// published (go.sum cannot hold hashes for an unpublished version); it is
// bumped to v0.11.0 immediately after the tag exists.
require (
	github.com/Backblaze/blazer v0.10.1
	github.com/google/subcommands v1.2.0
)

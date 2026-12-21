module github.com/AshwinSathian/weir/store/valkey

go 1.26.0

// Release candidates: rehearsals for the release of the same number. Use the release.
retract (
	v1.3.1-rc.1
	v1.3.0-rc.1
	v1.2.0-rc.1
	v1.1.0-rc.1
	v1.0.0-rc.3
	v1.0.0-rc.1
)

require (
	github.com/AshwinSathian/weir v0.0.0
	github.com/valkey-io/valkey-go v1.0.81
)

require golang.org/x/sys v0.50.0 // indirect

// ponytail: the root v0.1.0 tag predates the APIs this module uses; the
// release branch pins a v1 tag and drops this replace (docs/release.md; a
// replace is ignored by importers of this module).
replace github.com/AshwinSathian/weir => ../..

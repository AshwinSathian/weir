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
	github.com/AshwinSathian/weir v1.3.1-rc.1
	github.com/valkey-io/valkey-go v1.0.79
)

require golang.org/x/sys v0.47.0 // indirect

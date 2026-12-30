module github.com/AshwinSathian/weir/observe/prom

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
	github.com/prometheus/client_golang v1.25.0
)

require (
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/kylelemons/godebug v1.1.0 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.72.0 // indirect
	github.com/prometheus/procfs v0.22.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/sys v0.51.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// ponytail: the root v0.1.0 tag predates the APIs this module uses; the
// release branch pins a v1 tag and drops this replace (docs/release.md; a
// replace is ignored by importers of this module).
replace github.com/AshwinSathian/weir => ../..

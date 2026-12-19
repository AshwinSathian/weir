package weir

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"
)

const modulePath = "github.com/AshwinSathian/weir"

// NFR-6, P7: the root module imports only the standard library and itself,
// test-only imports and build-tagged files included, and requires no module.
// Every file must be seen: the check runs for each GOOS the module has files
// for, with no custom tag and with every custom tag found in a //go:build
// line, so a third-party import behind "integration || windows" fails too.
func TestNoThirdPartyImports(t *testing.T) {
	all := strings.Join(customBuildTags(t), ",")
	for _, p := range []struct{ goos, goarch string }{
		{"linux", "amd64"}, {"darwin", "arm64"}, {"windows", "amd64"}, {"linux", "386"},
		{"js", "wasm"}, {"wasip1", "wasm"},
	} {
		for _, tags := range []string{"", all} {
			t.Run(p.goos+"/"+p.goarch+"/tags="+tags, func(t *testing.T) {
				out := goCmdEnv(t, []string{"GOOS=" + p.goos, "GOARCH=" + p.goarch},
					"list", "-deps", "-test", "-tags="+tags, "-json=ImportPath,Standard,Module", "./...")
				checkStdlibOnly(t, out)
			})
		}
	}
	t.Run("go.mod requires nothing", func(t *testing.T) {
		mods := strings.Fields(string(goCmd(t, "list", "-m", "all")))
		if len(mods) != 1 || mods[0] != modulePath {
			t.Errorf("go list -m all = %q, want only %s", mods, modulePath)
		}
	})
}

// goCmd runs the go tool on the root module alone: workspace mode would pull
// in the sibling modules and their legitimate dependencies.
func goCmd(t *testing.T, args ...string) []byte {
	t.Helper()
	return goCmdEnv(t, nil, args...)
}

func goCmdEnv(t *testing.T, env []string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Env = append(append(os.Environ(), "GOWORK=off"), env...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, ee.Stderr)
		}
		t.Fatalf("go %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func checkStdlibOnly(t *testing.T, out []byte) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			ImportPath string
			Standard   bool
			Module     *struct{ Path string }
		}
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		// Module path, not import-path prefix: sibling modules
		// (observe/prom, store/valkey) share the prefix.
		if p.Standard || (p.Module != nil && p.Module.Path == modulePath) {
			continue
		}
		t.Errorf("third-party dependency %q", p.ImportPath)
	}
}

// customBuildTags returns the tags in the root module's //go:build lines
// that are not a GOOS, GOARCH, compiler or Go version.
func customBuildTags(t *testing.T) []string {
	t.Helper()
	known := map[string]bool{"unix": true, "gc": true, "gccgo": true, "cgo": true}
	for _, pair := range strings.Fields(string(goCmd(t, "tool", "dist", "list"))) {
		goos, goarch, _ := strings.Cut(pair, "/")
		known[goos], known[goarch] = true, true
	}
	tags := map[string]bool{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != "." {
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil || d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir // another module, fuzz data or tooling
			}
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(src)) {
			if !strings.HasPrefix(line, "//go:build ") {
				continue
			}
			for _, w := range strings.FieldsFunc(line[len("//go:build "):], func(r rune) bool {
				return !(r == '_' || r == '.' || unicode.IsLetter(r) || unicode.IsDigit(r))
			}) {
				if !known[w] && !strings.HasPrefix(w, "go1.") {
					tags[w] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(tags))
}

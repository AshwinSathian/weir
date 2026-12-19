package keys

import (
	"strings"
	"testing"
)

// D-R10, review SEC-3: spellings of one path share a path tag; different
// paths do not.
func TestPurgePath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/article", "/article"},
		{"/article/", "/article"},
		{"//article", "/article"},
		{"/./article", "/article"},
		{"/x/../article", "/article"},
		{"/../../article", "/article"},
		{"/article;x=1", "/article"},
		{"/%61rticle", "/article"},
		{"/%2e%2e/article", "/article"},
		{"/a%2fb", "/a%2Fb"},           // reserved: stays escaped, hex uppercased
		{"/a%2Fb", "/a%2Fb"},           // same as above
		{"/article%3F", "/article%3F"}, // a different resource
		{"/bad%zzx", "/bad%zzx"},       // malformed escape kept
		{"/tail%4", "/tail%4"},
		{"", "/"},
		{"/", "/"},
	} {
		if got := PurgePath(tc.in); got != tc.want {
			t.Errorf("PurgePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if TagPath("https://example.com", "/article/") != TagPath("https://example.com", "/%61rticle") {
		t.Error("spellings of one path have different tags")
	}
	if TagPath("https://example.com", "/a") == TagPath("https://example.com", "/b") {
		t.Error("different paths share a tag")
	}
	if TagPath("https://a.example", "/a") == TagPath("https://b.example", "/a") {
		t.Error("one path on two origins shares a tag")
	}
	if TagPath("https://example.com", "/a") == TagURI("https://example.com", "/a", "") {
		t.Error("path and URI tags of one path collide")
	}
}

// NFR-2, NFR-3: PurgePath never panics, is idempotent, starts with "/" and
// is at most one byte longer than its input.
func FuzzPurgePath(f *testing.F) {
	for _, s := range []string{"/article", "//a/./b/../c;x/", "/%61%2e%2E/%zz%4", "", "/..", "%%%"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		got := PurgePath(p)
		if !strings.HasPrefix(got, "/") || len(got) > len(p)+1 {
			t.Fatalf("PurgePath(%q) = %q", p, got)
		}
		if again := PurgePath(got); again != got {
			t.Fatalf("not idempotent: %q -> %q -> %q", p, got, again)
		}
	})
}

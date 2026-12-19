package weir

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"net/http"
	"slices"
)

// KeyGeneration returns a digest of the settings that change what an
// unchanged cache key means: Forward.Mode, Forward.Allow,
// Storable.StripSetCookie, Bypass.Cookies and Bypass.Headers. An entry
// stored while one of them was looser may hold a response shaped by a header
// or cookie the key never covered, or a Set-Cookie, and stays reachable under
// the same key after the setting is tightened: under ForwardAll a session
// cookie reached the origin unkeyed until Bypass.Cookies named it.
// Settings that only change which key a request maps to are left out, since
// entries under the old keys are no longer found.
//
// Use it wherever entries outlive a configuration: put it in the name of the
// memory store's snapshot file, so a restart with different forwarding rules
// starts from an empty cache instead of loading entries stored under the old
// ones (R-3), or in the key prefix of a remote store. The value is 64
// lowercase hex characters and is stable across releases for equal settings.
// The Caddy adapter keeps its own record and does this for you.
func (c Config) KeyGeneration() string {
	h := sha256.New()
	h.Write([]byte("weir/keygen/v1\x00"))
	h.Write([]byte{byte(c.Forward.Mode)})
	writeNames(h, c.Forward.Allow, http.CanonicalHeaderKey)
	if c.Storable.StripSetCookie {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	// Review SEC-9. Written only when set, after a section byte, so every
	// digest from v1.1 that had neither keeps its value: tightening a
	// bypass list empties the cache, upgrading does not.
	if len(c.Bypass.Cookies) > 0 {
		h.Write([]byte{'c'})
		writeNames(h, c.Bypass.Cookies, nil) // cookie names are case-sensitive
	}
	if len(c.Bypass.Headers) > 0 {
		h.Write([]byte{'h'})
		writeNames(h, c.Bypass.Headers, http.CanonicalHeaderKey)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// writeNames hashes a set of names: normalized, sorted, without repeats,
// each with a length prefix so ["X-Ab"] and ["X-A", "b"] differ.
func writeNames(h hash.Hash, names []string, norm func(string) string) {
	s := make([]string, 0, len(names))
	for _, n := range names {
		if norm != nil {
			n = norm(n)
		}
		s = append(s, n)
	}
	slices.Sort(s)
	s = slices.Compact(s)
	var n [binary.MaxVarintLen64]byte
	h.Write(n[:binary.PutUvarint(n[:], uint64(len(s)))])
	for _, name := range s {
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(name)))])
		h.Write([]byte(name))
	}
}

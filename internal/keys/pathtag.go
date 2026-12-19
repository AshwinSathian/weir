package keys

import (
	"strings"

	"github.com/AshwinSathian/weir/store"
)

// tagKindPath is the kind byte of the path tag (D-R10).
const tagKindPath = 0x04

// TagPath returns the path tag of origin o and path p: every spelling of
// one path that an origin is likely to treat alike shares it, whatever the
// query (D-R10). A purge by URL raises it so "/article/", "//article",
// "/x/../article", "/%61rticle" and "/article;v=1" are purged with
// "/article", where each was an entry of its own the URI tag missed.
func TagPath(o, p string) store.Tag {
	return tagOf(tagKindPath, o, PurgePath(p))
}

// PathTag is the request's path tag (D-R10).
func (c *Classified) PathTag() store.Tag { return TagPath(c.Origin, c.TagPath) }

// PurgePath normalizes p for the path tag only; the key and the forwarded
// request keep p as sent (P2). It decodes percent-encoded unreserved bytes
// (RFC 3986 §2.3), uppercases the hex of the rest, drops each segment's
// ;parameters, removes empty segments and dot-segments (RFC 3986 §5.2.4)
// and the trailing slash. The result starts with "/" and is never longer
// than p plus one byte, so it is bounded by Limits.MaxPathBytes.
func PurgePath(p string) string {
	segs := make([]string, 0, strings.Count(p, "/")+1)
	for seg := range strings.SplitSeq(p, "/") {
		seg, _, _ = strings.Cut(seg, ";")
		seg = decodeUnreserved(seg)
		switch seg {
		case "", ".":
		case "..":
			if len(segs) > 0 {
				segs = segs[:len(segs)-1]
			}
		default:
			segs = append(segs, seg)
		}
	}
	return "/" + strings.Join(segs, "/")
}

// decodeUnreserved decodes %XX when XX is an unreserved byte, '.' included
// (the result is only hashed, never forwarded, so T-1 does not apply), and
// uppercases the hex digits of every other escape. A segment with a
// malformed escape comes back unchanged: decoding around a stray '%' could
// form a new escape ("%7%30" to "%70"), as in normalizePath.
func decodeUnreserved(s string) string {
	if strings.IndexByte(s, '%') < 0 {
		return s
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
				return s
			}
			i += 2
		}
	}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b = append(b, s[i])
			continue
		}
		if c := unhex(s[i+1])<<4 | unhex(s[i+2]); unreserved(c) {
			b = append(b, c)
		} else {
			b = append(b, '%', upperHex(s[i+1]), upperHex(s[i+2]))
		}
		i += 2
	}
	return string(b)
}

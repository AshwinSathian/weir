package weir

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/AshwinSathian/weir/internal/keys"
	"github.com/AshwinSathian/weir/store"
)

// invalidate marks the target URI of an unsafe request, and the same-origin
// URIs its 2xx or 3xx response names in Location and Content-Location,
// invalid (FR-INV-1, FR-INV-3, RFC 9111 §4.4). The epoch is written after
// the response arrived, so every entry requested before it is covered
// (FR-PRG-7). Unless CacheGroups.Ignore is set, the groups its
// Cache-Group-Invalidation field lists are soft-purged on the request's
// origin (FR-INV-2); the soft form keeps their stale windows, so one cheap
// request cannot force a whole group to revalidate before it is served
// (T-28). A field that does not parse or exceeds Limits invalidates no
// group; each is reported as EvPurge{group-invalid} and the first is logged.
// A failed write is kept and retried (storeGuard.invalidateEpoch, D-R3):
// the client's response does not depend on it, but every later lookup does.
func (e *Engine) invalidate(ctx context.Context, c *keys.Classified, resp *Response) {
	ctx = context.WithoutCancel(ctx) // the response is already on its way to the client
	// The epoch time is read before any target is checked for a record
	// (needsEpoch relies on that order).
	ep := store.Epoch{At: time.Now(), Mode: store.EpochInvalid}
	emit(e.cfg.Observer, Event{Kind: EvPurge, Time: ep.At, Partition: c.Partition, Reason: "invalid"})
	// The target as a GET would be keyed: the unsafe request itself has no
	// key. It passed validation, so the error is unreachable; it fails closed.
	if kc, err := keys.Classify(&keys.Request{Method: http.MethodGet, Scheme: c.Forwarded.Scheme, Host: c.Forwarded.Host,
		Path: c.Forwarded.Path, RawQuery: c.Forwarded.RawQuery}, &e.kcfgPurge); err != nil || e.needsEpoch(ctx, kc.Primary) {
		e.sg.invalidateEpoch(ctx, c.URITag(), ep)
	}
	base, err := url.ParseRequestURI(c.Forwarded.Path) // Path is escaped; relative references resolve against it
	if err != nil {
		base = &url.URL{Path: "/"}
	}
	base.Scheme, base.Host = c.Forwarded.Scheme, c.Forwarded.Host
	for _, name := range [...]string{"Location", "Content-Location"} {
		if kc, ok := e.sameOrigin(c, base, resp.Header.Get(name)); ok && e.needsEpoch(ctx, kc.Primary) {
			e.sg.invalidateEpoch(ctx, kc.URITag(), ep)
		}
	}
	if e.cfg.CacheGroups.Ignore {
		return
	}
	// T-23: at most Limits.MaxGroups epochs per response, all in the store's
	// fixed-size sketch.
	groups, err := groupList(&e.cfg, resp.Header["Cache-Group-Invalidation"])
	if err != nil {
		// FR-OBS-3: once per engine, never one line per response.
		e.badGroup.Do(func() {
			e.cfg.Logger.Warn("weir: invalid Cache-Group-Invalidation field; no group invalidated (logged once)", "origin", c.Origin)
		})
		emit(e.cfg.Observer, Event{Kind: EvPurge, Time: ep.At, Partition: c.Partition, Reason: "group-invalid"})
		return
	}
	if len(groups) == 0 {
		return
	}
	ep.Mode = store.EpochSoft
	for _, g := range groups {
		e.sg.invalidateEpoch(ctx, keys.TagGroup(c.Origin, g), ep)
	}
	// Status is the number of group epochs, so an exporter can see a
	// response-driven flood of them (T-23).
	emit(e.cfg.Observer, Event{Kind: EvPurge, Time: ep.At, Partition: c.Partition, Status: len(groups), Reason: "group"})
}

// needsEpoch reports whether an invalidation epoch for the URI whose GET is
// keyed primary can change anything (FR-INV-1, T-29). It cannot when the URI
// has no record and no fetch on its way, and writing it anyway only loads
// the epoch sketch every other entry shares (05 E-8): unsafe requests to
// URIs nobody cached sent a growing share of unrelated entries back to the
// origin.
//
// The skip is exact only when one key covers the URI and this process sees
// every fetch for it (exactInvalidation). The caller read the epoch time
// first. A fetch sent at or before that time was counted before it was sent
// (fetchStored), so either it is still counted here, or it has finished and
// whatever it stored is visible to the read below. A fetch sent after the
// epoch time is not covered by the epoch at all (FR-PRG-7). Any answer but
// "no record" writes the epoch, a store error included.
func (e *Engine) needsEpoch(ctx context.Context, primary store.Key) bool {
	if !e.exactInvalidation || e.sg.fetches.FetchInProgress(primary) {
		return true
	}
	_, err := e.sg.get(ctx, primary)
	return !errors.Is(err, store.ErrNotFound)
}

// sameOrigin resolves ref against base and returns it classified as a GET
// when it names the request's origin. The URI is validated and rewritten
// exactly like a request, so its tag and key are those a GET for it would
// store under; invalid or cross-origin values are ignored.
func (e *Engine) sameOrigin(c *keys.Classified, base *url.URL, ref string) (keys.Classified, bool) {
	if ref == "" {
		return keys.Classified{}, false
	}
	r, err := url.Parse(ref)
	if err != nil {
		return keys.Classified{}, false
	}
	u := base.ResolveReference(r)
	kc, err := keys.Classify(&keys.Request{Method: http.MethodGet, Scheme: u.Scheme, Host: u.Host,
		Path: u.EscapedPath(), RawQuery: u.RawQuery}, &e.kcfgPurge)
	if err != nil || kc.Origin != c.Origin {
		return keys.Classified{}, false
	}
	return kc, true
}

// Purge makes the entries p names stale (PurgeSoft) or unreachable
// (PurgeHard) by writing one epoch per tag (FR-PRG-1, 04 §7). Its cost is
// the number of tags, not the number of matching entries, which are judged
// at their next lookup (FR-PRG-4). All of p is validated before the first
// write; invalid input returns an error matching ErrInvalidRequest and
// purges nothing. That includes a group name no stored response can carry:
// one longer than Limits.MaxGroupBytes or with a byte outside 0x20 to 0x7E
// (FR-STO-10). A store error stops the call and is returned: epochs
// already written stay, EvPurge is still emitted for them, and repeating
// the call is safe; with Eager, the tags written before the failure are not
// scrubbed. The memory store refuses a hard purge of a new URL or
// group past its MaxHardEpochs with an error matching store.ErrUnavailable
// (05 E-6); purge with All instead. Such a refusal does not count toward
// the store breaker.
//
// A purge shows at the next lookup. With the memory store a soft purge by
// URL or group is timed to the next whole second (05 E-7), so its
// stale-while-revalidate and stale-if-error windows can run up to 1 s long,
// and a refresh sent in that second may be repeated once.
//
// Eager with PurgeSoft is invalid input. Eager with PurgeHard writes its
// epochs, then deletes the matching records when the store implements
// store.Scrubber (FR-PRG-8); otherwise it returns ErrEagerUnsupported with
// the epochs in place. A scrub error is returned too, and the entries stay
// unreachable.
func (e *Engine) Purge(ctx context.Context, p Purge) error {
	if e.closed.Load() {
		return ErrClosed
	}
	mode, reason := store.EpochSoft, "soft"
	switch p.Mode {
	case PurgeSoft:
	case PurgeHard:
		mode, reason = store.EpochHard, "hard"
	default:
		return &RequestError{Reason: "purge-mode"}
	}
	if p.Eager && p.Mode != PurgeHard {
		return &RequestError{Reason: "purge-eager"} // FR-PRG-8
	}
	// Sized by the operator's own call, not by request input (P5).
	tags := make([]store.Tag, 0, 1+2*len(p.URLs)+len(p.Groups))
	if p.All {
		tags = append(tags, keys.TagGlobal()) // FR-PRG-5
	}
	for i, u := range p.URLs {
		kc, err := e.classifyURL(u, false)
		if err != nil {
			return fmt.Errorf("%w: purge url %d", err, i) // the index, never the URL's text
		}
		tags = append(tags, kc.URITag())
		if kc.TagQuery == "" {
			// D-R10: a URL without a query also purges every spelling and
			// query of its path ("/article/", "//article", "/%61rticle",
			// "/article?ref=x"). With a query only that URI is purged, so
			// "/search?q=a" does not empty every search.
			tags = append(tags, kc.PathTag())
		}
	}
	if len(p.Groups) > 0 || p.Origin != "" { // an Origin nothing uses is still checked
		kc, err := e.classifyURL(p.Origin, true)
		if err != nil {
			return &RequestError{Reason: "purge-origin"}
		}
		for _, g := range p.Groups {
			if !storableGroup(g, e.cfg.Limits.MaxGroupBytes) {
				return &RequestError{Reason: "purge-group"}
			}
			tags = append(tags, keys.TagGroup(kc.Origin, g)) // FR-PRG-6
		}
	}
	if len(tags) == 0 {
		// A Purge that names nothing used to succeed silently; an operator
		// tool that dropped its arguments looked like it had purged.
		return &RequestError{Reason: "purge-empty"}
	}
	ep := store.Epoch{At: time.Now(), Mode: mode}
	for i, t := range tags {
		if err := e.sg.purgeEpoch(ctx, t, ep); err != nil {
			if e.closed.Load() { // Close won the race and closed the store
				return ErrClosed
			}
			if i > 0 { // 04 §9.2: epochs were written, so the purge is reported
				emit(e.cfg.Observer, Event{Kind: EvPurge, Time: ep.At, Reason: reason})
			}
			return fmt.Errorf("weir: purge: %w", err)
		}
	}
	if !p.Eager {
		emit(e.cfg.Observer, Event{Kind: EvPurge, Time: ep.At, Reason: reason})
		return nil
	}
	return e.scrub(ctx, tags, ep.At)
}

// scrub is the eager half of a hard Purge (FR-PRG-8, 04 §13.5). The epochs
// are already written, so reachability never depends on it finishing: an
// error here leaves the entries unreachable and only their memory held.
// EvPurge carries the number of records deleted as Status.
func (e *Engine) scrub(ctx context.Context, tags []store.Tag, at time.Time) error {
	sc, ok := e.sg.s.(store.Scrubber)
	if !ok {
		emit(e.cfg.Observer, Event{Kind: EvPurge, Time: at, Reason: "hard"})
		return ErrEagerUnsupported // the epochs are written, nothing was deleted
	}
	n, err := e.sg.scrub(ctx, sc, tags)
	emit(e.cfg.Observer, Event{Kind: EvPurge, Time: at, Status: n, Reason: "hard"})
	if err != nil {
		if e.closed.Load() {
			return ErrClosed
		}
		return fmt.Errorf("weir: purge: scrub: %w", err)
	}
	return nil
}

// storableGroup reports whether a Cache-Groups member can be named g: an
// RFC 9651 String holds bytes 0x20 to 0x7E only, and FR-STO-10 caps its
// length. Any other name matches no entry, and purging it hard would spend
// one of the store's hard epochs (05 E-6) on nothing.
func storableGroup(g string, maxLen int) bool {
	for i := range len(g) {
		if g[i] < 0x20 || g[i] > 0x7e {
			return false
		}
	}
	return len(g) <= maxLen
}

// classifyURL classifies a GET for the absolute URL raw, so its tags and
// origin are the ones a request for it gets (FR-PRG-1). The URL is cut by
// hand: net/url would re-escape path bytes a request keeps as sent, and the
// purge would then miss the entry. Userinfo and fragments are not stripped:
// "@" in the host and "#" anywhere fail validation, while "@" in a path or
// query is kept, as in a request. With originOnly, raw must be exactly
// scheme://host[:port].
func (e *Engine) classifyURL(raw string, originOnly bool) (keys.Classified, error) {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return keys.Classified{}, &RequestError{Reason: "purge-url"}
	}
	host, path, query := rest, "/", ""
	if i := strings.IndexAny(rest, "/?"); i >= 0 {
		if originOnly {
			return keys.Classified{}, &RequestError{Reason: "purge-url"}
		}
		host = rest[:i]
		p, q, _ := strings.Cut(rest[i:], "?")
		if query = q; p != "" {
			path = p
		}
	}
	// Schemes are case-insensitive (RFC 9110 §4.2.3); Validate takes the lowercase form.
	kc, err := keys.Classify(&keys.Request{Method: http.MethodGet, Scheme: strings.ToLower(scheme), Host: host,
		Path: path, RawQuery: query}, &e.kcfgPurge)
	if err != nil {
		reason := "purge-url"
		if re, ok := errors.AsType[*keys.RequestError](err); ok {
			reason = re.Reason
		}
		return keys.Classified{}, &RequestError{Reason: reason}
	}
	return kc, nil
}

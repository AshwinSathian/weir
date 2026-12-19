package valkey

import (
	"bytes"
	"context"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/AshwinSathian/weir/store"
)

// SetVarySpec stores next at k if the record there is still prev, the entry
// Get returned (nil: no live record), in one server-side script (store.VarySetter,
// 05 V-1). prev is compared as its encoding: the codec writes headers in
// sorted order, so decoding then encoding reproduces the stored bytes,
// unless a newer codec wrote fields this one skips; swapOverReencoded
// covers that case.
//
// A next the store would decline (past its expiry, or the codec rejects it)
// is reported as swapped with the record at k left alone, like Set (S-4).
func (s *Store) SetVarySpec(ctx context.Context, k store.Key, prev, next *store.Entry) (bool, error) {
	if s.local != nil {
		s.local.begin(k)
	}
	swapped, err := s.setVarySpecRemote(ctx, k, prev, next)
	if s.local != nil {
		keep := next
		if err != nil || !swapped {
			keep = nil // read the server's spec next time
		}
		s.local.finish(ctx, k, keep)
	}
	return swapped, err
}

func (s *Store) setVarySpecRemote(ctx context.Context, k store.Key, prev, next *store.Entry) (bool, error) {
	cl, err := s.acquire(ctx)
	if err != nil {
		return false, err
	}
	pxat, ok := s.expiryMillis(next, time.Now())
	if !ok {
		return true, nil
	}
	val, err := store.Encode(next)
	if err != nil {
		return true, nil
	}
	var want []byte
	if prev != nil {
		if want, err = store.Encode(prev); err != nil {
			return false, nil // cannot equal anything stored
		}
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	key := s.entryKey(k)
	swapped, err := cl.evalVarySet(ctx, key, want, prev != nil, val, pxat)
	if err != nil {
		return false, mapError(err)
	}
	if swapped {
		return true, nil
	}
	if prev != nil {
		return s.swapOverReencoded(ctx, cl, key, want, val, pxat)
	}
	return s.swapOverStale(ctx, cl, key, val, pxat)
}

// swapOverReencoded handles a prev that lost only because the stored bytes
// are not its encoding: a newer codec wrote fields this one skips, so
// Encode(Decode(stored)) differs from stored (STO-11). It reads the record,
// and if it decodes to prev it swaps against the bytes actually stored, so a
// concurrent writer still wins. The two round trips share one callCtx
// deadline (05 §7).
func (s *Store) swapOverReencoded(ctx context.Context, cl client, key string, want, val []byte, pxat int64) (bool, error) {
	raw, err := cl.getEntry(ctx, key, s.cfg.MaxObjectBytes)
	if valkey.IsValkeyNil(err) {
		return false, nil
	}
	if err != nil {
		return false, mapError(err)
	}
	// A record that does not decode or re-encode is not prev: the swap lost.
	e, derr := store.Decode(raw, s.cfg.MaxObjectBytes)
	if derr != nil {
		return false, nil //nolint:nilerr // not prev: the swap lost, which is no store error
	}
	re, eerr := store.Encode(e)
	if eerr != nil || !bytes.Equal(re, want) || bytes.Equal(raw, want) {
		return false, nil //nolint:nilerr // a different record, or the plain loss the script saw
	}
	swapped, err := cl.evalVarySet(ctx, key, raw, true, val, pxat)
	if err != nil {
		return false, mapError(err)
	}
	return swapped, nil
}

// swapOverStale handles a nil prev that lost: Get reports a record past its
// Expires as absent while the server, on its own clock, may still hold it,
// and the swap must not fail until the server catches up (05 §2.2). If the
// key now holds a live record, the loss is real. Otherwise it swaps against
// whatever was seen there, which still loses to a concurrent writer. Get
// reports an undecodable record as ErrNotFound, so the engine passes a nil
// prev for one and this swaps over it.
// The three round trips share one callCtx deadline (05 §7).
func (s *Store) swapOverStale(ctx context.Context, cl client, key string, val []byte, pxat int64) (bool, error) {
	raw, err := cl.getEntry(ctx, key, s.cfg.MaxObjectBytes)
	switch {
	case err == nil:
		// An undecodable record counts as stale too: Get reports it as a miss,
		// and a plain Set would overwrite it, so the swap must as well.
		if e, derr := store.Decode(raw, s.cfg.MaxObjectBytes); derr == nil && (e.Expires.IsZero() || time.Now().Before(e.Expires)) {
			return false, nil
		}
	case valkey.IsValkeyNil(err):
		raw = nil // vanished since the script ran
	default:
		return false, mapError(err)
	}
	swapped, err := cl.evalVarySet(ctx, key, raw, raw != nil, val, pxat)
	if err != nil {
		return false, mapError(err)
	}
	return swapped, nil
}

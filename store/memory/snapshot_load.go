package memory

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/AshwinSathian/weir/store"
)

const (
	snapHeaderLen  = len(snapMagic) + 1 + 8
	snapTrailerLen = 1 + 1 + 8 + 4 // kind, uvarint(8), count, CRC
	snapKeyLen     = len(store.Key{})
	snapEpochLen   = len(store.Tag{}) + 8
)

// SnapshotLoad reports what New did with the snapshot file (FR-SNP-2). All
// zero when there was none, or none it could read.
type SnapshotLoad struct {
	Loaded  int  // records now in the store
	Skipped int  // failed CRC or decoding, unknown kind, or rejected epoch
	Expired int  // past Expires
	Dropped int  // beyond MaxBytes (FR-SNP-3) or MaxObjectBytes
	Lost    bool // a record that may have been a hard epoch was not applied; everything loaded is hard-purged
}

// SnapshotLoad returns what New did with the snapshot file. A cold start
// after a restart shows up here: Lost, or Loaded zero with Dropped or
// Skipped above zero.
func (s *Store) SnapshotLoad() SnapshotLoad {
	l := s.snapLoad
	return SnapshotLoad{Loaded: l.loaded, Skipped: l.skipped, Expired: l.expired, Dropped: l.dropped, Lost: l.lost}
}

// snapLoadStats counts what the loader did with each record (FR-SNP-2).
type snapLoadStats struct {
	loaded  int // records now in the store
	skipped int // failed CRC or decoding, unknown kind, or rejected epoch
	expired int // past Expires
	dropped int // beyond MaxBytes (FR-SNP-3) or MaxObjectBytes (STO-15)
	// lost: a record that may have been a hard epoch could not be applied
	// (bad CRC, unknown kind, framing break, rejected epoch, or fewer
	// records than the trailer counts). The loader then fails closed.
	lost bool
	seen uint64 // framed records read, including skipped ones
	kept bool   // the file carries the mark of SnapshotKeepFreshness
}

// loadSnapshot reads the snapshot at snapPath, if any, and removes it
// afterwards so a later crash cannot reload old content (FR-SNP-2, T-33).
// It never fails New: a missing, unreadable or incomplete snapshot leaves
// the store empty. A file that does not start with the snapshot magic is
// not ours and is left alone.
func (s *Store) loadSnapshot() {
	removeStaleTemps(s.snapPath)
	// A named pipe planted at the path must not block New forever (T-33):
	// openSnapshot never waits, and snapFileSize refuses anything not regular.
	f, err := openSnapshot(s.snapPath)
	if err != nil {
		return
	}
	defer f.Close() //nolint:errcheck // read-only
	size, ok := snapFileSize(f)
	if !ok {
		return
	}
	var hdr [snapHeaderLen]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil || string(hdr[:len(snapMagic)]) != snapMagic {
		return
	}
	// From here the file is ours: whatever its state, it must not load twice.
	// If it cannot be removed, a crash before the next Close would reload it
	// together with its old epochs and lose any purge issued meanwhile, so
	// that counts as a lost record (T-33).
	defer func() {
		if err := os.Remove(s.snapPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = s.ep.set(s.ep.globalTag, store.Epoch{At: time.Now(), Mode: store.EpochHard})
		}
	}()
	count, ok := trailerCount(f, size)
	if hdr[len(snapMagic)] != snapVersion || !ok {
		return
	}
	if s.readRecords(&io.LimitedReader{R: f, N: size - int64(snapHeaderLen) - snapTrailerLen}) != nil ||
		s.snapLoad.seen != count {
		s.snapLoad.lost = true
	}
	now := time.Now()
	// FR-SNP-5: the entries keep their freshness only when this store asks
	// for it, the writer vouched for the file, nothing was lost, and the
	// clock is not behind the one that wrote it (an entry's freshness is a
	// wall-clock time, and a clock set back would stretch it).
	written := time.Unix(0, int64(binary.BigEndian.Uint64(hdr[len(snapMagic)+1:]))) //nolint:gosec // bit pattern
	if s.snapKeep && s.snapLoad.kept && !s.snapLoad.lost && !written.After(now) {
		return
	}
	// Everything loaded is stale as of now, and never servable stale: the
	// writer does not persist soft or invalid epochs, so an entry that was
	// invalidated before the restart cannot be told from one that was not
	// (T-33, FR-STL-5). First hits revalidate.
	_ = s.ep.set(s.ep.globalTag, store.Epoch{At: now, Mode: store.EpochInvalid})
	if s.snapLoad.lost {
		// T-33: a purge's hard epoch may be among what was lost, and the
		// writer puts epochs last. Fail closed: nothing loaded may be served
		// stale.
		_ = s.ep.set(s.ep.globalTag, store.Epoch{At: now, Mode: store.EpochHard})
	}
}

// staleTempAge is how old a ".weir-snap-*" temp file must be before New
// removes it: a crash or kill during a write leaves a 0600 file holding cache
// contents, and nothing else would ever delete it. A live writer's file is
// younger than this.
const staleTempAge = time.Hour

// removeStaleTemps deletes abandoned snapshot temp files beside snapPath.
func removeStaleTemps(snapPath string) {
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(snapPath), ".weir-snap-*"))
	if err != nil {
		return
	}
	for _, m := range matches {
		if fi, err := os.Lstat(m); err == nil && fi.Mode().IsRegular() && time.Since(fi.ModTime()) > staleTempAge {
			_ = os.Remove(m)
		}
	}
}

func snapFileSize(f *os.File) (int64, bool) {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() < int64(snapHeaderLen+snapTrailerLen) {
		return 0, false
	}
	return fi.Size(), true
}

// trailerCount returns the record count in the last record if it is a
// well-formed trailer, so a file cut short by a crash is ignored whole
// (05 §5.5).
func trailerCount(f *os.File, size int64) (uint64, bool) {
	var t [snapTrailerLen]byte
	if _, err := f.ReadAt(t[:], size-snapTrailerLen); err != nil {
		return 0, false
	}
	if t[0] != snapKindTrailer || t[1] != 8 || binary.BigEndian.Uint32(t[10:]) != crc32.Checksum(t[:10], castagnoli) {
		return 0, false
	}
	return binary.BigEndian.Uint64(t[2:10]), true
}

// readRecords streams records until the framing breaks. A record with a bad
// CRC is skipped and the stream continues; a bad length prefix ends the load,
// since the next record cannot be found (T-21: no length is trusted before it
// is checked against maxRec and the bytes left). It returns an error when
// the stream ended before a clean end of file.
func (s *Store) readRecords(lr *io.LimitedReader) error {
	r := bufio.NewReader(lr)
	maxRec := uint64(s.MaxObjectBytes()) + uint64(snapKeyLen) + 1<<10 //nolint:gosec // MaxObjectBytes is positive; 1 KiB headroom for codec framing
	for {
		kind, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		n, err := binary.ReadUvarint(r)
		if left := uint64(lr.N) + uint64(r.Buffered()); err != nil || n+4 > left { //nolint:gosec // both non-negative
			s.snapLoad.skipped++
			return errors.New("store: memory: snapshot: bad record length")
		}
		if n > maxRec {
			// STO-15: an entry larger than this store's MaxObjectBytes (the
			// limit was lowered since the write) is passed over, not read:
			// its CRC is checked while streaming, so the next record is
			// found and nothing else is lost. Any other kind that large
			// cannot be ours, and the framing is not trusted past it.
			if kind != snapKindEntry {
				s.snapLoad.skipped++
				return errors.New("store: memory: snapshot: bad record length")
			}
			if err := s.skipRecord(r, kind, n); err != nil {
				return err
			}
			continue
		}
		buf := append(make([]byte, 0, 1+binary.MaxVarintLen64+int(n)+4), kind) //nolint:gosec // n <= maxRec
		buf = binary.AppendUvarint(buf, n)
		start := len(buf)
		buf = buf[:start+int(n)+4] //nolint:gosec // n <= maxRec
		if _, err := io.ReadFull(r, buf[start:]); err != nil {
			s.snapLoad.skipped++
			return err
		}
		s.snapLoad.seen++
		body := buf[:start+int(n)] //nolint:gosec // n <= maxRec
		if binary.BigEndian.Uint32(buf[len(body):]) != crc32.Checksum(body, castagnoli) {
			s.snapLoad.skipped++
			s.snapLoad.lost = true // the damaged record may have been an epoch
			continue
		}
		s.loadRecord(kind, buf[start:len(body)])
	}
}

// skipRecord reads past an entry record of n bytes without holding it,
// checking its CRC on the way. A sound record counts as dropped (it does
// not fit this store); a damaged one is lost, since it may have been
// anything.
func (s *Store) skipRecord(r io.Reader, kind byte, n uint64) error {
	h := crc32.New(castagnoli)
	_, _ = h.Write(binary.AppendUvarint([]byte{kind}, n))
	if _, err := io.CopyN(h, r, int64(n)); err != nil { //nolint:gosec // n+4 <= bytes left in the file
		s.snapLoad.skipped++
		return err
	}
	var sum [4]byte
	if _, err := io.ReadFull(r, sum[:]); err != nil {
		s.snapLoad.skipped++
		return err
	}
	s.snapLoad.seen++
	if binary.BigEndian.Uint32(sum[:]) != h.Sum32() {
		s.snapLoad.skipped++
		s.snapLoad.lost = true
		return nil
	}
	s.snapLoad.dropped++
	return nil
}

func (s *Store) loadRecord(kind byte, p []byte) {
	st := &s.snapLoad
	switch kind {
	case snapKindEntry:
		if len(p) <= snapKeyLen {
			st.skipped++
			return
		}
		e, err := store.Decode(p[snapKeyLen:], s.MaxObjectBytes())
		if err != nil {
			st.skipped++
			return
		}
		// A hand-edited file could carry a future request time and so sort
		// after the load-time soft epoch (T-33).
		if now := time.Now(); e.RequestTime.After(now) {
			e.RequestTime = now
		}
		// ponytail: every record enters the small queue, so under later
		// pressure the oldest-admitted (hottest) records are evicted first.
		// Upgrade: mark main-section records in the file and push them to main.
		switch s.put(store.Key(p[:snapKeyLen]), e, true, nil) {
		case putStored:
			st.loaded++
		case putExpired:
			st.expired++
		default:
			st.dropped++
		}
	case snapKindEpoch:
		if len(p) != snapEpochLen {
			st.skipped++
			st.lost = true
			return
		}
		at := time.Unix(0, int64(binary.BigEndian.Uint64(p[len(store.Tag{}):]))) //nolint:gosec // bit pattern
		// STO-5: a hard epoch from a writer whose clock ran ahead, or a clock
		// set back since, would purge everything stored until real time
		// catches up. Now is as strong as any later time for what is loaded.
		if now := time.Now(); at.After(now) {
			at = now
		}
		if err := s.ep.set(store.Tag(p[:len(store.Tag{})]), store.Epoch{At: at, Mode: store.EpochHard}); err != nil {
			st.skipped++
			st.lost = true
		}
	case snapKindKept:
		if len(p) != 1 || p[0] != 1 {
			st.skipped++
			st.lost = true
			return
		}
		st.kept = true
	default:
		st.skipped++
		st.lost = true
	}
}

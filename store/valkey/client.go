package valkey

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/valkey-io/valkey-go"
)

// client is the part of the Valkey client the store uses. It is a seam so
// tests can stand in a fake without implementing valkey.Client.
type client interface {
	// policies returns maxmemory-policy and maxmemory for every node the
	// client knows (all primaries and replicas in cluster mode), keyed by
	// address.
	policies(ctx context.Context) (map[string]nodeMemory, error)
	// get returns the value at key, or an error for which valkey.IsValkeyNil
	// is true when the key is absent.
	get(ctx context.Context, key string) ([]byte, error)
	// getEntry is get for a record of at most limit bytes: the server sends
	// no more than limit+1, so the caller can tell an oversized value from
	// one that fits without receiving it (T-21). An empty value is absent.
	getEntry(ctx context.Context, key string, limit int64) ([]byte, error)
	// set stores val at key until the Unix millisecond pxat.
	set(ctx context.Context, key string, val []byte, pxat int64) error
	del(ctx context.Context, key string) error
	// setString stores val at key with no expiry, replacing a value of any
	// type, and returns nothing (plain SET).
	setString(ctx context.Context, key string, val []byte) error
	// getRange returns bytes start..end (inclusive) of the string at key: an
	// empty slice for an absent key, a WRONGTYPE error for another type. It
	// bounds what a planted value can cost.
	getRange(ctx context.Context, key string, start, end int64) ([]byte, error)
	// exists reports whether key exists, of any type.
	exists(ctx context.Context, key string) (bool, error)
	// primaries returns the address of every primary node (the only nodes a
	// scrub may SCAN without visiting each key twice or sending DEL to a
	// replica), sorted.
	primaries(ctx context.Context) ([]string, error)
	// scanNode runs one SCAN step on the node at addr and returns the keys
	// and the next cursor (0 when done).
	scanNode(ctx context.Context, addr string, cursor uint64, match string, count int64) ([]string, uint64, error)
	// getMulti returns the value at each key, cut to limit+1 bytes as
	// getEntry does, nil where a key is absent. Keys may span cluster slots.
	getMulti(ctx context.Context, keys []string, limit int64) ([][]byte, error)
	// delMulti deletes keys (any slots) and returns how many existed.
	delMulti(ctx context.Context, keys []string) (int64, error)
	// evalVarySet stores val at key until pxat if the value there is prev
	// (hasPrev false: if there is none) and reports whether it did, in one
	// server-side step (05 V-1).
	evalVarySet(ctx context.Context, key string, prev []byte, hasPrev bool, val []byte, pxat int64) (bool, error)
	// evalWrite runs the epoch write script (scripts.go); evalRead the
	// read-only lookup script and returns its integer array reply.
	evalWrite(ctx context.Context, keys, args []string) error
	evalRead(ctx context.Context, keys, args []string) ([]int64, error)
	// seed stores fresh at meta.seed unless a seed is already there and
	// returns the stored one: HSETNX then HGET in one round trip (05 §7).
	seed(ctx context.Context, key string, fresh []byte) ([]byte, error)
	// evalWriteWait runs the write script and then WAIT replicas ms on the
	// same connection: WAIT only covers writes made on its own connection,
	// and the shared multiplexed one gives no such guarantee.
	evalWriteWait(ctx context.Context, keys, args []string, replicas, ms int64) error
	// setNX stores val at key for px milliseconds unless the key exists, and
	// reports whether it did (SET NX PX).
	setNX(ctx context.Context, key string, val []byte, px int64) (bool, error)
	// delIfEqual deletes key only while its value is val, in one
	// server-side step, so a lock is released only by its holder.
	delIfEqual(ctx context.Context, key string, val []byte) error
	// renewIfEqual sets key's expiry to px milliseconds from now only while
	// its value is val, and reports whether it did.
	renewIfEqual(ctx context.Context, key string, val []byte, px int64) (bool, error)
	close()
}

// dialFunc builds a client. It may block, so the store never holds a lock
// across it (P8).
type dialFunc func(ctx context.Context, cfg Config) (client, error)

// maxMovedRedirections bounds MOVED/ASK chasing so a misconfigured cluster
// cannot loop until the context ends (05 §7).
const maxMovedRedirections = 3

// clientOption builds the valkey-go options from a validated Config:
// no retry of reads, no client-side cache, one connection mode chosen by
// the operator, no replica reads (a replica read is a stale epoch).
func clientOption(cfg Config) valkey.ClientOption {
	opt := valkey.ClientOption{
		InitAddress:       cfg.Addrs,
		Username:          cfg.Username,
		Password:          cfg.Password,
		TLSConfig:         cfg.TLS,
		DisableRetry:      true,
		DisableCache:      true,
		ForceSingleClient: !cfg.Cluster,
	}
	opt.Dialer.Timeout = cfg.CallTimeout
	opt.ClusterOption.MaxMovedRedirections = maxMovedRedirections
	return opt
}

type valkeyClient struct{ c valkey.Client }

// dialValkey is the production dialFunc. valkey.NewClient takes no context,
// so its dial is bounded by Dialer.Timeout (CallTimeout).
func dialValkey(_ context.Context, cfg Config) (client, error) {
	c, err := valkey.NewClient(clientOption(cfg))
	if err != nil {
		if c != nil { // single-client mode returns the client with the error
			c.Close()
		}
		return nil, err
	}
	return valkeyClient{c}, nil
}

func (v valkeyClient) close() { v.c.Close() }

func (v valkeyClient) get(ctx context.Context, key string) ([]byte, error) {
	return v.c.Do(ctx, v.c.B().Get().Key(key).Build()).AsBytes()
}

func (v valkeyClient) getEntry(ctx context.Context, key string, limit int64) ([]byte, error) {
	// GETRANGE's end is inclusive, and it answers "" for an absent key.
	b, err := v.c.Do(ctx, v.c.B().Getrange().Key(key).Start(0).End(limit).Build()).AsBytes()
	if err == nil && len(b) == 0 {
		return nil, valkey.Nil
	}
	return b, err
}

func (v valkeyClient) set(ctx context.Context, key string, val []byte, pxat int64) error {
	return v.c.Do(ctx, v.c.B().Set().Key(key).Value(string(val)).PxatMillisecondsTimestamp(pxat).Build()).Error()
}

func (v valkeyClient) setString(ctx context.Context, key string, val []byte) error {
	return v.c.Do(ctx, v.c.B().Set().Key(key).Value(string(val)).Build()).Error()
}

func (v valkeyClient) getRange(ctx context.Context, key string, start, end int64) ([]byte, error) {
	return v.c.Do(ctx, v.c.B().Getrange().Key(key).Start(start).End(end).Build()).AsBytes()
}

func (v valkeyClient) exists(ctx context.Context, key string) (bool, error) {
	n, err := v.c.Do(ctx, v.c.B().Exists().Key(key).Build()).AsInt64()
	return n > 0, err
}

func (v valkeyClient) del(ctx context.Context, key string) error {
	return v.c.Do(ctx, v.c.B().Del().Key(key).Build()).Error()
}

func (v valkeyClient) primaries(ctx context.Context) ([]string, error) {
	var out []string
	for addr, n := range v.c.Nodes() {
		arr, err := n.Do(ctx, n.B().Role().Build()).ToArray()
		if err != nil {
			return nil, fmt.Errorf("store: valkey: role on %s: %w", addr, err)
		}
		if len(arr) == 0 {
			continue
		}
		if role, err := arr[0].ToString(); err == nil && role == "master" {
			out = append(out, addr)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (v valkeyClient) scanNode(ctx context.Context, addr string, cursor uint64, match string, count int64) ([]string, uint64, error) {
	n, ok := v.c.Nodes()[addr]
	if !ok {
		return nil, 0, fmt.Errorf("store: valkey: node %s left the cluster", addr)
	}
	e, err := n.Do(ctx, n.B().Scan().Cursor(cursor).Match(match).Count(count).Build()).AsScanEntry()
	return e.Elements, e.Cursor, err
}

func (v valkeyClient) getMulti(ctx context.Context, keys []string, limit int64) ([][]byte, error) {
	cmds := make(valkey.Commands, len(keys))
	for i, k := range keys {
		cmds[i] = v.c.B().Getrange().Key(k).Start(0).End(limit).Build()
	}
	out := make([][]byte, len(keys))
	for i, r := range v.c.DoMulti(ctx, cmds...) {
		b, err := r.AsBytes()
		switch {
		case err == nil && len(b) == 0:
			// GETRANGE answers "" for a key deleted or expired since the scan
		case err == nil:
			out[i] = b
		case valkey.IsValkeyNil(err):
			// deleted or expired since the scan
		case isWrongType(err):
			// Another application's key under our prefix: not an entry.
		default:
			return nil, err
		}
	}
	return out, nil
}

func (v valkeyClient) delMulti(ctx context.Context, keys []string) (int64, error) {
	cmds := make(valkey.Commands, len(keys))
	for i, k := range keys {
		cmds[i] = v.c.B().Del().Key(k).Build()
	}
	// Every reply is read: the pipeline ran in full, so the count must include
	// the DELs after a failed one.
	var total int64
	var first error
	for _, r := range v.c.DoMulti(ctx, cmds...) {
		n, err := r.AsInt64()
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		total += n
	}
	return total, first
}

// isWrongType reports the server's reply to GET on a key holding another type.
func isWrongType(err error) bool {
	ve, ok := valkey.IsValkeyErr(err)
	return ok && strings.HasPrefix(ve.Error(), "WRONGTYPE")
}

func (v valkeyClient) evalVarySet(ctx context.Context, key string, prev []byte, hasPrev bool, val []byte, pxat int64) (bool, error) {
	flag := "0"
	if hasPrev {
		flag = "1"
	}
	n, err := varySetScript.Exec(ctx, v.c, []string{key},
		[]string{flag, string(prev), string(val), strconv.FormatInt(pxat, 10)}).AsInt64()
	return n == 1, err
}

func (v valkeyClient) setNX(ctx context.Context, key string, val []byte, px int64) (bool, error) {
	err := v.c.Do(ctx, v.c.B().Set().Key(key).Value(string(val)).Nx().PxMilliseconds(px).Build()).Error()
	if valkey.IsValkeyNil(err) { // NX refused: the key exists
		return false, nil
	}
	return err == nil, err
}

func (v valkeyClient) delIfEqual(ctx context.Context, key string, val []byte) error {
	return unlockScript.Exec(ctx, v.c, []string{key}, []string{string(val)}).Error()
}

func (v valkeyClient) renewIfEqual(ctx context.Context, key string, val []byte, px int64) (bool, error) {
	n, err := renewScript.Exec(ctx, v.c, []string{key}, []string{string(val), strconv.FormatInt(px, 10)}).AsInt64()
	return n == 1, err
}

func (v valkeyClient) evalWrite(ctx context.Context, keys, args []string) error {
	err := writeEpochScript.Exec(ctx, v.c, keys, args).Error()
	if ve, ok := valkey.IsValkeyErr(err); ok && strings.HasPrefix(ve.Error(), "SEED_CHANGED") {
		return errSeedChanged
	}
	return err
}

func (v valkeyClient) evalRead(ctx context.Context, keys, args []string) ([]int64, error) {
	return readEpochScript.Exec(ctx, v.c, keys, args).AsIntSlice()
}

func (v valkeyClient) seed(ctx context.Context, key string, fresh []byte) ([]byte, error) {
	res := v.c.DoMulti(ctx,
		v.c.B().Hsetnx().Key(key).Field(fieldSeed).Value(string(fresh)).Build(),
		v.c.B().Hget().Key(key).Field(fieldSeed).Build())
	for _, r := range res {
		if err := r.Error(); err != nil {
			return nil, err
		}
	}
	return res[1].AsBytes()
}

func (v valkeyClient) evalWriteWait(ctx context.Context, keys, args []string, replicas, ms int64) error {
	// ponytail: valkey-go's Dedicated waits for a pooled connection without
	// honoring ctx, so a saturated pool delays a hard purge past its deadline.
	// Only hard writes with HardEpochWait take this path; the upgrade is a
	// separate small pool with a bounded wait.
	return v.c.Dedicated(func(dc valkey.DedicatedClient) error {
		// EVAL, not EVALSHA: a dedicated connection cannot fall back from
		// NOSCRIPT, and hard epochs are rare. The first command carries keys,
		// which cluster mode needs to pick the node.
		eval := dc.B().Eval().Script(writeEpochSrc).Numkeys(int64(len(keys))).Key(keys...).Arg(args...).Build()
		res := dc.DoMulti(ctx, eval, dc.B().Wait().Numreplicas(replicas).Timeout(ms).Build())
		for _, r := range res {
			if err := r.Error(); err != nil {
				return err
			}
		}
		// WAIT answers with the replicas that acknowledged, not an error, when
		// it times out. Fewer than asked means the epoch may not survive a
		// failover, which is what the option exists to rule out.
		if n, err := res[1].AsInt64(); err != nil || n < replicas {
			return fmt.Errorf("%w: %d of %d acknowledged", errNoReplicaAck, n, replicas)
		}
		return nil
	})
}

// nodeMemory is what one node reports for the connect check.
type nodeMemory struct {
	policy    string // maxmemory-policy
	maxmemory string // maxmemory in bytes, as the server prints it
}

func (v valkeyClient) policies(ctx context.Context) (map[string]nodeMemory, error) {
	out := make(map[string]nodeMemory)
	for addr, n := range v.c.Nodes() {
		var nm nodeMemory
		for _, p := range [...]string{"maxmemory-policy", "maxmemory"} {
			m, err := n.Do(ctx, n.B().ConfigGet().Parameter(p).Build()).AsStrMap()
			if err != nil {
				return nil, fmt.Errorf("store: valkey: config get %s on %s: %w", p, addr, err)
			}
			if p == "maxmemory" {
				nm.maxmemory = m[p]
			} else {
				nm.policy = m[p]
			}
		}
		out[addr] = nm
	}
	return out, nil
}

// policyOK is an allowlist: only a policy known to leave TTL-less keys alone
// passes, so a future allkeys-like policy fails closed.
func policyOK(p string) bool {
	return p == "noeviction" || strings.HasPrefix(p, "volatile-")
}

// checkPolicy refuses a server that may evict keys without a TTL: epoch
// state has none, and a lost epoch is a missed purge (T-29, 05 §7). It also
// refuses maxmemory 0 (the server default): nothing then bounds the keyspace
// but entry TTLs, and unique cacheable URLs grow the server until the host
// runs out of memory (NFR-3). It runs once per successful connect, so a
// later CONFIG SET or a node that joins the cluster afterwards is not
// rechecked.
func checkPolicy(nodes map[string]nodeMemory) error {
	if len(nodes) == 0 {
		return fmt.Errorf("store: valkey: %w: no node reported maxmemory-policy; set SkipPolicyCheck if the service hides it", errPolicy)
	}
	for _, addr := range slices.Sorted(maps.Keys(nodes)) {
		nm := nodes[addr]
		if nm.policy == "" {
			return fmt.Errorf("store: valkey: %w: node %s reported no maxmemory-policy; set SkipPolicyCheck if the service hides it", errPolicy, addr)
		}
		if !policyOK(nm.policy) {
			return fmt.Errorf("store: valkey: %w: node %s has maxmemory-policy %q, which can evict epoch keys; use volatile-lfu or noeviction (or set SkipPolicyCheck)", errPolicy, addr, nm.policy)
		}
		if mm, err := strconv.ParseInt(nm.maxmemory, 10, 64); err != nil || mm <= 0 {
			return fmt.Errorf("store: valkey: %w: node %s has maxmemory %q, which bounds nothing; set maxmemory (or set SkipPolicyCheck)", errPolicy, addr, nm.maxmemory)
		}
	}
	return nil
}

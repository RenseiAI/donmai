package sessionshim

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// Directory and file modes required by §D6. These are checked on READ as well
// as set on write: a record whose mode has been widened is quarantine evidence,
// not something to silently repair.
const (
	// RegistryDirMode is the required mode of the registry directory.
	RegistryDirMode fs.FileMode = 0o700
	// RecordFileMode is the required mode of a discovery record or tombstone.
	RecordFileMode fs.FileMode = 0o600
)

// ErrRegistryUnsafe reports a registry directory or entry whose ownership or
// mode violates the §D6 bounds.
var ErrRegistryUnsafe = errors.New("sessionshim: unsafe registry permissions")

// ErrTombstoneAmbiguous reports a legacy identity-only operation that matched
// more than one shim/process incarnation. Singular callers fail closed rather
// than deleting or returning an arbitrary proof.
var ErrTombstoneAmbiguous = errors.New("sessionshim: multiple terminal incarnations match session identity")

// Registry is the on-disk discovery surface: one bounded, secret-free record per
// live shim, plus a terminal tombstone per shim that reaped its own harness.
//
// Every full record write goes through the same durable publish sequence — temp file,
// fsync, rename, parent-directory fsync — because a torn record read by a
// starting daemon is indistinguishable from a corrupted one, and the daemon's
// only safe response to corruption is quarantine. Making publication atomic
// removes that failure mode at the source rather than handling it downstream.
//
// The directory is opened through os.Root so every name is confined to it: a
// symlink planted in the registry cannot redirect a write outside.
type Registry struct {
	dir string
}

// NewRegistry returns a Registry rooted at dir, creating it 0700 if absent.
//
// dir comes from the caller's injected state-directory seam. No brand-specific
// path is compiled in here (§ implementation notes) — that is what keeps the
// package embeddable without assuming a particular install layout.
func NewRegistry(dir string) (*Registry, error) {
	if dir == "" {
		return nil, errors.New("sessionshim: registry directory is required")
	}
	// The registry directory IS this package's configuration seam: an embedder
	// chooses where session state lives, and there is no narrower root to confine
	// it to. Cleaning normalises the operator's path; everything INSIDE the
	// directory is then confined by os.Root on every access, which is where
	// untrusted names (record filenames) actually appear.
	dir = filepath.Clean(dir)
	//nolint:gosec // G703: dir is the embedder-supplied state-directory seam, not untrusted input; entry names below are confined by os.Root
	if err := os.MkdirAll(dir, RegistryDirMode); err != nil {
		return nil, fmt.Errorf("sessionshim: create registry dir: %w", err)
	}
	// MkdirAll leaves an EXISTING directory's mode alone, so tighten explicitly.
	// A registry that is group- or world-readable would put the socket paths of
	// every live session in reach of another local user.
	//nolint:gosec // G703: same operator-supplied seam as the MkdirAll above
	if err := os.Chmod(dir, RegistryDirMode); err != nil {
		return nil, fmt.Errorf("sessionshim: tighten registry dir: %w", err)
	}
	return &Registry{dir: dir}, nil
}

// OpenExistingRegistry checks the directory without creating or repairing it.
func OpenExistingRegistry(dir string) (*Registry, error) {
	if dir == "" {
		return nil, errors.New("sessionshim: registry directory is required")
	}
	r := &Registry{dir: filepath.Clean(dir)}
	if err := r.checkDirMode(); err != nil {
		return nil, err
	}
	return r, nil
}

// Dir returns the registry directory path.
func (r *Registry) Dir() string { return r.dir }

// SocketPath returns the socket path this identity's shim must listen on.
// Deriving it (rather than letting a shim choose) means a record cannot point a
// controller at an arbitrary socket elsewhere on the filesystem.
func (r *Registry) SocketPath(id Identity) string {
	return filepath.Join(r.dir, id.SocketName())
}

// Put durably publishes a discovery record, replacing any previous record for
// the same identity.
func (r *Registry) Put(rec Record) error {
	recordWriteMu.Lock()
	defer recordWriteMu.Unlock()
	_, err := r.putRecord(rec, false)
	return err
}

// publishedKey keeps the first home of this thread through phase changes and
// exit. Older records may still carry a link, so even a carried key is resolved.
//
// Resolving only improves the value. Once a session is published, neither a
// record that cannot be read nor a home that is gone may stop a write, or a
// dead session would stay recorded as living. Only a first publication, one
// with republish false and no record of this incarnation, refuses such a home.
func (r *Registry) publishedKey(id Identity, shim string, epoch uint64, key *ResumeKey, republish bool) (*ResumeKey, error) {
	if key != nil {
		if err := key.Validate(); err != nil {
			return nil, err
		}
	}
	previous, err := r.readBase(id.RecordName())
	switch {
	case err != nil:
		// An unreadable record may be this session's own. The caller's key is
		// then the best evidence left.
		republish = republish || !errors.Is(err, fs.ErrNotExist)
	case previous.ShimID == shim && previous.ProcessEpoch == epoch:
		republish = true
		if previous.ResumeKey != nil && (key == nil || previous.ResumeKey.ThreadID == key.ThreadID) {
			key = previous.ResumeKey
		}
	}
	if key == nil {
		return nil, nil
	}
	home, err := filepath.EvalSymlinks(key.CodexHome)
	if err != nil {
		if !republish {
			return nil, fmt.Errorf("sessionshim: resolve conversation home: %w", err)
		}
		return key, nil
	}
	return &ResumeKey{CodexHome: home, ThreadID: key.ThreadID}, nil
}

func (r *Registry) putRecord(rec Record, retain bool) (*ResumeKey, error) {
	if retain || rec.ResumeKey != nil {
		key, err := r.publishedKey(rec.Identity(), rec.ShimID, rec.ProcessEpoch, rec.ResumeKey, retain)
		if err != nil {
			return nil, err
		}
		rec.ResumeKey = key
	}
	data, err := rec.encode()
	if err != nil {
		return nil, err
	}
	if err := r.publish(rec.Identity().RecordName(), data); err != nil {
		return nil, err
	}
	return rec.ResumeKey, nil
}

// recordWriteMu serializes every read-modify-write of a live discovery record.
//
// Two such writers run concurrently inside one process. The Codex harness
// records its resume key through its OWN Registry handle (PutResumeKey) while
// the shim that supervises it republishes the record on each phase transition
// (PutRetainingResumeKey) — and the naming window those two overlap in is tens
// of seconds wide. Both do Get → mutate → Put, so without a shared lock the
// interleaving Get/Get/Put/Put drops whichever field the loser carried, which
// is precisely the resume key this package was taught to keep. The two handles
// are distinct values over the same directory, so the serialization point has
// to be package-level rather than per-Registry. It costs nothing: a record is
// published only on phase transitions, never per frame, and one mutex cannot
// grow unbounded the way a per-identity lock table would.
var recordWriteMu sync.Mutex

// PutResumeKey records the first durable Codex rollout for a live shim. The
// record remains the source of truth through adoption and quarantine.
//
// The first key wins: a session has exactly one native conversation, and a
// later writer that disagreed would be describing a different one.
func (r *Registry) PutResumeKey(id Identity, key ResumeKey) error {
	if err := key.Validate(); err != nil {
		return err
	}
	recordWriteMu.Lock()
	defer recordWriteMu.Unlock()
	rec, err := r.Get(id)
	if err != nil {
		return fmt.Errorf("sessionshim: get record for resume key: %w", err)
	}
	if rec.ResumeKey != nil {
		return nil
	}
	rec.ResumeKey = &key
	_, err = r.putRecord(rec, true)
	return err
}

// PutRetainingResumeKey publishes rec while carrying forward the resume key the
// SAME incarnation already recorded, and returns the key the published record
// carries so a caller can hold it in memory.
//
// This is the republishing half of the pair above: the shim rebuilds its record
// from its own in-memory state on every phase transition, and that state has
// never held the harness's resume key. Reading the previous record inside the
// same critical section as the write is what makes a republish incapable of
// erasing a key recorded microseconds earlier.
//
// A previous record from a DIFFERENT shim or epoch is ignored: its key
// describes another incarnation's conversation.
func (r *Registry) PutRetainingResumeKey(rec Record) (*ResumeKey, error) {
	recordWriteMu.Lock()
	defer recordWriteMu.Unlock()
	return r.putRecord(rec, true)
}

// PutTombstone durably publishes a per-incarnation terminal tombstone AND
// removes only the matching live discovery record, in that order.
//
// The order is the safe one: publishing the proof of death before withdrawing
// the liveness claim means a daemon scanning concurrently can see both, or the
// record alone — never neither. A crash between the two leaves an exact record
// and tombstone correlation, while a different live incarnation under the same
// lifecycle identity remains visible rather than being erased.
func (r *Registry) PutTombstone(t Tombstone) error {
	// The terminal record replaces the live record. Preserve the resume key
	// before withdrawing that record, so an exited session remains resumable —
	// under the same lock the live writers hold, because this read-then-remove
	// is the third read-modify-write over the same file and a key published
	// between its two halves would be withdrawn without ever being carried.
	recordWriteMu.Lock()
	defer recordWriteMu.Unlock()
	key, err := r.publishedKey(t.Identity(), t.ShimID, t.ProcessEpoch, t.ResumeKey, true)
	if err != nil {
		return err
	}
	t.ResumeKey = key
	data, err := t.encode()
	if err != nil {
		return err
	}
	if err := r.publish(tombstoneIncarnationName(t), data); err != nil {
		return err
	}
	// Keep the legacy identity-only alias while it is unambiguous so older v1
	// readers can still consume a tombstone written by this release. Once a
	// second incarnation exists, never overwrite the first alias: an old reader
	// may then reconcile one proof and conservatively leave the other held, but it
	// can never receive the wrong proof under an identity.
	legacySafe, err := r.legacyTombstoneAliasSafe(t)
	if err != nil {
		return err
	}
	if legacySafe {
		if err := r.publish(t.Identity().TombstoneName(), data); err != nil {
			return err
		}
	}
	if err := r.RemoveIncarnation(t.Identity(), t.ShimID, t.ProcessEpoch); err != nil {
		return err
	}
	if err := r.setAsideUnreadable(t); err != nil {
		return err
	}
	if err := r.removeDurableAck(t.Identity(), t.ShimID, t.ProcessEpoch); err != nil {
		return err
	}
	// The back-pressure sidecar describes a LIVE reader that stopped reading.
	// Leaving it beside a tombstone would report a degradation for a harness
	// that is provably gone.
	return r.RemoveStreamFlow(t.Identity(), t.ShimID, t.ProcessEpoch)
}

// setAsideUnreadable takes an ended session's unreadable record out of the live
// listing. RemoveIncarnation cannot match such a record, and while it is listed
// it holds a slot and stops every cleanup of the host.
//
// The file is renamed, not deleted: it may name a conversation that nothing
// else recorded. A record that still names another incarnation stays. So does
// one whose read failed without showing that the record itself is at fault.
func (r *Registry) setAsideUnreadable(t Tombstone) error {
	name := t.Identity().RecordName()
	_, err := r.readBase(name)
	if !errors.Is(err, ErrRecordInvalid) && !errors.Is(err, ErrRegistryUnsafe) && !errors.Is(err, fs.ErrPermission) {
		return nil
	}
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var owner struct {
		ShimID       string `json:"shimId"`
		ProcessEpoch uint64 `json:"processEpoch"`
	}
	if f, err := root.Open(name); err == nil {
		// What does not decode names nobody.
		_ = json.NewDecoder(io.LimitReader(f, MaxRecordBytes)).Decode(&owner)
		_ = f.Close()
	}
	if owner.ShimID != "" && (owner.ShimID != t.ShimID || owner.ProcessEpoch != t.ProcessEpoch) {
		return nil
	}
	if err := root.Rename(name, name+unreadableSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sessionshim: set aside unreadable record: %w", err)
	}
	return nil
}

func tombstoneIncarnationName(t Tombstone) string {
	correlation := t.Identity().Key() + "\x1f" + t.ShimID + "\x1f" + strconv.FormatUint(t.ProcessEpoch, 10)
	sum := sha256.Sum256([]byte(correlation))
	return hex.EncodeToString(sum[:]) + tombstoneSuffix
}

// Remove deletes the live discovery record for an identity. A missing record is
// not an error — removal is idempotent because both the shim's own teardown and
// a daemon janitor may reach it.
func (r *Registry) Remove(id Identity) error {
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Remove(id.RecordName()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sessionshim: remove record: %w", err)
	}
	return nil
}

// RemoveIncarnation removes only discovery records whose decoded shim/process
// correlation matches the expected incarnation. It is the terminal path's safe
// alternative to legacy identity-only Remove when duplicate records coexist.
func (r *Registry) RemoveIncarnation(id Identity, shimID string, processEpoch uint64) error {
	entries, err := r.scan(context.Background(), r.readBase)
	if err != nil {
		return err
	}
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := removeHold(root, id, shimID, processEpoch); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Err != nil || entry.Record.Identity() != id || entry.Record.ShimID != shimID || entry.Record.ProcessEpoch != processEpoch {
			continue
		}
		if err := root.Remove(entry.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("sessionshim: remove exact discovery record: %w", err)
		}
	}
	// The back-pressure sidecar describes a live reader for THIS incarnation.
	// Withdrawing the record without it leaves a ~1 KiB file per incarnation
	// behind for the life of the host, and — worse — leaves a degradation
	// published for a lineage this daemon has stopped owning.
	//
	// Unconditional, deliberately: a shim that withdrew its own record first
	// makes the scan above match nothing, and gating the sidecar on that match
	// would leak it in exactly the ordering where nobody else cleans it up.
	// Removal is idempotent, so the ordinary no-op case costs one unlink
	// attempt.
	//
	// It does not stop a LIVE shim republishing the file afterwards: the
	// publisher is driven by that shim's own gate and knows nothing about a
	// daemon-side withdrawal. Nothing reads the sidecar, so that is cosmetic
	// today; a reader would have to check the record beside it.
	if err := r.RemoveStreamFlow(id, shimID, processEpoch); err != nil {
		return err
	}
	// The session-identity sidecar names the same incarnation (same identity
	// plus epoch), so it must share the withdrawal: a withdrawn-then-relaunched
	// incarnation at the same epoch would otherwise serve the PREVIOUS
	// incarnation's Repository/ProjectName/Harness to a scoped reader after
	// the record that proved the lineage moved is gone.
	return r.RemoveSessionSidecar(id, processEpoch)
}

// HasIncarnation reports whether an exact live discovery record remains.
func (r *Registry) HasIncarnation(id Identity, shimID string, processEpoch uint64) (bool, error) {
	entries, err := r.Scan()
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Err == nil && entry.Record.Identity() == id && entry.Record.ShimID == shimID && entry.Record.ProcessEpoch == processEpoch {
			return true, nil
		}
	}
	return false, nil
}

// RemoveTombstone deletes a tombstone. This is the audited-disposal path: it is
// called only after a daemon has DURABLY reported the terminal outcome, because
// the tombstone is the only remaining proof that the harness group was reaped.
func (r *Registry) RemoveTombstone(id Identity) error {
	entries, err := r.tombstoneEntries()
	if err != nil {
		return err
	}
	var matched []tombstoneFile
	unique := make(map[terminalIncarnation]struct{})
	for _, entry := range entries {
		if entry.tombstone.Identity() != id {
			continue
		}
		matched = append(matched, entry)
		unique[terminalIncarnationForTombstone(entry.tombstone)] = struct{}{}
	}
	if len(unique) > 1 {
		return fmt.Errorf("%w: %s", ErrTombstoneAmbiguous, id)
	}
	return r.removeTombstoneFiles(matched)
}

// RemoveTombstoneIncarnation deletes every legacy/new filename that contains
// the exact terminal correlation, leaving sibling incarnations untouched.
//
// The launch's seat record and session sidecar go with it: the tombstone is
// the incarnation's last proof, and once it is disposed no handle reports
// that seat again.
func (r *Registry) RemoveTombstoneIncarnation(t Tombstone) error {
	entries, err := r.tombstoneEntries()
	if err != nil {
		return err
	}
	want := terminalIncarnationForTombstone(t)
	matched := make([]tombstoneFile, 0, 2)
	for _, entry := range entries {
		if terminalIncarnationForTombstone(entry.tombstone) == want {
			matched = append(matched, entry)
		}
	}
	if err := r.removeTombstoneFiles(matched); err != nil {
		return err
	}
	if err := r.RemoveSeatLaunch(t.Identity(), t.ProcessEpoch); err != nil {
		return err
	}
	return r.RemoveSessionSidecar(t.Identity(), t.ProcessEpoch)
}

// Get reads one discovery record by identity.
func (r *Registry) Get(id Identity) (Record, error) {
	return r.readLive(id.RecordName())
}

func holdName(id Identity, shimID string, epoch uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x1f%s\x1f%d", id.Key(), shimID, epoch)))
	return hex.EncodeToString(sum[:]) + ".hold"
}

func removeHold(root *os.Root, id Identity, shimID string, epoch uint64) error {
	if err := root.Remove(holdName(id, shimID, epoch)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sessionshim: remove pending hold: %w", err)
	}
	return nil
}

func (r *Registry) readLive(name string) (Record, error) {
	rec, err := r.readBase(name)
	if err != nil {
		return Record{}, err
	}
	data, err := r.readEntry(holdName(rec.Identity(), rec.ShimID, rec.ProcessEpoch))
	if errors.Is(err, fs.ErrNotExist) {
		// A flush may have replaced the base and removed the pending
		// deadline between our two opens.
		return r.readBase(name)
	}
	if err != nil {
		return Record{}, err
	}
	until, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil || until <= 0 || len(data) != 19 {
		return Record{}, fmt.Errorf("%w: invalid pending deadline", ErrRecordInvalid)
	}
	rec.OrphanDeadlineUnixNano = until
	return rec, nil
}

func (r *Registry) readBase(name string) (Record, error) {
	data, err := r.readEntry(name)
	if err != nil {
		return Record{}, err
	}
	return decodeRecord(data)
}

// GetTombstone reads one tombstone by identity.
func (r *Registry) GetTombstone(id Identity) (Tombstone, error) {
	entries, err := r.tombstoneEntries()
	if err != nil {
		return Tombstone{}, err
	}
	unique := make(map[terminalIncarnation]Tombstone)
	for _, entry := range entries {
		if entry.tombstone.Identity() == id {
			unique[terminalIncarnationForTombstone(entry.tombstone)] = entry.tombstone
		}
	}
	if len(unique) == 0 {
		return Tombstone{}, fmt.Errorf("sessionshim: tombstone for %s: %w", id, fs.ErrNotExist)
	}
	if len(unique) > 1 {
		return Tombstone{}, fmt.Errorf("%w: %s", ErrTombstoneAmbiguous, id)
	}
	for _, tombstone := range unique {
		return tombstone, nil
	}
	return Tombstone{}, fmt.Errorf("sessionshim: tombstone for %s: %w", id, fs.ErrNotExist)
}

// GetTombstoneIncarnation returns one exact shim/process terminal proof.
func (r *Registry) GetTombstoneIncarnation(id Identity, shimID string, processEpoch uint64) (Tombstone, error) {
	want := terminalIncarnation{identity: id, shimID: shimID, processEpoch: processEpoch}
	entries, err := r.tombstoneEntries()
	if err != nil {
		return Tombstone{}, err
	}
	for _, entry := range entries {
		if terminalIncarnationForTombstone(entry.tombstone) == want {
			return entry.tombstone, nil
		}
	}
	return Tombstone{}, fmt.Errorf("sessionshim: exact tombstone for %s/%s/%d: %w", id, shimID, processEpoch, fs.ErrNotExist)
}

// ScanEntry is one raw registry entry as found on disk. Err is non-nil when the
// entry could not be read or decoded.
//
// A scan reports failures as ENTRIES rather than aborting, because a single
// corrupt file must not blind a starting daemon to every other live session —
// and because an unreadable entry is itself something the daemon has to account
// for, not something it may skip.
type ScanEntry struct {
	Name   string
	Record Record
	Err    error
}

// Scan reads every discovery record in the registry, sorted by filename for
// deterministic classification order.
func (r *Registry) Scan() ([]ScanEntry, error) {
	return r.ScanContext(context.Background())
}

// ScanContext stops between entries and never returns a partial inventory.
func (r *Registry) ScanContext(ctx context.Context) ([]ScanEntry, error) {
	return r.scan(ctx, r.readLive)
}

func (r *Registry) scan(ctx context.Context, read func(string) (Record, error)) ([]ScanEntry, error) {
	if err := r.checkDirMode(); err != nil {
		return nil, err
	}
	names, err := r.entryNames(recordSuffix, tombstoneSuffix)
	if err != nil {
		return nil, err
	}
	out := make([]ScanEntry, 0, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e := ScanEntry{Name: name}
		e.Record, e.Err = read(name)
		out = append(out, e)
	}
	return out, nil
}

// ScanCleanup reads live and terminal evidence in one directory listing. Like
// Scan it reports a live record it cannot use as an entry with Err set, since
// that puts only the session of the file in doubt. A record under a foreign
// name keeps its contents. A damaged end record proves nothing and is left
// out, as in GetTombstone.
func (r *Registry) ScanCleanup(ctx context.Context) ([]ScanEntry, []Tombstone, error) {
	entries, tombs, err := r.scanCleanup(ctx)
	if slices.ContainsFunc(entries, func(e ScanEntry) bool { return errors.Is(e.Err, fs.ErrNotExist) }) {
		// A concurrent retirement may have replaced the listed record with a tombstone.
		return r.scanCleanup(ctx)
	}
	return entries, tombs, err
}

func (r *Registry) scanCleanup(ctx context.Context) ([]ScanEntry, []Tombstone, error) {
	if err := r.checkDirMode(); err != nil {
		return nil, nil, err
	}
	names, err := r.entryNames(recordSuffix)
	if err != nil {
		return nil, nil, err
	}
	var entries []ScanEntry
	// A legacy alias and its incarnation file carry the same proof.
	unique := make(map[terminalIncarnation]Tombstone)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if strings.HasSuffix(name, tombstoneSuffix) {
			raw, err := r.readEntry(name)
			if err != nil {
				continue
			}
			tomb, err := decodeTombstone(raw)
			if err != nil {
				continue
			}
			if name == tomb.Identity().TombstoneName() || name == tombstoneIncarnationName(tomb) {
				unique[terminalIncarnationForTombstone(tomb)] = tomb
			}
			continue
		}
		e := ScanEntry{Name: name}
		e.Record, e.Err = r.readLive(name)
		if e.Err == nil && name != e.Record.Identity().RecordName() {
			e.Err = fmt.Errorf("%w: file name does not match its session", ErrRecordInvalid)
		}
		entries = append(entries, e)
	}
	tombs := make([]Tombstone, 0, len(unique))
	for _, tomb := range unique {
		tombs = append(tombs, tomb)
	}
	return entries, tombs, nil
}

// ScanTombstones reads every tombstone in the registry, sorted by filename.
func (r *Registry) ScanTombstones() ([]Tombstone, error) {
	entries, err := r.tombstoneEntries()
	if err != nil {
		return nil, err
	}
	unique := make(map[terminalIncarnation]Tombstone, len(entries))
	for _, entry := range entries {
		unique[terminalIncarnationForTombstone(entry.tombstone)] = entry.tombstone
	}
	out := make([]Tombstone, 0, len(unique))
	for _, tombstone := range unique {
		out = append(out, tombstone)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := terminalIncarnationForTombstone(out[i]), terminalIncarnationForTombstone(out[j])
		if a.identity.Key() != b.identity.Key() {
			return a.identity.Key() < b.identity.Key()
		}
		if a.shimID != b.shimID {
			return a.shimID < b.shimID
		}
		return a.processEpoch < b.processEpoch
	})
	return out, nil
}

type tombstoneFile struct {
	name      string
	tombstone Tombstone
}

func (r *Registry) tombstoneEntries() ([]tombstoneFile, error) {
	if err := r.checkDirMode(); err != nil {
		return nil, err
	}
	names, err := r.entryNames(tombstoneSuffix)
	if err != nil {
		return nil, err
	}
	out := make([]tombstoneFile, 0, len(names))
	for _, name := range names {
		data, readErr := r.readEntry(name)
		if readErr != nil {
			continue
		}
		tombstone, decodeErr := decodeTombstone(data)
		if decodeErr != nil {
			continue
		}
		out = append(out, tombstoneFile{name: name, tombstone: tombstone})
	}
	return out, nil
}

// legacyTombstoneAliasSafe reports whether the identity-only alias may carry
// this incarnation's proof.
//
// The alias says "this IDENTITY's harness group was reaped", so it may only be
// written while the identity has no OTHER live incarnation, and it is never
// overwritten once some incarnation owns it. §D7's duplicate-identity case
// makes both real: a sibling lineage tombstoning beside a running session would
// otherwise leave a v1 reader — which can only read the alias — believing the
// live session's group was reaped, and the real lineage's later tombstone could
// never replace an alias that is deliberately never overwritten.
//
// Both questions are answered from the two files that can possibly hold the
// answer, addressed by name. This runs on every PutTombstone, under the shim's
// recordMu, on the terminal path: scanning and decoding the whole registry
// there made a shim's own finalization cost grow with every other session on
// the host, and made one unreadable file belonging to a stranger suppress the
// alias for everyone.
func (r *Registry) legacyTombstoneAliasSafe(t Tombstone) (bool, error) {
	if err := r.checkDirMode(); err != nil {
		return false, err
	}
	want := terminalIncarnationForTombstone(t)

	// LIVE siblings only, and only this identity's. Put writes one discovery
	// record per identity under Identity().RecordName(), so TODAY an identity
	// has at most one record on disk and a later incarnation OVERWRITES the
	// earlier one — this reads that single file because that is the whole store
	// there is, not because the format guarantees it stays that way. Nothing
	// here enforces it; a store that ever kept a record per incarnation would
	// need this to read them all. What it does rule out is the case the
	// whole-registry scan got wrong: a tombstone belonging to a DEAD sibling is
	// not a liveness claim, and treating it as one refused the alias for a
	// lineage whose identity had nothing running at all.
	record, err := r.Get(t.Identity())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// No liveness claim for this identity at all.
	case err != nil:
		// This identity's OWN record is unreadable, so a sibling cannot be
		// ruled out. Errors on any other entry are not this question's
		// business and are never reached.
		return false, nil
	case record.Identity() != t.Identity():
		// A record whose contents disagree with the name it was read under.
		return false, nil
	case record.ShimID != t.ShimID || record.ProcessEpoch != t.ProcessEpoch:
		return false, nil
	}

	// The alias is a single file. If some incarnation already owns it, it keeps
	// it; if this one owns it, rewriting is idempotent.
	raw, err := r.readEntry(t.Identity().TombstoneName())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case err != nil:
		return false, nil
	}
	existing, err := decodeTombstone(raw)
	if err != nil {
		return false, nil
	}
	return terminalIncarnationForTombstone(existing) == want, nil
}

func (r *Registry) removeTombstoneFiles(files []tombstoneFile) error {
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, file := range files {
		if err := root.Remove(file.name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("sessionshim: remove exact tombstone: %w", err)
		}
	}
	return nil
}

// ---- internals -------------------------------------------------------------

func (r *Registry) openRoot() (*os.Root, error) {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return nil, fmt.Errorf("sessionshim: open registry root: %w", err)
	}
	return root, nil
}

// entryNames lists entries with the given suffix. exclude removes suffixes that
// would otherwise also match (".tombstone.json" ends with ".json").
func (r *Registry) entryNames(suffix string, exclude ...string) ([]string, error) {
	ents, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, fmt.Errorf("sessionshim: read registry dir: %w", err)
	}
	var names []string
	for _, ent := range ents {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, suffix) {
			continue
		}
		skip := false
		for _, ex := range exclude {
			if strings.HasSuffix(name, ex) {
				skip = true
				break
			}
		}
		if !skip {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// readEntry reads one registry file, enforcing the §D6 ownership, mode, type,
// and size bounds BEFORE returning bytes to a decoder.
func (r *Registry) readEntry(name string) ([]byte, error) {
	root, err := r.openRoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("sessionshim: open registry entry: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("sessionshim: stat registry entry: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrRegistryUnsafe, name)
	}
	if perm := info.Mode().Perm(); perm&^RecordFileMode != 0 {
		return nil, fmt.Errorf("%w: %s has mode %#o, want at most %#o", ErrRegistryUnsafe, name, perm, RecordFileMode)
	}
	if err := checkOwnedBySelf(info, name); err != nil {
		return nil, err
	}
	if info.Size() > MaxRecordBytes {
		return nil, fmt.Errorf("%w: %s is %d bytes, max %d", ErrRecordInvalid, name, info.Size(), MaxRecordBytes)
	}
	// LimitReader guards the size bound against a file that grows between Stat
	// and Read.
	data, err := io.ReadAll(io.LimitReader(f, MaxRecordBytes+1))
	if err != nil {
		return nil, fmt.Errorf("sessionshim: read registry entry: %w", err)
	}
	if len(data) > MaxRecordBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrRecordInvalid, name, MaxRecordBytes)
	}
	return data, nil
}

func (r *Registry) checkDirMode() error {
	info, err := os.Stat(r.dir)
	if err != nil {
		return fmt.Errorf("sessionshim: stat registry dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: registry path is not a directory", ErrRegistryUnsafe)
	}
	if perm := info.Mode().Perm(); perm&^RegistryDirMode != 0 {
		return fmt.Errorf("%w: registry dir has mode %#o, want at most %#o", ErrRegistryUnsafe, perm, RegistryDirMode)
	}
	return checkOwnedBySelf(info, r.dir)
}

// checkOwnedBySelf verifies the entry belongs to the running user. Same-UID
// processes are inside the daemon user's existing local trust boundary (§D3);
// a DIFFERENT uid is not, and is refused rather than repaired.
func checkOwnedBySelf(info fs.FileInfo, name string) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil // platform without stat details: the mode check above still applies
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%w: %s is owned by uid %d, not %d", ErrRegistryUnsafe, name, st.Uid, os.Getuid())
	}
	return nil
}

// publish writes data to name durably and atomically: a uniquely-named temp
// file, fsync, rename over the target, then a parent-directory fsync so the
// rename itself survives a crash. Every step is confined to the registry root.
func (r *Registry) publish(name string, data []byte) error {
	return r.replace(name, data, true)
}

func (r *Registry) replace(name string, data []byte, durable bool) error {
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("sessionshim: publish nonce: %w", err)
	}
	tmpName := fmt.Sprintf(".%x.tmp", nonce)
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, RecordFileMode)
	if err != nil {
		return fmt.Errorf("sessionshim: create temp record: %w", err)
	}
	// Removing the temp name unconditionally is safe after a successful rename
	// (the name no longer exists) and is what cleans up every failure path.
	defer func() { _ = root.Remove(tmpName) }()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("sessionshim: write temp record: %w", err)
	}
	if durable {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("sessionshim: sync temp record: %w", err)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("sessionshim: close temp record: %w", err)
	}
	if err := root.Rename(tmpName, name); err != nil {
		return fmt.Errorf("sessionshim: publish record: %w", err)
	}
	if !durable {
		return nil
	}
	dir, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("sessionshim: open registry dir for sync: %w", err)
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return fmt.Errorf("sessionshim: sync registry dir: %w", err)
	}
	if err := dir.Close(); err != nil {
		return fmt.Errorf("sessionshim: close registry dir: %w", err)
	}
	return nil
}

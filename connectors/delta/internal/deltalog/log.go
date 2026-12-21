package deltalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
)

var (
	// ErrNotFound is a key the store does not hold.
	ErrNotFound = errors.New("not found")
	// ErrExists is a put-if-absent that found its key taken.
	ErrExists = errors.New("already exists")
	// ErrRejected is a write the store refused before storing anything, such
	// as one without permission.
	ErrRejected = errors.New("rejected")
	// ErrBusy is a put-if-absent that stored nothing because another write of
	// the same key was still in progress.
	ErrBusy = errors.New("another write of the key is in progress")
	// ErrConflict is a commit that lost its version to another writer's.
	ErrConflict = errors.New("another writer committed the same table version first")
	// ErrUnsupported is a table this package cannot read or write.
	ErrUnsupported = errors.New("unsupported delta table")
)

// UncertainError is a commit that may or may not have landed.
type UncertainError struct {
	Version int64
	Err     error
}

func (e *UncertainError) Error() string {
	return fmt.Sprintf("commit of version %d may have landed: %v", e.Version, e.Err)
}

func (e *UncertainError) Unwrap() error { return e.Err }

// Store is the object storage under a table. Keys are slash-separated.
type Store interface {
	// Get reads a whole object, or fails with ErrNotFound.
	Get(ctx context.Context, key string) ([]byte, error)
	// List returns every key under prefix.
	List(ctx context.Context, prefix string) ([]string, error)
	// PutIfAbsent stores data unless key exists, atomically. It fails with
	// ErrExists when key exists, with ErrBusy when it stored nothing because
	// another write of key was in progress, and with ErrRejected when it
	// stored nothing for another reason.
	PutIfAbsent(ctx context.Context, key string, data []byte) error
}

// Table is one Delta table, stored by path under root.
type Table struct {
	store Store
	root  string
}

// NewTable is the table whose files are under root in store. An empty root
// is the store's top level.
func NewTable(store Store, root string) *Table {
	return &Table{store: store, root: strings.Trim(root, "/")}
}

// Root is the table's key prefix in its store.
func (t *Table) Root() string { return t.root }

// Key is the store key of a path relative to the table root.
func (t *Table) Key(rel string) string { return path.Join(t.root, rel) }

func (t *Table) logDir() string { return t.Key("_delta_log") + "/" }

func (t *Table) commitKey(version int64) string {
	return t.Key(fmt.Sprintf("_delta_log/%020d.json", version))
}

// Snapshot is the table as of one version. Version is -1 before the table's
// first commit.
type Snapshot struct {
	Version  int64
	Protocol Protocol
	Metadata Metadata
	Schema   Schema
	files    map[string]Add
}

// Exists reports whether the table has a commit.
func (s *Snapshot) Exists() bool { return s.Version >= 0 }

// Files returns the table's live data files, ordered by path.
func (s *Snapshot) Files() []Add {
	out := make([]Add, 0, len(s.files))
	for _, add := range s.files {
		out = append(out, add)
	}
	slices.SortFunc(out, func(a, b Add) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// Commit is what one version of the log changed.
type Commit struct {
	Version  int64
	Protocol *Protocol
	Metadata *Metadata
	Adds     []Add
	Removes  []Remove
}

// readConcurrency bounds how many commits Load reads at once.
const readConcurrency = 16

// Load reads the table's whole log. A table whose early commits are gone, as
// after a checkpoint and log cleanup, fails with ErrUnsupported.
func (t *Table) Load(ctx context.Context) (*Snapshot, error) {
	keys, err := t.store.List(ctx, t.logDir())
	if err != nil {
		return nil, fmt.Errorf("list log: %w", err)
	}
	var versions []int64
	checkpoint := false
	for _, key := range keys {
		name := path.Base(key)
		if v, ok := commitVersion(name); ok {
			versions = append(versions, v)
		} else if isCheckpoint(name) {
			checkpoint = true
		}
	}
	slices.Sort(versions)
	snap := &Snapshot{Version: -1, files: map[string]Add{}}
	if len(versions) == 0 {
		if checkpoint {
			return nil, fmt.Errorf("%w: the log has a checkpoint and no commits, and reading checkpoints is not supported yet", ErrUnsupported)
		}
		return snap, nil
	}
	if versions[0] != 0 {
		return nil, fmt.Errorf("%w: the log starts at version %d because older commits were cleaned up after a checkpoint, and reading checkpoints is not supported yet", ErrUnsupported, versions[0])
	}
	for i, v := range versions {
		if v != int64(i) {
			return nil, fmt.Errorf("log is missing version %d", i)
		}
	}

	commits := make([]*Commit, len(versions))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readConcurrency)
	for i, v := range versions {
		g.Go(func() error {
			data, err := t.store.Get(gctx, t.commitKey(v))
			if err != nil {
				return fmt.Errorf("read version %d: %w", v, err)
			}
			c, err := parseCommit(v, data)
			if err != nil {
				return err
			}
			commits[i] = c
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	for _, c := range commits {
		if err := snap.apply(c); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

// Update brings snap up to the table's latest version by reading the
// commits after it, and returns them in order.
func (t *Table) Update(ctx context.Context, snap *Snapshot) ([]*Commit, error) {
	var out []*Commit
	for v := snap.Version + 1; ; v++ {
		data, err := t.store.Get(ctx, t.commitKey(v))
		if errors.Is(err, ErrNotFound) {
			var found bool
			data, found, err = t.checkNotCleanedUp(ctx, v)
			if !found {
				return out, err
			}
		}
		if err != nil {
			return out, fmt.Errorf("read version %d: %w", v, err)
		}
		c, err := parseCommit(v, data)
		if err != nil {
			return out, err
		}
		if err := snap.apply(c); err != nil {
			return out, err
		}
		out = append(out, c)
	}
}

// checkNotCleanedUp tells the end of the log from a version that another
// engine's log cleanup deleted after a checkpoint. A checkpoint at or past
// the missing version means newer versions exist, and committing the missing
// one would rewrite history that readers no longer look at. Engines that
// clean up the log write _last_checkpoint when they checkpoint, but the file
// is a hint that can name an older checkpoint, so the log is listed as well.
// That is one listing each time Update reaches the end of the log, which is
// once per commit. Another writer may have committed the version and
// checkpointed since it was read, so it is read again first, and returned
// when it is there now.
func (t *Table) checkNotCleanedUp(ctx context.Context, missing int64) ([]byte, bool, error) {
	checkpoint, err := t.lastCheckpoint(ctx)
	if err != nil || checkpoint < missing {
		return nil, false, err
	}
	data, err := t.store.Get(ctx, t.commitKey(missing))
	if errors.Is(err, ErrNotFound) {
		return nil, false, fmt.Errorf("%w: version %d was cleaned up after checkpoint %d, and reading checkpoints is not supported yet", ErrUnsupported, missing, checkpoint)
	}
	if err != nil {
		return nil, false, fmt.Errorf("read version %d: %w", missing, err)
	}
	return data, true, nil
}

// lastCheckpoint is the newest checkpoint of the log, or -1 without one. It
// is the later of the version _last_checkpoint names and the newest
// checkpoint in a listing of the log. The file can be missing, cut short, or
// behind a checkpoint that another engine wrote after it.
func (t *Table) lastCheckpoint(ctx context.Context) (int64, error) {
	newest := int64(-1)
	data, err := t.store.Get(ctx, t.Key("_delta_log/_last_checkpoint"))
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return 0, fmt.Errorf("read _last_checkpoint: %w", err)
	default:
		var last struct {
			Version *int64 `json:"version"`
		}
		if json.Unmarshal(data, &last) == nil && last.Version != nil {
			newest = *last.Version
		}
	}
	keys, err := t.store.List(ctx, t.logDir())
	if err != nil {
		return 0, fmt.Errorf("list log: %w", err)
	}
	for _, key := range keys {
		if v, ok := checkpointVersion(path.Base(key)); ok {
			newest = max(newest, v)
		}
	}
	return newest, nil
}

// Commit writes actions as the given version. It returns nil once the
// version holds them, an error wrapping ErrConflict when another commit
// holds it or is being written to it, and an *UncertainError when the
// outcome is unknown. Actions must include a commitInfo with a unique TxnID,
// by which a retried write that already landed is recognized.
func (t *Table) Commit(ctx context.Context, version int64, actions []Action) error {
	txnID := ""
	for _, a := range actions {
		if a.CommitInfo != nil {
			txnID = a.CommitInfo.TxnID
		}
	}
	if txnID == "" {
		return fmt.Errorf("version %d has no commitInfo with a txnId", version)
	}
	data, err := encode(actions)
	if err != nil {
		return fmt.Errorf("encode version %d: %w", version, err)
	}
	key := t.commitKey(version)
	putErr := t.store.PutIfAbsent(ctx, key, data)
	if putErr == nil {
		return nil
	}
	// The version is taken, or the put failed in a way that may still have
	// stored it. What the version holds now tells which.
	got, err := t.store.Get(ctx, key)
	switch {
	case err == nil && holdsTxn(got, txnID):
		return nil
	case err == nil:
		return fmt.Errorf("version %d: %w", version, ErrConflict)
	case errors.Is(err, ErrNotFound) && errors.Is(putErr, ErrBusy):
		// The other writer's commit has not finished, so it is not readable
		// yet. This put stored nothing either way.
		return fmt.Errorf("version %d: %w: %w", version, ErrConflict, putErr)
	case errors.Is(err, ErrNotFound) && errors.Is(putErr, ErrRejected):
		return fmt.Errorf("write version %d: %w", version, putErr)
	default:
		return &UncertainError{Version: version, Err: errors.Join(putErr, err)}
	}
}

// holdsTxn reports whether commit data carries the commitInfo of txnID.
func holdsTxn(data []byte, txnID string) bool {
	quoted, _ := json.Marshal(txnID) // a string always marshals
	return bytes.Contains(data, append([]byte(`"txnId":`), quoted...))
}

// apply folds one commit into the snapshot.
func (s *Snapshot) apply(c *Commit) error {
	if c.Protocol != nil {
		s.Protocol = *c.Protocol
	}
	if c.Metadata != nil {
		schema, err := ParseSchema(c.Metadata.SchemaString)
		if err != nil {
			return fmt.Errorf("version %d: %w", c.Version, err)
		}
		s.Metadata = *c.Metadata
		s.Schema = schema
	}
	for _, r := range c.Removes {
		delete(s.files, fileKey(r.Path))
	}
	for _, a := range c.Adds {
		s.files[fileKey(a.Path)] = a
	}
	if s.Version < 0 && (c.Protocol == nil || c.Metadata == nil) {
		return fmt.Errorf("version %d: the table's first commit has no protocol or metadata", c.Version)
	}
	s.Version = c.Version
	return nil
}

// fileKey identifies a data file across differently encoded spellings of its
// path.
func fileKey(p string) string {
	if decoded, err := url.PathUnescape(p); err == nil {
		return decoded
	}
	return p
}

// parseCommit reads the actions this package uses from one commit file and
// skips the rest, such as commitInfo, whose content differs between writers.
func parseCommit(version int64, data []byte) (*Commit, error) {
	c := &Commit{Version: version}
	for n, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var action map[string]json.RawMessage
		if err := json.Unmarshal(line, &action); err != nil {
			return nil, fmt.Errorf("version %d line %d: %w", version, n+1, err)
		}
		var err error
		switch {
		case action["protocol"] != nil:
			c.Protocol = new(Protocol)
			err = json.Unmarshal(action["protocol"], c.Protocol)
		case action["metaData"] != nil:
			c.Metadata = new(Metadata)
			err = json.Unmarshal(action["metaData"], c.Metadata)
		case action["add"] != nil:
			var add Add
			err = json.Unmarshal(action["add"], &add)
			c.Adds = append(c.Adds, add)
		case action["remove"] != nil:
			var remove Remove
			err = json.Unmarshal(action["remove"], &remove)
			c.Removes = append(c.Removes, remove)
		}
		if err != nil {
			return nil, fmt.Errorf("version %d line %d: %w", version, n+1, err)
		}
	}
	return c, nil
}

// commitVersion parses a commit file name, 20 digits and .json.
func commitVersion(name string) (int64, bool) {
	digits, ok := strings.CutSuffix(name, ".json")
	if !ok || len(digits) != 20 {
		return 0, false
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	return v, err == nil
}

// isCheckpoint reports whether name is a checkpoint file of any kind.
func isCheckpoint(name string) bool {
	_, ok := checkpointVersion(name)
	return ok
}

// checkpointVersion is the version of a checkpoint file of any kind.
func checkpointVersion(name string) (int64, bool) {
	digits, rest, ok := strings.Cut(name, ".")
	if !ok || len(digits) != 20 || !strings.HasPrefix(rest, "checkpoint.") {
		return 0, false
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	return v, err == nil
}

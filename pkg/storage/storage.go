// Package storage implements the SQLite-backed object and branch store for
// AgentFS. All SQL lives in this package; the rest of the system only uses the
// five core operations (WithTx, GetObject, PutObject, GetBranch, CASBranch)
// plus read-only enumeration helpers needed for restart recovery.
package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// Object kinds stored in the objects table.
const (
	KindBlob   = "blob"
	KindTree   = "tree"
	KindCommit = "commit"
	KindMeta   = "meta"
)

// Object is one content-addressed record in the objects table.
type Object struct {
	Hash string
	Kind string
	Data []byte
}

// TxOps is the transaction-scoped persistence contract used by the core
// layer. *Tx implements it.
type TxOps interface {
	GetObject(hash string) (Object, bool, error)
	PutObject(obj Object) error
	PutObjectIfAbsent(obj Object) (bool, error)
	GetBranch(name string) (string, bool, error)
	CASBranch(name, oldHead, newHead string) (bool, error)
	DeleteBranchCAS(name, expectedHead string) (bool, error)
	GetLease(branch string) (LeaseRecord, bool, error)
	PutLease(rec LeaseRecord) error
}

// Backend is the storage interface the core layer depends on. *Store
// implements it; tests may wrap it to count or intercept operations.
type Backend interface {
	RunTx(ns string, fn func(TxOps) error) error
	GetObject(ns, hash string) (Object, bool, error)
	GetBranch(ns, name string) (string, bool, error)
	ListBranches(ns string) ([]BranchRecord, error)
	ListWorkspaceMetas() ([]MetaRecord, error)
	DeleteWorkspace(ns string) error
	AcquireLease(ns, branch, owner string, ttlMs, nowMs int64) (AcquireLeaseResult, error)
	ReleaseLease(ns, branch, owner string, epoch int64) (bool, error)
	Close() error
}

var _ Backend = (*Store)(nil)
var _ TxOps = (*Tx)(nil)

// Store wraps the SQLite database. Writes are serialised in-process (SQLite
// itself only allows one writer), while ns is carried on every transaction so
// a future sharded backend can route each workspace independently.
type Store struct {
	db      *sql.DB
	path    string
	writeMu sync.Mutex
}

// Open opens (or creates) the SQLite database at path, enables WAL and
// synchronous=FULL, and creates the schema.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("storage: empty database path")
	}
	db, err := sql.Open("sqlite", immediateTxDSN(path))
	if err != nil {
		return nil, fmt.Errorf("storage: open %s: %w", path, err)
	}
	// A single connection keeps PRAGMAs (WAL/FULL) on the one connection that
	// serves every query and removes SQLITE_BUSY retries between readers and
	// writers. Write transactions are additionally serialised by writeMu.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db, path: path}
	if err := s.init(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init() error {
	pragmas := []string{
		"PRAGMA busy_timeout = 10000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = FULL",
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("storage: %s: %w", p, err)
		}
	}
	// Verify WAL actually took effect (it can be refused on read-only media).
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("storage: read journal_mode: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("storage: journal_mode = %q, want wal", mode)
	}
	var syncMode int
	if err := s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil {
		return fmt.Errorf("storage: read synchronous: %w", err)
	}
	if syncMode != 2 { // FULL == 2
		return fmt.Errorf("storage: synchronous = %d, want 2 (FULL)", syncMode)
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS objects (
			ns   TEXT NOT NULL,
			hash TEXT NOT NULL,
			kind TEXT NOT NULL,
			data BLOB NOT NULL,
			PRIMARY KEY (ns, hash)
		)`,
		`CREATE TABLE IF NOT EXISTS branches (
			ns   TEXT NOT NULL,
			name TEXT NOT NULL,
			head TEXT NOT NULL,
			PRIMARY KEY (ns, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_objects_kind ON objects (kind)`,
		`CREATE TABLE IF NOT EXISTS branch_leases (
			ns         TEXT NOT NULL,
			name       TEXT NOT NULL,
			owner      TEXT NOT NULL,
			epoch      INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			PRIMARY KEY (ns, name)
		)`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("storage: schema: %w", err)
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// immediateTxDSN adds modernc.org/sqlite's _txlock=immediate DSN parameter so
// transactions take the SQLite write lock at BEGIN time. This avoids
// SQLITE_BUSY_SNAPSHOT when separate Store instances share one database file
// and a transaction reads before writing (for example lease check then CAS).
func immediateTxDSN(path string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "_txlock=immediate"
}

// Path returns the database path this store was opened with.
func (s *Store) Path() string { return s.path }

// Tx is a transaction bound to one namespace. It is only valid inside the
// callback passed to WithTx.
type Tx struct {
	tx *sql.Tx
	ns string
}

func validateObject(obj Object) error {
	if obj.Hash == "" {
		return errors.New("storage: object hash is empty")
	}
	if obj.Kind == "" {
		return errors.New("storage: object kind is empty")
	}
	return nil
}

// WithTx runs fn inside one SQLite transaction scoped to ns. Business code
// must never open a transaction spanning more than one namespace.
func (s *Store) WithTx(ns string, fn func(tx *Tx) error) error {
	if ns == "" {
		return errors.New("storage: empty namespace")
	}
	if fn == nil {
		return errors.New("storage: nil transaction callback")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("storage: begin tx for %s: %w", ns, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(&Tx{tx: tx, ns: ns}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit tx for %s: %w", ns, err)
	}
	committed = true
	return nil
}

// RunTx runs fn inside one write transaction scoped to ns through the Backend
// interface. It delegates to WithTx, whose transactions now begin IMMEDIATE.
func (s *Store) RunTx(ns string, fn func(TxOps) error) error {
	if fn == nil {
		return errors.New("storage: nil transaction callback")
	}
	return s.WithTx(ns, func(tx *Tx) error { return fn(tx) })
}

// AcquireLease atomically acquires or renews the branch lease in one
// transaction. It is the Backend-level counterpart of the package-level
// AcquireLease helper used inside RunTx.
func (s *Store) AcquireLease(ns, branch, owner string, ttlMs, nowMs int64) (AcquireLeaseResult, error) {
	var res AcquireLeaseResult
	err := s.RunTx(ns, func(tx TxOps) error {
		var err error
		res, err = AcquireLease(tx, branch, owner, ttlMs, nowMs)
		return err
	})
	return res, err
}

// ReleaseLease atomically releases the branch lease in one transaction when
// owner and epoch match. It is the Backend-level counterpart of the
// package-level ReleaseLease helper used inside RunTx.
func (s *Store) ReleaseLease(ns, branch, owner string, epoch int64) (bool, error) {
	var released bool
	err := s.RunTx(ns, func(tx TxOps) error {
		var err error
		released, err = ReleaseLease(tx, branch, owner, epoch)
		return err
	})
	return released, err
}

// GetObject reads one object in the transaction's namespace.
func (tx *Tx) GetObject(hash string) (Object, bool, error) {
	obj := Object{Hash: hash}
	err := tx.tx.QueryRow(
		`SELECT kind, data FROM objects WHERE ns = ? AND hash = ?`, tx.ns, hash,
	).Scan(&obj.Kind, &obj.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, false, nil
	}
	if err != nil {
		return Object{}, false, fmt.Errorf("storage: get object %s/%s: %w", tx.ns, hash, err)
	}
	return obj, true, nil
}

// PutObject inserts or replaces an object in the transaction's namespace.
// Content-addressed objects are immutable in practice; the upsert exists so
// the fixed workspace metadata key can be updated in place.
func (tx *Tx) PutObject(obj Object) error {
	if err := validateObject(obj); err != nil {
		return err
	}
	if obj.Data == nil {
		obj.Data = []byte{}
	}
	_, err := tx.tx.Exec(
		`INSERT INTO objects (ns, hash, kind, data) VALUES (?, ?, ?, ?)
		 ON CONFLICT(ns, hash) DO UPDATE SET kind = excluded.kind, data = excluded.data`,
		tx.ns, obj.Hash, obj.Kind, obj.Data,
	)
	if err != nil {
		return fmt.Errorf("storage: put object %s/%s: %w", tx.ns, obj.Hash, err)
	}
	return nil
}

// PutObjectIfAbsent inserts an object only when (ns, hash) does not exist yet.
// It returns true when a new row was inserted and false when an existing row
// was left untouched. Content-addressed immutable objects (blobs, trees,
// manifests, commits) use this to avoid rewriting unchanged rows.
func (tx *Tx) PutObjectIfAbsent(obj Object) (bool, error) {
	if err := validateObject(obj); err != nil {
		return false, err
	}
	if obj.Data == nil {
		obj.Data = []byte{}
	}
	res, err := tx.tx.Exec(
		`INSERT INTO objects (ns, hash, kind, data) VALUES (?, ?, ?, ?)
		 ON CONFLICT(ns, hash) DO NOTHING`,
		tx.ns, obj.Hash, obj.Kind, obj.Data,
	)
	if err != nil {
		return false, fmt.Errorf("storage: put object if absent %s/%s: %w", tx.ns, obj.Hash, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: put object if absent rows %s/%s: %w", tx.ns, obj.Hash, err)
	}
	return n > 0, nil
}

// GetBranch reads a branch head in the transaction's namespace.
func (tx *Tx) GetBranch(name string) (string, bool, error) {
	var head string
	err := tx.tx.QueryRow(
		`SELECT head FROM branches WHERE ns = ? AND name = ?`, tx.ns, name,
	).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: get branch %s/%s: %w", tx.ns, name, err)
	}
	return head, true, nil
}

// CASBranch compare-and-swaps a branch head in the transaction's namespace.
// oldHead == "" means the branch must not exist yet (create). It returns
// false when the current head does not match oldHead.
func (tx *Tx) CASBranch(name, oldHead, newHead string) (bool, error) {
	if name == "" || newHead == "" {
		return false, errors.New("storage: branch name and new head must be non-empty")
	}
	var (
		res sql.Result
		err error
	)
	if oldHead == "" {
		res, err = tx.tx.Exec(
			`INSERT INTO branches (ns, name, head) VALUES (?, ?, ?)
			 ON CONFLICT(ns, name) DO NOTHING`,
			tx.ns, name, newHead,
		)
	} else {
		res, err = tx.tx.Exec(
			`UPDATE branches SET head = ? WHERE ns = ? AND name = ? AND head = ?`,
			newHead, tx.ns, name, oldHead,
		)
	}
	if err != nil {
		return false, fmt.Errorf("storage: cas branch %s/%s: %w", tx.ns, name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: cas branch rows: %w", err)
	}
	return n == 1, nil
}

// DeleteBranchCAS deletes the branch row only when its current head equals
// expectedHead. It returns true when a row was deleted.
func (tx *Tx) DeleteBranchCAS(name, expectedHead string) (bool, error) {
	if name == "" || expectedHead == "" {
		return false, errors.New("storage: branch name and expected head must be non-empty")
	}
	res, err := tx.tx.Exec(
		`DELETE FROM branches WHERE ns = ? AND name = ? AND head = ?`,
		tx.ns, name, expectedHead,
	)
	if err != nil {
		return false, fmt.Errorf("storage: delete branch %s/%s: %w", tx.ns, name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: delete branch rows: %w", err)
	}
	return n == 1, nil
}

// GetLease reads the lease row for branch in the transaction's namespace.
func (tx *Tx) GetLease(branch string) (LeaseRecord, bool, error) {
	if branch == "" {
		return LeaseRecord{}, false, errors.New("storage: empty lease branch")
	}
	rec := LeaseRecord{NS: tx.ns, Branch: branch}
	err := tx.tx.QueryRow(
		`SELECT owner, epoch, expires_at FROM branch_leases WHERE ns = ? AND name = ?`,
		tx.ns, branch,
	).Scan(&rec.Owner, &rec.Epoch, &rec.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return LeaseRecord{}, false, nil
	}
	if err != nil {
		return LeaseRecord{}, false, fmt.Errorf("storage: get lease %s/%s: %w", tx.ns, branch, err)
	}
	return rec, true, nil
}

// PutLease upserts the lease row for rec.Branch in the transaction's namespace.
func (tx *Tx) PutLease(rec LeaseRecord) error {
	if rec.Branch == "" {
		return errors.New("storage: empty lease branch")
	}
	_, err := tx.tx.Exec(
		`INSERT INTO branch_leases (ns, name, owner, epoch, expires_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(ns, name) DO UPDATE SET
			owner = excluded.owner,
			epoch = excluded.epoch,
			expires_at = excluded.expires_at`,
		tx.ns, rec.Branch, rec.Owner, rec.Epoch, rec.ExpiresAt,
	)
	if err != nil {
		return fmt.Errorf("storage: put lease %s/%s: %w", tx.ns, rec.Branch, err)
	}
	return nil
}

// BranchRecord is one branch row read during recovery/enumeration.
type BranchRecord struct {
	Name string
	Head string
}

// ListBranches returns all branch rows in ns ordered by name. It is a
// read-only helper used by recovery and branch listing.
func (s *Store) ListBranches(ns string) ([]BranchRecord, error) {
	if ns == "" {
		return nil, errors.New("storage: empty namespace")
	}
	rows, err := s.db.Query(
		`SELECT name, head FROM branches WHERE ns = ? ORDER BY name`, ns,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list branches %s: %w", ns, err)
	}
	defer rows.Close()
	var out []BranchRecord
	for rows.Next() {
		var rec BranchRecord
		if err := rows.Scan(&rec.Name, &rec.Head); err != nil {
			return nil, fmt.Errorf("storage: scan branch %s: %w", ns, err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate branches %s: %w", ns, err)
	}
	return out, nil
}

// GetObject reads one object from ns using a standalone read query.
func (s *Store) GetObject(ns, hash string) (Object, bool, error) {
	if ns == "" {
		return Object{}, false, errors.New("storage: empty namespace")
	}
	obj := Object{Hash: hash}
	err := s.db.QueryRow(
		`SELECT kind, data FROM objects WHERE ns = ? AND hash = ?`, ns, hash,
	).Scan(&obj.Kind, &obj.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, false, nil
	}
	if err != nil {
		return Object{}, false, fmt.Errorf("storage: get object %s/%s: %w", ns, hash, err)
	}
	return obj, true, nil
}

// PutObject stores one object in ns in its own transaction.
func (s *Store) PutObject(ns string, obj Object) error {
	return s.WithTx(ns, func(tx *Tx) error { return tx.PutObject(obj) })
}

// GetBranch reads a branch head in ns using a standalone read query.
func (s *Store) GetBranch(ns, name string) (string, bool, error) {
	if ns == "" {
		return "", false, errors.New("storage: empty namespace")
	}
	var head string
	err := s.db.QueryRow(
		`SELECT head FROM branches WHERE ns = ? AND name = ?`, ns, name,
	).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: get branch %s/%s: %w", ns, name, err)
	}
	return head, true, nil
}

// CASBranch compare-and-swaps a branch head in ns in its own transaction.
func (s *Store) CASBranch(ns, name, oldHead, newHead string) (bool, error) {
	var ok bool
	err := s.WithTx(ns, func(tx *Tx) error {
		var err error
		ok, err = tx.CASBranch(name, oldHead, newHead)
		return err
	})
	return ok, err
}

// MetaHash is the fixed object key under which workspace metadata is stored.
const MetaHash = "__workspace__"

// DeleteWorkspace removes a workspace's metadata object and all of its branch
// rows in one transaction scoped to ns. Content-addressed objects are left in
// place (no GC by design; clones may still reference shared objects).
func (s *Store) DeleteWorkspace(ns string) error {
	if ns == "" {
		return errors.New("storage: empty namespace")
	}
	return s.WithTx(ns, func(tx *Tx) error {
		if _, err := tx.tx.Exec(`DELETE FROM branches WHERE ns = ?`, tx.ns); err != nil {
			return fmt.Errorf("storage: delete branches %s: %w", tx.ns, err)
		}
		if _, err := tx.tx.Exec(`DELETE FROM branch_leases WHERE ns = ?`, tx.ns); err != nil {
			return fmt.Errorf("storage: delete branch leases %s: %w", tx.ns, err)
		}
		if _, err := tx.tx.Exec(`DELETE FROM objects WHERE ns = ? AND hash = ?`, tx.ns, MetaHash); err != nil {
			return fmt.Errorf("storage: delete meta %s: %w", tx.ns, err)
		}
		return nil
	})
}

// MetaRecord is a workspace metadata object together with its namespace.
type MetaRecord struct {
	NS   string
	Data []byte
}

// ListWorkspaceMetas returns every workspace metadata object, ordered by
// namespace (workspace id). It is a read-only recovery helper; metadata
// objects always live in the workspace's own namespace under MetaHash.
func (s *Store) ListWorkspaceMetas() ([]MetaRecord, error) {
	rows, err := s.db.Query(
		`SELECT ns, data FROM objects
		 WHERE kind = ? AND hash = ? ORDER BY ns`,
		KindMeta, MetaHash,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list workspace metas: %w", err)
	}
	defer rows.Close()
	var out []MetaRecord
	for rows.Next() {
		var rec MetaRecord
		if err := rows.Scan(&rec.NS, &rec.Data); err != nil {
			return nil, fmt.Errorf("storage: scan workspace meta: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate workspace metas: %w", err)
	}
	return out, nil
}

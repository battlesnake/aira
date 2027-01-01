package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aira/internal/domain"
	"aira/internal/gitcontext"
	"aira/internal/runner"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// covers: AR-5, AR-6, AR-7

var (
	ErrPathIntentBusy     = errors.New("E_PATH_INTENT_BUSY")
	ErrWriteConflict      = errors.New("E_WRITE_CONFLICT")
	ErrDBBusy             = errors.New("E_DB_BUSY")
	errJournalKeyConflict = errors.New("E_JOURNAL_CORRUPT: journal key conflict")
	errJournalMalformed   = errors.New("E_JOURNAL_CORRUPT: malformed journal")
)

const journalLockTimeout = 2 * time.Second

// StoreOpBodyMax is the compile-time transport ceiling for a relayed store
// operation body. It lives in store so config validation and the daemon wire
// layer share one value without an app<->daemon import cycle.
const StoreOpBodyMax int64 = 64 << 20

// Test-only fault/observation seams. Production leaves both nil.
var (
	beforeFileSync func(*os.File) error
	beforeDirSync  func(*os.File) error
)

type Options struct {
	Root         string
	CommonDir    string
	GitDir       string
	DBPath       string
	RegistryPath string
	ProjectID    string
	WorktreeID   string
	ProjectSlug  string
	Prefixes     []string
	// RequirementPrefixes registers requirement-kind ID prefixes (e.g. "AR").
	// They must be disjoint from Prefixes (ticket-kind); a prefix belongs to
	// exactly one kind.
	RequirementPrefixes []string
	// IDPrefix is the per-project namespacing prefix (AIRA-237 Task 1). When
	// set (e.g. "FEE"), every bare prefix P is registered/keyed/filenamed as the
	// composed <IDPrefix>-P (e.g. FEE-BL), and ids are stored compound
	// (FEE-BL-123). Empty = today's behaviour (prefixes used verbatim).
	IDPrefix string
	// ReviewPolicy is validated eagerly by Open. A zero policy means the
	// project has no review block and therefore defaults to tier 3.
	ReviewPolicy      ReviewPolicy
	LeaseStateDir     string
	LeaseTTLNS        uint64
	MaxReports        int
	MaxAgeDays        int
	MaxComputeEvents  int
	MaxComputeAgeDays int
	MaxQuotaSnapshots int
	Clock             Clock
}

// ScopeOptions describes one worktree view over a machine-wide DB. DB and
// registry paths deliberately do not belong here: the DB owner pins them when
// it calls OpenDB.
type ScopeOptions struct {
	Root                string
	CommonDir           string
	GitDir              string
	ProjectID           string
	WorktreeID          string
	ProjectSlug         string
	Prefixes            []string
	RequirementPrefixes []string
	// IDPrefix mirrors Options.IDPrefix for the daemon/relay scope path.
	IDPrefix          string
	ReviewPolicy      ReviewPolicy
	LeaseStateDir     string
	LeaseTTLNS        uint64
	MaxReports        int
	MaxAgeDays        int
	MaxComputeEvents  int
	MaxComputeAgeDays int
	MaxQuotaSnapshots int
	ConfigDigest      string
	Bootstrap         bool
	Clock             Clock
}

// ConfineDBPathFor returns the dedicated confine telemetry/admission SQLite path
// beside stateDBPath (`confine.db` in the same directory).
func ConfineDBPathFor(stateDBPath string) string {
	if stateDBPath == "" || stateDBPath == ":memory:" {
		return stateDBPath
	}
	return filepath.Join(filepath.Dir(stateDBPath), "confine.db")
}

const confineReadMaxOpenConns = 4

// DB owns the machine-wide coordination SQLite connection (`state.db`) and a
// lazily opened separate admission/telemetry SQLite connection (`confine.db`)
// so coordination and confine telemetry never contend on MaxOpenConns(1) or
// share secure_delete / synchronous settings. Read queries on confine.db use a
// separate mode=ro WAL pool (confineReadDB) so admission reads never serialize
// behind writers. Many Store scopes may share it; only DB.Close closes the
// connections.
type DB struct {
	db           *sql.DB
	dbPath       string
	confinePath  string
	registryPath string

	confineMu     sync.Mutex
	confineDB     *sql.DB
	confineReadDB *sql.DB

	boardMu        sync.RWMutex
	boardNow       func() time.Time
	boardRetention *BoardRetentionConfig
}

// ConfineDBPath returns the path to the dedicated confine.db owned by db.
func (db *DB) ConfineDBPath() string {
	if db == nil {
		return ""
	}
	if db.confinePath != "" {
		return db.confinePath
	}
	return ConfineDBPathFor(db.dbPath)
}

func (db *DB) getConfineDB(ctx context.Context) (*sql.DB, error) {
	if db == nil {
		return nil, errors.New("E_DAEMON_UNAVAILABLE: confine database is unavailable")
	}
	db.confineMu.Lock()
	defer db.confineMu.Unlock()
	if db.confineDB != nil {
		return db.confineDB, nil
	}
	confinePath := db.confinePath
	if confinePath == "" {
		confinePath = ConfineDBPathFor(db.dbPath)
	}
	if confinePath == "" {
		return nil, errors.New("E_DAEMON_UNAVAILABLE: confine database is unavailable")
	}
	if err := os.MkdirAll(filepath.Dir(confinePath), 0o755); err != nil {
		return nil, err
	}
	dsn := confinePath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=secure_delete(OFF)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	if err := initConfineDB(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var readConn *sql.DB
	if confinePath != ":memory:" && !strings.HasPrefix(confinePath, "file::memory:") {
		readPath := confinePath
		if absPath, absErr := filepath.Abs(confinePath); absErr == nil {
			readPath = absPath
		}
		readDSN := (&url.URL{
			Scheme:   "file",
			Path:     readPath,
			RawQuery: "mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)",
		}).String()
		rc, openErr := sql.Open("sqlite", readDSN)
		if openErr != nil {
			_ = conn.Close()
			return nil, openErr
		}
		rc.SetMaxOpenConns(confineReadMaxOpenConns)
		rc.SetMaxIdleConns(confineReadMaxOpenConns)
		if pingErr := rc.PingContext(ctx); pingErr != nil {
			_ = rc.Close()
			_ = conn.Close()
			return nil, pingErr
		}
		readConn = rc
	}
	db.confineDB = conn
	db.confineReadDB = readConn
	db.confinePath = confinePath
	return conn, nil
}

// getConfineReadDB returns the read-only WAL connection pool for confine.db
// (MaxOpenConns=4) so concurrent admission and stats queries never serialize
// behind writers on MaxOpenConns(1). Falls back to confineDB for in-memory or
// pre-wired handles.
func (db *DB) getConfineReadDB(ctx context.Context) (*sql.DB, error) {
	if db == nil {
		return nil, errors.New("E_DAEMON_UNAVAILABLE: confine database is unavailable")
	}
	db.confineMu.Lock()
	if db.confineReadDB != nil {
		conn := db.confineReadDB
		db.confineMu.Unlock()
		return conn, nil
	}
	if db.confineDB != nil {
		conn := db.confineDB
		db.confineMu.Unlock()
		return conn, nil
	}
	db.confineMu.Unlock()
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return nil, err
	}
	db.confineMu.Lock()
	readConn := db.confineReadDB
	db.confineMu.Unlock()
	if readConn != nil {
		return readConn, nil
	}
	return conn, nil
}

// Close releases the connections owned by db.
func (db *DB) Close() error {
	if db == nil {
		return nil
	}
	var errs []error
	db.confineMu.Lock()
	confineConn := db.confineDB
	confineReadConn := db.confineReadDB
	db.confineDB = nil
	db.confineReadDB = nil
	db.confineMu.Unlock()
	if confineReadConn != nil && confineReadConn != confineConn {
		if err := confineReadConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if confineConn != nil {
		if err := confineConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if db.db != nil {
		if err := db.db.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type Store struct {
	db                *sql.DB
	confineDB         *sql.DB
	sharedDB          *DB
	owner             *DB
	root              string
	commonDir         string
	auditDir          string
	dbPath            string
	registryPath      string
	projectID         string
	worktreeID        string
	projectSlug       string
	configDigest      string
	reviewPolicy      ReviewPolicy
	prefixes          map[string]string // prefix -> entity kind (ticket|requirement)
	idPrefix          string            // per-project namespacing prefix (AIRA-237 Task 1); "" = none
	leaseStateDir     string
	leaseTTLNS        uint64
	maxReports        int
	maxAgeDays        int
	maxComputeEvents  int
	maxComputeAgeDays int
	maxQuotaSnapshots int
	clock             Clock
	bootstrap         bool
	// rantOrigin is set only on the derived view WithRantOrigin returns, for a
	// rant an explicit target selector redirected into this project from
	// another one. Nil on every ordinary view, which is what makes a local
	// rant record no origin and cross-check against its own scope (AIRA-179).
	rantOrigin *RantOrigin
	// beforeMaterialise is intentionally nil in production; tests use it to
	// observe the receipt-before-file ordering at the crash boundary.
	beforeMaterialise func(Intent) error
	// beforeLeaseCommit is a test-only crash hook for the DB/token ordering
	// boundary; production leaves it nil.
	beforeLeaseCommit func() error
	// beforeCommit is a test-only seam immediately before COMMIT for proving
	// cross-handle event allocation/commit ordering. Production leaves it nil.
	beforeCommit func()
	// afterLeaseBegin is a test-only observation hook for the lease clock
	// sampling boundary; production leaves it nil.
	afterLeaseBegin func()
	// beforeReapCAS is a test-only seam between advisory expiry detection and
	// the guarded reaping transaction; production leaves it nil.
	beforeReapCAS func(string)
	// afterJournalFlushEvent is a test-only cancellation seam between
	// successfully journaled events; production leaves it nil.
	afterJournalFlushEvent func(EventKey)
	// beforeRebuildFindingReconstruct is a test-only seam for the finding
	// scan/reconstruct race boundary; production leaves it nil.
	beforeRebuildFindingReconstruct func()
	// beforeSearchIndexBuild is a test-only seam after the canonical file scan
	// and before the rant read that completes a grep's snapshot; production
	// leaves it nil.
	beforeSearchIndexBuild func()
	// traceabilitySnapshotHook is a test-only seam used to reproduce a mutation
	// during the tracked-file snapshot validation window.
	traceabilitySnapshotHook func()
	// testReportInsertHook is a test-only crash seam for proving report/result
	// atomicity. Production leaves it nil.
	testReportInsertHook func(int) error
	// findingScanHook is a test-only seam fired once per finding-file scan, used
	// to prove a gauge reads findings a single time. Production leaves it nil.
	findingScanHook func()
	// rebuildPhaseBHook is a test-only failure seam inside the atomic rebuild
	// transaction, after projection replacement and before deferred findings.
	rebuildPhaseBHook func() error
	// afterRetireResolve fires between RetireIntent's advisory selector
	// resolution and its guard transaction, so a test can prove the
	// in-transaction re-read — not the cheap pre-check — is what refuses an
	// intent that completed underneath it. Production leaves it nil.
	afterRetireResolve func(EventKey)
	// beforeRecordConflictFinding fires in reconcile immediately before the
	// E_WRITE_CONFLICT finding is written, so a test can prove the
	// finding-mutation lock is what stops a concurrent reconcile from
	// re-recording a finding a retire just deleted. Production leaves it nil.
	beforeRecordConflictFinding func()
	// afterRetireJournalCommit fires after RetireIntent's guard transaction
	// commits and before it appends the retire event to the journal, so a test
	// can crash exactly in that window. Production leaves it nil.
	afterRetireJournalCommit func() error
}

type Intent struct {
	ProjectID    string
	WorktreeID   string
	Seq          int64
	Path         string
	Kind         IntentKind
	Precondition string
	Intended     []byte
	Ticket       domain.Ticket
	Finding      domain.Finding
	AllocationID string
	Receipt      AllocationReceipt
}

type IntentKind string

const (
	IntentKindTicketFile      IntentKind = "ticket-file"
	IntentKindFindingFile     IntentKind = "finding-file"
	IntentKindRequirementFile IntentKind = "requirement-file"
)

type AllocationReceipt struct {
	ProjectID  string `json:"project_id"`
	WorktreeID string `json:"worktree_id"`
	ID         string `json:"id"`
	Path       string `json:"path"`
	Seq        int64  `json:"seq"`
	At         string `json:"at"`
	State      string `json:"state"`
	// Kind is the entity kind of the allocation. A pre-M9 receipt has no kind
	// field, which decodes to "" and is normalised to ticket on read.
	Kind string `json:"kind,omitempty"`
}

type EventKey struct {
	ProjectID string `json:"project_id"`
	Seq       int64  `json:"seq"`
}

type registryEntry struct {
	ProjectID  string `json:"project_id"`
	CommonDir  string `json:"common_dir"`
	WorktreeID string `json:"worktree_id"`
	Root       string `json:"root"`
	// Prefixes lists ticket-kind prefixes; RequirementPrefixes lists
	// requirement-kind prefixes. A pre-M9 breadcrumb has no requirement_prefixes
	// field, which decodes to nil ⇒ every recorded prefix is ticket-kind (the
	// legacy decoder). omitempty keeps old-shaped output when there are none.
	Prefixes            []string `json:"prefixes"`
	RequirementPrefixes []string `json:"requirement_prefixes,omitempty"`
	At                  string   `json:"at"`
}

// RegistryEntry is the discovery-safe public projection of a registry
// breadcrumb. At is deliberately omitted because registry discovery needs the
// recorded identity and configuration only, not append chronology.
type RegistryEntry struct {
	ProjectID           string   `json:"project_id"`
	CommonDir           string   `json:"common_dir"`
	WorktreeID          string   `json:"worktree_id"`
	Root                string   `json:"root"`
	Prefixes            []string `json:"prefixes"`
	RequirementPrefixes []string `json:"requirement_prefixes,omitempty"`
}

type eventRecord struct {
	ProjectID     string `json:"project_id"`
	Seq           int64  `json:"seq"`
	At            string `json:"at"`
	Actor         string `json:"actor"`
	Verb          string `json:"verb"`
	Target        string `json:"target"`
	PayloadDigest string `json:"payload_digest"`
}

type scannedTicket struct {
	WorktreeID string
	Root       string
	Path       string
	Ticket     domain.Ticket
	Body       string
	Digest     string
}

// Open is the in-process convenience: it opens a private DB and one scope which
// owns that DB. Daemon callers use OpenDB and NewScope separately.
func Open(ctx context.Context, opts Options) (*Store, error) {
	if opts.Root == "" || opts.CommonDir == "" || opts.DBPath == "" || opts.RegistryPath == "" || opts.ProjectID == "" || opts.WorktreeID == "" {
		return nil, errors.New("E_CONFIG_INVALID: store options are incomplete")
	}
	db, err := openDBContext(ctx, opts.DBPath, opts.RegistryPath)
	if err != nil {
		return nil, err
	}
	scopeOpts := ScopeOptions{
		Root: opts.Root, CommonDir: opts.CommonDir, GitDir: opts.GitDir,
		ProjectID: opts.ProjectID, WorktreeID: opts.WorktreeID,
		ProjectSlug: opts.ProjectSlug, Prefixes: opts.Prefixes,
		RequirementPrefixes: opts.RequirementPrefixes, IDPrefix: opts.IDPrefix, ReviewPolicy: opts.ReviewPolicy,
		LeaseStateDir: opts.LeaseStateDir, LeaseTTLNS: opts.LeaseTTLNS,
		MaxReports: opts.MaxReports, MaxAgeDays: opts.MaxAgeDays,
		MaxComputeEvents: opts.MaxComputeEvents, MaxComputeAgeDays: opts.MaxComputeAgeDays,
		MaxQuotaSnapshots: opts.MaxQuotaSnapshots, Clock: opts.Clock,
	}
	// An empty GitDir selects the unchecked path used by isolated in-process
	// callers and tests; production discovery and every daemon descriptor
	// provide GitDir and take the checked path.
	s, err := newScopeContext(ctx, db, scopeOpts, opts.GitDir != "", true)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s.owner = db
	return s, nil
}

// OpenReadOnly opens an existing state database as a query-only WAL reader.
// It deliberately performs no schema initialisation, directory creation, or
// worktree registration. The returned Store owns only this read connection.
func OpenReadOnly(dbPath string, opts ScopeOptions) (*Store, error) {
	if dbPath == "" || opts.Root == "" || opts.CommonDir == "" || opts.GitDir == "" || opts.ProjectSlug == "" {
		return nil, errors.New("E_CONFIG_INVALID: read-only store options are incomplete")
	}
	reviewPolicy, err := ValidateReviewPolicy(opts.ReviewPolicy)
	if err != nil {
		return nil, err
	}
	root, err := CanonicalPath(opts.Root)
	if err != nil {
		return nil, err
	}
	common, err := CanonicalPath(opts.CommonDir)
	if err != nil {
		return nil, err
	}
	gitDir, err := CanonicalPath(opts.GitDir)
	if err != nil {
		return nil, err
	}
	projectID, worktreeID := hashPath(common), hashPath(gitDir)
	if opts.ProjectID != "" && opts.ProjectID != projectID {
		return nil, fmt.Errorf("E_DAEMON_PROJECT_INVALID: project identity %q does not match canonical common directory", opts.ProjectID)
	}
	if opts.WorktreeID != "" && opts.WorktreeID != worktreeID {
		return nil, fmt.Errorf("E_DAEMON_PROJECT_INVALID: worktree identity %q does not match canonical git directory", opts.WorktreeID)
	}
	if err := domain.ValidateProjectSlug(opts.ProjectSlug); err != nil {
		return nil, err
	}
	dbPath, err = filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"}).String()
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	if err := conn.PingContext(context.Background()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	confinePath := ConfineDBPathFor(dbPath)
	var confineConn *sql.DB
	if _, statErr := os.Stat(confinePath); statErr == nil {
		confineDSN := (&url.URL{Scheme: "file", Path: confinePath, RawQuery: "mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)"}).String()
		if cc, openErr := sql.Open("sqlite", confineDSN); openErr == nil {
			cc.SetMaxOpenConns(confineReadMaxOpenConns)
			cc.SetMaxIdleConns(confineReadMaxOpenConns)
			if pingErr := cc.PingContext(context.Background()); pingErr == nil {
				confineConn = cc
			} else {
				_ = cc.Close()
			}
		}
	}
	owner := &DB{db: conn, confineDB: confineConn, confineReadDB: confineConn, dbPath: dbPath, confinePath: confinePath, registryPath: filepath.Join(filepath.Dir(dbPath), "registry.jsonl")}
	s := &Store{
		db: conn, confineDB: confineConn, owner: owner, root: root, commonDir: common,
		auditDir: filepath.Join(common, "aira"), dbPath: dbPath, registryPath: owner.registryPath,
		projectID: projectID, worktreeID: worktreeID, projectSlug: opts.ProjectSlug,
		configDigest: opts.ConfigDigest, reviewPolicy: reviewPolicy, prefixes: map[string]string{},
		leaseStateDir: opts.LeaseStateDir, leaseTTLNS: opts.LeaseTTLNS,
		maxReports: opts.MaxReports, maxAgeDays: opts.MaxAgeDays,
		maxComputeEvents: opts.MaxComputeEvents, maxComputeAgeDays: opts.MaxComputeAgeDays,
		maxQuotaSnapshots: opts.MaxQuotaSnapshots, clock: opts.Clock, bootstrap: opts.Bootstrap,
	}
	if s.maxReports == 0 {
		s.maxReports = 5000
	}
	if s.maxComputeEvents == 0 {
		s.maxComputeEvents = 20000
	}
	if s.maxQuotaSnapshots == 0 {
		s.maxQuotaSnapshots = 5000
	}
	if s.maxReports < 1 || s.maxAgeDays < 0 || s.maxComputeEvents < 1 || s.maxComputeAgeDays < 0 || s.maxQuotaSnapshots < 1 {
		_ = conn.Close()
		return nil, errors.New("E_CONFIG_INVALID: telemetry retention is invalid")
	}
	if s.leaseStateDir == "" {
		resolved, err := DefaultStateDir()
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		s.leaseStateDir = resolved
	}
	if s.leaseTTLNS == 0 {
		s.leaseTTLNS = defaultLeaseTTLNS
	}
	if s.clock == nil {
		s.clock = systemClock{}
	}
	if err := s.registerPrefixes(opts.IDPrefix, opts.Prefixes, opts.RequirementPrefixes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

// OpenDB opens and initialises the one machine-wide connection. It pins the DB
// and registry paths for its lifetime and retains the bounded transient-I/OERR
// retry used before the M21 split.
func OpenDB(dbPath, registryPath string) (*DB, error) {
	return openDBContext(context.Background(), dbPath, registryPath)
}

func openDBContext(ctx context.Context, dbPath, registryPath string) (*DB, error) {
	var lastErr error
	for attempt := 0; attempt < storeOpenRetries; attempt++ {
		db, err := openOnceFn(ctx, dbPath, registryPath)
		if err == nil {
			return db, nil
		}
		lastErr = err
		if !isTransientDiskIOError(err) || ctx.Err() != nil {
			return nil, err
		}
		if attempt == storeOpenRetries-1 {
			break // budget exhausted — do not back off after the final attempt.
		}
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(storeOpenBackoff):
		}
	}
	return nil, lastErr
}

// openOnceFn is the single-shot DB open primitive OpenDB retries.
var openOnceFn = openOnce

// registerOnceFn is the single-shot per-worktree registration primitive which
// NewScope retries. It is a package variable solely for typed fault injection in
// the transient-I/OERR regression test.
var registerOnceFn = func(ctx context.Context, s *Store) error { return s.Register(ctx) }

const (
	// storeOpenRetries bounds the retry budget for a transient disk I/O error.
	storeOpenRetries = 3
	// storeOpenBackoff is the pause between transient-failure retries.
	storeOpenBackoff = 50 * time.Millisecond
)

// sqliteCoder is satisfied by *modernc.org/sqlite.Error, which exposes the numeric
// SQLite result code. Classifying by code (not message text) is what keeps an
// unrelated error whose text merely contains "disk I/O error" from being retried.
type sqliteCoder interface{ Code() int }

// isTransientDiskIOError reports whether err is a SQLite disk I/O error — the
// SQLITE_IOERR family (its extended codes, e.g. SQLITE_IOERR_WRITE=778, all share
// primary code SQLITE_IOERR). That is the one class safe to retry here;
// configuration, constraint, and corruption errors are deliberately not matched.
func isTransientDiskIOError(err error) bool {
	var coder sqliteCoder
	if !errors.As(err, &coder) {
		return false
	}
	return coder.Code()&0xff == sqlite3.SQLITE_IOERR
}

func openOnce(ctx context.Context, dbPath, registryPath string) (*DB, error) {
	if dbPath == "" || registryPath == "" {
		return nil, errors.New("E_CONFIG_INVALID: DB paths are incomplete")
	}
	dbPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	registry, err := filepath.Abs(registryPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(registry), 0o755); err != nil {
		return nil, err
	}
	// secure_delete overwrites freed content so a redacted rant body/note does
	// not linger as recoverable bytes in freelist pages after the logical scrub.
	dsn := dbPath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)&_pragma=secure_delete(ON)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	db := &DB{db: conn, dbPath: dbPath, confinePath: ConfineDBPathFor(dbPath), registryPath: registry}
	if err := (&Store{db: conn}).initDB(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// NewScope creates a checked worktree view over db. Project and worktree
// identities are always recomputed from canonical paths; supplied identities
// are evidence to validate, never authority.
func NewScope(db *DB, opts ScopeOptions) (*Store, error) {
	return newScopeContext(context.Background(), db, opts, true, true)
}

// NewUnregisteredScope builds a checked view without Register side effects.
// Lifecycle durability checks use it while the daemon's project exclusion is
// active, so checking a project can never resurrect it.
func NewUnregisteredScope(db *DB, opts ScopeOptions) (*Store, error) {
	return newScopeContext(context.Background(), db, opts, true, false)
}

func newScopeContext(ctx context.Context, db *DB, opts ScopeOptions, checkIdentity, register bool) (*Store, error) {
	if db == nil || db.db == nil {
		return nil, errors.New("E_CONFIG_INVALID: DB is unavailable")
	}
	if opts.Root == "" || opts.CommonDir == "" || opts.ProjectSlug == "" || (checkIdentity && opts.GitDir == "") {
		return nil, errors.New("E_CONFIG_INVALID: scope options are incomplete")
	}
	reviewPolicy, err := ValidateReviewPolicy(opts.ReviewPolicy)
	if err != nil {
		return nil, err
	}
	root, err := CanonicalPath(opts.Root)
	if err != nil {
		return nil, err
	}
	common, err := CanonicalPath(opts.CommonDir)
	if err != nil {
		return nil, err
	}
	gitDir := opts.GitDir
	if gitDir == "" {
		gitDir = root
	}
	gitDir, err = CanonicalPath(gitDir)
	if err != nil {
		return nil, err
	}
	projectID, worktreeID := hashPath(common), hashPath(gitDir)
	if checkIdentity {
		if opts.ProjectID != "" && opts.ProjectID != projectID {
			return nil, fmt.Errorf("E_DAEMON_PROJECT_INVALID: project identity %q does not match canonical common directory", opts.ProjectID)
		}
		if opts.WorktreeID != "" && opts.WorktreeID != worktreeID {
			return nil, fmt.Errorf("E_DAEMON_PROJECT_INVALID: worktree identity %q does not match canonical git directory", opts.WorktreeID)
		}
	} else {
		projectID, worktreeID = opts.ProjectID, opts.WorktreeID
	}
	if err := domain.ValidateProjectSlug(opts.ProjectSlug); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(common, "aira", "locks"), 0o755); err != nil {
		return nil, err
	}
	if err := syncDir(common); err != nil {
		return nil, err
	}
	s := &Store{
		db: db.db, sharedDB: db, root: root, commonDir: common, auditDir: filepath.Join(common, "aira"),
		dbPath: db.dbPath, registryPath: db.registryPath, projectID: projectID,
		worktreeID: worktreeID, projectSlug: opts.ProjectSlug, configDigest: opts.ConfigDigest,
		reviewPolicy: reviewPolicy, prefixes: map[string]string{},
		leaseStateDir: opts.LeaseStateDir, leaseTTLNS: opts.LeaseTTLNS,
		maxReports: opts.MaxReports, maxAgeDays: opts.MaxAgeDays,
		maxComputeEvents: opts.MaxComputeEvents, maxComputeAgeDays: opts.MaxComputeAgeDays,
		maxQuotaSnapshots: opts.MaxQuotaSnapshots, clock: opts.Clock, bootstrap: opts.Bootstrap,
	}
	if s.maxReports == 0 {
		s.maxReports = 5000
	}
	if s.maxComputeEvents == 0 {
		s.maxComputeEvents = 20000
	}
	if s.maxQuotaSnapshots == 0 {
		s.maxQuotaSnapshots = 5000
	}
	if s.maxReports < 1 || s.maxAgeDays < 0 || s.maxComputeEvents < 1 || s.maxComputeAgeDays < 0 || s.maxQuotaSnapshots < 1 {
		return nil, errors.New("E_CONFIG_INVALID: telemetry retention is invalid")
	}
	if s.leaseStateDir == "" {
		resolved, err := DefaultStateDir()
		if err != nil {
			return nil, err
		}
		s.leaseStateDir = resolved
	}
	if s.leaseTTLNS == 0 {
		s.leaseTTLNS = defaultLeaseTTLNS
	}
	if s.clock == nil {
		s.clock = systemClock{}
	}
	if err := s.registerPrefixes(opts.IDPrefix, opts.Prefixes, opts.RequirementPrefixes); err != nil {
		return nil, err
	}
	if !register {
		return s, nil
	}
	var lastErr error
	for attempt := 0; attempt < storeOpenRetries; attempt++ {
		if err := registerOnceFn(ctx, s); err == nil {
			return s, nil
		} else {
			lastErr = err
		}
		if !isTransientDiskIOError(lastErr) || ctx.Err() != nil {
			return nil, lastErr
		}
		if attempt == storeOpenRetries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(storeOpenBackoff):
		}
	}
	return nil, lastErr
}

// CanonicalPath returns path made absolute and clean, with symlinks resolved
// through its deepest existing ancestor and any missing tail re-joined.
func CanonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	candidate := abs
	remainder := []string(nil)
	for {
		_, statErr := os.Lstat(candidate)
		if statErr == nil {
			canonical, resolveErr := filepath.EvalSymlinks(candidate)
			if resolveErr != nil {
				return "", resolveErr
			}
			for index := len(remainder) - 1; index >= 0; index-- {
				canonical = filepath.Join(canonical, remainder[index])
			}
			return filepath.Clean(canonical), nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", statErr
		}
		remainder = append(remainder, filepath.Base(candidate))
		candidate = parent
	}
}

func hashPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// CanonicalScopeIdentity returns the path-derived identity used by NewScope and
// by daemon-side descriptor validation.
func CanonicalScopeIdentity(commonDir, gitDir string) (string, string, error) {
	common, err := CanonicalPath(commonDir)
	if err != nil {
		return "", "", err
	}
	git, err := CanonicalPath(gitDir)
	if err != nil {
		return "", "", err
	}
	return hashPath(common), hashPath(git), nil
}

// Close closes only a private DB opened by Open. A Store returned by NewScope
// owns no connection, so its Close is intentionally a no-op.
func (s *Store) Close() error {
	if s == nil || s.owner == nil {
		return nil
	}
	return s.owner.Close()
}

// ProjectID returns the path-derived project identity owned by this scope.
func (s *Store) ProjectID() string { return s.projectID }

// WorktreeID returns the path-derived worktree identity owned by this scope.
func (s *Store) WorktreeID() string { return s.worktreeID }

func (s *Store) getConfineDB(ctx context.Context) (*sql.DB, error) {
	if s == nil {
		return nil, errors.New("E_DAEMON_UNAVAILABLE: confine database is unavailable")
	}
	if s.confineDB != nil {
		return s.confineDB, nil
	}
	if s.sharedDB != nil {
		return s.sharedDB.getConfineDB(ctx)
	}
	return nil, errors.New("E_DAEMON_UNAVAILABLE: confine database is unavailable")
}

func (s *Store) getConfineReadDB(ctx context.Context) (*sql.DB, error) {
	if s == nil {
		return nil, errors.New("E_DAEMON_UNAVAILABLE: confine database is unavailable")
	}
	if s.confineDB != nil {
		return s.confineDB, nil
	}
	if s.sharedDB != nil {
		return s.sharedDB.getConfineReadDB(ctx)
	}
	return nil, errors.New("E_DAEMON_UNAVAILABLE: confine database is unavailable")
}

const (
	stateSchemaVersion   = 5
	confineSchemaVersion = 7 // 7: confine_worker_runs (AIRA-449)
)

func (s *Store) initDB(ctx context.Context, ownerDB *DB) error {
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return translateDBError(err)
	}
	if version > stateSchemaVersion {
		return fmt.Errorf("E_SCHEMA_INVALID: state database schema version %d is newer than supported version %d", version, stateSchemaVersion)
	}
	if version == stateSchemaVersion {
		return nil
	}
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
			return err
		}
		if version > stateSchemaVersion {
			return fmt.Errorf("E_SCHEMA_INVALID: state database schema version %d is newer than supported version %d", version, stateSchemaVersion)
		}
		if version == stateSchemaVersion {
			return nil
		}
		if version < 2 {
			for _, statement := range stateSchemaDDL() {
				if _, err := conn.ExecContext(ctx, statement); err != nil {
					return err
				}
			}
			if err := migrateLegacyProjectCounters(ctx, conn); err != nil {
				return err
			}
			if err := migrateLegacyConfineTables(ctx, conn, ownerDB); err != nil {
				return err
			}
		}
		if version < 3 {
			if err := migrateBoardV3(ctx, conn); err != nil {
				return err
			}
		}
		if version < 4 {
			if _, err := conn.ExecContext(ctx, boardContactsDDL); err != nil {
				return err
			}
		}
		if version < 5 {
			if _, err := conn.ExecContext(ctx, boardDeliveriesDDL); err != nil {
				return err
			}
		}
		if version >= 3 && version < 5 {
			if err := rebuildBoardV5(ctx, conn); err != nil {
				return err
			}
		}
		_, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, stateSchemaVersion))
		return err
	})
}

func sqliteTableExists(ctx context.Context, conn *sql.Conn, table string) (bool, error) {
	var count int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func sqliteTableColumns(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			dfltValue  sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &primaryKey); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func migrateLegacyConfineTables(ctx context.Context, stateConn *sql.Conn, ownerDB *DB) error {
	legacyTables := []string{"confine_peak_history", "confine_runs", "confine_session_tiers"}
	var present []string
	for _, table := range legacyTables {
		exists, err := sqliteTableExists(ctx, stateConn, table)
		if err != nil {
			return err
		}
		if exists {
			present = append(present, table)
		}
	}
	if len(present) > 0 && ownerDB != nil {
		confineConn, err := ownerDB.getConfineDB(ctx)
		if err != nil {
			return err
		}
		if err := (&Store{db: confineConn}).withImmediate(ctx, func(dstConn *sql.Conn) error {
			for _, table := range present {
				if err := copyLegacyConfineTable(ctx, stateConn, dstConn, table); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, table := range legacyTables {
		if _, err := stateConn.ExecContext(ctx, `DROP TABLE IF EXISTS `+table); err != nil {
			return err
		}
	}
	return nil
}

func canonicalPeakTuple(vals []any) string {
	var b strings.Builder
	for i, v := range vals {
		if i > 0 {
			b.WriteByte('\x00')
		}
		switch x := v.(type) {
		case nil:
			b.WriteString("N:")
		case int64:
			b.WriteString("I:")
			b.WriteString(strconv.FormatInt(x, 10))
		case float64:
			b.WriteString("F:")
			b.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
		case string:
			b.WriteString("S:")
			b.WriteString(strconv.Itoa(len(x)))
			b.WriteByte(':')
			b.WriteString(x)
		case []byte:
			b.WriteString("B:")
			b.WriteString(strconv.Itoa(len(x)))
			b.WriteByte(':')
			b.Write(x)
		default:
			s := fmt.Sprint(x)
			b.WriteString("O:")
			b.WriteString(strconv.Itoa(len(s)))
			b.WriteByte(':')
			b.WriteString(s)
		}
	}
	return b.String()
}

func confinePeakColumnDefault(col string) any {
	switch col {
	case "kind":
		return "confine"
	case "command_key":
		return ""
	case "oom":
		return int64(0)
	default:
		return nil
	}
}

func loadLegacyPeakRowCounts(ctx context.Context, dstConn *sql.Conn, dstCols []string) (map[string]int, error) {
	rows, err := dstConn.QueryContext(ctx, `SELECT `+strings.Join(dstCols, ", ")+` FROM confine_peak_history`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	vals := make([]any, len(dstCols))
	ptrs := make([]any, len(dstCols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		counts[canonicalPeakTuple(vals)]++
	}
	return counts, rows.Err()
}

func copyLegacyConfineTable(ctx context.Context, srcConn, dstConn *sql.Conn, table string) error {
	srcCols, err := sqliteTableColumns(ctx, srcConn, table)
	if err != nil {
		return err
	}
	dstCols, err := sqliteTableColumns(ctx, dstConn, table)
	if err != nil {
		return err
	}
	dstSet := make(map[string]bool, len(dstCols))
	for _, col := range dstCols {
		dstSet[col] = true
	}
	var common []string
	commonIdx := make(map[string]int)
	for _, col := range srcCols {
		if dstSet[col] {
			commonIdx[col] = len(common)
			common = append(common, col)
		}
	}
	if len(common) == 0 {
		return nil
	}
	colList := strings.Join(common, ", ")
	var dstPeakCounts map[string]int
	var normPeakVals []any
	if table == "confine_peak_history" {
		dstPeakCounts, err = loadLegacyPeakRowCounts(ctx, dstConn, dstCols)
		if err != nil {
			return err
		}
		normPeakVals = make([]any, len(dstCols))
	}
	rows, err := srcConn.QueryContext(ctx, `SELECT `+colList+` FROM `+table)
	if err != nil {
		return err
	}
	defer rows.Close()

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(common)), ",")
	verb := "INSERT OR IGNORE INTO "
	if table == "confine_peak_history" {
		verb = "INSERT INTO "
	}
	stmt, err := dstConn.PrepareContext(ctx, verb+table+`(`+colList+`) VALUES(`+placeholders+`)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	vals := make([]any, len(common))
	ptrs := make([]any, len(common))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var copied, skipped int64
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if table == "confine_peak_history" {
			for i, col := range dstCols {
				if idx, ok := commonIdx[col]; ok {
					normPeakVals[i] = vals[idx]
				} else {
					normPeakVals[i] = confinePeakColumnDefault(col)
				}
			}
			k := canonicalPeakTuple(normPeakVals)
			if dstPeakCounts[k] > 0 {
				dstPeakCounts[k]--
				skipped++
				continue
			}
		}
		if _, err := stmt.ExecContext(ctx, vals...); err != nil {
			return err
		}
		copied++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if table == "confine_peak_history" {
		var srcCount int64
		if err := srcConn.QueryRowContext(ctx, `SELECT COUNT(*) FROM confine_peak_history`).Scan(&srcCount); err != nil {
			return err
		}
		if copied+skipped != srcCount {
			return fmt.Errorf("migrate confine_peak_history: accounted %d (%d copied, %d skipped) of %d rows", copied+skipped, copied, skipped, srcCount)
		}
	}
	return nil
}

func migrateLegacyProjectCounters(ctx context.Context, conn *sql.Conn) error {
	legacyCounters := []struct {
		table string
		kind  string
	}{
		{"rant_counter", "rant"},
		{"test_report_counter", "test_report"},
		{"compute_event_counter", "compute_event"},
		{"quota_snapshot_counter", "quota_snapshot"},
	}
	for _, lc := range legacyCounters {
		exists, err := sqliteTableExists(ctx, conn, lc.table)
		if err != nil {
			return err
		}
		if exists {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO project_counters(project_id, kind, next_number, next_seq)
				SELECT project_id, ?, MAX(1, next_number), MAX(1, next_seq) FROM `+lc.table+` WHERE 1
				ON CONFLICT(project_id, kind) DO UPDATE SET
					next_number = MAX(project_counters.next_number, excluded.next_number),
					next_seq    = MAX(project_counters.next_seq, excluded.next_seq)`, lc.kind); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS `+lc.table); err != nil {
				return err
			}
		}
	}
	entitySeeds := []struct {
		table  string
		kind   string
		seqCol string
	}{
		{"rants", "rant", "seq"},
		{"test_reports", "test_report", "at_seq"},
		{"compute_events", "compute_event", "at_seq"},
		{"quota_snapshots", "quota_snapshot", "at_seq"},
	}
	for _, seed := range entitySeeds {
		if err := seedProjectCounterFromEntity(ctx, conn, seed.table, seed.kind, seed.seqCol); err != nil {
			return err
		}
	}
	return nil
}

func seedProjectCounterFromEntity(ctx context.Context, conn *sql.Conn, table, kind, seqCol string) error {
	rows, err := conn.QueryContext(ctx, `SELECT project_id, id, `+seqCol+` FROM `+table)
	if err != nil {
		return err
	}
	type highWater struct {
		maxNum int64
		maxSeq int64
	}
	perProject := map[string]highWater{}
	for rows.Next() {
		var projectID, id string
		var seq int64
		if err := rows.Scan(&projectID, &id, &seq); err != nil {
			_ = rows.Close()
			return err
		}
		hw := perProject[projectID]
		if seq > hw.maxSeq {
			hw.maxSeq = seq
		}
		if idx := strings.LastIndexByte(id, '-'); idx >= 0 {
			if num, parseErr := strconv.ParseInt(id[idx+1:], 10, 64); parseErr == nil && num > hw.maxNum {
				hw.maxNum = num
			}
		}
		perProject[projectID] = hw
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for projectID, hw := range perProject {
		nextNum := max(int64(1), hw.maxNum+1)
		nextSeq := max(int64(1), hw.maxSeq+1)
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO project_counters(project_id, kind, next_number, next_seq) VALUES(?, ?, ?, ?)
			ON CONFLICT(project_id, kind) DO UPDATE SET
				next_number = MAX(project_counters.next_number, excluded.next_number),
				next_seq    = MAX(project_counters.next_seq, excluded.next_seq)`, projectID, kind, nextNum, nextSeq); err != nil {
			return err
		}
	}
	return nil
}

func initConfineDB(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return translateDBError(err)
	}
	if version == confineSchemaVersion {
		return nil
	}
	return (&Store{db: db}).withImmediate(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
			return err
		}
		if version == confineSchemaVersion {
			return nil
		}
		if version < 4 {
			if err := rebuildConfineSessionTiers(ctx, conn); err != nil {
				return fmt.Errorf("rebuild confine_session_tiers for schema version 4: %w", err)
			}
		}
		if version < 5 {
			if err := addConfineColumns(ctx, conn, "confine_runs", "repo_name TEXT", "session_name TEXT"); err != nil {
				return fmt.Errorf("add the confine_runs name columns for schema version 5: %w", err)
			}
		}
		if version < 6 {
			if err := addConfineColumns(ctx, conn, "confine_admit_observations", grantColumns...); err != nil {
				return fmt.Errorf("add the grant columns for schema version 6: %w", err)
			}
			if err := addConfineColumns(ctx, conn, "confine_memory_samples", sampleColumns...); err != nil {
				return fmt.Errorf("add the sample columns for schema version 6: %w", err)
			}
		}
		for _, statement := range confineSchemaDDL() {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		_, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, confineSchemaVersion))
		return err
	})
}

// rebuildConfineSessionTiers gives an existing tier table the CHECK of the
// current tier list (AIRA-434: SQLite cannot alter a CHECK), every row copied as
// stored: a mark keeps its name and so its meaning. It runs again after an older
// binary has set the version back, and does nothing on a new database, whose
// table the create list makes. A row the CHECK refuses fails the whole step and
// leaves the database as it was.
func rebuildConfineSessionTiers(ctx context.Context, conn *sql.Conn) error {
	exists, err := sqliteTableExists(ctx, conn, "confine_session_tiers")
	if err != nil || !exists {
		return err
	}
	for _, statement := range []string{
		`ALTER TABLE confine_session_tiers RENAME TO confine_session_tiers_old`,
		confineSessionTiersDDL(),
		`INSERT INTO confine_session_tiers(owner, tier) SELECT owner, tier FROM confine_session_tiers_old`,
		`DROP TABLE confine_session_tiers_old`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// What the Statistics view needs recorded (AIRA-442). NULL is not recorded.
var (
	grantColumns  = []string{"tier TEXT", "job_priority TEXT", "pushed INTEGER", "lane INTEGER"}
	sampleColumns = []string{"slice_cap_bytes INTEGER", "slice_cpu_usage_usec INTEGER", "cpu_pressure_some_avg10 REAL", "vram_reserved_bytes INTEGER", "vram_free_bytes INTEGER"}
)

// addConfineColumns gives an existing table the nullable columns ("name TYPE") it
// lacks, so it can run again after an older binary has set the version back. A
// table that does not exist is left to the create list.
func addConfineColumns(ctx context.Context, conn *sql.Conn, table string, definitions ...string) error {
	columns, err := sqliteTableColumns(ctx, conn, table)
	if err != nil || len(columns) == 0 {
		return err
	}
	for _, definition := range definitions {
		name, _, _ := strings.Cut(definition, " ")
		if slices.Contains(columns, name) {
			continue
		}
		if _, err := conn.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+definition); err != nil {
			return err
		}
	}
	return nil
}

func confineSessionTiersDDL() string {
	return `CREATE TABLE IF NOT EXISTS confine_session_tiers (
            owner TEXT PRIMARY KEY, tier TEXT NOT NULL CHECK (tier IN ('` + strings.Join(runner.MarkedSessionTierNames(), "','") + `'))
        )`
}

func stateSchemaDDL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS projects (
            project_id TEXT PRIMARY KEY, slug TEXT NOT NULL, common_dir TEXT NOT NULL,
            config_digest TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL
        )`,
		`CREATE TABLE IF NOT EXISTS worktrees (
            project_id TEXT NOT NULL, worktree_id TEXT NOT NULL, root TEXT NOT NULL,
            active INTEGER NOT NULL DEFAULT 1, updated_at TEXT NOT NULL,
            PRIMARY KEY(project_id, worktree_id),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS prefix_ownership (
            prefix TEXT PRIMARY KEY, project_id TEXT NOT NULL, registered_seq INTEGER NOT NULL,
            kind TEXT NOT NULL DEFAULT 'ticket',
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS event_counters (
            project_id TEXT PRIMARY KEY, next_seq INTEGER NOT NULL,
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS id_counters (
            project_id TEXT NOT NULL, prefix TEXT NOT NULL, next_number INTEGER NOT NULL,
            PRIMARY KEY(project_id, prefix),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS allocations (
            project_id TEXT NOT NULL, prefix TEXT NOT NULL, number INTEGER NOT NULL,
            worktree_id TEXT NOT NULL, state TEXT NOT NULL, path TEXT NOT NULL,
            seq INTEGER NOT NULL, kind TEXT NOT NULL DEFAULT 'ticket', suffix TEXT NOT NULL,
            PRIMARY KEY(project_id, prefix, number, suffix),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS outbox (
            project_id TEXT NOT NULL, seq INTEGER NOT NULL, worktree_id TEXT NOT NULL,
            path TEXT NOT NULL, verb TEXT NOT NULL, precondition_digest TEXT NOT NULL,
            intended_digest TEXT NOT NULL, intended_bytes BLOB, materialised INTEGER NOT NULL DEFAULT 0,
            journaled INTEGER NOT NULL DEFAULT 0, allocation_id TEXT NOT NULL DEFAULT '',
            kind TEXT NOT NULL DEFAULT 'ticket-file',
            PRIMARY KEY(project_id, seq),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE UNIQUE INDEX IF NOT EXISTS unresolved_path_intent
            ON outbox(project_id, worktree_id, path)
            WHERE materialised = 0`,
		`CREATE TABLE IF NOT EXISTS events (
            project_id TEXT NOT NULL, seq INTEGER NOT NULL, at_wall TEXT NOT NULL,
            actor TEXT NOT NULL, verb TEXT NOT NULL, target TEXT NOT NULL,
            payload_digest TEXT NOT NULL, journaled INTEGER NOT NULL DEFAULT 0,
            PRIMARY KEY(project_id, seq),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS tickets (
            project_id TEXT NOT NULL, worktree_id TEXT NOT NULL, id TEXT NOT NULL,
            path TEXT NOT NULL, digest TEXT NOT NULL, status TEXT NOT NULL, hold INTEGER NOT NULL,
            title TEXT NOT NULL, kind TEXT NOT NULL, severity TEXT NOT NULL,
            PRIMARY KEY(project_id, worktree_id, id),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS requirements (
            project_id TEXT NOT NULL, worktree_id TEXT NOT NULL, id TEXT NOT NULL,
            path TEXT NOT NULL, digest TEXT NOT NULL, status TEXT NOT NULL, text TEXT NOT NULL DEFAULT '',
            PRIMARY KEY(project_id, worktree_id, id),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS relations (
            project_id TEXT NOT NULL, worktree_id TEXT NOT NULL, kind TEXT NOT NULL,
            from_id TEXT NOT NULL, to_id TEXT NOT NULL, canonical_file TEXT NOT NULL,
            PRIMARY KEY(project_id, worktree_id, kind, from_id, to_id),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE INDEX IF NOT EXISTS relations_from ON relations(project_id, worktree_id, from_id)`,
		`CREATE INDEX IF NOT EXISTS relations_to ON relations(project_id, worktree_id, to_id)`,
		`CREATE TABLE IF NOT EXISTS findings (
            project_id TEXT NOT NULL, worktree_id TEXT NOT NULL DEFAULT '', finding_key TEXT NOT NULL,
            subtype TEXT NOT NULL DEFAULT 'reconciliation', code TEXT NOT NULL DEFAULT '',
            subject TEXT NOT NULL DEFAULT '', details TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
            ticket_id TEXT NOT NULL DEFAULT '', category TEXT NOT NULL DEFAULT '', severity TEXT NOT NULL DEFAULT '',
            verdict TEXT NOT NULL DEFAULT '', disposition TEXT NOT NULL DEFAULT 'open', source TEXT NOT NULL DEFAULT '',
            file TEXT NOT NULL DEFAULT '', line INTEGER NOT NULL DEFAULT 0, requirement_id TEXT NOT NULL DEFAULT '',
            waiver_reason TEXT NOT NULL DEFAULT '', waiver_actor TEXT NOT NULL DEFAULT '', canonical_file TEXT NOT NULL DEFAULT '',
            message TEXT NOT NULL DEFAULT '',
            PRIMARY KEY(project_id, worktree_id, finding_key),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS leases (
            project_id TEXT NOT NULL, ticket_id TEXT NOT NULL, state TEXT NOT NULL,
            generation INTEGER NOT NULL, holder_token_hash TEXT, boot_id TEXT,
            last_heartbeat_mono_ns INTEGER, ttl_ns INTEGER, actor TEXT, worktree_id TEXT,
            PRIMARY KEY(project_id, ticket_id),
            CHECK (state IN ('free', 'held')),
            CHECK ((state = 'free' AND generation >= 0 AND holder_token_hash IS NULL AND boot_id IS NULL AND
                    last_heartbeat_mono_ns IS NULL AND ttl_ns IS NULL AND actor IS NULL AND worktree_id IS NULL)
                OR (state = 'held' AND generation >= 1 AND holder_token_hash IS NOT NULL AND length(holder_token_hash) = 43 AND
                    boot_id IS NOT NULL AND length(trim(boot_id)) > 0 AND
                    last_heartbeat_mono_ns IS NOT NULL AND last_heartbeat_mono_ns >= 0 AND
                    ttl_ns IS NOT NULL AND ttl_ns > 0 AND actor IS NOT NULL AND length(trim(actor)) > 0 AND
                    worktree_id IS NOT NULL AND length(trim(worktree_id)) > 0)),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS area_hints (
            project_id TEXT NOT NULL, ticket_id TEXT NOT NULL, worktree_id TEXT NOT NULL,
            generation INTEGER NOT NULL DEFAULT 0, glob TEXT NOT NULL,
            PRIMARY KEY(project_id, ticket_id, worktree_id, glob),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS worktree_bindings (
            project_id TEXT NOT NULL, worktree_id TEXT NOT NULL, ticket_id TEXT NOT NULL,
            branch TEXT NOT NULL DEFAULT '', base_ref TEXT NOT NULL DEFAULT '',
            base_commit TEXT NOT NULL DEFAULT '', owner TEXT NOT NULL DEFAULT '',
            owner_attested INTEGER NOT NULL DEFAULT 0, registered_at TEXT NOT NULL,
            PRIMARY KEY(project_id, worktree_id, ticket_id),
            CHECK (length(trim(ticket_id)) > 0),
            CHECK (owner_attested IN (0, 1)),
            CHECK (owner_attested = 0 OR length(trim(owner)) > 0),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS project_counters (
            project_id TEXT NOT NULL, kind TEXT NOT NULL,
            next_number INTEGER NOT NULL CHECK(next_number >= 1),
            next_seq INTEGER NOT NULL CHECK(next_seq >= 1),
            PRIMARY KEY(project_id, kind),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS rants (
            project_id TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL,
            severity TEXT NOT NULL DEFAULT '' CHECK(severity IN ('','papercut','annoyance','blocker')),
            idempotency_key TEXT, actor TEXT NOT NULL, session TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
            observed_at TEXT NOT NULL DEFAULT '', received_at TEXT NOT NULL, resolver_version TEXT NOT NULL DEFAULT '',
            seq INTEGER NOT NULL CHECK(seq >= 1), redacted INTEGER NOT NULL DEFAULT 0 CHECK(redacted IN (0,1)),
            origin_project_id TEXT NOT NULL DEFAULT '',
            PRIMARY KEY(project_id,id), UNIQUE(project_id,seq), UNIQUE(project_id,idempotency_key),
            CHECK(length(CAST(body AS BLOB)) BETWEEN 1 AND 8192), CHECK(instr(body,char(0)) = 0),
            CHECK(idempotency_key IS NULL OR (length(CAST(idempotency_key AS BLOB)) BETWEEN 1 AND 256 AND instr(idempotency_key,char(0)) = 0)),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS rant_tags (
            project_id TEXT NOT NULL, rant_id TEXT NOT NULL, tag TEXT NOT NULL,
            PRIMARY KEY(project_id,rant_id,tag),
            CHECK(length(CAST(tag AS BLOB)) BETWEEN 1 AND 64), CHECK(instr(tag,char(0)) = 0),
            FOREIGN KEY(project_id,rant_id) REFERENCES rants(project_id,id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS rant_git_context (
            project_id TEXT NOT NULL, rant_id TEXT NOT NULL, field TEXT NOT NULL,
            value TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
            PRIMARY KEY(project_id,rant_id,field),
            CHECK(field IN ('repo_root','worktree_path','worktree_id','head_hash','head_ref','remote_url')),
            CHECK(status IN ('value','none','unevaluated','mismatch')),
            CHECK((status IN ('value','mismatch') AND length(value)>0) OR (status IN ('none','unevaluated') AND value='')),
            FOREIGN KEY(project_id,rant_id) REFERENCES rants(project_id,id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS rant_context_refs (
            project_id TEXT NOT NULL, rant_id TEXT NOT NULL, kind TEXT NOT NULL, ref_id TEXT NOT NULL,
            PRIMARY KEY(project_id,rant_id,kind,ref_id), CHECK(kind IN ('ticket','finding')),
            CHECK(length(ref_id)>0), CHECK(instr(ref_id,char(0)) = 0),
            FOREIGN KEY(project_id,rant_id) REFERENCES rants(project_id,id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS rant_reviews (
            project_id TEXT NOT NULL, review_id INTEGER PRIMARY KEY AUTOINCREMENT, rant_id TEXT NOT NULL,
            reviewer TEXT NOT NULL, at TEXT NOT NULL, note TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT '',
            resolved_kind TEXT, resolved_id TEXT,
            CHECK(length(reviewer)>0), CHECK(length(at)>0),
            CHECK(outcome IN ('','actioned','planned','duplicate','wont-fix','needs-evidence')),
            CHECK((resolved_kind IS NULL AND resolved_id IS NULL) OR
                  (resolved_kind IN ('ticket','finding') AND resolved_id IS NOT NULL AND length(resolved_id)>0)),
            CHECK(length(CAST(note AS BLOB)) <= 8192), CHECK(instr(note,char(0)) = 0),
            FOREIGN KEY(project_id,rant_id) REFERENCES rants(project_id,id) ON DELETE CASCADE
        )`,
		`CREATE TRIGGER IF NOT EXISTS rant_reviews_no_delete BEFORE DELETE ON rant_reviews
         BEGIN SELECT RAISE(ABORT,'rant reviews are append-only'); END`,
		`DROP TRIGGER IF EXISTS rant_reviews_no_update`,
		rantReviewNoUpdateTriggerDDL,
		`CREATE TABLE IF NOT EXISTS test_reports (
            project_id TEXT NOT NULL, id TEXT NOT NULL, ticket_id TEXT NOT NULL DEFAULT '',
            phase TEXT NOT NULL DEFAULT '', "commit" TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '',
            worktree_id TEXT NOT NULL DEFAULT '', agent TEXT NOT NULL DEFAULT '', session TEXT NOT NULL DEFAULT '',
            at TEXT NOT NULL, run_ref TEXT NOT NULL DEFAULT '', suite_id TEXT NOT NULL DEFAULT '',
            runner TEXT NOT NULL DEFAULT '', config TEXT NOT NULL DEFAULT '', env_digest TEXT NOT NULL DEFAULT '',
            shard TEXT NOT NULL, retry_index INTEGER NOT NULL DEFAULT 0, parser_complete INTEGER NOT NULL,
            coverage_pct REAL, lines_covered INTEGER, lines_total INTEGER, format TEXT NOT NULL,
            source_digest TEXT NOT NULL, at_seq INTEGER NOT NULL, pinned INTEGER NOT NULL DEFAULT 0,
            PRIMARY KEY(project_id, id),
            UNIQUE(project_id, source_digest, format, "commit", suite_id, config, env_digest, shard, retry_index),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS test_report_results (
            project_id TEXT NOT NULL, report_id TEXT NOT NULL, name TEXT NOT NULL,
            outcome TEXT NOT NULL, duration_ns INTEGER, message TEXT NOT NULL DEFAULT '',
            PRIMARY KEY(project_id, report_id, name),
            FOREIGN KEY(project_id, report_id) REFERENCES test_reports(project_id, id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS compute_events (
            project_id TEXT NOT NULL, id TEXT NOT NULL, ticket_id TEXT NOT NULL DEFAULT '',
            phase TEXT NOT NULL DEFAULT '', model TEXT NOT NULL, provider TEXT NOT NULL,
            at TEXT NOT NULL, session TEXT NOT NULL DEFAULT '', agent TEXT NOT NULL DEFAULT '',
            source TEXT NOT NULL, fresh_input INTEGER, cache_read INTEGER, cache_write INTEGER,
            output INTEGER, reasoning INTEGER, reported_total INTEGER, cost_usd REAL,
            conservation TEXT NOT NULL, reasoning_subset INTEGER NOT NULL DEFAULT 0,
            wall_ms INTEGER, cpu_user INTEGER, cpu_sys INTEGER, peak_rss INTEGER,
            head_hash TEXT NOT NULL DEFAULT '', head_hash_status TEXT NOT NULL DEFAULT 'unevaluated',
            head_ref TEXT NOT NULL DEFAULT '', head_ref_status TEXT NOT NULL DEFAULT 'unevaluated',
            worktree_id TEXT NOT NULL DEFAULT '', worktree_id_status TEXT NOT NULL DEFAULT 'unevaluated',
            at_seq INTEGER NOT NULL,
            turn_id TEXT NOT NULL DEFAULT '',
            ticket_status TEXT CHECK(ticket_status IS NULL OR ticket_status IN ('lease-held','none','unevaluated','declared')),
            PRIMARY KEY(project_id, id),
            CHECK(head_hash_status IN ('value','none','unevaluated','mismatch')),
            CHECK(head_ref_status IN ('value','none','unevaluated','mismatch')),
            CHECK(worktree_id_status IN ('value','none','unevaluated','mismatch')),
            CHECK((head_hash_status IN ('value','mismatch') AND length(head_hash)>0) OR (head_hash_status IN ('none','unevaluated') AND head_hash='')),
            CHECK((head_ref_status IN ('value','mismatch') AND length(head_ref)>0) OR (head_ref_status IN ('none','unevaluated') AND head_ref='')),
            CHECK((worktree_id_status IN ('value','mismatch') AND length(worktree_id)>0) OR (worktree_id_status IN ('none','unevaluated') AND worktree_id='')),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE UNIQUE INDEX IF NOT EXISTS compute_events_turn_key ON compute_events(project_id, source, session, agent, turn_id) WHERE turn_id <> ''`,
		`CREATE INDEX IF NOT EXISTS compute_events_mod_seq ON compute_events(project_id, at_seq) WHERE ` + computePartitions[0],
		`CREATE INDEX IF NOT EXISTS compute_events_other_seq ON compute_events(project_id, at_seq) WHERE ` + computePartitions[1],
		`CREATE TABLE IF NOT EXISTS quota_snapshots (
            project_id TEXT NOT NULL, id TEXT NOT NULL, provider TEXT NOT NULL, at TEXT NOT NULL,
            window TEXT NOT NULL DEFAULT '', used INTEGER, limit_value INTEGER, remaining INTEGER,
            reset_at TEXT NOT NULL DEFAULT '', source TEXT NOT NULL, at_seq INTEGER NOT NULL,
            PRIMARY KEY(project_id, id),
            FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
        )`,
		`CREATE TABLE IF NOT EXISTS ejections (
            project_id TEXT PRIMARY KEY, ejected_at TEXT NOT NULL
        )`,
	}
}

func confineSchemaDDL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS confine_peak_history (
            signature TEXT NOT NULL, peak_rss INTEGER, oom INTEGER NOT NULL, at TEXT NOT NULL,
            kind TEXT NOT NULL DEFAULT 'confine', budget INTEGER, budget_basis TEXT,
            wall_ms INTEGER, wait_ms INTEGER, started_at_ms INTEGER, repo TEXT,
            anon_peak INTEGER, cpu_us INTEGER, command_key TEXT NOT NULL DEFAULT '',
            CHECK(length(signature)>0), CHECK(peak_rss IS NULL OR peak_rss>0), CHECK(oom IN (0,1)),
            CHECK(length(kind)>0), CHECK(budget IS NULL OR budget>0)
        )`,
		`CREATE INDEX IF NOT EXISTS confine_peak_history_subject_repo
            ON confine_peak_history(kind, COALESCE(repo, ''), signature, at DESC)`,
		`CREATE INDEX IF NOT EXISTS confine_peak_history_cmd_key
            ON confine_peak_history(kind, COALESCE(repo, ''), command_key, at DESC)
            WHERE command_key <> ''`,
		`CREATE INDEX IF NOT EXISTS confine_peak_history_at
            ON confine_peak_history(at)`,
		`CREATE TABLE IF NOT EXISTS confine_runs (
            scope_id TEXT PRIMARY KEY,
            parent_scope_id TEXT NOT NULL DEFAULT '',
            owner TEXT NOT NULL DEFAULT '',
            repo TEXT NOT NULL DEFAULT 'none',
            worktree_id TEXT NOT NULL DEFAULT '',
            ticket_id TEXT NOT NULL DEFAULT '',
            phase TEXT NOT NULL DEFAULT '',
            label TEXT NOT NULL DEFAULT '',
            command_key TEXT NOT NULL DEFAULT '',
            argv_preview TEXT NOT NULL DEFAULT '',
            enqueued_at_ms INTEGER NOT NULL,
            started_at_ms INTEGER NOT NULL DEFAULT 0,
            ended_at_ms INTEGER NOT NULL,
            wait_ms INTEGER NOT NULL DEFAULT 0,
            wall_ms INTEGER NOT NULL DEFAULT 0,
            admit_outcome TEXT NOT NULL,
            wait_reason TEXT NOT NULL DEFAULT '',
            containment TEXT NOT NULL,
            scope_integrity TEXT NOT NULL DEFAULT '',
            exit_code INTEGER NOT NULL,
            oom_killed INTEGER NOT NULL DEFAULT 0,
            timed_out INTEGER NOT NULL DEFAULT 0,
            terminated_by TEXT NOT NULL DEFAULT '',
            booked_bytes INTEGER NOT NULL DEFAULT 0,
            cap_bytes INTEGER NOT NULL DEFAULT 0,
            cpu_reserved INTEGER NOT NULL DEFAULT 0,
            reserve_basis TEXT NOT NULL DEFAULT '',
            anon_peak_bytes INTEGER,
            cgroup_peak_bytes INTEGER,
            cpu_user_us INTEGER,
            cpu_sys_us INTEGER,
            rusage_maxrss_bytes INTEGER,
            repo_name TEXT,
            session_name TEXT
        )`,
		`CREATE INDEX IF NOT EXISTS idx_confine_runs_ended
            ON confine_runs(ended_at_ms DESC, scope_id DESC)`,
		`CREATE INDEX IF NOT EXISTS confine_runs_repo_cmd_ended
            ON confine_runs(repo, command_key, ended_at_ms DESC)`,
		`CREATE INDEX IF NOT EXISTS confine_runs_owner_ended
            ON confine_runs(owner, ended_at_ms DESC)`,
		`CREATE INDEX IF NOT EXISTS confine_runs_session_name
            ON confine_runs(owner, ended_at_ms DESC) WHERE session_name IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS confine_runs_repo_name
            ON confine_runs(repo, ended_at_ms DESC) WHERE repo_name IS NOT NULL`,
		confineSessionTiersDDL(),
		// AIRA-413. A NULL measurement is unevaluated, never zero.
		`CREATE TABLE IF NOT EXISTS confine_admit_observations (
            id INTEGER PRIMARY KEY,
            decided_at_ms INTEGER NOT NULL,
            measured_at_ms INTEGER NOT NULL,
            waiter_seq INTEGER NOT NULL,
            scope_id TEXT NOT NULL,
            is_worker INTEGER NOT NULL,
            decision TEXT NOT NULL CHECK (decision IN ('granted','queued')),
            reason TEXT NOT NULL,
            waited_ms INTEGER NOT NULL,
            booked_bytes INTEGER NOT NULL,
            cap_bytes INTEGER NOT NULL,
            booked_cpu INTEGER NOT NULL,
            slice_anon_bytes INTEGER,
            slice_limit_bytes INTEGER,
            mem_available_bytes INTEGER,
            swap_used_bytes INTEGER,
            predicted_bytes INTEGER,
            predicted_basis TEXT NOT NULL,
            recent_predicted_bytes INTEGER,
            slice_verdict TEXT NOT NULL CHECK (slice_verdict IN ('fits','refuses','unevaluated')),
            free_verdict TEXT NOT NULL CHECK (free_verdict IN ('fits','refuses','unevaluated')),
            worker_leases INTEGER NOT NULL,
            worker_booked_bytes INTEGER NOT NULL,
            worker_booked_cpu INTEGER NOT NULL,
            all_leases INTEGER NOT NULL,
            all_booked_bytes INTEGER NOT NULL,
            all_booked_cpu INTEGER NOT NULL,
            ` + strings.Join(grantColumns, ", ") + `
        )`,
		`CREATE INDEX IF NOT EXISTS confine_admit_observations_at
            ON confine_admit_observations(decided_at_ms)`,
		`CREATE TABLE IF NOT EXISTS confine_memory_samples (
            at_ms INTEGER PRIMARY KEY,
            mem_available_bytes INTEGER,
            mem_total_bytes INTEGER,
            swap_used_bytes INTEGER,
            slice_anon_bytes INTEGER,
            slice_file_bytes INTEGER,
            outside_anon TEXT,
            leases INTEGER NOT NULL,
            booked_bytes INTEGER NOT NULL,
            cpu_booked INTEGER NOT NULL,
            cpu_total INTEGER NOT NULL,
            queued INTEGER NOT NULL,
            lost_observations INTEGER NOT NULL,
            ` + strings.Join(sampleColumns, ", ") + `
        )`,
		// AIRA-449. One row per ended suite-worker lease; NULL is unevaluated.
		`CREATE TABLE IF NOT EXISTS confine_worker_runs (
            scope_id TEXT PRIMARY KEY,
            parent_scope_id TEXT NOT NULL,
            ended_at_ms INTEGER NOT NULL,
            wall_ms INTEGER,
            booked_cpu INTEGER NOT NULL,
            cpu_usec INTEGER,
            CHECK(wall_ms IS NULL OR wall_ms >= 0), CHECK(cpu_usec IS NULL OR cpu_usec >= 0)
        )`,
		`CREATE INDEX IF NOT EXISTS confine_worker_runs_parent
            ON confine_worker_runs(parent_scope_id)`,
		`CREATE INDEX IF NOT EXISTS confine_worker_runs_ended
            ON confine_worker_runs(ended_at_ms)`,
		// AIRA-418. Counts only: no argument, path, ticket text or session id.
		`CREATE TABLE IF NOT EXISTS verb_use (
            day TEXT NOT NULL, verb TEXT NOT NULL, face TEXT NOT NULL,
            harness TEXT NOT NULL, count INTEGER NOT NULL,
            PRIMARY KEY (day, verb, face, harness)
        ) WITHOUT ROWID`,
	}
}

func nextCounterNumbers(ctx context.Context, conn *sql.Conn, project, kind, corrupt string) (int64, int64, error) {
	var number, sequence int64
	err := conn.QueryRowContext(ctx, `SELECT next_number,next_seq FROM project_counters WHERE project_id=? AND kind=?`, project, kind).Scan(&number, &sequence)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := conn.ExecContext(ctx, `INSERT INTO project_counters(project_id,kind,next_number,next_seq) VALUES(?,?,?,?)`, project, kind, 2, 2); err != nil {
			return 0, 0, err
		}
		return 1, 1, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if number < 1 || sequence < 1 {
		return 0, 0, errors.New(corrupt)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE project_counters SET next_number=?,next_seq=? WHERE project_id=? AND kind=?`, number+1, sequence+1, project, kind); err != nil {
		return 0, 0, err
	}
	return number, sequence, nil
}

// rantReviewNoUpdateTriggerDDL is the current append-only trigger with the one
// narrow redaction exception: redaction may scrub a review's free-text note to
// the '[redacted]' sentinel (domain.RedactedRantBody), leaving every other
// column identical. Any other update still aborts.
const rantReviewNoUpdateTriggerDDL = `CREATE TRIGGER rant_reviews_no_update BEFORE UPDATE ON rant_reviews
		 WHEN NEW.review_id IS NOT OLD.review_id OR NEW.project_id IS NOT OLD.project_id
		   OR NEW.rant_id IS NOT OLD.rant_id OR NEW.reviewer IS NOT OLD.reviewer
		   OR NEW.at IS NOT OLD.at OR NEW.outcome IS NOT OLD.outcome
		   OR NEW.resolved_kind IS NOT OLD.resolved_kind OR NEW.resolved_id IS NOT OLD.resolved_id
		   OR NEW.note <> '[redacted]'
		 BEGIN SELECT RAISE(ABORT,'rant reviews are append-only'); END`

// Register refreshes this project/worktree registration and validates global
// prefix ownership. NewScope already calls it once while constructing a scope.
func (s *Store) Register(ctx context.Context) error {
	if s.bootstrap {
		return s.RegisterBootstrap(ctx)
	}
	var ejected int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM ejections WHERE project_id=?`, s.projectID).Scan(&ejected)
	if err == nil {
		return fmt.Errorf("E_NOT_ADOPTED: project %s was ejected; run aira init to re-adopt", s.projectID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return translateDBError(err)
	}
	// AIRA-301: ownership of the repository's shared audit log is decided
	// before this registration writes anything, so a refused state (another
	// state's marker, an unreadable marker, the loser of a concurrent claim)
	// leaves no breadcrumb and no rows.
	ownership, err := s.decideRegistrationOwnership(ctx)
	if err != nil {
		return err
	}
	entry := registryEntry{
		ProjectID: s.projectID, CommonDir: s.commonDir, WorktreeID: s.worktreeID,
		Root: s.root, Prefixes: s.prefixesByKind(kindTicket), RequirementPrefixes: s.prefixesByKind(kindRequirement),
		At: time.Now().UTC().Format(time.RFC3339Nano),
	}
	// The breadcrumb is written before the DB transaction. A stale breadcrumb is
	// recoverable evidence; a DB row without a breadcrumb is not recoverable after DB loss.
	if err := appendJSONLine(s.registryPath, entry, s.registryPath+".lock"); err != nil {
		return err
	}
	return s.registerDB(ctx, false, ownership)
}

// RegisterBootstrap is the only registration path allowed to clear an eject
// tombstone. It is called by explicit init after any adoption rebuild has
// succeeded; ordinary discovery and verbs always use Register.
func (s *Store) RegisterBootstrap(ctx context.Context) error {
	ownership, err := s.decideRegistrationOwnership(ctx)
	if err != nil {
		return err
	}
	entry := registryEntry{
		ProjectID: s.projectID, CommonDir: s.commonDir, WorktreeID: s.worktreeID,
		Root: s.root, Prefixes: s.prefixesByKind(kindTicket), RequirementPrefixes: s.prefixesByKind(kindRequirement),
		At: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := appendJSONLine(s.registryPath, entry, s.registryPath+".lock"); err != nil {
		return err
	}
	if err := s.registerDB(ctx, true, ownership); err != nil {
		if trimErr := TrimRegistryProject(s.registryPath, s.projectID); trimErr != nil {
			return fmt.Errorf("%w; bootstrap registry rollback failed: %v", err, trimErr)
		}
		return err
	}
	return nil
}

func (s *Store) registerDB(ctx context.Context, bootstrap bool, ownership registrationOwnership) error {
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if bootstrap {
			if _, err := conn.ExecContext(ctx, `DELETE FROM ejections WHERE project_id=?`, s.projectID); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO projects(project_id, slug, common_dir, config_digest, created_at)
			VALUES(?, ?, ?, ?, ?) ON CONFLICT(project_id) DO UPDATE SET slug=excluded.slug, common_dir=excluded.common_dir, config_digest=excluded.config_digest`,
			s.projectID, s.projectSlug, s.commonDir, s.configDigest, now); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO worktrees(project_id, worktree_id, root, active, updated_at)
            VALUES(?, ?, ?, 1, ?) ON CONFLICT(project_id, worktree_id) DO UPDATE SET root=excluded.root, active=1, updated_at=excluded.updated_at`,
			s.projectID, s.worktreeID, s.root, now); err != nil {
			return err
		}
		for prefix, kind := range s.prefixes {
			var owner, ownerKind string
			err := conn.QueryRowContext(ctx, `SELECT project_id, kind FROM prefix_ownership WHERE prefix=?`, prefix).Scan(&owner, &ownerKind)
			if err == nil && owner != s.projectID {
				var root string
				_ = conn.QueryRowContext(ctx, `SELECT root FROM worktrees WHERE project_id=? AND active=1 ORDER BY updated_at DESC LIMIT 1`, owner).Scan(&root)
				return fmt.Errorf("E_PREFIX_OWNERSHIP_CONFLICT: %s owned by project %s at %s; pass a different --prefixes, or if that project is yours to retire, aira eject --project %s", prefix, owner, root, owner)
			}
			if err == nil && normaliseKind(ownerKind) != kind {
				// A prefix's kind is immutable: it may not be re-registered under
				// a different entity kind (disjoint-by-kind, enforced durably).
				return fmt.Errorf("E_PREFIX_OWNERSHIP_CONFLICT: %s registered as %s, cannot re-register as %s", prefix, normaliseKind(ownerKind), kind)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO prefix_ownership(prefix, project_id, registered_seq, kind)
                VALUES(?, ?, 0, ?) ON CONFLICT(prefix) DO NOTHING`, prefix, s.projectID, kind); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO id_counters(project_id, prefix, next_number)
                VALUES(?, ?, 1) ON CONFLICT(project_id, prefix) DO NOTHING`, s.projectID, prefix); err != nil {
				return err
			}
		}
		// AIRA-301: a new counter row starts at 1 only when the shared log is
		// known to hold nothing for this project; otherwise at 0, "not yet set
		// from the log", which nextSequence refuses until Rebuild lifts it. An
		// existing row is left as it is, except that a registration in an
		// unmarked repository that could not claim demotes it to 0 (a
		// pre-upgrade, stale or burned counter cannot prove that this state has
		// read the log). The demotion is conditioned on the counter still not
		// being above ownership.bound, so a concurrent Rebuild that raised it
		// above the high water and the counter read is not undone (the limits
		// of that guard are on registrationOwnership).
		var existing int64
		err := conn.QueryRowContext(ctx, `SELECT next_seq FROM event_counters WHERE project_id=?`, s.projectID).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = conn.ExecContext(ctx, `INSERT INTO event_counters(project_id, next_seq)
            VALUES(?, ?) ON CONFLICT(project_id) DO NOTHING`, s.projectID, s.counterSeed())
			return err
		}
		if err != nil {
			return err
		}
		if !ownership.demote {
			return nil
		}
		_, err = conn.ExecContext(ctx, `UPDATE event_counters SET next_seq=0 WHERE project_id=? AND next_seq<=?`, s.projectID, ownership.bound)
		return err
	})
}

func (s *Store) RegisterWorktree(ctx context.Context, worktreeID, root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	entry := registryEntry{
		ProjectID: s.projectID, CommonDir: s.commonDir, WorktreeID: worktreeID,
		Root: root, Prefixes: s.prefixesByKind(kindTicket), RequirementPrefixes: s.prefixesByKind(kindRequirement),
		At: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := appendJSONLine(s.registryPath, entry, s.registryPath+".lock"); err != nil {
		return err
	}
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO worktrees(project_id, worktree_id, root, active, updated_at)
            VALUES(?, ?, ?, 1, ?) ON CONFLICT(project_id, worktree_id) DO UPDATE SET root=excluded.root, active=1, updated_at=excluded.updated_at`,
			s.projectID, worktreeID, root, time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
}

func (s *Store) AllocateID(ctx context.Context, prefix string) (string, error) {
	// A bare prefix (BL) typed under id_prefix=FEE mints against the composed
	// FEE-BL ownership + counter (AIRA-237 Task 1); already-compound passes
	// through. canonicalID keys off the registered prefix, not HasPrefix.
	prefix = strings.ToUpper(s.canonicalID(prefix))
	kind, owned := s.prefixes[prefix]
	if !validPrefix(prefix) || !owned {
		return "", fmt.Errorf("E_ID_INVALID: unowned prefix %q", prefix)
	}
	var id string
	var receipt AllocationReceipt
	err := s.withImmediate(ctx, func(conn *sql.Conn) error {
		number, err := nextNumber(ctx, conn, s.projectID, prefix)
		if err != nil {
			return err
		}
		id = fmt.Sprintf("%s-%d", prefix, number)
		seq, err := nextSequence(ctx, conn, s.projectID)
		if err != nil {
			return err
		}
		path := s.entityPathForKind(kind, id)
		// The allocator mints a NUMBER, never a suffix, so a freshly-minted
		// allocation carries suffix='' (AIRA-237 Task 3).
		if _, err := conn.ExecContext(ctx, `INSERT INTO allocations(project_id, prefix, number, worktree_id, state, path, seq, kind, suffix)
            VALUES(?, ?, ?, ?, 'allocated', ?, ?, ?, '')`, s.projectID, prefix, number, s.worktreeID, path, seq, kind); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO outbox(project_id, seq, worktree_id, path, verb,
            precondition_digest, intended_digest, intended_bytes, allocation_id)
			VALUES(?, ?, ?, ?, 'id.allocate', '', '', NULL, ?)`, s.projectID, seq, s.worktreeID, path, id); err != nil {
			return err
		}
		if err := insertAllocationEvent(ctx, conn, s.projectID, seq, "id.allocate", id, kind); err != nil {
			return err
		}
		receipt = AllocationReceipt{ProjectID: s.projectID, WorktreeID: s.worktreeID, ID: id, Path: path,
			Seq: seq, At: time.Now().UTC().Format(time.RFC3339Nano), State: "allocated", Kind: kind}
		return nil
	})
	if err != nil {
		return "", err
	}
	if err := s.appendReceiptIfMissing(receipt); err != nil {
		return "", err
	}
	if err := s.markReceiptOnly(ctx, s.projectID, receipt.Seq); err != nil {
		return "", err
	}
	if err := s.journalEvent(ctx, s.projectID, receipt.Seq); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) CreateTicket(ctx context.Context, input domain.CreateTicketInput) (domain.Ticket, error) {
	ticket, _, err := s.CreateTicketWithEvent(ctx, input)
	return ticket, err
}

func (s *Store) CreateTicketWithEvent(ctx context.Context, input domain.CreateTicketInput) (domain.Ticket, EventKey, error) {
	intent, err := s.prepareCreate(ctx, input)
	if err != nil {
		return domain.Ticket{}, EventKey{}, err
	}
	if err := s.appendReceiptIfMissing(intent.Receipt); err != nil {
		return domain.Ticket{}, EventKey{}, err
	}
	if err := s.materialiseIntent(ctx, intent); err != nil {
		return domain.Ticket{}, EventKey{}, err
	}
	return intent.Ticket, EventKey{ProjectID: intent.ProjectID, Seq: intent.Seq}, nil
}

func (s *Store) prepareCreate(ctx context.Context, input domain.CreateTicketInput) (Intent, error) {
	if strings.TrimSpace(input.Title) == "" {
		return Intent{}, errors.New("E_CONFIG_INVALID: empty title")
	}
	if input.Kind == "" {
		input.Kind = domain.KindFeature
	}
	if input.Severity == "" {
		input.Severity = domain.SeverityP2
	}
	prefix, err := s.defaultPrefix()
	if err != nil {
		return Intent{}, err
	}
	var intent Intent
	err = s.withImmediate(ctx, func(conn *sql.Conn) error {
		number, err := nextNumber(ctx, conn, s.projectID, prefix)
		if err != nil {
			return err
		}
		id := fmt.Sprintf("%s-%d", prefix, number)
		ticket := domain.Ticket{Schema: 1, ID: id, Project: s.projectSlug, Title: input.Title,
			Status: domain.StatusPlanned, Kind: input.Kind, Severity: input.Severity, Labels: input.Labels,
			Hold: input.Hold}
		if milestone := strings.TrimSpace(input.Milestone); milestone != "" {
			ticket.Milestone = &milestone
		}
		if ticket.Labels == nil {
			ticket.Labels = []string{}
		}
		ticket.Relations = []domain.Relation{}
		data, err := domain.RenderTicket(ticket, input.Body)
		if err != nil {
			return err
		}
		seq, err := nextSequence(ctx, conn, s.projectID)
		if err != nil {
			return err
		}
		path := s.ticketPath(id)
		digest := digestBytes(data)
		// Fresh ticket create: number minted, suffix='' (AIRA-237 Task 3).
		if _, err := conn.ExecContext(ctx, `INSERT INTO allocations(project_id, prefix, number, worktree_id, state, path, seq, suffix)
            VALUES(?, ?, ?, ?, 'allocated', ?, ?, '')`, s.projectID, prefix, number, s.worktreeID, path, seq); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO outbox(project_id, seq, worktree_id, path, verb,
            precondition_digest, intended_digest, intended_bytes, allocation_id)
            VALUES(?, ?, ?, ?, 'ticket.create', '', ?, ?, ?)`, s.projectID, seq, s.worktreeID, path, digest, data, id); err != nil {
			return err
		}
		if err := insertEvent(ctx, conn, s.projectID, seq, "ticket.create", id); err != nil {
			return err
		}
		intent = Intent{ProjectID: s.projectID, WorktreeID: s.worktreeID, Seq: seq, Path: path,
			Kind: IntentKindTicketFile, Precondition: "", Intended: data, Ticket: ticket, AllocationID: id,
			Receipt: AllocationReceipt{ProjectID: s.projectID, WorktreeID: s.worktreeID, ID: id, Path: path, Seq: seq, State: "allocated"}}
		return nil
	})
	return intent, err
}

func (s *Store) defaultPrefix() (string, error) {
	// Ticket creation must never draw a requirement-kind prefix, so restrict the
	// default to ticket-kind prefixes.
	prefixes := s.prefixesByKind(kindTicket)
	if len(prefixes) == 0 {
		return "", errors.New("E_CONFIG_INVALID: no owned ticket prefix")
	}
	return prefixes[0], nil
}

func (s *Store) preparePathMutation(ctx context.Context, path, precondition string, intended []byte, verb string) (Intent, error) {
	return s.preparePathMutationEvent(ctx, path, precondition, intended, verb, filepath.Base(path))
}

func (s *Store) preparePathMutationEvent(ctx context.Context, path, precondition string, intended []byte, verb, target string) (Intent, error) {
	return s.preparePathMutationEventKind(ctx, path, precondition, intended, verb, target, IntentKindTicketFile)
}

func (s *Store) preparePathMutationEventKind(ctx context.Context, path, precondition string, intended []byte, verb, target string, kind IntentKind) (Intent, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return Intent{}, err
	}
	var intent Intent
	err = s.withImmediate(ctx, func(conn *sql.Conn) error {
		var existing int
		err := conn.QueryRowContext(ctx, `SELECT 1 FROM outbox WHERE project_id=? AND worktree_id=? AND path=? AND materialised=0 LIMIT 1`,
			s.projectID, s.worktreeID, path).Scan(&existing)
		if err == nil {
			return ErrPathIntentBusy
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// The caller read the file, computed `intended` from it and only now
		// prepares. A peer that wrote the file in between has already
		// materialised its own row (a pending one was refused above), so the
		// precondition is stale and materialise could only ever refuse this
		// intent. Refuse it HERE, before a row exists: a pending row whose
		// precondition can never hold wedges the path (every later write is
		// E_PATH_INTENT_BUSY) until `aira intent-retire`. A file is written only
		// while its writer's row is pending, and this read is inside the
		// immediate transaction that would insert ours, so it cannot go stale
		// between this check and the insert.
		current, err := fileDigest(path)
		if err != nil {
			return err
		}
		if current != precondition && current != digestBytes(intended) {
			return fmt.Errorf("%w: %s", ErrWriteConflict, path)
		}
		seq, err := nextSequence(ctx, conn, s.projectID)
		if err != nil {
			return err
		}
		digest := digestBytes(intended)
		if _, err := conn.ExecContext(ctx, `INSERT INTO outbox(project_id, seq, worktree_id, path, verb,
            precondition_digest, intended_digest, intended_bytes, kind)
            VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`, s.projectID, seq, s.worktreeID, path, verb, precondition, digest, intended, kind); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return ErrPathIntentBusy
			}
			return err
		}
		if err := insertEvent(ctx, conn, s.projectID, seq, verb, target); err != nil {
			return err
		}
		intent = Intent{ProjectID: s.projectID, WorktreeID: s.worktreeID, Seq: seq, Path: path,
			Kind: kind, Precondition: precondition, Intended: intended}
		return nil
	})
	return intent, err
}

func (s *Store) UpdateTicket(ctx context.Context, id string, update func(domain.Ticket) (domain.Ticket, error)) error {
	_, err := s.UpdateTicketContent(ctx, id, func(ticket domain.Ticket, body string) (domain.Ticket, string, error) {
		updated, err := update(ticket)
		return updated, body, err
	})
	return err
}

// UpdateTicketContent performs one optimistic frontmatter/body mutation and
// keeps the existing SQLite → file → journal protocol intact.
func (s *Store) UpdateTicketContent(ctx context.Context, id string, update func(domain.Ticket, string) (domain.Ticket, string, error)) (EventKey, error) {
	path := s.ticketPath(id)
	data, outcome, err := readRegularTicket(path)
	if outcome == scanReadInconclusive {
		return EventKey{}, indexUnestablishedError()
	}
	if err != nil {
		return EventKey{}, err
	}
	ticket, body, err := domain.ParseTicket(data)
	if err != nil {
		return EventKey{}, err
	}
	updated, body, err := update(ticket, body)
	if err != nil {
		return EventKey{}, err
	}
	// RenderTicket validates the ticket (every enum field) BEFORE the transition
	// is judged, so an unreadable status (`set X status=in_progress`) is
	// reported as the invalid ticket field it is and E_TRANSITION_INVALID is
	// left for a known status on a forbidden edge (AIRA-210).
	newData, err := domain.RenderTicket(updated, body)
	if err != nil {
		return EventKey{}, err
	}
	if updated.Status != ticket.Status {
		if err := domain.ValidateTransition(ticket.Status, updated.Status); err != nil {
			return EventKey{}, err
		}
	}
	intent, err := s.preparePathMutation(ctx, path, digestBytes(data), newData, "ticket.update")
	if err != nil {
		return EventKey{}, err
	}
	intent.Ticket = updated
	if err := s.materialiseIntent(ctx, intent); err != nil {
		return EventKey{}, err
	}
	return EventKey{ProjectID: intent.ProjectID, Seq: intent.Seq}, nil
}

func (s *Store) materialiseIntent(ctx context.Context, intent Intent) error {
	if len(intent.Intended) == 0 {
		return nil
	}
	searchLock, err := s.acquireSearchLock()
	if err != nil {
		return err
	}
	defer unlockFile(searchLock)
	lock, err := acquireLock(s.pathLockFor(intent.WorktreeID, intent.Path))
	if err != nil {
		return err
	}
	defer lock.Close()
	current, err := fileDigest(intent.Path)
	if err != nil {
		return err
	}
	if current == digestBytes(intent.Intended) {
		if err := s.markMaterialised(ctx, intent); err != nil {
			return err
		}
		return s.journalEvent(ctx, intent.ProjectID, intent.Seq)
	}
	if current != intent.Precondition {
		return fmt.Errorf("%w: %s", ErrWriteConflict, intent.Path)
	}
	if s.beforeMaterialise != nil {
		if err := s.beforeMaterialise(intent); err != nil {
			return err
		}
	}
	if err := writeAtomic(intent.Path, intent.Intended, intent.Seq); err != nil {
		return err
	}
	// The path flock coordinates AIRA writers. A non-cooperative user editing
	// the file directly during this window cannot be made into a POSIX CAS;
	// rename therefore accepts the documented limitation of check-then-rename.
	if err := s.markMaterialised(ctx, intent); err != nil {
		return err
	}
	return s.journalEvent(ctx, intent.ProjectID, intent.Seq)
}

func (s *Store) markMaterialised(ctx context.Context, intent Intent) error {
	// Dispatch on the exact intent kind; an unknown kind is a programming error
	// and must never silently fall through to ticket materialisation.
	switch intent.Kind {
	case IntentKindTicketFile:
		return s.markTicketMaterialised(ctx, intent)
	case IntentKindFindingFile:
		return s.markFindingMaterialised(ctx, intent)
	case IntentKindRequirementFile:
		return s.markRequirementMaterialised(ctx, intent)
	default:
		return fmt.Errorf("E_INTERNAL: unknown intent kind %q", intent.Kind)
	}
}

func (s *Store) markTicketMaterialised(ctx context.Context, intent Intent) error {
	ticket, _, err := domain.ParseTicket(intent.Intended)
	if err != nil {
		return err
	}
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE outbox SET materialised=1 WHERE project_id=? AND seq=? AND materialised=0`, intent.ProjectID, intent.Seq); err != nil {
			return err
		}
		// AIRA-237 Task 2: on the allocated→materialised transition ONLY, rewrite
		// the allocation's path/worktree to the materialising worktree, so a
		// cross-worktree pre-allocated mint (aira id in worktree A, aira import in
		// worktree B) resolves against B's file. The CASE guard keeps this a no-op
		// for a normal create (already this worktree's path) and for any
		// re-materialisation of an already-materialised row (ticket.update), so it
		// changes nothing outside the pre-allocated-adoption path.
		// AIRA-237 Task 3: the WHERE carries the suffix so materialising a
		// suffixed child (FEE-BL-10a) updates ONLY its own allocation row and
		// never over-matches the plain twin's still-allocated row (which the
		// CASE-guarded path/worktree rewrite would otherwise silently steal).
		mtPrefix, mtNumber, mtSuffix := splitTicketID(ticket.ID)
		if _, err := conn.ExecContext(ctx, `UPDATE allocations SET state='materialised',
            path=CASE WHEN state='allocated' THEN ? ELSE path END,
            worktree_id=CASE WHEN state='allocated' THEN ? ELSE worktree_id END
            WHERE project_id=? AND prefix=? AND number=? AND suffix=?`,
			intent.Path, intent.WorktreeID, intent.ProjectID, mtPrefix, mtNumber, mtSuffix); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO tickets(project_id, worktree_id, id, path, digest, status, hold, title, kind, severity)
            VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(project_id, worktree_id, id) DO UPDATE SET path=excluded.path, digest=excluded.digest,
            status=excluded.status, hold=excluded.hold, title=excluded.title, kind=excluded.kind, severity=excluded.severity`,
			intent.ProjectID, intent.WorktreeID, ticket.ID, intent.Path, digestBytes(intent.Intended), ticket.Status, boolInt(ticket.Hold), ticket.Title, ticket.Kind, ticket.Severity)
		if err != nil {
			return err
		}
		return replaceRelationIndex(ctx, conn, intent.ProjectID, intent.WorktreeID, ticket, s.root, intent.Path)
	})
}

func replaceRelationIndex(ctx context.Context, conn *sql.Conn, projectID, worktreeID string, ticket domain.Ticket, root, path string) error {
	canonicalFile := repoPath(root, path)
	if _, err := conn.ExecContext(ctx, `DELETE FROM relations WHERE project_id=? AND worktree_id=? AND canonical_file=?`, projectID, worktreeID, canonicalFile); err != nil {
		return err
	}
	for _, relation := range ticket.Relations {
		if _, err := conn.ExecContext(ctx, `INSERT INTO relations(project_id, worktree_id, kind, from_id, to_id, canonical_file)
			VALUES(?, ?, ?, ?, ?, ?)`, projectID, worktreeID, relation.Kind, relation.From, relation.To, canonicalFile); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) markReceiptOnly(ctx context.Context, projectID string, seq int64) error {
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE outbox SET materialised=1, intended_bytes=NULL
            WHERE project_id=? AND seq=? AND materialised=0`, projectID, seq)
		return err
	})
}

func (s *Store) journalEvent(ctx context.Context, projectID string, seq int64) error {
	var event eventRecord
	row := s.db.QueryRowContext(ctx, `SELECT project_id, seq, at_wall, actor, verb, target, payload_digest FROM events WHERE project_id=? AND seq=?`, projectID, seq)
	err := row.Scan(&event.ProjectID, &event.Seq, &event.At, &event.Actor, &event.Verb, &event.Target, &event.PayloadDigest)
	if err != nil {
		return err
	}
	if err := s.requireAuditOwner(); err != nil {
		return err
	}
	if err := appendEventIfMissing(filepath.Join(s.auditDir, "journal.jsonl"), event, filepath.Join(s.auditDir, "journal.lock")); err != nil {
		return err
	}
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE events SET journaled=1 WHERE project_id=? AND seq=?`, projectID, seq); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE outbox SET journaled=1, intended_bytes=NULL WHERE project_id=? AND seq=? AND materialised=1`, projectID, seq)
		return err
	})
}

func (s *Store) journalEventBounded(ctx context.Context, projectID string, seq int64, timeout time.Duration) error {
	var event eventRecord
	row := s.db.QueryRowContext(ctx, `SELECT project_id, seq, at_wall, actor, verb, target, payload_digest FROM events WHERE project_id=? AND seq=?`, projectID, seq)
	if err := row.Scan(&event.ProjectID, &event.Seq, &event.At, &event.Actor, &event.Verb, &event.Target, &event.PayloadDigest); err != nil {
		return err
	}
	if err := s.requireAuditOwner(); err != nil {
		return err
	}
	if err := appendEventIfMissingBounded(ctx, filepath.Join(s.auditDir, "journal.jsonl"), event, filepath.Join(s.auditDir, "journal.lock"), timeout); err != nil {
		return err
	}
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE events SET journaled=1 WHERE project_id=? AND seq=?`, projectID, seq); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE outbox SET journaled=1, intended_bytes=NULL WHERE project_id=? AND seq=? AND materialised=1`, projectID, seq)
		return err
	})
}

func (s *Store) appendReceiptIfMissing(receipt AllocationReceipt) error {
	path := filepath.Join(s.auditDir, "receipts.jsonl")
	if receipt.At == "" {
		receipt.At = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := s.requireAuditOwner(); err != nil {
		return err
	}
	lock, err := acquireLock(path + ".lock")
	if err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	defer unlockFile(lock)
	f, err := openAppendFile(path)
	if err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	defer f.Close()
	if err := syncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	if err := repairJSONLTail(f); err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	curSize := info.Size()
	hwm, hwmOK := readJSONLHWM(path)
	maxSeq := receipt.Seq
	singleProject := true
	if curSize > 0 && !(hwmOK && hwm.size == curSize && hwm.projectID == receipt.ProjectID && receipt.Seq > 0 && hwm.maxSeq > 0 && receipt.Seq > hwm.maxSeq) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("E_RECEIPT_IO: %w", err)
		}
		var scannedMax int64
		dec := json.NewDecoder(f)
		for {
			var existing AllocationReceipt
			err := dec.Decode(&existing)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("E_RECEIPT_IO: malformed receipts: %w", err)
			}
			if existing.ProjectID != receipt.ProjectID {
				singleProject = false
			} else if existing.Seq > scannedMax {
				scannedMax = existing.Seq
			}
			if existing.ProjectID == receipt.ProjectID && existing.ID == receipt.ID && existing.Seq == receipt.Seq {
				return nil
			}
		}
		if scannedMax > maxSeq {
			maxSeq = scannedMax
		}
	} else if hwmOK && hwm.size == curSize && hwm.projectID == receipt.ProjectID && hwm.maxSeq > maxSeq {
		maxSeq = hwm.maxSeq
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	if err := appendJSONValue(f, receipt); err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	if err := syncFile(f); err != nil {
		return fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	if singleProject && maxSeq > 0 {
		if after, statErr := f.Stat(); statErr == nil {
			writeJSONLHWM(path, after.Size(), maxSeq, receipt.ProjectID)
		}
	}
	return nil
}

func (s *Store) intentMaterialised(ctx context.Context, intent Intent) (bool, error) {
	var materialised int
	err := s.db.QueryRowContext(ctx, `SELECT materialised FROM outbox WHERE project_id=? AND seq=?`, intent.ProjectID, intent.Seq).Scan(&materialised)
	return materialised != 0, err
}

func (s *Store) recordFinding(ctx context.Context, intent Intent, cause error) error {
	return s.withImmediate(ctx, func(conn *sql.Conn) error {
		return upsertReconciliationFinding(ctx, conn, intent.ProjectID, intent.WorktreeID, fmt.Sprintf("reconcile:%s:%d", intent.WorktreeID, intent.Seq), "E_WRITE_CONFLICT", intent.Path, cause.Error())
	})
}

func (s *Store) reconcile(ctx context.Context) error {
	findingLock, err := s.acquireFindingMutationLock()
	if err != nil {
		return err
	}
	defer unlockFile(findingLock)
	rows, err := s.db.QueryContext(ctx, `SELECT project_id, seq, worktree_id, path, verb, kind, precondition_digest,
		intended_digest, intended_bytes, materialised, journaled, allocation_id FROM outbox
		WHERE project_id=? AND (worktree_id=? OR path='') AND (materialised=0 OR journaled=0) ORDER BY seq`, s.projectID, s.worktreeID)
	if err != nil {
		return err
	}
	var pending []Intent
	for rows.Next() {
		var intent Intent
		var materialised int
		var journaled int
		var intended []byte
		var verb string
		var kind IntentKind
		var intendedDigest string
		if err := rows.Scan(&intent.ProjectID, &intent.Seq, &intent.WorktreeID, &intent.Path, &verb, &kind,
			&intent.Precondition, &intendedDigest, &intended, &materialised, &journaled, &intent.AllocationID); err != nil {
			return err
		}
		_ = verb
		_ = intendedDigest
		_ = journaled
		intent.Intended = intended
		intent.Kind = kind
		pending = append(pending, intent)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var firstErr error
	for _, intent := range pending {
		// Replay always resumes at the first incomplete stage. In particular,
		// an allocation receipt is repaired before any file materialisation.
		if intent.AllocationID != "" {
			if err := s.appendReceiptIfMissing(repairedAllocationReceipt(s.projectID, intent)); err != nil {
				return err
			}
		}
		if materialised, err := s.intentMaterialised(ctx, intent); err != nil {
			return err
		} else if materialised {
			if err := s.journalEvent(ctx, intent.ProjectID, intent.Seq); err != nil {
				return err
			}
			continue
		}
		// The digest read is skipped for a receipt-only intent, exactly as it
		// always was: such an intent has no file to compare against, and its
		// path may legitimately be empty (a lease event) or absent.
		current := ""
		if len(intent.Intended) > 0 {
			read, err := fileDigest(intent.Path)
			if err != nil {
				return err
			}
			current = read
		}
		// classifyPendingIntent is the SINGLE decision this loop and
		// RetireIntent share, so "a retire never discards work reconcile could
		// still have completed" is structural rather than reviewed (AIRA-73).
		switch classifyPendingIntent(intent.Intended, intent.Precondition, current) {
		case dispositionReceiptOnly:
			if err := s.markReceiptOnly(ctx, intent.ProjectID, intent.Seq); err != nil {
				return err
			}
			if err := s.journalEvent(ctx, intent.ProjectID, intent.Seq); err != nil {
				return err
			}
			continue
		case dispositionAlreadyWritten:
			if err := s.markMaterialised(ctx, intent); err != nil {
				return err
			}
			if err := s.journalEvent(ctx, intent.ProjectID, intent.Seq); err != nil {
				return err
			}
			continue
		case dispositionReplayable:
			if err := s.materialiseIntent(ctx, intent); err != nil {
				return err
			}
			continue
		}
		conflict := fmt.Errorf("%w: pending intent %s", ErrWriteConflict, intent.Path)
		if s.beforeRecordConflictFinding != nil {
			s.beforeRecordConflictFinding()
		}
		if err := s.recordFinding(ctx, intent, conflict); err != nil {
			return err
		}
		if firstErr == nil {
			firstErr = conflict
		}
	}
	return firstErr
}

func (s *Store) Reconcile(ctx context.Context) error { return s.reconcile(ctx) }

// replayUnjournaledEvents closes the crash window shared by all materialised
// mutations: the DB event is durable, but the common journal append may not
// have happened yet. Empty-path lease events are intentionally project-wide so
// any registered worktree can re-drive them.
func (s *Store) replayUnjournaledEvents(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT project_id, seq FROM outbox
		WHERE project_id=? AND materialised=1 AND journaled=0 ORDER BY seq`, s.projectID)
	if err != nil {
		return err
	}
	var keys []EventKey
	for rows.Next() {
		var key EventKey
		if err := rows.Scan(&key.ProjectID, &key.Seq); err != nil {
			_ = rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, key := range keys {
		if err := s.journalEvent(ctx, key.ProjectID, key.Seq); err != nil {
			return err
		}
	}
	return nil
}

// FlushDeferredJournal durably appends the project-wide snapshot of completed
// but unjournaled events. Key-local poison is skipped so later events can make
// progress; journal-global failures abort the pass immediately.
func (s *Store) FlushDeferredJournal(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project_id, seq FROM outbox
		WHERE project_id=? AND materialised=1 AND journaled=0 ORDER BY seq`, s.projectID)
	if err != nil {
		return 0, err
	}
	var keys []EventKey
	for rows.Next() {
		var key EventKey
		if err := rows.Scan(&key.ProjectID, &key.Seq); err != nil {
			_ = rows.Close()
			return 0, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	flushed := 0
	var firstPoison error
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return flushed, err
		}
		err := s.journalEventBounded(ctx, key.ProjectID, key.Seq, journalLockTimeout)
		if err == nil {
			flushed++
			if s.afterJournalFlushEvent != nil {
				s.afterJournalFlushEvent(key)
			}
			continue
		}
		if errors.Is(err, errJournalKeyConflict) || errors.Is(err, sql.ErrNoRows) {
			log.Printf("aira store: deferred journal poison %s/%d: %v", key.ProjectID, key.Seq, err)
			if firstPoison == nil {
				// Lead with the E_JOURNAL_CORRUPT code so ErrorCode() classifies
				// the accumulated poison as journal corruption (both a key
				// conflict and an orphaned outbox row are corruption); %w keeps
				// errors.Is for the specific sentinel / sql.ErrNoRows cause.
				firstPoison = fmt.Errorf("E_JOURNAL_CORRUPT: deferred journal poison %s/%d: %w", key.ProjectID, key.Seq, err)
			}
			continue
		}
		return flushed, err
	}
	return flushed, firstPoison
}

func (s *Store) Rebuild(ctx context.Context) error {
	// AIRA-301: never rebuild from (and later append to) a log another state
	// owns, or one whose owner marker cannot be read. Read only, before this
	// state's database is touched; this covers init adoption, which runs Rebuild
	// in an unregistered scope before RegisterBootstrap.
	owner, err := s.readAuditOwner()
	if err != nil {
		return err
	}
	if owner.kind == auditOwnerOther || owner.kind == auditOwnerUnreadable {
		return s.notOwnerError(owner, "Rebuild changed neither this state's database nor the shared log.")
	}
	lock, err := acquireLock(filepath.Join(filepath.Dir(s.dbPath), "rebuild.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	// Deferred journal lines are appended here only when this state already owns
	// the log. In an unmarked repository the append would be refused, so they are
	// appended after the claim below instead (review finding, AIRA-301); until
	// then the events table they live in is what the allocation steps read.
	replayed := false
	if owner.kind == auditOwnerOurs {
		if err := s.replayUnjournaledEvents(ctx); err != nil {
			return err
		}
		replayed = true
	}
	entries, err := readRegistry(s.registryPath)
	if err != nil {
		return err
	}
	entries, err = discoverWorktrees(s.root, s.projectID, entries)
	if err != nil {
		return err
	}
	// These JSONL reads intentionally remain lock-free during Rebuild. A concurrent
	// append may be observed as a benign torn tail and repaired on the next run.
	receipts, err := readReceipts(filepath.Join(s.auditDir, "receipts.jsonl"))
	if err != nil {
		return err
	}
	journal, err := readJournal(filepath.Join(s.auditDir, "journal.jsonl"))
	if err != nil {
		return err
	}
	findingLock, err := s.acquireFindingMutationLock()
	if err != nil {
		return err
	}
	defer unlockFile(findingLock)
	requirementLock, err := s.acquireRequirementMutationLock()
	if err != nil {
		return err
	}
	defer unlockFile(requirementLock)
	searchLock, err := s.acquireSearchLock()
	if err != nil {
		return err
	}
	defer unlockFile(searchLock)
	receiptKeys := make(map[string]bool, len(receipts))
	maxima := map[string]int64{}
	maxSeq := int64(0)
	for _, receipt := range receipts {
		if receipt.ProjectID != s.projectID {
			continue
		}
		// Every current-project line counts toward the sequence high water, the
		// same set logHighWater counts, so the counter this Rebuild leaves is
		// above the log's high water and can claim an unmarked log (AIRA-301).
		if receipt.Seq > maxSeq {
			maxSeq = receipt.Seq
		}
		if domain.ValidateID(receipt.ID) != nil {
			continue
		}
		prefix, number, _ := splitTicketID(receipt.ID) // HWM is number-only (no minted suffix)
		if int64(number) > maxima[prefix] {
			maxima[prefix] = int64(number)
		}
		receiptKeys[receiptKey(receipt.ProjectID, receipt.ID, receipt.Seq)] = true
	}
	for _, event := range journal {
		if event.ProjectID == s.projectID && event.Seq > maxSeq {
			maxSeq = event.Seq
		}
	}
	var scanned []scannedTicket
	var scannedFindings []scannedFinding
	var scannedRequirements []scannedRequirement
	var deferredScanFindings []struct {
		entry   registryEntry
		finding CheckFinding
	}
	var deferredRebuildFindings []struct {
		entry  registryEntry
		reason string
	}
	for _, entry := range entries {
		valid, reason, gitErr := validGitRoot(entry.Root)
		if gitErr != nil {
			return gitErr
		}
		if err := s.markWorktreeActive(ctx, entry, valid); err != nil {
			return err
		}
		tickets, scanFindings, _, inconclusive, err := scanTickets(entry.Root, entry.WorktreeID, s.projectSlug)
		if err != nil {
			return err
		}
		if inconclusive {
			return indexUnestablishedError()
		}
		for _, finding := range scanFindings {
			deferredScanFindings = append(deferredScanFindings, struct {
				entry   registryEntry
				finding CheckFinding
			}{entry: entry, finding: finding})
			if id, ok := ticketIDFromFilename(finding.Subject); ok {
				prefix, number, _ := splitTicketID(id) // number-only
				if int64(number) > maxima[prefix] {
					maxima[prefix] = int64(number)
				}
			}
		}
		findingScan, inconclusive, err := scanFindingFiles(entry.Root, entry.WorktreeID)
		if err != nil {
			return err
		}
		if inconclusive {
			return indexUnestablishedError()
		}
		for _, finding := range findingScan.invalid {
			deferredScanFindings = append(deferredScanFindings, struct {
				entry   registryEntry
				finding CheckFinding
			}{entry: entry, finding: finding})
		}
		scannedFindings = append(scannedFindings, findingScan.valid...)
		requirementScan, inconclusive, err := scanRequirements(entry.Root, entry.WorktreeID)
		if err != nil {
			return err
		}
		if inconclusive {
			return indexUnestablishedError()
		}
		for _, invalid := range requirementScan.invalid {
			deferredScanFindings = append(deferredScanFindings, struct {
				entry   registryEntry
				finding CheckFinding
			}{entry: entry, finding: invalid})
			// A malformed file still claims its ID: advance the high-water so the
			// broken node's ID is never reallocated (mirrors the ticket scan).
			if id, ok := ticketIDFromFilename(invalid.Subject); ok {
				prefix, number, _ := splitTicketID(id) // number-only
				if int64(number) > maxima[prefix] {
					maxima[prefix] = int64(number)
				}
			}
		}
		scannedRequirements = append(scannedRequirements, requirementScan.valid...)
		scanned = append(scanned, tickets...)
		for _, ticket := range tickets {
			prefix, number, _ := splitTicketID(ticket.Ticket.ID) // HWM is number-only
			if int64(number) > maxima[prefix] {
				maxima[prefix] = int64(number)
			}
		}
		for _, req := range requirementScan.valid {
			prefix, number, _ := splitTicketID(req.Requirement.ID) // HWM is number-only
			if int64(number) > maxima[prefix] {
				maxima[prefix] = int64(number)
			}
		}
		if !valid {
			deferredRebuildFindings = append(deferredRebuildFindings, struct {
				entry  registryEntry
				reason string
			}{entry: entry, reason: reason})
			continue
		}
		refMax, err := scanRefMax(entry.Root)
		if err != nil {
			return err
		}
		for prefix, number := range refMax {
			if number > maxima[prefix] {
				maxima[prefix] = number
			}
		}
	}
	if s.beforeRebuildFindingReconstruct != nil {
		s.beforeRebuildFindingReconstruct()
	}
	var recovered []AllocationReceipt
	err = s.withImmediate(ctx, func(conn *sql.Conn) error {
		// Relations are a disposable projection of every scanned canonical
		// ticket. Clear the project slice first so rows owned by removed or
		// malformed files cannot survive a rebuild.
		if _, err := conn.ExecContext(ctx, `DELETE FROM relations WHERE project_id=?`, s.projectID); err != nil {
			return err
		}
		// The requirement index is a disposable projection of the scanned
		// requirement files; clear the project slice so a removed file's row
		// cannot survive a rebuild.
		if _, err := conn.ExecContext(ctx, `DELETE FROM requirements WHERE project_id=?`, s.projectID); err != nil {
			return err
		}
		for _, entry := range entries {
			if _, err := conn.ExecContext(ctx, `DELETE FROM findings WHERE project_id=? AND worktree_id=? AND subtype='review'`, s.projectID, entry.WorktreeID); err != nil {
				return err
			}
			prefix := "scan:" + entry.WorktreeID + ":"
			if _, err := conn.ExecContext(ctx, `DELETE FROM findings WHERE project_id=? AND worktree_id=? AND subtype='reconciliation' AND substr(finding_key,1,?)=?`, s.projectID, entry.WorktreeID, len(prefix), prefix); err != nil {
				return err
			}
		}
		if s.rebuildPhaseBHook != nil {
			if err := s.rebuildPhaseBHook(); err != nil {
				return err
			}
			s.rebuildPhaseBHook = nil
		}
		for _, deferred := range deferredScanFindings {
			if err := recordScanFindingConn(ctx, conn, s.projectID, s.root, deferred.entry, deferred.finding); err != nil {
				return err
			}
		}
		for _, deferred := range deferredRebuildFindings {
			if err := recordRebuildFindingConn(ctx, conn, s.projectID, deferred.entry, deferred.reason); err != nil {
				return err
			}
		}
		for _, finding := range scannedFindings {
			if err := upsertReviewFinding(ctx, conn, s.projectID, finding.WorktreeID, finding.Path, finding.Finding, finding.Digest); err != nil {
				return err
			}
		}
		// The counter also stays above every sequence number this database
		// already holds: a demoted state (counter 0) may hold numbers it burned
		// while its appends were refused, which the log never received and its
		// replay after the claim below appends (review round 4, AIRA-301). This
		// lift precedes the scanned-file loops below, which mint recovered
		// allocations from this counter (review round 5).
		for _, table := range []string{"events", "outbox", "allocations"} {
			var own int64
			if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+table+` WHERE project_id=?`, s.projectID).Scan(&own); err != nil {
				return err
			}
			if own > maxSeq {
				maxSeq = own
			}
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO event_counters(project_id,next_seq) VALUES(?,?)
			ON CONFLICT(project_id) DO UPDATE SET next_seq=CASE WHEN event_counters.next_seq < excluded.next_seq THEN excluded.next_seq ELSE event_counters.next_seq END`,
			s.projectID, maxSeq+1); err != nil {
			return err
		}
		for _, event := range journal {
			if event.ProjectID != s.projectID {
				continue
			}
			if !validJournalEventDigest(event.Verb, event.Target, event.PayloadDigest) {
				return fmt.Errorf("E_JOURNAL_CORRUPT: event %s/%d has invalid payload digest", event.ProjectID, event.Seq)
			}
			var existing eventRecord
			err := conn.QueryRowContext(ctx, `SELECT project_id, seq, at_wall, actor, verb, target, payload_digest FROM events WHERE project_id=? AND seq=?`, event.ProjectID, event.Seq).
				Scan(&existing.ProjectID, &existing.Seq, &existing.At, &existing.Actor, &existing.Verb, &existing.Target, &existing.PayloadDigest)
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := conn.ExecContext(ctx, `INSERT INTO events(project_id,seq,at_wall,actor,verb,target,payload_digest,journaled) VALUES(?,?,?,?,?,?,?,1)`,
					event.ProjectID, event.Seq, event.At, event.Actor, event.Verb, event.Target, event.PayloadDigest); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else if !sameJournalLine(existing, event) {
				// Actor and time included: the digest covers only verb and
				// target, so another state's update of the same ticket at a
				// sequence number this database burned matches on those alone
				// (review round 4, AIRA-301).
				return fmt.Errorf("E_JOURNAL_CORRUPT: duplicate project/seq %s/%d has different payload", event.ProjectID, event.Seq)
			}
		}
		for _, receipt := range receipts {
			if receipt.ProjectID != s.projectID || domain.ValidateID(receipt.ID) != nil || receipt.Seq <= 0 {
				continue
			}
			if err := s.ensureReceiptAllocation(ctx, conn, receipt, journal); err != nil {
				return err
			}
		}
		// AIRA-73: a retirement is recorded in the DB (allocations.state) and
		// witnessed by the JOURNAL, exactly as a materialisation is recorded in
		// the DB and witnessed by the ticket file. receipts.jsonl keeps its
		// single meaning ("this ID was allocated"), so replaying the retire
		// events is what carries a retirement across a database loss.
		//
		// Ordering is load-bearing: this must run AFTER the receipt loop above,
		// or a replayed 'allocated' receipt would re-open a retirement.
		for _, event := range journal {
			if event.ProjectID != s.projectID || event.Verb != "intent.retire" {
				continue
			}
			// A retire of a plain path mutation targets the path, not an ID,
			// and retires no allocation. Skipping it is not an error.
			if domain.ValidateID(event.Target) != nil {
				continue
			}
			prefix, number, suffix := splitTicketID(event.Target)
			// allocated -> retired only. A forged or corrupt frame can therefore
			// never silence a materialised allocation's E_ID_UNRESOLVED, which
			// an unnarrowed UPDATE would let it do.
			//
			// ACCEPTED GAP: this does not make a retirement unforgeable. The
			// journal digest is unkeyed (see allocationEventDigest), so anyone
			// who can write journal.jsonl can synthesise a well-formed
			// intent.retire frame and retire an allocation that is still
			// genuinely unresolved, hiding one E_ID_UNRESOLVED. That is the same
			// limitation every journal-replayed fact already carries — the same
			// writer could forge an id.allocate — and closing it needs a keyed
			// digest, which is a whole-journal design decision, not this verb's.
			// The narrowing above is what keeps the blast radius to unresolved
			// allocations only.
			if _, err := conn.ExecContext(ctx, `UPDATE allocations SET state='retired'
				WHERE project_id=? AND prefix=? AND number=? AND suffix=? AND state='allocated'`,
				s.projectID, prefix, number, suffix); err != nil {
				return err
			}
		}
		for _, ticket := range scanned {
			if _, err := conn.ExecContext(ctx, `INSERT INTO tickets(project_id, worktree_id, id, path, digest, status, hold, title, kind, severity)
                    VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    ON CONFLICT(project_id, worktree_id, id) DO UPDATE SET path=excluded.path, digest=excluded.digest,
                    status=excluded.status, hold=excluded.hold, title=excluded.title, kind=excluded.kind, severity=excluded.severity`,
				s.projectID, ticket.WorktreeID, ticket.Ticket.ID, ticket.Path, ticket.Digest,
				ticket.Ticket.Status, boolInt(ticket.Ticket.Hold), ticket.Ticket.Title, ticket.Ticket.Kind, ticket.Ticket.Severity); err != nil {
				return err
			}
			if err := replaceRelationIndex(ctx, conn, s.projectID, ticket.WorktreeID, ticket.Ticket, ticket.Root, ticket.Path); err != nil {
				return err
			}
			allocationSeq, recoveredReceipt, err := s.reconcileScannedAllocation(ctx, conn, ticket.Ticket.ID, ticket.WorktreeID, ticket.Path, kindTicket, journal, receiptKeys)
			if err != nil {
				return err
			}
			if recoveredReceipt != nil {
				recovered = append(recovered, *recoveredReceipt)
			}
			if allocationSeq > maxSeq {
				maxSeq = allocationSeq
			}
		}
		for _, req := range scannedRequirements {
			if _, err := conn.ExecContext(ctx, `INSERT INTO requirements(project_id, worktree_id, id, path, digest, status, text)
                    VALUES(?, ?, ?, ?, ?, ?, ?)
                    ON CONFLICT(project_id, worktree_id, id) DO UPDATE SET path=excluded.path, digest=excluded.digest,
                    status=excluded.status, text=excluded.text`,
				s.projectID, req.WorktreeID, req.Requirement.ID, req.Path, req.Digest,
				string(req.Requirement.Status), req.Requirement.Text); err != nil {
				return err
			}
			allocationSeq, recoveredReceipt, err := s.reconcileScannedAllocation(ctx, conn, req.Requirement.ID, req.WorktreeID, req.Path, kindRequirement, journal, receiptKeys)
			if err != nil {
				return err
			}
			if recoveredReceipt != nil {
				recovered = append(recovered, *recoveredReceipt)
			}
			if allocationSeq > maxSeq {
				maxSeq = allocationSeq
			}
		}
		for prefix, maxNumber := range maxima {
			if _, err := conn.ExecContext(ctx, `INSERT INTO id_counters(project_id, prefix, next_number)
                VALUES(?, ?, ?) ON CONFLICT(project_id, prefix) DO UPDATE SET next_number=
                CASE WHEN id_counters.next_number < excluded.next_number THEN excluded.next_number ELSE id_counters.next_number END`,
				s.projectID, prefix, maxNumber+1); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO event_counters(project_id,next_seq) VALUES(?,?)
			ON CONFLICT(project_id) DO UPDATE SET next_seq=CASE WHEN event_counters.next_seq < excluded.next_seq THEN excluded.next_seq ELSE event_counters.next_seq END`,
			s.projectID, maxSeq+1); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// AIRA-301: a Rebuild has just lifted this state's counter above the log's
	// high water, so it may claim an unmarked log, and must before it appends
	// its recovered receipts. Not eligible here is a bug in the counter this
	// Rebuild wrote, or a race (a registration of this same state demoting the
	// counter after the commit, see registrationOwnership, or a line appended to
	// the log meanwhile), and is refused rather than appended.
	if owner, err = s.readAuditOwner(); err != nil {
		return err
	}
	if owner.kind == auditOwnerAbsent {
		var counter int64
		if err := s.db.QueryRowContext(ctx, `SELECT next_seq FROM event_counters WHERE project_id=?`, s.projectID).Scan(&counter); err != nil {
			return translateDBError(err)
		}
		claimed, high, err := s.claimAuditOwnerIfEligible(ctx, counter)
		if err != nil {
			return err
		}
		if !claimed {
			return fmt.Errorf("E_INTERNAL: Rebuild absorbed the audit log of project %s but is not eligible to claim it (counter %d, log high water %d, or a log line its database does not hold); refusing to claim %s or append to the shared log. If another aira command of this state ran meanwhile, run 'aira check' again", s.projectID, counter, high, s.auditOwnerPath())
		}
	}
	if !replayed {
		if err := s.replayUnjournaledEvents(ctx); err != nil {
			return err
		}
	}
	for _, receipt := range recovered {
		if err := s.appendReceiptIfMissing(receipt); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) markWorktreeActive(ctx context.Context, entry registryEntry, active bool) error {
	if entry.WorktreeID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE worktrees SET active=?, updated_at=? WHERE project_id=? AND worktree_id=?`, boolInt(active), time.Now().UTC().Format(time.RFC3339Nano), s.projectID, entry.WorktreeID)
	return err
}

func receiptKey(project, id string, seq int64) string {
	return fmt.Sprintf("%s\x00%s\x00%d", project, id, seq)
}

func journalEventFor(journal []eventRecord, project string, seq int64) (eventRecord, bool) {
	for _, event := range journal {
		if event.ProjectID == project && event.Seq == seq {
			return event, true
		}
	}
	return eventRecord{}, false
}

func (s *Store) ensureReceiptAllocation(ctx context.Context, conn *sql.Conn, receipt AllocationReceipt, journal []eventRecord) error {
	prefix, number, suffix := splitTicketID(receipt.ID)
	kind, err := s.reconcileAllocationKind(prefix, receipt.Kind, receipt.Path)
	if err != nil {
		return err
	}
	var allocationSeq int64
	var allocationKind string
	err = conn.QueryRowContext(ctx, `SELECT seq, kind FROM allocations WHERE project_id=? AND prefix=? AND number=? AND suffix=?`, receipt.ProjectID, prefix, number, suffix).Scan(&allocationSeq, &allocationKind)
	if errors.Is(err, sql.ErrNoRows) {
		allocationSeq = receipt.Seq
		_, err = conn.ExecContext(ctx, `INSERT INTO allocations(project_id,prefix,number,worktree_id,state,path,seq,kind,suffix) VALUES(?,?,?,?,?,?,?,?,?)`,
			receipt.ProjectID, prefix, number, receipt.WorktreeID, receipt.State, receipt.Path, allocationSeq, kind, suffix)
	} else if err == nil {
		if allocationSeq != receipt.Seq {
			return fmt.Errorf("E_JOURNAL_CORRUPT: receipt %s has seq %d but allocation has seq %d (receipt worktree %s, path %s, at %s; inspect %s)",
				receipt.ID, receipt.Seq, allocationSeq, receipt.WorktreeID, receipt.Path, receipt.At, filepath.Join(s.auditDir, "receipts.jsonl"))
		}
		if normaliseKind(allocationKind) != kind {
			return fmt.Errorf("E_JOURNAL_CORRUPT: receipt %s kind %s but allocation row kind %s", receipt.ID, kind, normaliseKind(allocationKind))
		}
	}
	if err != nil {
		return err
	}
	return ensureAllocationEvent(ctx, conn, receipt.ProjectID, receipt.ID, receipt.WorktreeID, receipt.Path, receipt.Seq, kind, journal)
}

// reconcileAllocationKind cross-validates the entity kind claimed by the durable
// receipt, the entity kind implied by the allocation path, and the authoritative
// kind from the prefix registry, returning the single agreed kind or
// E_JOURNAL_CORRUPT on any disagreement. A pre-M9 receipt (no kind) normalises to
// ticket, which agrees with its ticket path and a ticket-registered prefix.
func (s *Store) reconcileAllocationKind(prefix, receiptKind, path string) (string, error) {
	kind := normaliseKind(receiptKind)
	if !validAllocationKind(kind) {
		return "", fmt.Errorf("E_JOURNAL_CORRUPT: allocation for prefix %s has invalid kind %q", prefix, receiptKind)
	}
	// The path is a durable, self-describing kind witness: a real allocation
	// always materialises under an entity directory. A path under neither
	// directory cannot corroborate the kind, so it is refused rather than
	// silently accepted (which would let a rewritten path pass unchecked).
	pathKind := kindForPath(path)
	if pathKind == "" {
		return "", fmt.Errorf("E_JOURNAL_CORRUPT: allocation for prefix %s has a path outside the entity directories: %q", prefix, path)
	}
	if pathKind != kind {
		return "", fmt.Errorf("E_JOURNAL_CORRUPT: allocation kind %s disagrees with path %s", kind, path)
	}
	if registered, ok := s.prefixes[prefix]; ok && registered != kind {
		return "", fmt.Errorf("E_JOURNAL_CORRUPT: prefix %s is registered as %s but allocation kind is %s", prefix, registered, kind)
	}
	return kind, nil
}

// reconcileScannedAllocation is Rebuild's one "scanned entity file to
// allocation" step, shared by tickets and requirements (AIRA-297). pathKind is
// the kind the file's directory implies. With no allocation row it mints a
// `recovered` row and its event and returns the recovered receipt. With a row it
// reconciles the kind, validates or reconstructs the allocation event, re-points
// a still-`allocated` row at the scanned file (the AIRA-175 resolution; a
// materialised or retired row is never moved), and returns a recovered receipt
// when the receipts log lacks this allocation's key.
func (s *Store) reconcileScannedAllocation(ctx context.Context, conn *sql.Conn, id, worktreeID, path, pathKind string, journal []eventRecord, receiptKeys map[string]bool) (int64, *AllocationReceipt, error) {
	prefix, number, suffix := splitTicketID(id)
	var allocationSeq int64
	var allocationWorktree, allocationPath, allocationState, allocationKind string
	err := conn.QueryRowContext(ctx, `SELECT seq, worktree_id, path, state, kind FROM allocations WHERE project_id=? AND prefix=? AND number=? AND suffix=?`,
		s.projectID, prefix, number, suffix).Scan(&allocationSeq, &allocationWorktree, &allocationPath, &allocationState, &allocationKind)
	if errors.Is(err, sql.ErrNoRows) {
		// A scanned file's directory names its kind. Cross-validate before
		// manufacturing a durable recovery: refuse an ID of the other kind
		// masquerading as this kind's file rather than poisoning the
		// append-only journal with a mis-kinded "recovered" receipt.
		reconciledKind, err := s.reconcileAllocationKind(prefix, pathKind, path)
		if err != nil {
			return 0, nil, err
		}
		allocationSeq, err = nextSequence(ctx, conn, s.projectID)
		if err != nil {
			return 0, nil, err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO allocations(project_id, prefix, number, worktree_id, state, path, seq, kind, suffix)
            VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`, s.projectID, prefix, number, worktreeID, "recovered", path, allocationSeq, reconciledKind, suffix); err != nil {
			return 0, nil, err
		}
		if err := ensureAllocationEvent(ctx, conn, s.projectID, id, worktreeID, path, allocationSeq, reconciledKind, journal); err != nil {
			return 0, nil, err
		}
		return allocationSeq, &AllocationReceipt{ProjectID: s.projectID, WorktreeID: worktreeID,
			ID: id, Path: path, Seq: allocationSeq, State: "recovered", Kind: reconciledKind}, nil
	}
	if err != nil {
		return 0, nil, err
	}
	// An allocation row already exists; a scanned file for the same ID must not
	// disagree with the recorded kind (e.g. a fake ticket file shadowing a real
	// requirement allocation).
	reconciledKind, err := s.reconcileAllocationKind(prefix, normaliseKind(allocationKind), path)
	if err != nil {
		return 0, nil, err
	}
	// Validate (or reconstruct) the allocation event against the reconciled kind
	// even when the receipt is absent, so a mis-kinded or downgraded journal
	// event cannot survive a rebuild undetected.
	if err := ensureAllocationEvent(ctx, conn, s.projectID, id, worktreeID, path, allocationSeq, reconciledKind, journal); err != nil {
		return 0, nil, err
	}
	// A cross-worktree-adopted entity (aira id in A, a file in B) replays from
	// the mint receipt as state='allocated' at A's path, but the file is scanned
	// here in B. Re-point the still-allocated row at the scanned file's
	// path/worktree -- the same allocated->file resolution the materialise step
	// performs -- so Check does not fabricate an E_ID_UNRESOLVED against the
	// empty A path. Guarded to state='allocated' (never moves a
	// materialised/retired row) and to a genuine path change (no-op otherwise).
	if _, err := conn.ExecContext(ctx, `UPDATE allocations SET path=?, worktree_id=?
        WHERE project_id=? AND prefix=? AND number=? AND suffix=? AND state='allocated' AND path<>?`,
		path, worktreeID, s.projectID, prefix, number, suffix, path); err != nil {
		return 0, nil, err
	}
	if !receiptKeys[receiptKey(s.projectID, id, allocationSeq)] {
		return allocationSeq, &AllocationReceipt{ProjectID: s.projectID, WorktreeID: allocationWorktree,
			ID: id, Path: allocationPath, Seq: allocationSeq, State: "recovered", Kind: normaliseKind(allocationKind)}, nil
	}
	return allocationSeq, nil, nil
}

// ensureAllocationEvent validates or reconstructs the allocation event for a
// recovered allocation. kind is the already-reconciled entity kind (from
// reconcileAllocationKind); the payload digest is validated strictly against it,
// so a journal event whose kind-inclusive digest disagrees with the reconciled
// kind — a coordinated tamper of DB/receipt/path/registry that missed the
// journal — is caught as E_JOURNAL_CORRUPT.
func ensureAllocationEvent(ctx context.Context, conn *sql.Conn, project, id, worktreeID, path string, seq int64, kind string, journal []eventRecord) error {
	fromJournal, journaled := journalEventFor(journal, project, seq)
	verb, target, payload := "id.allocate", id, allocationEventDigest("id.allocate", id, kind)
	if fromJournal.ProjectID != "" {
		if fromJournal.Target != id {
			// Name the conflicting allocation's PATH, not just the two ids
			// (AIRA-93). The message used to read "duplicate project/seq …/1 has
			// target AIRA-1 and LIFE-1" and leave the reader with no way to tell
			// which of the two entries is the intruder or where it came from. The
			// path is what makes it obvious: the entries that corrupted this
			// repository's own journal carry /tmp/TestInitAdopts…/ and
			// /tmp/TestSkillExamples…/ paths, i.e. they were written by a test
			// working directory that resolved to this project's id.
			return fmt.Errorf("E_JOURNAL_CORRUPT: duplicate project/seq %s/%d has target %s and %s (conflicting allocation path %s; inspect <common>/aira/receipts.jsonl)", project, seq, fromJournal.Target, id, path)
		}
		if fromJournal.PayloadDigest != allocationEventDigest(fromJournal.Verb, fromJournal.Target, kind) {
			return fmt.Errorf("E_JOURNAL_CORRUPT: event %s/%d has invalid payload digest", project, seq)
		}
		verb = fromJournal.Verb
	} else {
		var existing eventRecord
		err := conn.QueryRowContext(ctx, `SELECT project_id, seq, at_wall, actor, verb, target, payload_digest FROM events WHERE project_id=? AND seq=?`, project, seq).
			Scan(&existing.ProjectID, &existing.Seq, &existing.At, &existing.Actor, &existing.Verb, &existing.Target, &existing.PayloadDigest)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := conn.ExecContext(ctx, `INSERT INTO events(project_id,seq,at_wall,actor,verb,target,payload_digest,journaled) VALUES(?,?,?,'aira',?,?,?,0)`,
				project, seq, time.Now().UTC().Format(time.RFC3339Nano), verb, target, payload); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if existing.Target != id {
			return fmt.Errorf("E_JOURNAL_CORRUPT: duplicate project/seq %s/%d has different payload", project, seq)
		} else if existing.PayloadDigest != allocationEventDigest(existing.Verb, existing.Target, kind) {
			return fmt.Errorf("E_JOURNAL_CORRUPT: event %s/%d has invalid payload digest", project, seq)
		} else {
			verb = existing.Verb
		}
	}
	_, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO outbox(project_id,seq,worktree_id,path,verb,precondition_digest,intended_digest,intended_bytes,materialised,journaled,allocation_id)
		VALUES(?, ?, ?, ?, ?, '', '', NULL, 1, ?, ?)`, project, seq, worktreeID, path, verb, boolInt(journaled), id)
	return err
}

func (s *Store) withImmediate(ctx context.Context, fn func(*sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return translateDBError(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return translateDBError(err)
	}
	if err := fn(conn); err != nil {
		if rollbackErr := rollbackConn(conn); rollbackErr != nil {
			discardConn(conn)
			return translateDBError(fmt.Errorf("%w; rollback failed: %v", err, rollbackErr))
		}
		return translateDBError(err)
	}
	if s.beforeCommit != nil {
		s.beforeCommit()
	}
	// Check cancellation BEFORE entering COMMIT so an expired caller rolls back
	// cleanly; once COMMIT starts, run it with context.Background() so SQLite
	// never commits a transaction while returning a spurious DeadlineExceeded.
	if err := ctx.Err(); err != nil {
		if rollbackErr := rollbackConn(conn); rollbackErr != nil {
			discardConn(conn)
			return translateDBError(fmt.Errorf("%w; rollback failed: %v", err, rollbackErr))
		}
		return translateDBError(err)
	}
	if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
		if rollbackErr := rollbackConn(conn); rollbackErr != nil {
			discardConn(conn)
			return translateDBError(fmt.Errorf("%w; rollback failed: %v", err, rollbackErr))
		}
		return translateDBError(err)
	}
	return nil
}

func rollbackConn(conn *sql.Conn) error {
	_, err := conn.ExecContext(context.Background(), "ROLLBACK")
	return err
}

func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(driverConn any) error {
		if closer, ok := driverConn.(io.Closer); ok {
			return closer.Close()
		}
		return nil
	})
}

func translateDBError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrDBBusy) || strings.Contains(strings.ToLower(err.Error()), "database is locked") {
		return fmt.Errorf("%w: %v", ErrDBBusy, err)
	}
	return err
}

func nextNumber(ctx context.Context, conn *sql.Conn, project, prefix string) (int64, error) {
	var next int64
	err := conn.QueryRowContext(ctx, `SELECT next_number FROM id_counters WHERE project_id=? AND prefix=?`, project, prefix).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		next = 1
		if _, err := conn.ExecContext(ctx, `INSERT INTO id_counters(project_id, prefix, next_number) VALUES(?, ?, 2)`, project, prefix); err != nil {
			return 0, err
		}
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, `UPDATE id_counters SET next_number=? WHERE project_id=? AND prefix=?`, next+1, project, prefix); err != nil {
		return 0, err
	}
	return next, nil
}

func nextSequence(ctx context.Context, conn *sql.Conn, project string) (int64, error) {
	var next int64
	err := conn.QueryRowContext(ctx, `SELECT next_seq FROM event_counters WHERE project_id=?`, project).Scan(&next)
	// AIRA-301: a counter row that does not exist, or is below 1, was never set
	// from the shared audit log, so a number handed out from it could collide
	// with one the log already holds. Refuse inside the caller's transaction,
	// which rolls back.
	if errors.Is(err, sql.ErrNoRows) || err == nil && next < 1 {
		return 0, reconcileRequiredError(project)
	}
	if err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, `UPDATE event_counters SET next_seq=? WHERE project_id=?`, next+1, project); err != nil {
		return 0, err
	}
	return next, nil
}

func reconcileRequiredError(project string) error {
	return fmt.Errorf("E_RECONCILE_REQUIRED: this AIRA state has not read the audit log of project %s, so its counters cannot be trusted. If this is your repository and your usual AIRA state, run 'aira reconcile --rebuild' (or 'aira check'). If you did not expect to be in this repository, stop: rebuilding would make this state a writer of its log. Nothing was committed.", project)
}

func insertEvent(ctx context.Context, conn *sql.Conn, project string, seq int64, verb, target string) error {
	return insertEventActor(ctx, conn, project, seq, "aira", verb, target)
}

func insertEventActor(ctx context.Context, conn *sql.Conn, project string, seq int64, actor, verb, target string) error {
	payload := digestBytes([]byte(verb + "\x00" + target))
	_, err := conn.ExecContext(ctx, `INSERT INTO events(project_id, seq, at_wall, actor, verb, target, payload_digest)
        VALUES(?, ?, ?, ?, ?, ?, ?)`, project, seq, time.Now().UTC().Format(time.RFC3339Nano), actor, verb, target, payload)
	return err
}

// allocationEventDigest binds the entity kind into an allocation-bearing event's
// authenticated payload digest. A ticket allocation keeps the pre-M9 two-part
// digest — kind is the legacy default, so existing ticket journals validate
// unchanged — while any non-ticket kind gets an explicit three-part digest, so
// the journal is an independent cross-check source for kind. A kind tamper that
// changes the DB/receipt/path/registry but leaves the journal is then caught as a
// digest disagreement in ensureAllocationEvent. digestBytes is unkeyed, so this
// detects inconsistent corruption/tamper across sources, not a fully consistent
// rewrite of every source (an unkeyed hash cannot, and that is out of scope).
func allocationEventDigest(verb, id, kind string) string {
	if normaliseKind(kind) == kindTicket {
		return digestBytes([]byte(verb + "\x00" + id))
	}
	return digestBytes([]byte(verb + "\x00" + id + "\x00" + normaliseKind(kind)))
}

// insertAllocationEvent writes an allocation-bearing event with the kind-inclusive
// payload digest. Used by every path that establishes an allocation's kind
// (id.allocate, requirement.create, requirement.import); ticket.create keeps the
// plain insertEvent, which allocationEventDigest reproduces byte-for-byte.
func insertAllocationEvent(ctx context.Context, conn *sql.Conn, project string, seq int64, verb, id, kind string) error {
	payload := allocationEventDigest(verb, id, kind)
	_, err := conn.ExecContext(ctx, `INSERT INTO events(project_id, seq, at_wall, actor, verb, target, payload_digest)
        VALUES(?, ?, ?, 'aira', ?, ?, ?)`, project, seq, time.Now().UTC().Format(time.RFC3339Nano), verb, id, payload)
	return err
}

// validJournalEventDigest is the weak, kind-agnostic well-formedness gate used
// when replaying the journal into the events index. It accepts the legacy
// two-part digest for any event, and the three-part kind-inclusive digest only
// for allocation-bearing verbs (the only non-ticket kind is requirement). The
// strict binding against the reconciled kind is enforced in ensureAllocationEvent.
func validJournalEventDigest(verb, target, digest string) bool {
	if digest == digestBytes([]byte(verb+"\x00"+target)) {
		return true
	}
	switch verb {
	case "id.allocate", "requirement.create", "requirement.import":
		return digest == digestBytes([]byte(verb+"\x00"+target+"\x00"+kindRequirement))
	}
	return false
}

func (s *Store) ticketPath(id string) string {
	return filepath.Join(s.root, ".aira", "tickets", id+".md")
}

func (s *Store) pathLockFor(worktreeID, path string) string {
	triple := s.projectID + "\x00" + worktreeID + "\x00" + path
	return filepath.Join(s.commonDir, "aira", "locks", "path-"+digestBytes([]byte(triple))+".lock")
}

// splitTicketID is the ONE parser for a stored id (AIRA-237 Task 3 collapsed
// prefixOf/numberOf into it). It splits the prefix on the last '-', peels an
// optional single trailing split-suffix letter (`BL-10a` -> ("BL", 10, "a")),
// and parses the numeric part; a plain id has an empty suffix (`BL-10` ->
// ("BL", 10, "")). Allocation-keying callers carry all three so a suffixed
// child stays distinct from its plain twin in the allocations PK; the number-
// only maxima/HWM callers ignore the suffix (the allocator mints numbers, never
// suffixes). It must only be reached with a well-formed id: a dash-less string
// slices out of range, so every caller validates (domain.ValidateID) first,
// exactly as prefixOf/numberOf required.
func splitTicketID(id string) (prefix string, number int, suffix string) {
	idx := strings.LastIndexByte(id, '-')
	prefix = id[:idx]
	tail := id[idx+1:]
	if n := len(tail); n > 0 {
		if c := tail[n-1]; c >= 'a' && c <= 'z' {
			suffix = tail[n-1:]
			tail = tail[:n-1]
		}
	}
	number, _ = strconv.Atoi(tail)
	return prefix, number, suffix
}

// validPrefix accepts a bare prefix (A-Z, len>=2, e.g. "BL") or ONE composed
// <id_prefix>-<PREFIX> shape (AIRA-237 Task 1, e.g. "FEE-BL"): at most one '-'
// separator, each segment A-Z and len>=2. It rejects arbitrary hyphens
// ("FEE-BL-X"), a trailing separator ("FEE-"), and lowercase. Task 3 does not
// widen this further (the compound is only ever formed by composition).
func validPrefix(prefix string) bool {
	if prefix == "" {
		return false
	}
	segments := strings.Split(prefix, "-")
	if len(segments) > 2 {
		return false
	}
	for _, segment := range segments {
		if len(segment) < 2 {
			return false
		}
		for _, r := range segment {
			if r < 'A' || r > 'Z' {
				return false
			}
		}
	}
	return true
}

// validIDPrefix reports whether p is a valid per-project namespacing prefix:
// plain A-Z, len>=2 (AIRA-237 Task 1). No hyphen — the compound is only ever
// composed, never authored.
func validIDPrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	for _, r := range p {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

// registerPrefixes composes and registers a project's ticket and requirement
// prefixes into s.prefixes, retaining s.idPrefix (AIRA-237 Task 1). When
// idPrefix is set, each bare prefix P is registered as the composed key
// <idPrefix>-P, so prefix_ownership and id_counters own the compound (FEE-BL)
// and every stored/keyed/filenamed id is the full FEE-BL-123. It refuses an
// id_prefix that is also a project prefix (the segment-count prepend rule would
// be ambiguous).
func (s *Store) registerPrefixes(idPrefix string, ticketPrefixes, requirementPrefixes []string) error {
	idPrefix = strings.ToUpper(strings.TrimSpace(idPrefix))
	if idPrefix != "" && !validIDPrefix(idPrefix) {
		return fmt.Errorf("E_CONFIG_INVALID: invalid id_prefix %q", idPrefix)
	}
	s.idPrefix = idPrefix
	compose := func(bare string) (string, error) {
		up := strings.ToUpper(bare)
		if idPrefix != "" && up == idPrefix {
			return "", fmt.Errorf("E_CONFIG_INVALID: id_prefix %q must not also be a project prefix", idPrefix)
		}
		key := up
		if idPrefix != "" {
			key = idPrefix + "-" + up
		}
		if !validPrefix(key) {
			return "", fmt.Errorf("E_ID_INVALID: invalid prefix %q", bare)
		}
		return key, nil
	}
	for _, bare := range ticketPrefixes {
		key, err := compose(bare)
		if err != nil {
			return err
		}
		s.prefixes[key] = kindTicket
	}
	for _, bare := range requirementPrefixes {
		key, err := compose(bare)
		if err != nil {
			return err
		}
		if existing, dup := s.prefixes[key]; dup && existing != kindRequirement {
			// Prefixes are disjoint by kind: a prefix may not be both a ticket
			// and a requirement prefix.
			return fmt.Errorf("E_PREFIX_OWNERSHIP_CONFLICT: prefix %q registered as both ticket and requirement", key)
		}
		s.prefixes[key] = kindRequirement
	}
	return nil
}

// IDPrefix returns this project's namespacing prefix ("" when none).
func (s *Store) IDPrefix() string { return s.idPrefix }

// CanonicalID is the exported façade over canonicalID for the core faces.
func (s *Store) CanonicalID(raw string) string { return s.canonicalID(raw) }

// DisplayID is the exported façade over displayID for the core faces.
func (s *Store) DisplayID(value string) string { return s.displayID(value) }

// canonicalID prepends the project's id_prefix to a human-typed id (or bare
// prefix, for `aira id`) when — and only when — doing so names a registered
// prefix (AIRA-237 Task 1). It is idempotent: an already-compound id copied
// from aira's own output (FEE-BL-123) has first segment FEE, and FEE-FEE is not
// registered, so it passes through unchanged. This is NOT a HasPrefix test,
// which would double-prepend or mangle an unrelated id.
func (s *Store) canonicalID(raw string) string {
	if s.idPrefix == "" || raw == "" {
		return raw
	}
	seg1 := raw
	if i := strings.IndexByte(raw, '-'); i >= 0 {
		seg1 = raw[:i]
	}
	if _, ok := s.prefixes[s.idPrefix+"-"+strings.ToUpper(seg1)]; ok {
		return s.idPrefix + "-" + raw
	}
	return raw
}

// displayID strips the project's id_prefix from a stored compound id for
// human-facing output (AIRA-237 Task 1), the exact inverse of canonicalID. It
// strips iff the value's first two segments name a registered composed prefix,
// so a value that merely begins with the id_prefix text but is not one of this
// project's ids is left intact.
func (s *Store) displayID(value string) string {
	if s.idPrefix == "" || value == "" {
		return value
	}
	head := s.idPrefix + "-"
	if !strings.HasPrefix(value, head) {
		return value
	}
	rest := value[len(head):]
	seg2 := rest
	if i := strings.IndexByte(rest, '-'); i >= 0 {
		seg2 = rest[:i]
	}
	if _, ok := s.prefixes[s.idPrefix+"-"+strings.ToUpper(seg2)]; ok {
		return rest
	}
	return value
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func fileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return digestBytes(data), nil
}

func writeAtomic(path string, data []byte, seq int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".aira-tmp-"+strconv.FormatInt(seq, 10))
	var f *os.File
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		f, err = os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0o644)
		if err == nil {
			break
		}
		if (!errors.Is(err, os.ErrExist) && !errors.Is(err, unix.ELOOP)) || attempt == 1 {
			return err
		}
		if removeErr := os.Remove(tmp); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return removeErr
		}
	}
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		_ = f.Close()
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	err = dir.Sync()
	_ = dir.Close()
	cleanup = false
	return err
}

func acquireLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func acquireLockBounded(ctx context.Context, path string, timeout time.Duration) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(int(f.Fd()))
	if timeout <= 0 {
		timeout = journalLockTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		default:
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
			_ = f.Close()
			return nil, fmt.Errorf("timed out acquiring journal lock %s", path)
		case <-ticker.C:
		}
	}
}

func appendJSONLine(path string, value any, lockPath string) error {
	lock, err := acquireLock(lockPath)
	if err != nil {
		return err
	}
	defer unlockFile(lock)
	f, err := openAppendFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := repairJSONLTail(f); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if err := appendJSONValue(f, value); err != nil {
		return err
	}
	return f.Sync()
}

func appendEventIfMissing(path string, event eventRecord, lockPath string) error {
	lock, err := acquireLock(lockPath)
	if err != nil {
		return err
	}
	defer unlockFile(lock)
	return appendEventIfMissingLocked(path, event)
}

func appendEventIfMissingBounded(ctx context.Context, path string, event eventRecord, lockPath string, timeout time.Duration) error {
	lock, err := acquireLockBounded(ctx, lockPath, timeout)
	if err != nil {
		return err
	}
	defer unlockFile(lock)
	return appendEventIfMissingLocked(path, event)
}

// sameJournalLine reports whether two records of one project and sequence
// number are the same journal line: actor, time, verb, target and digest.
func sameJournalLine(a, b eventRecord) bool {
	return a.At == b.At && a.Actor == b.Actor && a.Verb == b.Verb && a.Target == b.Target && a.PayloadDigest == b.PayloadDigest
}

func appendEventIfMissingLocked(path string, event eventRecord) error {
	f, err := openAppendFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syncDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := repairJSONLTail(f); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	curSize := info.Size()
	hwm, hwmOK := readJSONLHWM(path)
	maxSeq := event.Seq
	singleProject := true
	if curSize > 0 && !(hwmOK && hwm.size == curSize && hwm.projectID == event.ProjectID && event.Seq > 0 && hwm.maxSeq > 0 && event.Seq > hwm.maxSeq) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		var scannedMax int64
		dec := json.NewDecoder(f)
		found := false
		for {
			var existing eventRecord
			err := dec.Decode(&existing)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("%w: %v", errJournalMalformed, err)
			}
			if existing.ProjectID != event.ProjectID {
				singleProject = false
			} else if existing.Seq > scannedMax {
				scannedMax = existing.Seq
			}
			if existing.ProjectID == event.ProjectID && existing.Seq == event.Seq {
				if !sameJournalLine(existing, event) {
					return fmt.Errorf("%w: duplicate project/seq %s/%d has different identity", errJournalKeyConflict, event.ProjectID, event.Seq)
				}
				found = true
			}
		}
		if scannedMax > maxSeq {
			maxSeq = scannedMax
		}
		if found {
			if err := syncFile(f); err != nil {
				return err
			}
			if singleProject && maxSeq > 0 {
				writeJSONLHWM(path, curSize, maxSeq, event.ProjectID)
			}
			return nil
		}
	} else if hwmOK && hwm.size == curSize && hwm.projectID == event.ProjectID && hwm.maxSeq > maxSeq {
		maxSeq = hwm.maxSeq
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if err := appendJSONValue(f, event); err != nil {
		return err
	}
	if err := syncFile(f); err != nil {
		return err
	}
	if singleProject && maxSeq > 0 {
		if after, statErr := f.Stat(); statErr == nil {
			writeJSONLHWM(path, after.Size(), maxSeq, event.ProjectID)
		}
	}
	return nil
}

type jsonlHWM struct {
	size      int64
	maxSeq    int64
	projectID string
}

func readJSONLHWM(jsonlPath string) (jsonlHWM, bool) {
	data, err := os.ReadFile(jsonlPath + ".hwm")
	if err != nil {
		return jsonlHWM{}, false
	}
	parts := strings.SplitN(strings.TrimSpace(string(data)), "\t", 3)
	if len(parts) != 3 {
		return jsonlHWM{}, false
	}
	sz, err1 := strconv.ParseInt(parts[0], 10, 64)
	seq, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || sz < 0 || seq <= 0 || parts[2] == "" {
		return jsonlHWM{}, false
	}
	return jsonlHWM{size: sz, maxSeq: seq, projectID: parts[2]}, true
}

func writeJSONLHWM(jsonlPath string, size, maxSeq int64, projectID string) {
	if size < 0 || maxSeq <= 0 || projectID == "" || strings.ContainsAny(projectID, "\t\r\n") {
		return
	}
	line := strconv.FormatInt(size, 10) + "\t" + strconv.FormatInt(maxSeq, 10) + "\t" + projectID + "\n"
	hwmPath := jsonlPath + ".hwm"
	tmpPath := hwmPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(line), 0o644); err != nil {
		return
	}
	_ = os.Rename(tmpPath, hwmPath)
}

func syncFile(f *os.File) error {
	if beforeFileSync != nil {
		if err := beforeFileSync(f); err != nil {
			return err
		}
	}
	return f.Sync()
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if beforeDirSync != nil {
		if err := beforeDirSync(dir); err != nil {
			return err
		}
	}
	return dir.Sync()
}

func openAppendFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
}

func appendJSONValue(f *os.File, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

func repairJSONLTail(f *os.File) error {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	cut := bytes.LastIndexByte(data, '\n')
	if cut < 0 {
		cut = 0
	} else {
		cut++
	}
	tail := append([]byte(nil), data[cut:]...)
	if len(tail) > 0 {
		if err := preserveTornTail(f.Name(), tail); err != nil {
			return err
		}
	}
	if err := f.Truncate(int64(cut)); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	return f.Sync()
}

func preserveTornTail(path string, tail []byte) error {
	evidence := path + ".torn-tail-" + digestBytes(tail)[:16]
	evidenceFile, err := os.OpenFile(evidence, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := evidenceFile.Write(tail); err != nil {
		_ = evidenceFile.Close()
		return err
	}
	if err := evidenceFile.Sync(); err != nil {
		_ = evidenceFile.Close()
		return err
	}
	return evidenceFile.Close()
}

func unlockFile(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

func readRegistry(path string) ([]registryEntry, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var entries []registryEntry
	dec := json.NewDecoder(f)
	for {
		var entry registryEntry
		err := dec.Decode(&entry)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("E_CONFIG_INVALID: registry: %w", err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// ListRegistryEntries returns the intact registry breadcrumbs used by daemon
// discovery. A crash-torn final JSONL record is ignored, matching the tail
// repair performed before registry appends; malformed completed records still
// fail the read.
func ListRegistryEntries(path string) ([]RegistryEntry, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []RegistryEntry
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var entry RegistryEntry
		err := dec.Decode(&entry)
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			if isTornRegistryTail(data, dec.InputOffset()) {
				return entries, nil
			}
			return nil, fmt.Errorf("E_CONFIG_INVALID: registry: %w", err)
		}
		entries = append(entries, entry)
	}
}

func isTornRegistryTail(data []byte, decodedOffset int64) bool {
	if len(data) == 0 || data[len(data)-1] == '\n' {
		return false
	}
	start := int(decodedOffset)
	for start < len(data) {
		switch data[start] {
		case ' ', '\t', '\r', '\n':
			start++
		default:
			return start > bytes.LastIndexByte(data, '\n')
		}
	}
	return false
}

func discoverWorktrees(root, projectID string, registry []registryEntry) ([]registryEntry, error) {
	byRoot := map[string]registryEntry{}
	for _, entry := range registry {
		if entry.ProjectID != projectID || entry.Root == "" {
			continue
		}
		absolute, err := filepath.Abs(entry.Root)
		if err != nil {
			return nil, err
		}
		entry.Root = absolute
		byRoot[absolute] = entry
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if _, ok := byRoot[absoluteRoot]; !ok {
		byRoot[absoluteRoot] = registryEntry{ProjectID: projectID, WorktreeID: "current", Root: absoluteRoot}
	}
	if _, err := os.Stat(absoluteRoot); err != nil {
		return sortedRegistryEntries(byRoot), nil
	}
	out, stderr, err := runGit(absoluteRoot, "worktree", "list", "--porcelain")
	if err != nil {
		if isNotGitRepository(stderr) {
			return sortedRegistryEntries(byRoot), nil
		}
		return nil, fmt.Errorf("E_GIT_SCAN: worktree list: %w: %s", err, strings.TrimSpace(stderr))
	}
	var worktreeRoot string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			worktreeRoot = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		case line == "" && worktreeRoot != "":
			if err := addDiscoveredWorktree(byRoot, projectID, worktreeRoot); err != nil {
				return nil, err
			}
			worktreeRoot = ""
		}
	}
	if worktreeRoot != "" {
		if err := addDiscoveredWorktree(byRoot, projectID, worktreeRoot); err != nil {
			return nil, err
		}
	}
	return sortedRegistryEntries(byRoot), nil
}

func addDiscoveredWorktree(byRoot map[string]registryEntry, projectID, root string) error {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if _, ok := byRoot[absolute]; ok {
		return nil
	}
	if candidateInfo, err := os.Stat(absolute); err == nil {
		for existingRoot := range byRoot {
			existingInfo, err := os.Stat(existingRoot)
			if err == nil && os.SameFile(existingInfo, candidateInfo) {
				return nil
			}
		}
	}
	byRoot[absolute] = registryEntry{ProjectID: projectID, WorktreeID: "worktree-" + digestBytes([]byte(absolute))[:16], Root: absolute}
	return nil
}

func sortedRegistryEntries(byRoot map[string]registryEntry) []registryEntry {
	roots := make([]string, 0, len(byRoot))
	for root := range byRoot {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	entries := make([]registryEntry, 0, len(roots))
	for _, root := range roots {
		entries = append(entries, byRoot[root])
	}
	return entries
}

func isNotGitRepository(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "not a git repository") || strings.Contains(output, "not a git work tree")
}

func runGit(root string, args ...string) (string, string, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Env = append(gitcontext.ScrubbedEnvironment(), "LC_ALL=C", "LANG=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func validGitRoot(root string) (bool, string, error) {
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, "worktree root does not exist", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("E_GIT_SCAN: stat worktree root: %w", err)
	}
	if !info.IsDir() {
		return false, "worktree root is not a directory", nil
	}
	top, stderr, err := runGit(root, "rev-parse", "--show-toplevel")
	if err != nil {
		if isNotGitRepository(stderr) {
			return false, fmt.Sprintf("rev-parse: %v: %s", err, strings.TrimSpace(stderr)), nil
		}
		return false, "", fmt.Errorf("E_GIT_SCAN: rev-parse: %w: %s", err, strings.TrimSpace(stderr))
	}
	topPath := strings.TrimSpace(top)
	topInfo, err := os.Stat(topPath)
	if err != nil {
		return false, "", fmt.Errorf("E_GIT_SCAN: stat git top-level %q: %w", topPath, err)
	}
	if !os.SameFile(info, topInfo) {
		return false, fmt.Sprintf("git top-level %q does not identify root %q", topPath, root), nil
	}
	return true, "", nil
}

func readReceipts(path string) ([]AllocationReceipt, error) {
	records, err := readJSONLRecords(path)
	if err != nil {
		return nil, fmt.Errorf("E_RECEIPT_IO: %w", err)
	}
	var receipts []AllocationReceipt
	for _, record := range records {
		var receipt AllocationReceipt
		if err := json.Unmarshal(record, &receipt); err != nil {
			return nil, fmt.Errorf("E_RECEIPT_IO: malformed receipts: %w", err)
		}
		receipts = append(receipts, receipt)
	}
	return receipts, nil
}

func readJournal(path string) ([]eventRecord, error) {
	records, err := readJSONLRecords(path)
	if err != nil {
		return nil, fmt.Errorf("E_JOURNAL_CORRUPT: %w", err)
	}
	var events []eventRecord
	seen := map[string]eventRecord{}
	for _, record := range records {
		var event eventRecord
		if err := json.Unmarshal(record, &event); err != nil {
			return nil, fmt.Errorf("E_JOURNAL_CORRUPT: %w", err)
		}
		key := fmt.Sprintf("%s\x00%d", event.ProjectID, event.Seq)
		// The full line identity, as every other journal comparison uses it
		// (sameJournalLine): two lines at one sequence number that differ only
		// in actor or time are two events, not one line written twice.
		if prior, ok := seen[key]; ok && !sameJournalLine(prior, event) {
			return nil, fmt.Errorf("E_JOURNAL_CORRUPT: duplicate project/seq %s/%d has different payload", event.ProjectID, event.Seq)
		}
		seen[key] = event
		events = append(events, event)
	}
	return events, nil
}

func readJSONLRecords(path string) ([][]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lines := bytes.Split(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		tail := lines[len(lines)-1]
		if len(bytes.TrimSpace(tail)) > 0 && !json.Valid(tail) {
			if err := preserveTornTail(path, tail); err != nil {
				return nil, err
			}
			lines = lines[:len(lines)-1]
		}
	}
	records := make([][]byte, 0, len(lines))
	for _, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var record json.RawMessage
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, fmt.Errorf("malformed JSONL record: %w", err)
		}
		records = append(records, append([]byte(nil), record...))
	}
	return records, nil
}

func recordScanFindingConn(ctx context.Context, conn *sql.Conn, project, root string, entry registryEntry, finding CheckFinding) error {
	rootPath := repoPath(root, entry.Root)
	subject := filepath.ToSlash(filepath.Join(rootPath, finding.Subject))
	if rootPath == "." {
		subject = finding.Subject
	}
	return upsertReconciliationFinding(ctx, conn, project, entry.WorktreeID, "scan:"+entry.WorktreeID+":"+finding.Code+":"+digestBytes([]byte(subject)), finding.Code, subject, finding.Message)
}

func recordRebuildFindingConn(ctx context.Context, conn *sql.Conn, project string, entry registryEntry, reason string) error {
	return upsertReconciliationFinding(ctx, conn, project, entry.WorktreeID, "rebuild:git-root:"+digestBytes([]byte(entry.Root)), "E_GIT_SCAN", entry.Root, reason)
}

// scanTickets returns the canonical tickets, scan findings, and the exact set
// of ticket paths excluded from the canonical scan. Readiness uses that set as
// its graph-establishment boundary, independent of the finding code catalog.
func scanTickets(root, worktreeID, project string) ([]scannedTicket, []CheckFinding, map[string]struct{}, bool, error) {
	if scanTicketsHook != nil {
		scanTicketsHook()
	}
	dir := filepath.Join(root, ".aira", "tickets")
	entries, err := os.ReadDir(dir)
	directoryMissing := false
	if errors.Is(err, os.ErrNotExist) {
		entries = nil
		directoryMissing = true
	}
	if err != nil && !directoryMissing {
		return nil, nil, nil, false, err
	}
	firstNames := scanEntityNames(entries)
	seen := map[string]string{}
	resultByID := map[string]int{}
	var result []scannedTicket
	var findings []CheckFinding
	excludedTicketPaths := make(map[string]struct{})
	exclude := func(path string) {
		excludedTicketPaths[repoPath(root, path)] = struct{}{}
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, outcome, err := readRegularTicket(path)
		if outcome == scanReadInconclusive {
			return nil, nil, nil, true, nil
		}
		if err != nil {
			if isTicketFileInvalidCode(ErrorCode(err)) {
				findings = append(findings, scanFinding(root, path, err))
				exclude(path)
				continue
			}
			return nil, nil, nil, false, err
		}
		ticket, body, err := domain.ParseTicket(data)
		if err != nil {
			findings = append(findings, scanFinding(root, path, err))
			exclude(path)
			continue
		}
		if ticket.Project != project {
			findings = append(findings, scanFinding(root, path, fmt.Errorf("E_PROJECT_MISMATCH: ticket project %q does not match configured project %q", ticket.Project, project)))
		}
		if prior, ok := seen[ticket.ID]; ok {
			findings = append(findings, scanFinding(root, path, fmt.Errorf("E_DUPLICATE_ID: %s and %s in worktree %s", repoPath(root, prior), repoPath(root, path), worktreeID)))
			exclude(prior)
			exclude(path)
			if index, ok := resultByID[ticket.ID]; ok {
				result = append(result[:index], result[index+1:]...)
				delete(resultByID, ticket.ID)
				for id, currentIndex := range resultByID {
					if currentIndex > index {
						resultByID[id] = currentIndex - 1
					}
				}
			}
			continue
		}
		seen[ticket.ID] = path
		if filepath.Base(path) != ticket.ID+".md" {
			findings = append(findings, scanFinding(root, path, fmt.Errorf("E_CONFIG_INVALID: filename/frontmatter mismatch %s", repoPath(root, path))))
			exclude(path)
			continue
		}
		resultByID[ticket.ID] = len(result)
		result = append(result, scannedTicket{WorktreeID: worktreeID, Root: root, Path: path, Ticket: ticket, Body: body, Digest: digestBytes(data)})
	}
	secondEntries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		if directoryMissing {
			return result, findings, excludedTicketPaths, false, nil
		}
		return nil, nil, nil, true, nil
	}
	if err != nil {
		return nil, nil, nil, false, err
	}
	if !sameScanEntityNames(firstNames, scanEntityNames(secondEntries)) {
		return nil, nil, nil, true, nil
	}
	return result, findings, excludedTicketPaths, false, nil
}

func ticketIDFromFilename(path string) (string, bool) {
	base := filepath.Base(filepath.FromSlash(path))
	if !strings.HasSuffix(base, ".md") {
		return "", false
	}
	id := strings.TrimSuffix(base, ".md")
	return id, domain.ValidateID(id) == nil
}

func scanFinding(root, path string, err error) CheckFinding {
	code := ErrorCode(err)
	if code == "E_INTERNAL" {
		code = "E_CONFIG_INVALID"
	}
	detail := strings.TrimSpace(strings.TrimPrefix(err.Error(), code+":"))
	return CheckFinding{Code: code, Subject: repoPath(root, path), Message: code + ": " + detail, Kind: "fail"}
}

func scanRefMax(root string) (map[string]int64, error) {
	result := map[string]int64{}
	out, stderr, err := runGit(root, "for-each-ref", "--format=%(refname)")
	if err != nil {
		if isNotGitRepository(stderr) {
			return result, nil
		}
		return nil, fmt.Errorf("E_GIT_SCAN: for-each-ref: %w: %s", err, strings.TrimSpace(stderr))
	}
	for _, ref := range strings.Split(strings.TrimSpace(out), "\n") {
		if ref == "" {
			continue
		}
		paths, stderr, err := runGit(root, "ls-tree", "-r", "--name-only", ref, "--", ".aira/tickets")
		if err != nil {
			if isNotGitRepository(stderr) {
				return result, nil
			}
			return nil, fmt.Errorf("E_GIT_SCAN: ls-tree %s: %w: %s", ref, err, strings.TrimSpace(stderr))
		}
		for _, path := range strings.Split(strings.TrimSpace(string(paths)), "\n") {
			base := filepath.Base(path)
			if !strings.HasSuffix(base, ".md") {
				continue
			}
			id := strings.TrimSuffix(base, ".md")
			if err := domain.ValidateID(id); err != nil {
				continue
			}
			prefix, number, _ := splitTicketID(id) // number-only
			if int64(number) > result[prefix] {
				result[prefix] = int64(number)
			}
		}
	}
	return result, nil
}

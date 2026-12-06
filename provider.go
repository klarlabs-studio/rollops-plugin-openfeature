// Package openfeature stores reviewed Rollops feature flags and serves their
// committed definitions to flagd.
package openfeature

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"go.klarlabs.de/rollops/pkg/plugin"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS flags (
    environment TEXT NOT NULL,
    flag TEXT NOT NULL,
    revision TEXT NOT NULL,
    percentage INTEGER NOT NULL CHECK (percentage BETWEEN 0 AND 100),
    disabled INTEGER NOT NULL CHECK (disabled IN (0, 1)),
    PRIMARY KEY (environment, flag)
);
CREATE TABLE IF NOT EXISTS receipts (
    environment TEXT NOT NULL,
    flag TEXT NOT NULL,
    request_key TEXT NOT NULL,
    expected_revision TEXT NOT NULL,
    revision TEXT NOT NULL,
    percentage INTEGER NOT NULL CHECK (percentage BETWEEN 0 AND 100),
    disabled INTEGER NOT NULL CHECK (disabled IN (0, 1)),
    PRIMARY KEY (environment, flag, request_key),
    FOREIGN KEY (environment, flag) REFERENCES flags (environment, flag)
);
`

// Store is the authoritative flag backend. Each writer and reader can open an
// independent connection to the same database on a local filesystem.
type Store struct {
	db *sql.DB
}

var _ plugin.ReviewedFlagProvider = (*Store)(nil)

// Open creates or opens a database and prepares the schema.
func Open(ctx context.Context, path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("openfeature: an absolute flag database path is required")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("openfeature: open flag database: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	store, err := OpenExisting(ctx, path, false)
	if err != nil {
		return nil, err
	}
	if err := store.provision(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("openfeature: prepare flag database: %w", err)
	}
	return store, nil
}

func (s *Store) provision(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("expected WAL journal mode, got %q", mode)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenExisting connects to a provisioned database without creating it or
// changing its schema. Use readOnly for a flagd sync server.
func OpenExisting(ctx context.Context, path string, readOnly bool) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("openfeature: an absolute flag database path is required")
	}
	query := url.Values{
		"mode":    {"rw"},
		"_pragma": {"busy_timeout(5000)", "foreign_keys(1)", "synchronous(FULL)"},
	}
	if readOnly {
		query.Set("mode", "ro")
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("openfeature: open existing flag database: %w", err)
	}
	return &Store{db: db}, nil
}

// Close releases this store's connection.
func (s *Store) Close() error { return s.db.Close() }

// Seed creates an initial flag without changing an existing flag.
func (s *Store) Seed(ctx context.Context, ref plugin.FlagRef, value plugin.FlagValue) error {
	initial := plugin.FlagSnapshot{Revision: newRevision(), Value: value}
	if err := validateRef(ref); err != nil {
		return err
	}
	if err := initial.Validate(); err != nil {
		return err
	}
	insert, err := s.db.ExecContext(ctx, `
        INSERT INTO flags (environment, flag, revision, percentage, disabled)
        VALUES (?, ?, ?, ?, ?) ON CONFLICT (environment, flag) DO NOTHING`,
		ref.Environment, ref.Flag, initial.Revision, value.Percentage, value.Disabled)
	if err != nil {
		return err
	}
	count, err := insert.RowsAffected()
	if err == nil && count != 1 {
		return errors.New("openfeature: flag already exists")
	}
	return err
}

// InspectFlag reports the current committed flag and revision.
func (s *Store) InspectFlag(ctx context.Context, ref plugin.FlagRef) (plugin.FlagSnapshot, error) {
	if err := validateRef(ref); err != nil {
		return plugin.FlagSnapshot{}, err
	}
	var current plugin.FlagSnapshot
	err := s.db.QueryRowContext(ctx, `
        SELECT revision, percentage, disabled FROM flags
        WHERE environment = ? AND flag = ?`, ref.Environment, ref.Flag).
		Scan(&current.Revision, &current.Value.Percentage, &current.Value.Disabled)
	return current, err
}

// ApplyReviewedFlag atomically checks the revision, saves a receipt, and
// changes exposure. Exact replays return the original result across restarts.
func (s *Store) ApplyReviewedFlag(ctx context.Context, update plugin.FlagUpdate) (plugin.FlagUpdateResult, error) {
	if err := validateRef(update.Ref); err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	if err := (plugin.FlagSnapshot{Revision: update.ExpectedRevision, Value: update.Desired}).Validate(); err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	if err := (plugin.FlagSnapshot{Revision: update.Key}).Validate(); err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// The first statement takes the write lock even if the revision differs.
	// A second connection cannot pass the same precondition while we commit.
	next := plugin.FlagSnapshot{Revision: newRevision(), Value: update.Desired}
	insert, err := tx.ExecContext(ctx, `
        INSERT INTO receipts (environment, flag, request_key, expected_revision, revision, percentage, disabled)
        SELECT environment, flag, ?, revision, ?, ?, ? FROM flags
        WHERE environment = ? AND flag = ? AND revision = ?
        ON CONFLICT (environment, flag, request_key) DO NOTHING`,
		update.Key, next.Revision, next.Value.Percentage, next.Value.Disabled,
		update.Ref.Environment, update.Ref.Flag, update.ExpectedRevision)
	if err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	count, err := insert.RowsAffected()
	if err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	if count == 0 {
		return replayReceipt(ctx, tx, update)
	}
	_, err = tx.ExecContext(ctx, `
        UPDATE flags SET revision = ?, percentage = ?, disabled = ?
        WHERE environment = ? AND flag = ?`,
		next.Revision, next.Value.Percentage, next.Value.Disabled, update.Ref.Environment, update.Ref.Flag)
	if err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	return plugin.FlagUpdateResult{Snapshot: &next}, nil
}

func replayReceipt(ctx context.Context, tx *sql.Tx, update plugin.FlagUpdate) (plugin.FlagUpdateResult, error) {
	var expected string
	var saved plugin.FlagSnapshot
	err := tx.QueryRowContext(ctx, `
        SELECT expected_revision, revision, percentage, disabled FROM receipts
        WHERE environment = ? AND flag = ? AND request_key = ?`, update.Ref.Environment, update.Ref.Flag, update.Key).
		Scan(&expected, &saved.Revision, &saved.Value.Percentage, &saved.Value.Disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return plugin.FlagUpdateResult{Conflict: true}, nil
	}
	if err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	if expected != update.ExpectedRevision || saved.Value != update.Desired {
		return plugin.FlagUpdateResult{Conflict: true}, nil
	}
	return plugin.FlagUpdateResult{Snapshot: &saved}, nil
}

func validateRef(ref plugin.FlagRef) error {
	if !validEnvironment(ref.Environment) || ref.Flag == "" || strings.TrimSpace(ref.Flag) != ref.Flag {
		return errors.New("openfeature: invalid flag reference")
	}
	return nil
}

func validEnvironment(environment string) bool {
	return environment != "" && strings.TrimSpace(environment) == environment &&
		environment != "." && environment != ".." && !strings.Contains(environment, "/")
}

func newRevision() string { return digest(rand.Text()) }

func digest(value string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(value))) }

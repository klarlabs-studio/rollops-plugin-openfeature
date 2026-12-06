package openfeature

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/pkg/flagconformance"
	"go.klarlabs.de/rollops/pkg/plugin"
)

func TestReviewedProvider(t *testing.T) {
	ref := plugin.FlagRef{Flag: "checkout", Environment: "production"}
	flagconformance.RunReviewed(t, func(t *testing.T) flagconformance.ReviewedFactory {
		path := filepath.Join(t.TempDir(), "flags.db")
		initial, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if err := initial.Seed(t.Context(), ref, plugin.FlagValue{Percentage: 25}); err != nil {
			_ = initial.Close()
			t.Fatal(err)
		}
		if err := initial.Close(); err != nil {
			t.Fatal(err)
		}
		return func(t *testing.T) plugin.ReviewedFlagProvider {
			return reopenStore(t, path, false)
		}
	}, ref)
}

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	store, err := Open(t.Context(), path)
	return cleanupStore(t, store, err)
}

func reopenStore(t *testing.T, path string, readOnly bool) *Store {
	t.Helper()
	store, err := OpenExisting(t.Context(), path, readOnly)
	return cleanupStore(t, store, err)
}

func cleanupStore(t *testing.T, store *Store, err error) *Store {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func TestOpenExistingDoesNotProvision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	for _, readOnly := range []bool{false, true} {
		store, err := OpenExisting(t.Context(), path, readOnly)
		if err == nil {
			_ = store.Close()
			t.Fatal("opened an unprovisioned flag database")
		}
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("opening an unprovisioned database created it: %v", err)
		}
	}
}

func TestUpdateFailureRollsBackReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flags.db")
	store := openStore(t, path)
	ctx := t.Context()
	ref := plugin.FlagRef{Flag: "checkout", Environment: "production"}
	if err := store.Seed(ctx, ref, plugin.FlagValue{Percentage: 25}); err != nil {
		t.Fatal(err)
	}
	initial, err := store.InspectFlag(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.db.ExecContext(ctx, `
		CREATE TRIGGER abort_update BEFORE UPDATE ON flags
		BEGIN SELECT RAISE(ABORT, 'forced write failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	update := plugin.FlagUpdate{
		Ref: ref, ExpectedRevision: initial.Revision, Key: digest("increase checkout"),
		Desired: plugin.FlagValue{Percentage: 75},
	}
	if _, err := store.ApplyReviewedFlag(ctx, update); err == nil {
		t.Fatal("apply reported a failed write as committed")
	}
	reopened := reopenStore(t, path, false)
	if observed, err := reopened.InspectFlag(ctx, ref); err != nil || observed != initial {
		t.Fatalf("failed write changed flag: %+v, %v", observed, err)
	}
	if _, err := reopened.db.ExecContext(ctx, "DROP TRIGGER abort_update"); err != nil {
		t.Fatal(err)
	}
	committed, err := reopened.ApplyReviewedFlag(ctx, update)
	if err != nil || committed.Conflict || committed.Snapshot == nil {
		t.Fatalf("could not retry rolled-back write: %+v, %v", committed, err)
	}
	if observed, err := reopened.InspectFlag(ctx, ref); err != nil || observed != *committed.Snapshot {
		t.Fatalf("receipt and flag diverged: %+v, %v", observed, err)
	}
}

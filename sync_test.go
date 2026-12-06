package openfeature

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/pkg/plugin"
)

func TestFlagdSyncReflectsOnlyCommittedFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flags.db")
	writer := openStore(t, path)
	reader := reopenStore(t, path, true)
	ref := plugin.FlagRef{Flag: "checkout", Environment: "production"}
	initial := plugin.FlagValue{Percentage: 25}
	if err := writer.Seed(t.Context(), ref, initial); err != nil {
		t.Fatal(err)
	}
	if err := writer.Seed(t.Context(), plugin.FlagRef{Flag: "internal", Environment: "dev"}, initial); err != nil {
		t.Fatal(err)
	}
	if err := writer.Seed(t.Context(), ref, plugin.FlagValue{}); err == nil {
		t.Fatal("duplicate seed replaced the live flag")
	}
	host := reader.SyncHandler()
	get := func(method, etag string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/flags/production", nil)
		r.Header.Set("If-None-Match", etag)
		host.ServeHTTP(w, r)
		return w
	}
	first := get(http.MethodGet, "")
	assertDefinition(t, first, "ENABLED", 25)
	tag := first.Header().Get("ETag")
	if tag == "" || get(http.MethodGet, tag).Code != http.StatusNotModified {
		t.Fatal("flagd polling did not get a conditional response")
	}
	if got := get(http.MethodPut, "").Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("read endpoint accepted a write: %d", got)
	}
	observed, err := writer.InspectFlag(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	update := plugin.FlagUpdate{
		Ref: ref, ExpectedRevision: observed.Revision, Key: digest("disable checkout"),
		Desired: plugin.FlagValue{Percentage: 75, Disabled: true},
	}
	result, err := writer.ApplyReviewedFlag(t.Context(), update)
	if err != nil || result.Conflict || result.Snapshot == nil {
		t.Fatalf("update did not commit: %+v, %v", result, err)
	}
	assertDefinition(t, get(http.MethodGet, tag), "DISABLED", 75)
}

func assertDefinition(t *testing.T, response *httptest.ResponseRecorder, state string, exposure int) {
	t.Helper()
	var document struct {
		Flags map[string]struct {
			State     string `json:"state"`
			Targeting struct {
				Fractional [][]json.RawMessage `json:"fractional"`
			} `json:"targeting"`
		} `json:"flags"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &document) != nil || len(document.Flags) != 1 {
		t.Fatalf("invalid environment snapshot (%d): %s", response.Code, response.Body)
	}
	flag := document.Flags["checkout"]
	allocations := flag.Targeting.Fractional
	if flag.State != state || len(allocations) != 2 || len(allocations[0]) != 2 {
		t.Fatalf("unexpected flag definition: %s", response.Body)
	}
	var percentage int
	if err := json.Unmarshal(allocations[0][1], &percentage); err != nil || percentage != exposure {
		t.Fatalf("unexpected exposure: %s", response.Body)
	}
}

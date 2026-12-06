package openfeature

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"
)

type flagdFlag struct {
	State          string          `json:"state"`
	DefaultVariant string          `json:"defaultVariant"`
	Variants       map[string]bool `json:"variants"`
	Targeting      map[string]any  `json:"targeting"`
}

type flagdDoc struct {
	Flags map[string]flagdFlag `json:"flags"`
}

// SyncHandler returns a read-only HTTP source for flagd. Each environment is a
// complete flag set from a single committed SQLite snapshot.
func (s *Store) SyncHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /flags/{environment}", s.syncFlags)
	return mux
}

func (s *Store) syncFlags(w http.ResponseWriter, r *http.Request) {
	environment := r.PathValue("environment")
	if !validEnvironment(environment) {
		http.Error(w, "invalid environment", http.StatusBadRequest)
		return
	}
	// Prepare the fixed query before binding any request data.
	statement, err := s.db.PrepareContext(r.Context(), `
        SELECT flag, percentage, disabled FROM flags WHERE environment = ?`)
	if err != nil {
		http.Error(w, "flag store unavailable", http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = statement.Close() }()
	rows, err := statement.QueryContext(r.Context(), environment)
	if err != nil {
		http.Error(w, "flag store unavailable", http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = rows.Close() }()

	document := flagdDoc{Flags: make(map[string]flagdFlag)}
	for rows.Next() {
		var flag string
		var percentage int
		var disabled bool
		if err := rows.Scan(&flag, &percentage, &disabled); err != nil {
			http.Error(w, "flag store unavailable", http.StatusServiceUnavailable)
			return
		}
		document.Flags[flag] = flagdDefinition(percentage, disabled)
	}
	if rows.Err() != nil {
		http.Error(w, "flag store unavailable", http.StatusServiceUnavailable)
		return
	}
	if len(document.Flags) == 0 {
		http.NotFound(w, r)
		return
	}
	data, err := json.Marshal(document)
	if err != nil {
		http.Error(w, "could not encode flags", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"`+digest(string(data))+`"`)
	http.ServeContent(w, r, "flags.json", time.Time{}, bytes.NewReader(data))
}

func flagdDefinition(percentage int, disabled bool) flagdFlag {
	state := "ENABLED"
	if disabled {
		state = "DISABLED"
	}
	return flagdFlag{
		State: state, DefaultVariant: "off", Variants: map[string]bool{"on": true, "off": false},
		Targeting: map[string]any{"fractional": [][]any{{"on", percentage}, {"off", 100 - percentage}}},
	}
}

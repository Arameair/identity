package main

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"regexp"

	"github.com/Arameair/identity/internal/entity"
)

var updateHex = regexp.MustCompile(`^[a-f0-9]{64}$`)
var updateEntity = regexp.MustCompile(`^ent_[a-f0-9]{24}$`)

func registerUpdateStatus(mux *http.ServeMux, st *entity.Store,
	owner func(http.HandlerFunc) http.HandlerFunc,
	service func(func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc, installation string) {
	const path = "/v1/owner/updates/status/"
	ownerRequest := func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Cache-Control", "no-store")
		return updateHex.MatchString(installation) && r.Header.Get("Origin") == "http://"+r.Host
	}
	mux.HandleFunc("POST "+path+"enable", owner(func(w http.ResponseWriter, r *http.Request) {
		if !ownerRequest(w, r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		in, ok := decodeUpdateFields(w, r, "passphrase")
		if !ok {
			return
		}
		if err := st.EnableUpdateStatus(installation, in["passphrase"]); err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST "+path+"disable", owner(func(w http.ResponseWriter, r *http.Request) {
		if !ownerRequest(w, r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		st.RevokeUpdateStatus()
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST "+path+"check", service(func(w http.ResponseWriter, r *http.Request, principal string) {
		w.Header().Set("Cache-Control", "no-store")
		contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if principal != "core" || contentType != "application/json" || !updateHex.MatchString(installation) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		in, ok := decodeUpdateFields(w, r, "installation_id", "entity_id", "report_sha256")
		if !ok {
			return
		}
		binding, entityID, report := in["installation_id"], in["entity_id"], in["report_sha256"]
		if !updateHex.MatchString(binding) || !updateEntity.MatchString(entityID) || !updateHex.MatchString(report) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		allowed := binding == installation && st.AllowsUpdateStatus(installation, entityID)
		writeJSON(w, http.StatusOK, map[string]any{"allow": allowed, "decision_id": "dec_" + randHex(8),
			"installation_id": binding, "entity_id": entityID, "report_sha256": report})
	}))
}

// Each consent request is a flat object with exact, unique string fields.
func decodeUpdateFields(w http.ResponseWriter, r *http.Request, names ...string) (map[string]string, bool) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	fail := func() (map[string]string, bool) {
		w.WriteHeader(http.StatusBadRequest)
		return nil, false
	}
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return fail()
	}
	values := make(map[string]string, len(names))
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		allowed := false
		for _, name := range names {
			allowed = allowed || name == key
		}
		_, duplicate := values[key]
		if err != nil || !ok || !allowed || duplicate {
			return fail()
		}
		value, err := decoder.Token()
		text, ok := value.(string)
		if err != nil || !ok || text == "" {
			return fail()
		}
		values[key] = text
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') || len(values) != len(names) {
		return fail()
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fail()
	}
	return values, true
}

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Arameair/identity/internal/entity"
)

func TestUpdateStatusConsent(t *testing.T) {
	t.Setenv("TASS_UPDATES_INSTALLATION", strings.Repeat("a", 64))
	const password = "fixture owner passphrase"
	dir := t.TempDir()
	st, err := entity.Open(dir, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st.Now = func() time.Time { return now }
	state, err := st.Create("Fixture", password)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{"core-key": "core", "engine-key": "engine"}
	h := routes(st, keys, "owner-token")
	const path = "/v1/owner/updates/status/"
	call := func(handler http.Handler, route, body, key, token, origin string, code int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "http://localhost"+route, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Identity-Page", token)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s returned %d, want %d", route, w.Code, code)
		}
		return w
	}
	installation := strings.Repeat("a", 64)
	entityID := state.Entity.EntityID
	digest := strings.Repeat("b", 64)
	binding := func(id, ent, report string) string {
		raw, _ := json.Marshal(map[string]string{"installation_id": id, "entity_id": ent, "report_sha256": report})
		return string(raw)
	}
	check := func(handler http.Handler, id, ent string, allowed bool) {
		t.Helper()
		w := call(handler, path+"check", binding(id, ent, digest), "core-key", "", "", 200)
		var result struct {
			Allow        bool   `json:"allow"`
			ID           string `json:"decision_id"`
			Entity       string `json:"entity_id"`
			Installation string `json:"installation_id"`
			Digest       string `json:"report_sha256"`
		}
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Allow != allowed || result.ID == "" ||
			result.Entity != ent || result.Installation != id || result.Digest != digest {
			t.Fatalf("unexpected decision: %s", w.Body)
		}
	}
	enable := func(pass, token, origin string, code int) {
		t.Helper()
		call(h, path+"enable", `{"passphrase":"`+pass+`"}`, "", token, origin, code)
	}
	check(h, installation, entityID, false)
	enable(password, "wrong", "http://localhost", 403)
	enable(password, "owner-token", "http://other", 403)
	enable("wrong", "owner-token", "http://localhost", 403)
	enable(password, "owner-token", "http://localhost", 204)
	check(h, installation, entityID, true)
	check(h, strings.Repeat("c", 64), entityID, false)
	check(h, installation, "ent_"+strings.Repeat("9", 24), false)
	call(h, path+"check", binding(installation, entityID, digest), "engine-key", "", "", 403)
	call(h, path+"check", binding(installation, entityID, "invalid"), "core-key", "", "", 400)
	generic := call(h, "/v1/authorize", `{"action":"updates.status.read"}`, "core-key", "", "", 200)
	if !strings.Contains(generic.Body.String(), `"allow":false`) {
		t.Fatal("generic authorization allowed")
	}
	call(h, path+"disable", "{}", "", "owner-token", "http://localhost", 204)
	check(h, installation, entityID, false)
	enable(password, "owner-token", "http://localhost", 204)
	st.Lock()
	check(h, installation, entityID, false)
	if _, err := st.Unlock(password); err != nil {
		t.Fatal(err)
	}
	check(h, installation, entityID, false)
	enable(password, "owner-token", "http://localhost", 204)
	now = now.Add(time.Minute)
	check(h, installation, entityID, false)
	if _, err := st.Unlock(password); err != nil {
		t.Fatal(err)
	}
	enable(password, "owner-token", "http://localhost", 204)
	restarted, err := entity.Open(dir, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Unlock(password); err != nil {
		t.Fatal(err)
	}
	check(routes(restarted, keys, "owner-token"), installation, entityID, false)
}

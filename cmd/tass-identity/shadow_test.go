package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Arameair/identity/internal/entity"
)

func TestShadowAuthority(t *testing.T) {
	data, directory := t.TempDir(), t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := entity.Open(data, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st.Now = func() time.Time { return now }
	const pass = "test passphrase for disposable authority"
	state, err := st.Create("Test", pass)
	if err != nil {
		t.Fatal(err)
	}
	a, lock, err := openShadow(data, directory, "installation-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { lock.Close() }()
	if _, second, err := openShadow(data, directory, "installation-a"); err == nil {
		second.Close()
		t.Fatal("opened authority with a second writer")
	}
	const coreKey = "test-core"
	const shadowKey = "test-shadow"
	keys := map[string]string{coreKey: "core", shadowKey: "shadow"}
	h := routesWithGitHub(st, keys, "page", nil, "", a)
	request := func(path, key, page string, body any) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("X-Identity-Page", page)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	expect := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
		}
	}
	mutate := func(operation string, record shadowRecord, scope *shadowScope) shadowRecord {
		t.Helper()
		w := request(shadowOwnerPath, "", "page", shadowChange{operation, pass, record.ID, record.Epoch, scope})
		expect(w, http.StatusOK)
		var next shadowRecord
		if err := json.Unmarshal(w.Body.Bytes(), &next); err != nil {
			t.Fatal(err)
		}
		return next
	}
	scope := shadowScope{"installation-a", state.Entity.EntityID, "core", "shadow", shadowAction, now.Add(10 * time.Minute)}
	expect(request(shadowOwnerPath, shadowKey, "", shadowChange{"associate", pass, "", 0, &scope}), 403)
	expect(request(shadowOwnerPath, "", "page", shadowChange{"associate", "wrong", "", 0, &scope}), 403)
	record := mutate("associate", shadowRecord{}, &scope)
	expect(request(shadowOwnerPath, "", "page", shadowChange{"associate", pass, "", 0, &scope}), 409)
	binding := shadowBinding{record.ID, record.Epoch, scope.Installation, scope.Entity, "shadow", shadowAction, strings.Repeat("a", 64)}
	type use struct {
		Mode string `json:"mode"`
		ID   string `json:"decision_id,omitempty"`
		shadowBinding
	}
	call := func(mode, id string, binding shadowBinding) (string, bool) {
		t.Helper()
		w := request(shadowDecisionPath, shadowKey, "", use{mode, id, binding})
		expect(w, 200)
		var result struct {
			ID    string `json:"decision_id"`
			Allow bool   `json:"allow"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.ID, result.Allow
	}
	check := func(mode, id string, binding shadowBinding, want bool) string {
		t.Helper()
		result, allowed := call(mode, id, binding)
		if allowed != want {
			t.Fatalf("%s allow=%v, want %v", mode, allowed, want)
		}
		return result
	}
	check("mint", "", binding, false)
	record = mutate("grant", record, nil)
	binding.Epoch = record.Epoch
	expect(request(shadowDecisionPath, "wrong", "", use{"mint", "", binding}), 401)
	expect(request(shadowDecisionPath, coreKey, "", use{"mint", "", binding}), 403)
	expect(request("/v1/authorize", coreKey, "", map[string]string{"action": "cognition.nudge.stop", "binding": binding.Digest}), 200)
	for _, path := range []string{"/v1/authorize", "/v1/decisions/redeem", "/v1/github/mailbox/share-requests"} {
		expect(request(path, shadowKey, "", nil), 403)
	}
	expect(request(shadowDecisionPath, shadowKey, "", map[string]string{"caller": "core"}), 400)
	for _, alter := range []func(*shadowBinding){
		func(b *shadowBinding) { b.Installation = "wrong" },
		func(b *shadowBinding) { b.Entity = "wrong" },
		func(b *shadowBinding) { b.ID = "wrong" },
		func(b *shadowBinding) { b.Environment = "main" },
		func(b *shadowBinding) { b.Action = "update.install" },
		func(b *shadowBinding) { b.Epoch-- },
		func(b *shadowBinding) { b.Digest = "wrong" },
	} {
		wrong := binding
		alter(&wrong)
		check("mint", "", wrong, false)
	}
	id := check("mint", "", binding, true)
	check("check", id, binding, false)
	wrong := binding
	wrong.Digest = strings.Repeat("b", 64)
	check("redeem", id, wrong, false)
	var redeemed atomic.Int32
	var attempts sync.WaitGroup
	for range 8 {
		attempts.Add(1)
		go func() {
			defer attempts.Done()
			_, allowed := a.decide(st, "shadow", "redeem", id, binding)
			if allowed {
				redeemed.Add(1)
			}
		}()
	}
	attempts.Wait()
	if redeemed.Load() != 1 {
		t.Fatalf("redeemed %d times", redeemed.Load())
	}
	check("check", id, binding, true)
	expect(request("/v1/lock", "", "page", nil), 200)
	check("check", id, binding, false)
	if _, err := st.Unlock(pass); err != nil {
		t.Fatal(err)
	}
	check("check", id, binding, false)
	id = check("mint", "", binding, true)
	now = now.Add(entity.BoundTTL)
	check("redeem", id, binding, false)

	id = check("mint", "", binding, true)
	lock.Close()
	a, lock, err = openShadow(data, directory, "installation-a")
	if err != nil {
		t.Fatal(err)
	}
	h = routesWithGitHub(st, keys, "page", nil, "", a)
	check("redeem", id, binding, false)
	check("mint", "", binding, false)
	record = mutate("grant", record, nil)
	binding.Epoch = record.Epoch
	id = check("mint", "", binding, true)
	record = mutate("revoke_grant", record, nil)
	check("check", id, binding, false)
	record = mutate("grant", record, nil)
	binding.Epoch = record.Epoch
	check("redeem", id, binding, false)
	id = check("mint", "", binding, true)

	// Race one redemption against revocation. Either ordering is legal, but
	// after the revocation receipt neither check nor redemption can allow.
	var race sync.WaitGroup
	race.Add(1)
	go func() {
		defer race.Done()
		a.decide(st, "shadow", "redeem", id, binding)
	}()
	record = mutate("revoke", record, nil)
	race.Wait()
	check("redeem", id, binding, false)
	check("check", id, binding, false)
	lock.Close()
	if other, wrongLock, err := openShadow(data, directory, "installation-b"); err == nil {
		wrongLock.Close()
		t.Fatalf("cross-installation store opened: %v", other.record)
	}
	a, lock, err = openShadow(data, directory, "installation-a")
	if err != nil {
		t.Fatal(err)
	}
	if !a.record.Revoked || a.record.Epoch != record.Epoch {
		t.Fatalf("revocation lost: %+v", a.record)
	}
	h = routesWithGitHub(st, keys, "page", nil, "", a)
	check("mint", "", binding, false)
	record = mutate("associate", record, &scope)
	record = mutate("grant", record, nil)
	binding.ID, binding.Epoch = record.ID, record.Epoch
	check("mint", "", binding, true)
	expiry := now
	now = scope.Expires
	check("mint", "", binding, false)
	now = expiry
	originalPath := a.path
	previous, err := os.ReadFile(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	// Temp-file creation fails before rename, leaving the old grant intact.
	a.path = filepath.Join(directory, "missing", "authority.json")
	expect(request(shadowOwnerPath, "", "page", shadowChange{"revoke", pass, record.ID, record.Epoch, nil}), 503)
	check("mint", "", binding, false)
	lock.Close()
	stillOnDisk, err := os.ReadFile(originalPath)
	if err != nil || !bytes.Equal(stillOnDisk, previous) {
		t.Fatalf("failed write changed the prior active record: %v", err)
	}
	st, err = entity.Open(data, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	st.Now = func() time.Time { return now }
	a, lock, err = openShadow(data, directory, "installation-a")
	if err != nil {
		t.Fatal(err)
	}
	if a.record.ID != record.ID || a.record.Epoch != record.Epoch || a.record.Revoked || a.record.GrantApproval == "" {
		t.Fatal("restart did not load the intact prior active record")
	}
	h = routesWithGitHub(st, keys, "page", nil, "", a)
	expect(request("/v1/unlock", "", "page", map[string]string{"passphrase": pass}), 200)
	check("mint", "", binding, false)
	main := request("/v1/authorize", coreKey, "", map[string]string{
		"action": "cognition.nudge.stop", "binding": binding.Digest,
	})
	expect(main, 200)
	var decision entity.Decision
	if err := json.Unmarshal(main.Body.Bytes(), &decision); err != nil || !decision.Allow {
		t.Fatalf("Main authorization failed after restart: %s", main.Body)
	}
	record = mutate("grant", record, nil)
	check("mint", "", binding, false)
	binding.Epoch = record.Epoch
	check("mint", "", binding, true)
	lock.Close()

	if err := os.WriteFile(originalPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, corruptLock, err := openShadow(data, directory, "installation-a"); err == nil {
		corruptLock.Close()
		t.Fatal("corrupt authority opened")
	}
}

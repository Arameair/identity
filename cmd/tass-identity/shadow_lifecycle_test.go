package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Arameair/identity/internal/entity"
)

func TestShadowLifecycle(t *testing.T) {
	const passphrase = "test lifecycle owner passphrase"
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
	state, err := st.Create("Test", passphrase)
	if err != nil {
		t.Fatal(err)
	}
	scope := shadowScope{"installation-a", state.Entity.EntityID, "core", "shadow", shadowAction, now.Add(10 * time.Minute)}
	a, lock, err := openShadow(data, directory, scope.Installation)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	record, status := a.change(st, shadowChange{Operation: "associate", Passphrase: passphrase, Scope: &scope})
	if status != http.StatusOK {
		t.Fatalf("associate status = %d", status)
	}
	keys := map[string]string{"core-key": "core", "shadow-key": "shadow", "launcher-key": lifecyclePrincipal}
	h := routesWithGitHub(st, keys, "page", nil, "", a)
	type reply struct {
		Allow bool      `json:"allow"`
		ID    string    `json:"decision_id"`
		Until time.Time `json:"expires_at"`
	}
	post := func(handler http.Handler, path, key, token string, payload any, status int) reply {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "http://localhost"+path, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("X-Identity-Page", token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Errorf("%s status = %d, want %d (%s)", path, w.Code, status, w.Body)
		}
		var result reply
		if status == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Error(err)
			}
		}
		return result
	}
	intent := lifecycleIntent{
		Installation: scope.Installation, Entity: scope.Entity, Association: a.record.ID, Epoch: a.record.Epoch,
		Project: lifecycleProject, Action: "recover",
		FromArtifact: strings.Repeat("a", 64), ToArtifact: strings.Repeat("b", 64),
		Backup: strings.Repeat("c", 64), Disclosure: strings.Repeat("d", 64), Fence: strings.Repeat("e", 64),
	}
	approve := func(handler http.Handler, in lifecycleIntent, token, pass string, status int) reply {
		return post(handler, lifecycleOwnerPath, "", token, struct {
			lifecycleIntent
			Pass string `json:"passphrase"`
		}{in, pass}, status)
	}
	redeem := func(handler http.Handler, in lifecycleIntent, id, key string, status int) bool {
		return post(handler, lifecycleUsePath, key, "", struct {
			lifecycleIntent
			ID string `json:"decision_id"`
		}{in, id}, status).Allow
	}
	mint := func() string {
		t.Helper()
		result := approve(h, intent, "page", passphrase, 200)
		if result.ID == "" || !result.Until.Equal(now.Add(entity.BoundTTL)) {
			t.Fatalf("invalid approval: %+v", result)
		}
		return result.ID
	}

	approve(routesWithGitHub(st, nil, "page", nil, "", a), intent, "page", passphrase, 404)
	approve(h, intent, "", passphrase, 403)
	approve(h, intent, "page", "incorrect", 403)
	for _, change := range []func(*lifecycleIntent){
		func(in *lifecycleIntent) { in.Project = "tass-app" },
		func(in *lifecycleIntent) { in.Action = shadowAction },
		func(in *lifecycleIntent) { in.Backup = "" },
		func(in *lifecycleIntent) { in.Disclosure = "bad" },
	} {
		wrong := intent
		change(&wrong)
		approve(h, wrong, "page", passphrase, 400)
	}
	for _, action := range []string{"start", "stop", "update", "restore"} {
		in := intent
		in.Action = action
		if action == "start" || action == "stop" {
			in.ToArtifact = in.FromArtifact
			in.Backup = ""
		}
		decision := approve(h, in, "page", passphrase, 200)
		if !redeem(h, in, decision.ID, "launcher-key", 200) {
			t.Errorf("approved %s denied", action)
		}
	}
	id := mint()
	for _, key := range []string{"core-key", "shadow-key"} {
		redeem(h, intent, id, key, 403)
	}
	redeem(h, intent, id, "unknown", 401)
	for _, path := range []string{"/v1/authorize", "/v1/decisions/redeem", shadowDecisionPath} {
		post(h, path, "launcher-key", "", nil, 403)
	}
	for _, change := range []func(*lifecycleIntent){
		func(in *lifecycleIntent) { in.Installation += "-other" },
		func(in *lifecycleIntent) { in.Entity += "-other" },
		func(in *lifecycleIntent) { in.Association += "-other" },
		func(in *lifecycleIntent) { in.Epoch++ },
		func(in *lifecycleIntent) { in.Project = "tass-app" },
		func(in *lifecycleIntent) { in.Action = "restore" },
		func(in *lifecycleIntent) { in.FromArtifact = in.ToArtifact },
		func(in *lifecycleIntent) { in.ToArtifact = in.FromArtifact },
		func(in *lifecycleIntent) { in.Backup = in.Fence },
		func(in *lifecycleIntent) { in.Disclosure = in.Fence },
		func(in *lifecycleIntent) { in.Fence = in.Backup },
	} {
		wrong := intent
		change(&wrong)
		if redeem(h, wrong, id, "launcher-key", 200) {
			t.Fatalf("mismatched intent allowed: %+v", wrong)
		}
	}
	var allowed atomic.Int32
	var concurrent sync.WaitGroup
	for i := 0; i < 8; i++ {
		concurrent.Add(1)
		go func() {
			defer concurrent.Done()
			if redeem(h, intent, id, "launcher-key", 200) {
				allowed.Add(1)
			}
		}()
	}
	concurrent.Wait()
	if allowed.Load() != 1 {
		t.Fatalf("concurrent redemptions allowed: %d", allowed.Load())
	}

	id = mint()
	post(h, "/v1/lock", "", "page", nil, 200)
	if _, err := st.Unlock(passphrase); err != nil {
		t.Fatal(err)
	}
	if redeem(h, intent, id, "launcher-key", 200) {
		t.Fatal("unlock resurrected a decision")
	}
	id = mint()
	reopened := &shadowAuthority{installation: a.installation, record: a.record}
	if redeem(routesWithGitHub(st, keys, "page", nil, "", reopened), intent, id, "launcher-key", 200) {
		t.Fatal("fresh authority process accepted old decision")
	}
	now = now.Add(entity.BoundTTL)
	if redeem(h, intent, id, "launcher-key", 200) {
		t.Fatal("expired decision allowed")
	}
	id = mint()
	post(h, shadowOwnerPath, "", "page", shadowChange{
		Operation: "revoke", Passphrase: passphrase, ExpectedID: record.ID, ExpectedEpoch: record.Epoch,
	}, 200)
	if redeem(h, intent, id, "launcher-key", 200) {
		t.Fatal("revoked association allowed")
	}
	approve(h, intent, "page", passphrase, 403)
	if !post(h, "/v1/authorize", "core-key", "", map[string]string{"action": "conversation"}, 200).Allow {
		t.Fatal("Main conversation denied")
	}
}

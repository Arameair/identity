package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Arameair/identity/internal/entity"
	githubauth "github.com/Arameair/identity/internal/github"
)

const sectionsCoreKey = "core-service-key-settings-sections-0123456789"

func sectionsHandler(t *testing.T, coreURL string) (http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := entity.Open(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	gh := githubauth.New(githubauth.Config{WebBase: githubauth.RealWeb, APIBase: githubauth.RealAPI}, nil, nil)
	keys := map[string]string{sectionsCoreKey: "core", engineKey: "engine"}
	return routesWithGitHub(st, keys, "pagetoken-sections", gh, coreURL), dir
}

func getPage(h http.Handler, host, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "http://"+host+path, nil)
	r.Host = host
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func decisionLines(t *testing.T, dir string) int {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "decisions.jsonl"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	for s := bufio.NewScanner(f); s.Scan(); {
		n++
	}
	return n
}

// Settings sections are the owner page with one section shown: same owner-only access, CSP, framing
// protection, no-store and page token; the section comes from the route table only.
func TestSettingsSectionsAreOwnerPagesWithTheSameProtections(t *testing.T) {
	h, _ := sectionsHandler(t, "http://127.0.0.1:18797/")
	fallback := getPage(h, "127.0.0.1:18796", "/")
	for _, s := range []string{"identity", "permissions", "github"} {
		path := "/settings/" + s
		if w := getPage(h, "identity:8796", path); w.Code != 403 {
			t.Fatalf("%s from another container: got %d, want 403", path, w.Code)
		}
		w := getPage(h, "127.0.0.1:18796", path+"?section=github&return_to=https://evil.example/")
		if w.Code != 200 {
			t.Fatalf("%s: got %d", path, w.Code)
		}
		body := w.Body.String()
		for k, v := range map[string]string{"Cache-Control": "no-store", "Content-Security-Policy": fallback.Header().Get("Content-Security-Policy")} {
			if got := w.Header().Get(k); got != v || v == "" {
				t.Fatalf("%s %s = %q, want %q", path, k, got, v)
			}
		}
		if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Fatal("framing protection missing")
		}
		if !strings.Contains(body, `<body data-section="`+s+`">`) || strings.Count(body, "<body") != 1 {
			t.Fatalf("%s must be selected by the route only", path)
		}
		if strings.Contains(body, "evil.example") || strings.Contains(body, "return_to") {
			t.Fatalf("%s reflected a request parameter", path)
		}
		if !strings.Contains(body, "pagetoken-sections") || strings.Contains(body, sectionsCoreKey) || strings.Contains(body, engineKey) {
			t.Fatalf("%s: only Identity's own page token may appear; no service keys", path)
		}
		if strings.Contains(body, "X-TASS-Token") {
			t.Fatalf("%s must not carry the Core token", path)
		}
		// preview navigation: every Core link uses this installation's Core URL, constant paths only
		for _, link := range []string{`href="http://127.0.0.1:18797/"`, `href="http://127.0.0.1:18797/settings"`,
			`href="http://127.0.0.1:18797/settings#permissions"`, `href="http://127.0.0.1:18797/cognition"`,
			`href="/settings/identity"`, `href="/settings/permissions"`, `href="/settings/github"`} {
			if !strings.Contains(body, link) {
				t.Fatalf("%s missing navigation %s", path, link)
			}
		}
		if strings.Contains(body, "127.0.0.1:8797") || strings.Contains(body, "127.0.0.1:8795") {
			t.Fatalf("%s links to another installation's Core", path)
		}
		if !strings.Contains(body, `href="/settings/`+s+`" aria-current="page"`) {
			t.Fatalf("%s does not mark its own section", path)
		}
	}
	if w := getPage(h, "127.0.0.1:18796", "/settings/other"); w.Code != 404 {
		t.Fatalf("unknown section: got %d, want 404", w.Code)
	}
	if w := getPage(h, "127.0.0.1:18796", "/settings/"); w.Code != 404 {
		t.Fatalf("bare settings: got %d, want 404", w.Code)
	}
}

// Live keeps its own Core address.
func TestSettingsNavigationFollowsTheInstallationCoreURL(t *testing.T) {
	h, _ := sectionsHandler(t, "http://127.0.0.1:8797/")
	body := getPage(h, "127.0.0.1:8796", "/settings/permissions").Body.String()
	if !strings.Contains(body, `href="http://127.0.0.1:8797/settings"`) || strings.Contains(body, "18797") {
		t.Fatal("live section pages must link to the live Core only")
	}
}

// The standalone page stays the full recovery fallback, including the developer test approval, and
// the section pages hide that developer test and every other section's controls.
func TestStandaloneFallbackAndSectionIsolation(t *testing.T) {
	h, _ := sectionsHandler(t, "http://127.0.0.1:18797/")
	full := getPage(h, "127.0.0.1:18796", "/").Body.String()
	if strings.Contains(full, "<body data-section") || !strings.Contains(full, "<body>") || strings.Contains(full, `class="settings-nav"`) {
		t.Fatal("the standalone page must stay unchanged: no section filter or Settings header")
	}
	if strings.Contains(full, "<!-- SETTINGS_NAV -->") {
		t.Fatal("placeholder left in the standalone page")
	}
	marks := map[string]string{`id="create"`: "identity", `id="unlock"`: "identity", `id="open"`: "identity permissions",
		`id="learningGrants"`: "permissions", `id="skillGrants"`: "permissions", `id="shareApprovals"`: "permissions",
		`id="githubPanel"`: "github", `id="githubApprove"`: "fallback"}
	for id, sec := range marks {
		if !strings.Contains(full, id+` data-sec="`+sec+`"`) {
			t.Fatalf("%s must be marked data-sec=%q", id, sec)
		}
	}
	for _, rule := range []string{`body[data-section] [data-sec~="fallback"] { display: none !important; }`,
		`body[data-section="identity"] [data-sec]:not([data-sec~="identity"])`,
		`body[data-section="permissions"] [data-sec]:not([data-sec~="permissions"])`,
		`body[data-section="github"] [data-sec]:not([data-sec~="github"]) { display: none !important; }`} {
		if !strings.Contains(full, rule) {
			t.Fatalf("missing section isolation rule %q", rule)
		}
	}
}

// Section pages add no new action: mutations keep the owner page token, and grant semantics are
// unchanged (learning grants enable-only; no route to revoke base grants).
func TestSectionPagesAddNoMutationOrGrantPower(t *testing.T) {
	h, _ := sectionsHandler(t, "http://127.0.0.1:18797/")
	for _, path := range []string{"/v1/entity", "/v1/unlock", "/v1/lock", "/v1/grants/learning", "/v1/grants/skill", "/v1/github/connect", "/v1/github/disconnect"} {
		if c, _ := req(t, h, "POST", "127.0.0.1:18796", path, nil, map[string]string{}); c != 403 {
			t.Fatalf("POST %s without the page token: got %d, want 403", path, c)
		}
	}
	for _, path := range []string{"/settings/identity", "/settings/permissions", "/settings/github", "/v1/grants/revoke", "/v1/grants/base"} {
		if c, _ := req(t, h, "POST", "127.0.0.1:18796", path, map[string]string{"X-Identity-Page": "pagetoken-sections"}, map[string]string{}); c != 405 && c != 404 {
			t.Fatalf("POST %s must not exist: got %d", path, c)
		}
	}
	if c, _ := req(t, h, "POST", "127.0.0.1:18796", "/v1/grants/learning", map[string]string{"X-Identity-Page": "pagetoken-sections"},
		map[string]any{"passphrase": "x", "revoke": true}); c != 400 {
		t.Fatalf("learning grants stay enable-only (unknown revoke field refused): got %d", c)
	}
}

// Core's GitHub summary: core key only, sanitized, and it records no decision.
func TestGitHubSessionIsCoreOnlySanitizedAndUnaudited(t *testing.T) {
	h, dir := sectionsHandler(t, "http://127.0.0.1:18797/")
	before := decisionLines(t, dir)
	if c, _ := req(t, h, "GET", "identity:8796", "/v1/github/session", nil, nil); c != 401 {
		t.Fatalf("no key: got %d, want 401", c)
	}
	if c, _ := req(t, h, "GET", "identity:8796", "/v1/github/session", map[string]string{"Authorization": "Bearer " + engineKey}, nil); c != 403 {
		t.Fatalf("engine key: got %d, want 403", c)
	}
	for i := 0; i < 10; i++ {
		c, out := req(t, h, "GET", "identity:8796", "/v1/github/session", map[string]string{"Authorization": "Bearer " + sectionsCoreKey}, nil)
		if c != 200 {
			t.Fatalf("core key: got %d", c)
		}
		for k := range out {
			switch k {
			case "status", "mode", "account_login", "token_expires_at", "last_checked_at", "as_of":
			default:
				t.Fatalf("unexpected field %q in the GitHub session summary", k)
			}
		}
		if out["account_login"] != nil {
			t.Fatalf("not connected: account_login must be null, got %v", out["account_login"])
		}
	}
	if after := decisionLines(t, dir); after != before {
		t.Fatalf("the GitHub session summary recorded %d Identity decisions; want 0", after-before)
	}
	// A view in the middle of sign-in carries every sensitive field: none may leave.
	exp := time.Now().Add(time.Hour)
	v := githubauth.View{Status: "verified", Mode: "device", ClientIDSet: true, ClientIDSource: "SRC-SECRET",
		ClientIDKind: "KIND-SECRET", ClientIDHint: "HINT-SECRET", UserCode: "CODE-1234", VerifyURL: "https://github.com/login/device",
		ExpiresAt: &exp, Account: &githubauth.Account{Login: "owner-login", ID: 42, Name: "NAME-SECRET", ProfileURL: "https://github.com/x"},
		Publisher: &githubauth.Publisher{}, TokenExpiresAt: &exp, Message: "MESSAGE-SECRET", LastCheckedAt: &exp}
	b, _ := json.Marshal(githubSession(v, time.Now()))
	s := string(b)
	for _, secret := range []string{"CODE-1234", "login/device", "SECRET", "client_id", "publisher", "\"id\""} {
		if strings.Contains(s, secret) {
			t.Fatalf("sanitized summary leaked %q: %s", secret, s)
		}
	}
	if !strings.Contains(s, `"account_login":"owner-login"`) || !strings.Contains(s, `"status":"verified"`) {
		t.Fatalf("summary must keep status and login: %s", s)
	}
}

// Loading section pages records no decision either.
func TestSectionPagesRecordNoDecisions(t *testing.T) {
	h, dir := sectionsHandler(t, "http://127.0.0.1:18797/")
	before := decisionLines(t, dir)
	for i := 0; i < 5; i++ {
		for _, s := range []string{"identity", "permissions", "github"} {
			getPage(h, "127.0.0.1:18796", "/settings/"+s)
		}
	}
	if after := decisionLines(t, dir); after != before {
		t.Fatalf("section pages recorded %d decisions; want 0", after-before)
	}
}

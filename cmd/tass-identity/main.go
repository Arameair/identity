// tass-identity: Identity for one TASS installation. It creates this installation's own entity,
// unlocks it with the owner's passphrase, and answers other services' "may I?" questions.
//
//	tass-identity                  serve (default 0.0.0.0:8796 in a container; publish it on 127.0.0.1 only)
//	tass-identity -healthcheck     container healthcheck
//
// Environment:
//
//	IDENTITY_DATA          entity.json, credential, decisions.jsonl          (default ~/.tass-identity)
//	IDENTITY_SERVICE_KEYS  file with "service key" lines (core, engine, and optionally discord-door,
//	                       which may only redeem discord.reply)              (required to authorize anything)
//	IDENTITY_LISTEN        listen address                                   (default 127.0.0.1:8796)
//	IDENTITY_UNLOCK_HOURS  how long an unlock lasts                         (default 12)
//	IDENTITY_CORE_URL      owner-facing local Core link (loopback only)     (default 127.0.0.1:8795)
//	IDENTITY_GITHUB_CLIENT_ID optional public GitHub App Client ID override
//
// Owner routes (the page, create, unlock, lock) answer only requests addressed to localhost/127.0.0.1,
// so other containers on the internal network can't use them. Service routes need a service key.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"html"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"strings"
	"time"

	"github.com/Arameair/identity/internal/entity"
	githubauth "github.com/Arameair/identity/internal/github"
	"github.com/Arameair/identity/internal/publisher"
 "github.com/Arameair/identity/internal/profile"
)

//go:embed page.html
var page embed.FS

var version = "dev"

func env(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

func main() {
	hc := flag.Bool("healthcheck", false, "container healthcheck")
	flag.Parse()
	listen := env("IDENTITY_LISTEN", "127.0.0.1:8796")
	if *hc {
		addr := strings.Replace(listen, "0.0.0.0", "127.0.0.1", 1)
		r, err := (&http.Client{Timeout: 4 * time.Second}).Get("http://" + addr + "/v1/health")
		if err != nil || r.StatusCode != 200 {
			fmt.Println("not answering:", err)
			os.Exit(1)
		}
		return
	}
	log.SetFlags(log.Ltime)
	home, _ := os.UserHomeDir()
	hours, _ := strconv.ParseFloat(env("IDENTITY_UNLOCK_HOURS", "12"), 64)
	if hours <= 0 {
		hours = 12
	}
	st, err := entity.Open(env("IDENTITY_DATA", filepath.Join(home, ".tass-identity")), time.Duration(hours*float64(time.Hour)))
	if err != nil {
		log.Fatal(err)
	}
	keys, err := loadKeys(os.Getenv("IDENTITY_SERVICE_KEYS"))
	if err != nil {
		log.Fatalf("service keys: %v", err)
	}
	var shadow *shadowAuthority
	if directory := os.Getenv("IDENTITY_SHADOW_AUTHORITY_DIR"); directory != "" && hasShadowKey(keys) {
		var lock *profile.Store
		shadow, lock, err = openShadow(st.Dir(), directory, os.Getenv("IDENTITY_INSTALLATION_ID"))
		if err != nil {
			log.Printf("Shadow authority disabled: %v", err)
		} else {
			defer lock.Close()
		}
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		log.Fatal(err)
	}
	s := st.State()
	log.Printf("tass-identity %s on %s · %s · %d service key(s)", version, listen, s.State, len(keys))
	clientID := env("IDENTITY_GITHUB_CLIENT_ID", publisher.GitHubAppClientID)
	if clientID != "" && !githubauth.ValidClientID(clientID) {
		log.Fatal("invalid public GitHub App Client ID")
	}
	coreURL, err := validatedCoreURL(env("IDENTITY_CORE_URL", "http://127.0.0.1:8795/"))
	if err != nil {
		log.Fatal(err)
	}
	gh := githubauth.New(githubauth.Config{ClientID: clientID, ClientIDKind: "built-in",
		ClientIDSource: "publisher", WebBase: githubauth.RealWeb, APIBase: githubauth.RealAPI}, nil, nil)
	log.Fatal((&http.Server{Handler: routesWithGitHub(st, keys, randHex(32), gh, coreURL, shadow), ReadHeaderTimeout: 10 * time.Second}).Serve(ln))
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// loadKeys reads "service key" lines. Keys shorter than 32 characters are refused, and so is a
// key that appears on more than one line.
func loadKeys(path string) (map[string]string, error) {
	out := map[string]string{}
 counts := map[string]int{}
	if path == "" {
		return out, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) != 2 || len(f[1]) < 32 {
			return nil, fmt.Errorf("each line must be: <service> <key of 32+ characters>")
		}
		if prev, dup := out[f[1]]; dup {
			// One key must name one service. A shared key would silently collapse two services
			// into whichever line came last (e.g. the redeem-only discord-door becoming core).
			// Refuse the whole file rather than guess; the key itself is never printed.
			return nil, fmt.Errorf("the same key is listed more than once (services %q and %q); every service needs its own key", prev, f[0])
		}
		out[f[1]] = f[0]
 counts[f[0]]++
	}
	if counts[lifecyclePrincipal] > 1 {
		return nil, errors.New("Shadow lifecycle requires one distinct launcher key")
	}
	if counts[shadowPrincipal] > 0 && (counts[shadowPrincipal] != 1 || counts[entity.MintService] != 1) {
		return nil, errors.New("Shadow requires one distinct key for each Main and Shadow principal")
	}
	return out, nil
}

func localHost(r *http.Request) bool {
	h, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		h = r.Host
	}
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// validatedCoreURL forbids arbitrary targets and browser redirects in the owner's Identity page.
func validatedCoreURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") ||
		(u.Path != "" && u.Path != "/") {
		return "", errors.New("IDENTITY_CORE_URL must be a local http://127.0.0.1:PORT/ address")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("IDENTITY_CORE_URL requires a valid explicit local port")
	}
	return "http://127.0.0.1:" + strconv.Itoa(port) + "/", nil
}

func routes(st *entity.Store, keys map[string]string, pageToken string) http.Handler {
	return routesWithGitHub(st, keys, pageToken, githubauth.New(githubauth.Config{
		ClientID: publisher.GitHubAppClientID, WebBase: githubauth.RealWeb, APIBase: githubauth.RealAPI,
	}, nil, nil), "http://127.0.0.1:8795/")
}

// The GitHub session and approval are memory-only and belong to this exact Identity process.
func routesWithGitHub(st *entity.Store, keys map[string]string, pageToken string, gh *githubauth.Client, coreURL string, options ...*shadowAuthority) http.Handler {
	mux := http.NewServeMux()
	var shadow *shadowAuthority
	if len(options) != 0 {
		shadow = options[0]
	}
	lifecycleAvailable := shadow != nil && hasLifecycleKey(keys)
	var approved struct {
		sync.Mutex
		value bool
		generation uint64 // invalidates in-flight fetch on connect/disconnect/lock
	}
	owner := func(h http.HandlerFunc) http.HandlerFunc { // the owner's page only: localhost + this page's token
		return func(w http.ResponseWriter, r *http.Request) {
			if !localHost(r) {
				writeJSON(w, 403, map[string]string{"error": "owner actions only from this computer's own page"})
				return
			}
			if r.Method == http.MethodPost {
				if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Identity-Page")), []byte(pageToken)) != 1 {
					writeJSON(w, 403, map[string]string{"error": "reload Identity's page"})
					return
				}
				if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
					writeJSON(w, 415, map[string]string{"error": "JSON only"})
					return
				}
			}
			h(w, r)
		}
	}
	service := func(h func(w http.ResponseWriter, r *http.Request, svc string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			k := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			for key, name := range keys {
				if subtle.ConstantTimeCompare([]byte(k), []byte(key)) == 1 {
					if (name == shadowPrincipal) != (r.URL.Path == shadowDecisionPath) ||
						(name == lifecyclePrincipal) != (r.URL.Path == lifecycleUsePath) {
						writeJSON(w, http.StatusForbidden, map[string]string{"error": "service route refused"})
						return
					}
					h(w, r, name)
					return
				}
			}
			writeJSON(w, 401, map[string]string{"error": "missing or wrong service key"})
		}
	}
	registerUpdateStatus(mux, st, owner, service, os.Getenv("TASS_UPDATES_INSTALLATION"))
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"service": "tass-identity", "version": version, "state": st.State().State})
	})
	mux.HandleFunc("GET /v1/state", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, st.State()) })
	mux.HandleFunc("GET /{$}", owner(func(w http.ResponseWriter, r *http.Request) {
		b, _ := page.ReadFile("page.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'")
		body := strings.Replace(string(b), "__PAGE_TOKEN__", pageToken, 1)
		body = strings.ReplaceAll(body, "__CORE_URL__", html.EscapeString(coreURL))
		body = strings.ReplaceAll(body, "__SHADOW_AVAILABLE__", strconv.FormatBool(shadow != nil))
		body = strings.ReplaceAll(body, "__LIFECYCLE_AVAILABLE__", strconv.FormatBool(lifecycleAvailable))
		body = strings.ReplaceAll(body, "__UPDATES_AVAILABLE__", strconv.FormatBool(updateHex.MatchString(os.Getenv("TASS_UPDATES_INSTALLATION"))))
		w.Write([]byte(body))
	}))
	decode := func(w http.ResponseWriter, r *http.Request, v any) bool {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad request"})
			return false
		}
		return true
	}
	mux.HandleFunc("POST /v1/entity", owner(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name       string `json:"name"`
			Passphrase string `json:"passphrase"`
		}
		if !decode(w, r, &in) {
			return
		}
		s, err := st.Create(in.Name, in.Passphrase)
		if errors.Is(err, entity.ErrExists) {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("entity created: %s (%s)", s.Entity.EntityID, s.Entity.Name)
		writeJSON(w, 201, s)
	}))
	mux.HandleFunc("POST /v1/unlock", owner(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Passphrase string `json:"passphrase"`
		}
		if !decode(w, r, &in) {
			return
		}
		s, err := st.Unlock(in.Passphrase)
		switch {
		case errors.Is(err, entity.ErrThrottled):
			writeJSON(w, 429, map[string]string{"error": err.Error()})
		case err != nil:
			log.Printf("unlock refused: %v", err)
			writeJSON(w, 403, map[string]string{"error": err.Error()})
		default:
			log.Printf("unlocked %s until %s", s.Entity.EntityID, s.UnlockedUntil.Format(time.RFC3339))
			writeJSON(w, 200, s)
		}
	}))
	// Explicit, narrowly-scoped consent for existing entities created before the
	// learning grants existed. Only the local owner page can request it, and a
	// fresh passphrase check inside the store proves owner authorization.
	mux.HandleFunc("POST /v1/grants/learning", owner(func(w http.ResponseWriter, r *http.Request) {
		var in struct { Passphrase string `json:"passphrase"` }
		if !decode(w, r, &in) {
			return
		}
		s, err := st.EnableLearningGrants(in.Passphrase)
		switch {
		case errors.Is(err, entity.ErrThrottled):
			writeJSON(w, 429, map[string]string{"error": err.Error()})
		case err != nil:
			log.Printf("learning grant request refused: %v", err)
			writeJSON(w, 403, map[string]string{"error": err.Error()})
		default:
			log.Printf("owner enabled learning grants for %s", s.Entity.EntityID)
			writeJSON(w, 200, s)
		}
	}))
	// Skill grants (#72): only allowlisted skills; enable re-checks the passphrase, revoke does not.
	mux.HandleFunc("GET /v1/skills", owner(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"skills": entity.SkillList()})
	}))
	mux.HandleFunc("POST /v1/grants/skill", owner(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Skill      string `json:"skill"`
			Passphrase string `json:"passphrase"`
			Revoke     bool   `json:"revoke"`
		}
		if !decode(w, r, &in) {
			return
		}
		s, err := st.SetSkillGrant(in.Passphrase, in.Skill, !in.Revoke)
		switch {
		case errors.Is(err, entity.ErrThrottled):
			writeJSON(w, 429, map[string]string{"error": err.Error()})
		case err != nil:
			log.Printf("skill grant request refused: %v", err)
			writeJSON(w, 403, map[string]string{"error": err.Error()})
		default:
			log.Printf("owner %s skill %s for %s", map[bool]string{true: "revoked", false: "enabled"}[in.Revoke], in.Skill, s.Entity.EntityID)
			writeJSON(w, 200, s)
		}
	}))
	mux.HandleFunc("POST /v1/lock", owner(func(w http.ResponseWriter, r *http.Request) {
		if shadow != nil {
			shadow.mu.Lock()
			clear(shadow.decisions)
			clear(shadow.lifecycle)
			defer shadow.mu.Unlock()
		}
		st.Lock()
		approved.Lock()
		approved.value = false
		approved.generation++
		approved.Unlock()
		log.Printf("locked by the owner")
		writeJSON(w, 200, st.State())
	}))
	// Owner's GitHub control plane: no GitHub token ever reaches the page or Core.
	mux.HandleFunc("GET /v1/github/status", owner(func(w http.ResponseWriter, r *http.Request) {
		approved.Lock()
		ok := approved.value
		approved.Unlock()
		writeJSON(w, 200, map[string]any{"github": gh.View(), "approved": ok,
			"repository": "Arameair/Thought-Processor", "issue": 51, "skill": "@identity-test"})
	}))
	mux.HandleFunc("POST /v1/github/connect", owner(func(w http.ResponseWriter, r *http.Request) {
		if st.State().State != entity.Unlocked {
			writeJSON(w, 403, map[string]string{"error": "unlock your entity first"})
			return
		}
		approved.Lock()
		approved.value = false
		approved.generation++
		approved.Unlock()
		if err := gh.Start(); err != nil {
			writeJSON(w, 503, map[string]string{"error": "GitHub sign-in did not start; check the status"})
			return
		}
		writeJSON(w, 200, gh.View())
	}))
	mux.HandleFunc("POST /v1/github/disconnect", owner(func(w http.ResponseWriter, r *http.Request) {
		approved.Lock()
		approved.value = false
		approved.generation++
		gh.Disconnect() // memory-only token and pending device authorization cleared
		approved.Unlock()
		writeJSON(w, 200, map[string]string{"status": "signed_out"})
	}))
	mux.HandleFunc("POST /v1/github/approve", owner(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Repository string `json:"repository"`
			Issue int `json:"issue"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.Repository != "Arameair/Thought-Processor" || in.Issue != 51 {
			writeJSON(w, 403, map[string]string{"error": "only the #51 @identity-test pilot is allowlisted"})
			return
		}
		if st.State().State != entity.Unlocked || gh.View().Status != githubauth.Verified {
			writeJSON(w, 403, map[string]string{"error": "unlock TASS and connect GitHub first"})
			return
		}
		approved.Lock()
		generation := approved.generation
		approved.Unlock()
		if _, err := gh.ReadIdentityTestLesson(); err != nil {
			writeJSON(w, 502, map[string]string{"error": "the lesson could not be read with this GitHub connection"})
			return
		}
		if st.State().State != entity.Unlocked {
			writeJSON(w, 403, map[string]string{"error": "Identity locked during approval"})
			return
		}
		approved.Lock()
		if approved.generation != generation || gh.View().Status != githubauth.Verified || st.State().State != entity.Unlocked {
			approved.Unlock()
			writeJSON(w, 403, map[string]string{"error": "GitHub session or Identity changed during approval"})
			return
		}
		approved.value = true
		approved.Unlock()
		writeJSON(w, 200, map[string]any{"approved": true, "repository": in.Repository, "issue": in.Issue, "skill": "@identity-test"})
	}))
	// This is a read-only service-key endpoint, not a generic GitHub proxy.
	mux.HandleFunc("GET /v1/github/lesson", service(func(w http.ResponseWriter, r *http.Request, svc string) {
		if svc != "core" || st.State().State != entity.Unlocked {
			writeJSON(w, 403, map[string]string{"error": "Identity authorization required"})
			return
		}
		approved.Lock()
		ok := approved.value
		generation := approved.generation
		approved.Unlock()
		if !ok || gh.View().Status != githubauth.Verified {
			writeJSON(w, 403, map[string]string{"error": "owner has not approved a connected GitHub lesson"})
			return
		}
		body, err := gh.ReadIdentityTestLesson()
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": "approved GitHub lesson unavailable"})
			return
		}
		approved.Lock()
		stillApproved := approved.value && approved.generation == generation && gh.View().Status == githubauth.Verified
		approved.Unlock()
		if st.State().State != entity.Unlocked || !stillApproved {
			writeJSON(w, 403, map[string]string{"error": "Identity or GitHub permission changed during fetch"})
			return
		}
		writeJSON(w, 200, map[string]any{"skill": "@identity-test", "repository": "Arameair/Thought-Processor",
			"issue": 51, "comment_id": 6636766875, "source": "https://github.com/Arameair/Thought-Processor/issues/51#issuecomment-6636766875",
			"mode": "reference_only", "body": body})
	}))
	mux.HandleFunc("POST /v1/authorize", service(func(w http.ResponseWriter, r *http.Request, svc string) {
		var in struct {
			Action   string `json:"action"`
			EntityID string `json:"entity_id"`
			Detail   string `json:"detail"`
			Binding  string `json:"binding"`
			Memory   *entity.MemoryScope `json:"memory_scope"`
			Enhancement *entity.EnhancementScope `json:"enhancement_scope"`
		}
		if !decode(w, r, &in) || in.Action == "" {
			if in.Action == "" {
				writeJSON(w, 400, map[string]string{"error": "action is required"})
			}
			return
		}
		if in.Action == entity.MailboxRead && !entity.RedeemOnly(svc) {
			// Identity derives the thread (owner table) and the binding; the caller names the junction.
			bd, thread := st.MintMailbox(svc, in.EntityID, in.Detail)
			resp := map[string]any{"allow": bd.Allow, "decision_id": bd.ID, "reason": bd.Reason, "entity_id": bd.EntityID, "service": svc}
			if bd.Allow {
				resp["binding"], resp["mailbox_thread"], resp["expires_at"] = bd.Binding, thread, bd.ExpiresAt
			}
			writeJSON(w, 200, resp)
			return
		}
		if in.Action == entity.MemoryRead || in.Action == entity.MemoryWrite {
			// Identity computes the binding from the cleartext scope and the owner's audience table;
			// a caller-supplied binding is never used for memory.
			var sc entity.MemoryScope
			if in.Memory != nil {
				sc = *in.Memory
			}
			bd := st.MintMemory(svc, in.Action, sc, in.Detail, in.EntityID)
			resp := map[string]any{"allow": bd.Allow, "decision_id": bd.ID, "reason": bd.Reason, "entity_id": bd.EntityID,
				"service": svc, "binding": bd.Binding}
			if bd.Allow {
				resp["expires_at"] = bd.ExpiresAt
			}
			writeJSON(w, 200, resp)
			return
		}
		if entity.RedeemOnly(svc) {
			// A redeem-only service (the Discord door) can neither obtain decisions nor ask
			// for plain authorizations: its key works on /v1/decisions/redeem and nowhere else.
			writeJSON(w, 403, map[string]string{"error": svc + " may only redeem bound decisions"})
			return
		}
		if entity.IsEnhancementAction(in.Action) || in.Enhancement != nil {
			bd := st.MintEnhancement(svc, in.Action, in.EntityID, in.Enhancement)
			writeJSON(w, 200, bd)
			return
		}
		if _, isBound := entity.BoundActions[in.Action]; isBound || in.Binding != "" {
			// Stage 2: a bound, single-use decision (only Core may obtain one).
			bd := st.MintBound(svc, in.Action, in.Binding, in.Detail, in.EntityID)
			resp := map[string]any{"allow": bd.Allow, "decision_id": bd.ID, "reason": bd.Reason, "entity_id": bd.EntityID,
				"service": svc, "binding": bd.Binding}
			if bd.Allow {
				resp["expires_at"] = bd.ExpiresAt
			}
			writeJSON(w, 200, resp)
			return
		}
		d := st.Authorize(svc, in.Action, in.Detail, in.EntityID)
		s := st.State()
		resp := map[string]any{"allow": d.Allow, "decision_id": d.ID, "reason": d.Reason, "entity_id": d.EntityID, "service": svc}
		if s.Entity != nil {
			resp["entity_name"] = s.Entity.Name
		}
		if s.UnlockedUntil != nil && d.Allow {
			resp["valid_until"] = s.UnlockedUntil
		}
		writeJSON(w, 200, resp)
	}))
	// Protected GitHub mailbox (github_mailbox.go): Core asks the owner to approve one share; only the
	// owner's page, with the passphrase, approves the exact text and makes Identity mint the decision.
	mux.HandleFunc("POST /v1/github/mailbox/share-requests", service(func(w http.ResponseWriter, r *http.Request, svc string) {
		var in struct {
			ShareID  string `json:"share_id"`
			Repo     string `json:"repo"`
			Issue    int    `json:"issue"`
			Text     string `json:"text"`
			EntityID string `json:"entity_id"`
		}
		if !decode(w, r, &in) {
			return
		}
		req, err := st.RequestShare(svc, in.ShareID, in.Repo, in.Issue, in.Text, in.EntityID)
		if err != nil {
			writeJSON(w, 403, map[string]string{"error": err.Error()})
			return
		}
		req.Text = "" // Core already has it; the response carries state only
		writeJSON(w, 200, req)
	}))
	mux.HandleFunc("GET /v1/github/mailbox/share-requests/{id}", service(func(w http.ResponseWriter, r *http.Request, svc string) {
		req, err := st.ShareRequestFor(svc, r.PathValue("id"), r.URL.Query().Get("entity_id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": err.Error()})
			return
		}
		req.Text = ""
		writeJSON(w, 200, req)
	}))
	// The pending texts are the owner's unpublished words: a read needs this page's token too, not
	// only a localhost address (Codex audit of 9c23c28). Approval (POST) already requires it.
	mux.HandleFunc("GET /v1/github/mailbox/share-requests", owner(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Identity-Page")), []byte(pageToken)) != 1 {
			writeJSON(w, 403, map[string]string{"error": "reload Identity's page"})
			return
		}
		writeJSON(w, 200, map[string]any{"requests": st.ShareRequests()})
	}))
	mux.HandleFunc("POST /v1/github/mailbox/share-approve", owner(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ShareID    string `json:"share_id"`
			TextSHA256 string `json:"text_sha256"`
			Passphrase string `json:"passphrase"`
			Approve    bool   `json:"approve"`
		}
		if !decode(w, r, &in) {
			return
		}
		req, err := st.ApproveShare(in.Passphrase, in.ShareID, in.TextSHA256, in.Approve)
		switch {
		case errors.Is(err, entity.ErrThrottled):
			writeJSON(w, 429, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, 403, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, 200, req)
		}
	}))
	// Stage 2: the Engine redeems (consumes) or checks a bound decision Core obtained.
	mux.HandleFunc("POST /v1/decisions/redeem", service(func(w http.ResponseWriter, r *http.Request, svc string) {
		var in struct {
			DecisionID string `json:"decision_id"`
			Action     string `json:"action"`
			Binding    string `json:"binding"`
			Check      bool   `json:"check"`
		}
		if !decode(w, r, &in) {
			return
		}
		bd := st.RedeemBound(svc, in.DecisionID, in.Action, in.Binding, !in.Check)
		writeJSON(w, 200, map[string]any{"allow": bd.Allow, "decision_id": bd.ID, "for_decision": in.DecisionID,
			"reason": bd.Reason, "entity_id": bd.EntityID, "service": svc, "mode": bd.Mode})
	}))
	if shadow != nil {
		mux.HandleFunc("GET "+shadowOwnerPath, owner(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Identity-Page") != pageToken {
				writeJSON(w, http.StatusForbidden, nil)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			shadow.mu.Lock()
			defer shadow.mu.Unlock()
			if shadow.failed {
				writeJSON(w, http.StatusServiceUnavailable, nil)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"installation_id": shadow.installation, "association": shadow.record,
				"grant_confirmed": shadow.grantConfirmed,
			})
		}))
		mux.HandleFunc("POST "+shadowOwnerPath, owner(func(w http.ResponseWriter, r *http.Request) {
			var in shadowChange
			if !decodeShadow(w, r, &in) {
				return
			}
			record, status := shadow.change(st, in)
			if status != http.StatusOK {
				writeJSON(w, status, map[string]string{"error": "Shadow authority change refused"})
				return
			}
			writeJSON(w, status, record)
		}))
		mux.HandleFunc("POST "+shadowDecisionPath, service(func(w http.ResponseWriter, r *http.Request, caller string) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, nil)
				return
			}
			var in struct {
				Mode string `json:"mode"`
				ID string `json:"decision_id,omitempty"`
				shadowBinding
			}
			if !decodeShadow(w, r, &in) {
				return
			}
			id, allow := shadow.decide(st, caller, in.Mode, in.ID, in.shadowBinding)
			writeJSON(w, http.StatusOK, map[string]any{"allow": allow, "decision_id": id})
		}))
	}
	if lifecycleAvailable {
		mux.HandleFunc("POST "+lifecycleOwnerPath, owner(func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				lifecycleIntent
				Passphrase string `json:"passphrase"`
			}
			if !decodeShadow(w, r, &in) {
				return
			}
			id, expires, status := shadow.approveLifecycle(st, in.lifecycleIntent, in.Passphrase)
			if status != http.StatusOK {
				writeJSON(w, status, map[string]string{"error": "Shadow lifecycle approval refused"})
				return
			}
			writeJSON(w, status, map[string]any{"decision_id": id, "expires_at": expires})
		}))
		mux.HandleFunc("POST "+lifecycleUsePath, service(func(w http.ResponseWriter, r *http.Request, _ string) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, nil)
				return
			}
			var in struct {
				lifecycleIntent
				ID string `json:"decision_id"`
			}
			if !decodeShadow(w, r, &in) {
				return
			}
			allow := shadow.redeemLifecycle(st, in.ID, in.lifecycleIntent)
			writeJSON(w, http.StatusOK, map[string]any{"allow": allow, "decision_id": in.ID})
		}))
	}
	return mux
}

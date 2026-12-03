package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Arameair/identity/internal/entity"
	"github.com/Arameair/identity/internal/profile"
)

const (
	shadowPrincipal    = "shadow"
	shadowAction       = "shadow.experiment.run"
	shadowOwnerPath    = "/v1/shadow/association"
	shadowDecisionPath = "/v1/shadow/decision"
)

var installationIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type shadowScope struct {
	Installation string    `json:"installation_id"`
	Entity       string    `json:"entity_id"`
	Main         string    `json:"main_service_id"`
	Shadow       string    `json:"shadow_service_id"`
	Action       string    `json:"action"`
	Expires      time.Time `json:"expires_at"`
}

type shadowRecord struct {
	Version int `json:"version"`
	shadowScope
	ID            string `json:"association_id"`
	Epoch         uint64 `json:"epoch"`
	Approval      string `json:"approval_id"`
	GrantApproval string `json:"grant_approval_id,omitempty"`
	Revoked       bool   `json:"revoked"`
}

type shadowBinding struct {
	ID           string `json:"association_id"`
	Epoch        uint64 `json:"epoch"`
	Installation string `json:"installation_id"`
	Entity       string `json:"entity_id"`
	Environment  string `json:"environment"`
	Action       string `json:"action"`
	Digest       string `json:"digest"`
}

type shadowDecision struct {
	Binding shadowBinding
	Caller  string
	Effect  string
	Grant   string
	Expires time.Time
	Used    bool
}

type shadowAuthority struct {
	mu           sync.Mutex
	path         string
	installation string
	record       shadowRecord
	decisions    map[string]shadowDecision
	lifecycle    map[string]lifecycleDecision
	failed       bool
	// A failed save can leave the previous active grant on disk. Loading a
	// record never arms it. Only a fresh, successfully saved owner grant can.
	grantConfirmed bool
}

func openShadow(data, directory, installation string) (*shadowAuthority, *profile.Store, error) {
	if !installationIDPattern.MatchString(installation) {
		return nil, nil, errors.New("Shadow requires a configured installation ID")
	}
	data, err := filepath.EvalSymlinks(data)
	if err != nil {
		return nil, nil, err
	}
	// Require an explicitly managed existing directory outside the entity restore tree.
	directory, err = filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, nil, err
	}
	data, err = filepath.Abs(data)
	if err != nil {
		return nil, nil, err
	}
	directory, err = filepath.Abs(directory)
	if err != nil {
		return nil, nil, err
	}
	rel, err := filepath.Rel(data, directory)
	if err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return nil, nil, errors.New("Shadow authority directory must be outside entity data")
	}
	info, err := os.Stat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, nil, errors.New("Shadow authority requires a private directory")
	}
	lock, err := profile.Open(directory)
	if err != nil {
		return nil, nil, err
	}
	a := &shadowAuthority{
		path:         filepath.Join(directory, "shadow-association.json"),
		installation: installation,
		decisions:    make(map[string]shadowDecision),
	}
	raw, err := os.ReadFile(a.path)
	if errors.Is(err, os.ErrNotExist) {
		return a, lock, nil
	}
	if err != nil || json.Unmarshal(raw, &a.record) != nil ||
		a.record.Version != 1 || a.record.ID == "" || a.record.Epoch == 0 ||
		a.record.Approval == "" || !a.validScope(a.record.shadowScope) ||
		(a.record.Revoked && a.record.GrantApproval != "") {
		lock.Close()
		return nil, nil, errors.New("Shadow authority store unreadable, invalid or bound to another installation")
	}
	return a, lock, nil
}

func (a *shadowAuthority) validScope(scope shadowScope) bool {
	return scope.Installation == a.installation && scope.Entity != "" &&
		scope.Main == entity.MintService && scope.Shadow == shadowPrincipal &&
		scope.Action == shadowAction && !scope.Expires.IsZero()
}

func (a *shadowAuthority) save(next shadowRecord) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(a.path), ".shadow-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), a.path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(a.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

type shadowChange struct {
	Operation     string       `json:"operation"`
	Passphrase    string       `json:"passphrase"`
	ExpectedID    string       `json:"association_id"`
	ExpectedEpoch uint64       `json:"epoch"`
	Scope         *shadowScope `json:"scope,omitempty"`
}

func (a *shadowAuthority) change(st *entity.Store, in shadowChange) (shadowRecord, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failed {
		return shadowRecord{}, http.StatusServiceUnavailable
	}
	current := a.record
	if current.ID != in.ExpectedID || current.Epoch != in.ExpectedEpoch {
		return shadowRecord{}, http.StatusConflict
	}
	state := st.State()
	if state.State != entity.Unlocked {
		return shadowRecord{}, http.StatusForbidden
	}
	now := st.Now()
	next := current
	switch in.Operation {
	case "associate":
		if in.Scope == nil || !a.validScope(*in.Scope) || in.Scope.Entity != state.Entity.EntityID ||
			!now.Before(in.Scope.Expires) || (current.ID != "" && !current.Revoked && now.Before(current.Expires)) {
			return shadowRecord{}, http.StatusConflict
		}
		next = shadowRecord{Version: 1, shadowScope: *in.Scope, ID: "asc_" + randHex(16), Approval: "apr_" + randHex(16)}
	case "grant", "revoke_grant", "revoke":
		if in.Scope != nil || current.ID == "" || current.Revoked || current.Entity != state.Entity.EntityID ||
			(in.Operation == "grant" && !now.Before(current.Expires)) {
			return shadowRecord{}, http.StatusConflict
		}
		next.GrantApproval = ""
		if in.Operation == "grant" {
			next.GrantApproval = "apr_" + randHex(16)
		}
		next.Revoked = in.Operation == "revoke"
	default:
		return shadowRecord{}, http.StatusBadRequest
	}
	if current.Epoch == ^uint64(0) {
		return shadowRecord{}, http.StatusConflict
	}
	confirmed, err := st.ConfirmUnlockedOwner(in.Passphrase)
	if err != nil {
		if errors.Is(err, entity.ErrThrottled) {
			return shadowRecord{}, http.StatusTooManyRequests
		}
		return shadowRecord{}, http.StatusForbidden
	}
	if confirmed.State != entity.Unlocked || confirmed.Entity.EntityID != state.Entity.EntityID ||
		((in.Operation == "associate" || in.Operation == "grant") && !st.Now().Before(next.Expires)) {
		return shadowRecord{}, http.StatusForbidden
	}
	next.Epoch = current.Epoch + 1
	clear(a.decisions)
	clear(a.lifecycle)
	a.grantConfirmed = false
	if err := a.save(next); err != nil {
		a.failed = true
		return shadowRecord{}, http.StatusServiceUnavailable
	}
	a.record = next
	a.grantConfirmed = in.Operation == "grant"
	return next, http.StatusOK
}

func (a *shadowAuthority) decide(st *entity.Store, caller, mode, id string, binding shadowBinding) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := st.State()
	now := st.Now()
	rec := a.record
	digest, err := hex.DecodeString(binding.Digest)
	if a.failed || !a.grantConfirmed || state.State != entity.Unlocked || rec.ID == "" || rec.Revoked || rec.GrantApproval == "" ||
		!now.Before(rec.Expires) || state.Entity.EntityID != rec.Entity ||
		binding.ID != rec.ID || binding.Epoch != rec.Epoch || binding.Installation != rec.Installation ||
		binding.Entity != rec.Entity || binding.Environment != shadowPrincipal || binding.Action != rec.Action ||
		err != nil || len(digest) != 32 {
		return "", false
	}
	switch mode {
	case "mint":
		if caller != rec.Shadow || id != "" {
			return "", false
		}
		for key, decision := range a.decisions {
			if !now.Before(decision.Expires) {
				delete(a.decisions, key)
			}
		}
		if len(a.decisions) >= 1000 {
			return "", false
		}
		id = "dec_" + randHex(16)
		a.decisions[id] = shadowDecision{
			Binding: binding, Caller: caller, Effect: rec.Shadow, Grant: rec.GrantApproval,
			Expires: minTime(now.Add(entity.BoundTTL), rec.Expires, *state.UnlockedUntil),
		}
		return id, true
	case "redeem", "check":
		d, ok := a.decisions[id]
		if !ok || d.Caller != rec.Shadow || d.Effect != caller || d.Grant != rec.GrantApproval ||
			d.Binding != binding || !now.Before(d.Expires) || d.Used != (mode == "check") {
			return "", false
		}
		d.Used = true
		a.decisions[id] = d
		return id, true
	default:
		return "", false
	}
}

func minTime(a, b, c time.Time) time.Time {
	if b.Before(a) {
		a = b
	}
	if c.Before(a) {
		a = c
	}
	return a
}

func decodeShadow(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid Shadow request"})
		return false
	}
	return true
}

func hasShadowKey(keys map[string]string) bool {
	for _, principal := range keys {
		if principal == shadowPrincipal {
			return true
		}
	}
	return false
}

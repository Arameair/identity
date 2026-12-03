package main

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Arameair/identity/internal/entity"
)

const (
	lifecyclePrincipal = "shadow-launcher"
	lifecycleProject   = "tass-shadow"
	lifecycleOwnerPath = "/v1/shadow/lifecycle/approve"
	lifecycleUsePath   = "/v1/shadow/lifecycle/redeem"
)

// The launcher computes these bindings under its operation fence and sends
// the same intent to the owner for approval and to Identity at point of use.
type lifecycleIntent struct {
	Installation string `json:"installation_id"`
	Entity       string `json:"entity_id"`
	Association  string `json:"association_id"`
	Epoch        uint64 `json:"epoch"`
	Project      string `json:"project"`
	Action       string `json:"action"`
	FromArtifact string `json:"from_artifact_sha256"`
	ToArtifact   string `json:"to_artifact_sha256"`
	Backup       string `json:"backup_sha256,omitempty"`
	Disclosure   string `json:"disclosure_sha256"`
	Fence        string `json:"fence_sha256"`
}

type lifecycleDecision struct {
	Intent    lifecycleIntent
	ExpiresAt time.Time
}

func lifecycleDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

func (in lifecycleIntent) valid() bool {
	switch in.Action {
	case "start", "stop":
		if in.Backup != "" || in.FromArtifact != in.ToArtifact {
			return false
		}
	case "update", "restore", "recover":
		if !lifecycleDigest(in.Backup) {
			return false
		}
	default:
		return false
	}
	return in.Project == lifecycleProject && in.Project != in.Installation &&
		lifecycleDigest(in.FromArtifact) && lifecycleDigest(in.ToArtifact) &&
		lifecycleDigest(in.Disclosure) && lifecycleDigest(in.Fence)
}

// The association, lock, expiry and lifecycle decisions share the authority
// mutex. Experiment grants are not needed or changed by lifecycle approval.
func (a *shadowAuthority) allowsLifecycle(state entity.State, now time.Time, in lifecycleIntent) bool {
	r := a.record
	return !a.failed && state.State == entity.Unlocked && state.UnlockedUntil != nil &&
		now.Before(*state.UnlockedUntil) && r.ID != "" && !r.Revoked && now.Before(r.Expires) &&
		in.Association == r.ID && in.Epoch == r.Epoch && in.Installation == a.installation &&
		in.Entity == r.Entity && in.Entity == state.Entity.EntityID
}

func (a *shadowAuthority) approveLifecycle(st *entity.Store, in lifecycleIntent, passphrase string) (string, time.Time, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !in.valid() {
		return "", time.Time{}, http.StatusBadRequest
	}
	if !a.allowsLifecycle(st.State(), st.Now(), in) {
		return "", time.Time{}, http.StatusForbidden
	}
	state, err := st.ConfirmUnlockedOwner(passphrase)
	if errors.Is(err, entity.ErrThrottled) {
		return "", time.Time{}, http.StatusTooManyRequests
	}
	now := st.Now()
	if err != nil || !a.allowsLifecycle(state, now, in) {
		return "", time.Time{}, http.StatusForbidden
	}
	for id, decision := range a.lifecycle {
		if !now.Before(decision.ExpiresAt) {
			delete(a.lifecycle, id)
		}
	}
	if len(a.lifecycle) >= 1000 {
		return "", time.Time{}, http.StatusServiceUnavailable
	}
	if a.lifecycle == nil {
		a.lifecycle = make(map[string]lifecycleDecision)
	}
	expires := minTime(now.Add(entity.BoundTTL), a.record.Expires, *state.UnlockedUntil)
	id := "lc_" + randHex(16)
	a.lifecycle[id] = lifecycleDecision{Intent: in, ExpiresAt: expires}
	return id, expires, http.StatusOK
}

func (a *shadowAuthority) redeemLifecycle(st *entity.Store, id string, in lifecycleIntent) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := st.State()
	now := st.Now()
	decision, ok := a.lifecycle[id]
	if !ok || decision.Intent != in || !now.Before(decision.ExpiresAt) ||
		!a.allowsLifecycle(state, now, in) {
		return false
	}
	delete(a.lifecycle, id)
	return true
}

func hasLifecycleKey(keys map[string]string) bool {
	count := 0
	for _, principal := range keys {
		if principal == lifecyclePrincipal {
			count++
		}
	}
	return count == 1
}

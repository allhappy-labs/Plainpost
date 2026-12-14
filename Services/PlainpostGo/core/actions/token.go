package actions

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// ConfirmationLifetime is how long a needsConfirmation card can be answered (design 3.1: a 10-minute expiry).
const ConfirmationLifetime = 10 * time.Minute

// tokenDomain separates the confirmation MAC from every other use of the key.
const tokenDomain = "plainpost.action-confirmation.v1\x00"

// A confirmation token is base64url(expiry as big-endian Unix seconds ‖ HMAC-SHA256(key, domain ‖ expiry ‖ bound)),
// where bound is the canonical JSON of the action as proposed and the actor that proposed it (origin, surface, runID).
// It is a capability the core hands only to the caller that asked, for a person's answer: it never names a person,
// and a token for one action or actor never approves another.
type tokenBinding struct {
	Action  mailactionsv1.Action `json:"action"`
	Origin  string               `json:"origin"`
	Surface string               `json:"surface,omitempty"`
	RunID   string               `json:"runID,omitempty"`
}

func binding(action mailactionsv1.Action, actor api.ActionActor) ([]byte, error) {
	b := tokenBinding{Action: action, Origin: string(actor.Origin)}
	if actor.Surface != nil {
		b.Surface = string(*actor.Surface)
	}
	if actor.RunID != nil {
		b.RunID = *actor.RunID
	}
	return json.Marshal(b)
}

func (e *Executor) mac(expires int64, bound []byte) []byte {
	var head [8]byte
	binary.BigEndian.PutUint64(head[:], uint64(expires))
	h := hmac.New(sha256.New, e.key)
	h.Write([]byte(tokenDomain))
	h.Write(head[:])
	h.Write(bound)
	return append(head[:], h.Sum(nil)...)
}

// issueToken is the token for action as actor proposed it, valid until the returned time.
func (e *Executor) issueToken(action mailactionsv1.Action, actor api.ActionActor, now time.Time) (string, time.Time, error) {
	bound, err := binding(action, actor)
	if err != nil {
		return "", time.Time{}, err
	}
	expires := now.Add(ConfirmationLifetime).Truncate(time.Second)
	return base64.RawURLEncoding.EncodeToString(e.mac(expires.Unix(), bound)), expires, nil
}

// checkToken says why token doesn't approve action for actor at now ("" when it does): confirmation_invalid for a
// token this core didn't issue for them (a token from before a restart among them: the key was the process's),
// confirmation_expired for one past its expiry. It also answers the token's expiry. A valid token is still single
// use: Perform spends it (ClaimActionRequest) before anything changes.
func (e *Executor) checkToken(token string, action mailactionsv1.Action, actor api.ActionActor, now time.Time) (string, time.Time) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != 8+sha256.Size {
		return ReasonConfirmationInvalid, time.Time{}
	}
	bound, err := binding(action, actor)
	if err != nil {
		return ReasonConfirmationInvalid, time.Time{}
	}
	expires := int64(binary.BigEndian.Uint64(raw[:8]))
	if !hmac.Equal(raw, e.mac(expires, bound)) {
		return ReasonConfirmationInvalid, time.Time{}
	}
	if now.Unix() >= expires {
		return ReasonConfirmationExpired, time.Time{}
	}
	return "", time.Unix(expires, 0).UTC()
}

// requestDomain separates a request's fingerprint from the confirmation MAC's input.
const requestDomain = "plainpost.action-request.v1\x00"

// fingerprint is what an idempotency key is bound to: SHA-256 hex of the canonical JSON of the action as executed
// (after an approval's selection, so its targets) and the actor (origin, surface, runID). A retry of the same request
// has the same one; any other action, selection or actor under the key has another.
func fingerprint(executed mailactionsv1.Action, actor api.ActionActor) (string, error) {
	bound, err := binding(executed, actor)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(requestDomain), bound...))
	return hex.EncodeToString(sum[:]), nil
}

// tokenHash is the hash a spent token is recorded under (the store never holds a live token).
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

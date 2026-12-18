package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/azukaar/plurality/src/utils"
)

// Keeping an OpenID sign-in honest after the fact.
//
// A Plurality JWT is good for 30 days, and on its own nothing about it notices
// that the person was removed at the provider in the meantime. So an OpenID
// sign-in also opens a session here, named by the token's "sid" claim, holding
// the provider's refresh token. Whenever that token is used and the last check
// is older than the configured interval, the refresh token is redeemed. A
// provider that answers invalid_grant has withdrawn the sign-in: the session is
// dropped and the JWT stops working.
//
// The check rides on the user's own requests instead of a background sweep on
// purpose: an idle session costs the provider nothing, and a session nobody is
// using has nothing to protect until its next request, which is checked.
//
// Only a positive refusal ends a session. A provider that is down, a token that
// cannot be decrypted, a sign-in that came without a refresh token — every way
// of not knowing leaves the user signed in.
//
// Tokens issued before this existed carry no sid and are not re-checked; they
// run out within the 30 days they always had.

type openIDSession struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	// Subject is the provider's "sub". A re-check must come back for the same
	// one, because native clients hand their refresh token over themselves and
	// could otherwise present somebody else's.
	Subject string `json:"subject"`
	// RefreshToken is sealed (see sealGrant). Empty when the provider gave none,
	// in which case the session cannot be re-checked.
	RefreshToken string    `json:"refresh_token,omitempty"`
	CheckedAt    time.Time `json:"checked_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

var (
	sessionsMu sync.Mutex
	sessions   = map[string]*openIDSession{}
	// checking marks sessions with a re-check in flight. A client fires requests
	// in parallel, and a rotating refresh token redeemed twice looks stolen to
	// the provider, which would then revoke the whole chain.
	checking = map[string]bool{}
)

func openIDSessionsPath() string {
	return filepath.Join(dataDir(), "openid_sessions.json")
}

func loadOpenIDSessions() error {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()

	sessions = map[string]*openIDSession{}
	data, err := os.ReadFile(openIDSessionsPath())
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(data) == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	var loaded []*openIDSession
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}
	for _, s := range loaded {
		sessions[s.ID] = s
	}
	return nil
}

// saveSessionsLocked persists the sessions, dropping the ones whose JWT has
// expired anyway.
func saveSessionsLocked() {
	now := time.Now()
	out := make([]*openIDSession, 0, len(sessions))
	for id, s := range sessions {
		if now.After(s.ExpiresAt) {
			delete(sessions, id)
			continue
		}
		out = append(out, s)
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err == nil {
		err = os.WriteFile(openIDSessionsPath(), data, 0600)
	}
	if err != nil {
		utils.Error("[Auth] saving OpenID sessions failed", err)
	}
}

// startOpenIDSession opens the session a fresh OpenID sign-in's JWT will name.
func startOpenIDSession(username, subject, refreshToken string) (string, error) {
	sealed := ""
	if refreshToken == "" {
		utils.Warn("[Auth] OIDC: sign-in for %s came without a refresh token, so it cannot be re-checked with the provider later; allow the offline_access scope for this client", username)
	} else {
		var err error
		if sealed, err = sealGrant(refreshToken); err != nil {
			return "", err
		}
	}
	now := time.Now()
	s := &openIDSession{
		ID: randomHex(16), Username: username, Subject: subject,
		RefreshToken: sealed, CheckedAt: now, ExpiresAt: now.Add(tokenLifetime),
	}
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	sessions[s.ID] = s
	saveSessionsLocked()
	return s.ID, nil
}

func endOpenIDSession(id string) {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	if _, ok := sessions[id]; ok {
		delete(sessions, id)
		saveSessionsLocked()
	}
}

// openIDSessionValid reports whether the session a JWT names still stands,
// re-checking it with the provider when that is due.
func openIDSessionValid(id, username string) bool {
	sessionsMu.Lock()
	s, ok := sessions[id]
	if !ok || s.Username != username {
		sessionsMu.Unlock()
		return false
	}
	if s.RefreshToken == "" || checking[id] || time.Since(s.CheckedAt) < openIDRecheckEvery() {
		sessionsMu.Unlock()
		return true
	}
	// Stamped before the attempt, so a check that cannot be completed is tried
	// again next interval rather than on every request.
	checking[id] = true
	s.CheckedAt = time.Now()
	sealed, subject := s.RefreshToken, s.Subject
	sessionsMu.Unlock()

	next, refused := redeemGrant(sealed, subject)

	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	delete(checking, id)
	if refused {
		delete(sessions, id)
		saveSessionsLocked()
		utils.Log("[Auth] OIDC: provider refused the grant for %s; session ended", username)
		return false
	}
	// The session may have been logged out while the provider was answering.
	if s, ok := sessions[id]; ok {
		if next != "" {
			s.RefreshToken = next
		}
		saveSessionsLocked()
	}
	return true
}

// redeemGrant runs one re-check. next is the sealed replacement when the
// provider rotated the token; refused is true only on a positive refusal.
func redeemGrant(sealed, subject string) (next string, refused bool) {
	token, err := openGrant(sealed)
	if err != nil {
		utils.Warn("[Auth] OIDC: a stored grant could not be decrypted (was the JWT secret changed?); the session stays but is not re-checked")
		return "", false
	}
	rt, err := getOIDC(context.Background())
	if err != nil {
		return "", false
	}
	fresh, err := rt.recheck(token, subject)
	switch {
	case errors.Is(err, errGrantRefused):
		return "", true
	case err != nil:
		utils.Warn("[Auth] OIDC: re-check could not be completed, trying again next interval: %v", err)
		return "", false
	case fresh == token:
		return "", false
	}
	if next, err = sealGrant(fresh); err != nil {
		// The provider has already retired the old token, so the next check
		// will be refused and this user will have to sign in again.
		utils.Error("[Auth] OIDC: sealing a rotated refresh token failed", err)
		return "", false
	}
	return next, false
}

// grantCipher encrypts refresh tokens at rest with a key derived from the JWT
// secret. That only separates the two when JWT_SECRET comes from the
// environment; a secret left in data/config.json sits right next to the
// sessions file, and then this is no more than obfuscation.
func grantCipher() (cipher.AEAD, error) {
	key := sha256.Sum256([]byte("plurality/oidc-grant/v1\x00" + GetConfig().JWTSecret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealGrant(token string) (string, error) {
	aead, err := grantCipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(token), nil)), nil
}

func openGrant(sealed string) (string, error) {
	aead, err := grantCipher()
	if err != nil {
		return "", err
	}
	raw, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("malformed grant")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	return string(plain), err
}

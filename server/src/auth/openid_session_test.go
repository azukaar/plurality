package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

const fakeClientID = "plurality-test"

// fakeIDP is a minimal OpenID Connect provider: discovery, a JWKS, and a token
// endpoint that redeems codes and rotating refresh tokens. It is enough to run
// the server's real verification path rather than a stub of it.
type fakeIDP struct {
	*httptest.Server
	key *rsa.PrivateKey

	mu       sync.Mutex
	codes    map[string]string // authorization code -> subject
	refresh  map[string]string // live refresh token -> subject
	disabled map[string]bool   // subjects the provider has since removed
	down     bool
	n        int
}

func newFakeIDP(t *testing.T) *fakeIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &fakeIDP{key: key, codes: map[string]string{}, refresh: map[string]string{}, disabled: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                idp.URL,
			"authorization_endpoint":                idp.URL + "/authorize",
			"token_endpoint":                        idp.URL + "/token",
			"jwks_uri":                              idp.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		b64 := base64.RawURLEncoding.EncodeToString
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		idp.mu.Lock()
		defer idp.mu.Unlock()
		if idp.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		refuse := func() {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
		}
		var sub string
		if r.Form.Get("grant_type") == "refresh_token" {
			old := r.Form.Get("refresh_token")
			s, ok := idp.refresh[old]
			if !ok || idp.disabled[s] {
				refuse()
				return
			}
			delete(idp.refresh, old)
			sub = s
		} else {
			s, ok := idp.codes[r.Form.Get("code")]
			if !ok || r.Form.Get("code_verifier") != "v" || r.Form.Get("client_id") != fakeClientID {
				refuse()
				return
			}
			delete(idp.codes, r.Form.Get("code"))
			sub = s
		}
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at", "token_type": "Bearer",
			"id_token": idp.idToken(t, sub), "refresh_token": idp.issueRefresh(sub),
		})
	})
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

// issueRefresh mints a refresh token for sub. Callers hold mu.
func (idp *fakeIDP) issueRefresh(sub string) string {
	idp.n++
	tok := fmt.Sprintf("rt-%s-%d", sub, idp.n)
	idp.refresh[tok] = sub
	return tok
}

func (idp *fakeIDP) idToken(t *testing.T, sub string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": idp.URL, "aud": fakeClientID, "sub": sub,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		"email": sub + "@example.com", "preferred_username": sub,
	})
	tok.Header["kid"] = "k1"
	signed, err := tok.SignedString(idp.key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// setupOpenID points the package's globals at a fresh data dir and idp.
func setupOpenID(t *testing.T, idp *fakeIDP) {
	t.Helper()
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("JWT_SECRET", "test-secret")
	t.Setenv("OPENID_ISSUER", idp.URL)
	t.Setenv("OPENID_CLIENT_ID", fakeClientID)
	if err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	oidcInst, oidcInitE = nil, nil
	if err := loadOpenIDSessions(); err != nil {
		t.Fatal(err)
	}
}

func exchange(t *testing.T, body map[string]string) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	HandleOIDCExchange(rec, httptest.NewRequest("POST", "/auth/openid/exchange", bytes.NewReader(raw)))
	if rec.Code != http.StatusOK {
		return rec.Code, rec.Body.String()
	}
	var out map[string]string
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out["token"]
}

// signIn runs the web flow: the server redeems an authorization code.
func (idp *fakeIDP) signIn(t *testing.T, sub string) string {
	t.Helper()
	idp.mu.Lock()
	idp.n++
	code := fmt.Sprintf("code-%d", idp.n)
	idp.codes[code] = sub
	idp.mu.Unlock()
	status, tok := exchange(t, map[string]string{"code": code, "code_verifier": "v", "redirect_uri": "https://app.example/"})
	if status != http.StatusOK {
		t.Fatalf("sign-in for %s: %d %s", sub, status, tok)
	}
	return tok
}

// call makes an authenticated request through the middleware.
func call(token string, h http.HandlerFunc) int {
	req := httptest.NewRequest("GET", "/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	AuthMiddleware(h)(rec, req)
	return rec.Code
}

func makeChecksDue() {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	for _, s := range sessions {
		s.CheckedAt = time.Now().Add(-2 * openIDRecheckEvery())
	}
}

func TestOpenIDRemovedUserIsSignedOut(t *testing.T) {
	idp := newFakeIDP(t)
	setupOpenID(t, idp)
	alice, bob := idp.signIn(t, "alice"), idp.signIn(t, "bob")

	raw, _ := os.ReadFile(openIDSessionsPath())
	if strings.Contains(string(raw), "rt-alice") {
		t.Error("the refresh token is stored in the clear")
	}

	idp.mu.Lock()
	idp.disabled["alice"] = true
	idp.mu.Unlock()

	// Not due yet: nobody is asked, nobody is affected.
	if got := call(alice, HandleMe); got != http.StatusOK {
		t.Fatalf("before the check is due: want 200, got %d", got)
	}
	makeChecksDue()
	if got := call(alice, HandleMe); got != http.StatusUnauthorized {
		t.Errorf("removed user: want 401, got %d", got)
	}
	if got := call(alice, HandleMe); got != http.StatusUnauthorized {
		t.Errorf("removed user, again: want 401, got %d", got)
	}

	// Bob's token rotates on every check and must keep working across several.
	for i := 0; i < 3; i++ {
		if got := call(bob, HandleMe); got != http.StatusOK {
			t.Fatalf("check %d for a user in good standing: want 200, got %d", i, got)
		}
		makeChecksDue()
	}

	// The rotated token survives a restart.
	if err := loadOpenIDSessions(); err != nil {
		t.Fatal(err)
	}
	makeChecksDue()
	if got := call(bob, HandleMe); got != http.StatusOK {
		t.Errorf("after reloading sessions: want 200, got %d", got)
	}
}

func TestOpenIDProviderOutageSignsNobodyOut(t *testing.T) {
	idp := newFakeIDP(t)
	setupOpenID(t, idp)
	alice := idp.signIn(t, "alice")

	idp.mu.Lock()
	idp.down = true
	idp.mu.Unlock()
	makeChecksDue()
	if got := call(alice, HandleMe); got != http.StatusOK {
		t.Fatalf("during an outage: want 200, got %d", got)
	}

	idp.mu.Lock()
	idp.down = false
	idp.mu.Unlock()
	makeChecksDue()
	if got := call(alice, HandleMe); got != http.StatusOK {
		t.Errorf("after the outage: want 200, got %d", got)
	}
}

// A native client hands over its own refresh token, so it could hand over one
// belonging to a different account it also controls, to keep a removed one alive.
func TestOpenIDNativeGrantMustMatchSubject(t *testing.T) {
	idp := newFakeIDP(t)
	setupOpenID(t, idp)

	idp.mu.Lock()
	own, other := idp.issueRefresh("alice"), idp.issueRefresh("mallory")
	idp.mu.Unlock()

	status, honest := exchange(t, map[string]string{"id_token": idp.idToken(t, "alice"), "refresh_token": own})
	if status != http.StatusOK {
		t.Fatalf("native sign-in: %d %s", status, honest)
	}
	status, swapped := exchange(t, map[string]string{"id_token": idp.idToken(t, "alice"), "refresh_token": other})
	if status != http.StatusOK {
		t.Fatalf("native sign-in: %d %s", status, swapped)
	}

	makeChecksDue()
	if got := call(honest, HandleMe); got != http.StatusOK {
		t.Errorf("own grant: want 200, got %d", got)
	}
	if got := call(swapped, HandleMe); got != http.StatusUnauthorized {
		t.Errorf("somebody else's grant: want 401, got %d", got)
	}
}

func TestOpenIDLogoutRetiresToken(t *testing.T) {
	idp := newFakeIDP(t)
	setupOpenID(t, idp)
	alice := idp.signIn(t, "alice")

	if got := call(alice, HandleLogout); got != http.StatusNoContent {
		t.Fatalf("logout: want 204, got %d", got)
	}
	if got := call(alice, HandleMe); got != http.StatusUnauthorized {
		t.Errorf("after logout: want 401, got %d", got)
	}
}

func TestLocalTokenHasNoSession(t *testing.T) {
	idp := newFakeIDP(t)
	setupOpenID(t, idp)
	tok, err := IssueToken("local-user")
	if err != nil {
		t.Fatal(err)
	}
	if got := call(tok, HandleMe); got != http.StatusOK {
		t.Errorf("local token: want 200, got %d", got)
	}
}

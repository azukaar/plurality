package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/azukaar/plurality/src/utils"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// oidcRuntime holds just what we need to verify ID tokens. The OAuth flow
// (authorization code exchange, client secret, redirect URL) lives entirely in
// the client, which uses PKCE — so the server never needs a secret. The
// provider is kept so we can call the userinfo endpoint for providers (e.g.
// Ory) that return only "sub" in the ID token.
type oidcRuntime struct {
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

var (
	oidcInst  *oidcRuntime
	oidcInitE error
)

func setupOIDC(ctx context.Context) (*oidcRuntime, error) {
	if !OpenIDEnabled() {
		return nil, errors.New("OpenID is not configured")
	}
	c := GetConfig().OpenID
	provider, err := oidc.NewProvider(ctx, c.Issuer)
	if err != nil {
		return nil, err
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: c.ClientID})
	return &oidcRuntime{provider: provider, verifier: verifier}, nil
}

func getOIDC(ctx context.Context) (*oidcRuntime, error) {
	if oidcInst != nil || oidcInitE != nil {
		return oidcInst, oidcInitE
	}
	oidcInst, oidcInitE = setupOIDC(ctx)
	return oidcInst, oidcInitE
}

// HandleOIDCExchange takes an ID token obtained client-side (e.g. by the
// Flutter client's openid_client flow) and returns a Plurality JWT. The same
// verifier and allowlist rules used by the server-side callback apply.
func HandleOIDCExchange(w http.ResponseWriter, r *http.Request) {
	rt, err := getOIDC(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	var req struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		Code         string `json:"code"`
		CodeVerifier string `json:"code_verifier"`
		RedirectURI  string `json:"redirect_uri"`
		// RefreshToken accompanies a native client's id_token: that client
		// redeemed the code itself, so it is the one holding the provider's
		// refresh token, and hands it over for the server to re-check with.
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Web clients send an authorization code + PKCE verifier instead of an
	// id_token: the browser can't reliably call the provider's token endpoint
	// (CORS) and providers forbid the implicit grant, so the server performs the
	// Authorization Code + PKCE exchange here. Native clients still send the
	// id_token they obtained via the loopback flow.
	if req.Code != "" {
		tok, status, err := exchangeAuthCode(
			r.Context(), rt, req.Code, req.CodeVerifier, req.RedirectURI)
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		req.IDToken, _ = tok.Extra("id_token").(string)
		req.AccessToken = tok.AccessToken
		req.RefreshToken = tok.RefreshToken
	}
	if req.IDToken == "" {
		http.Error(w, "id_token or code required", http.StatusBadRequest)
		return
	}
	username, subject, status, err := exchangeIDTokenForUsername(r.Context(), rt, req.IDToken, req.AccessToken)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	sid, err := startOpenIDSession(username, subject, req.RefreshToken)
	if err != nil {
		http.Error(w, "session start failed", http.StatusInternalServerError)
		return
	}
	jwtTok, err := issueToken(username, sid)
	if err != nil {
		http.Error(w, "token issue failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"token": jwtTok, "username": username})
}

// exchangeAuthCode performs the OAuth 2.0 Authorization Code + PKCE token
// exchange against the provider's token endpoint, on behalf of a web client
// that cannot do it in-browser. The client is public (no secret) — PKCE's
// code_verifier authenticates the request. Returns the raw id_token and access
// token from the provider's response — it carries the id_token, the access
// token and, when the client asked for offline_access, the refresh token.
func exchangeAuthCode(ctx context.Context, rt *oidcRuntime, code, verifier, redirectURI string) (*oauth2.Token, int, error) {
	if rt.provider == nil {
		return nil, http.StatusServiceUnavailable, errors.New("OpenID provider unavailable")
	}
	if verifier == "" || redirectURI == "" {
		return nil, http.StatusBadRequest, errors.New("code_verifier and redirect_uri are required for the code flow")
	}
	conf := rt.oauthConfig()
	conf.RedirectURL = redirectURI
	tok, err := conf.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		return nil, http.StatusBadGateway, errors.New("authorization code exchange failed: " + err.Error())
	}
	if rawID, _ := tok.Extra("id_token").(string); rawID == "" {
		return nil, http.StatusBadGateway, errors.New("token response did not include an id_token")
	}
	return tok, http.StatusOK, nil
}

// oauthConfig describes the public client: client_id in the request body
// (AuthStyleInParams) and no client secret.
func (rt *oidcRuntime) oauthConfig() oauth2.Config {
	endpoint := rt.provider.Endpoint()
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	return oauth2.Config{
		ClientID: GetConfig().OpenID.ClientID,
		Endpoint: endpoint,
		Scopes:   []string{"openid", "email", "profile"},
	}
}

// errGrantRefused is recheck's verdict that the provider no longer stands
// behind a sign-in. Nothing else it returns means that.
var errGrantRefused = errors.New("openid grant refused")

const oidcRecheckTimeout = 10 * time.Second

// recheck redeems a session's refresh token, returning the token to keep for
// next time (a new one when the provider rotates, the same one otherwise).
// Only invalid_grant — or a grant that turns out to belong to a different
// subject — is a refusal; an outage or any other error is not.
//
// It deliberately runs on its own context rather than the request's: a provider
// that rotates has retired the old token the moment it answers, so a caller
// hanging up mid-redeem must not cost the session the new one.
func (rt *oidcRuntime) recheck(refreshToken, subject string) (string, error) {
	if rt.provider == nil {
		return "", errors.New("OpenID provider unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), oidcRecheckTimeout)
	defer cancel()
	conf := rt.oauthConfig()
	tok, err := conf.TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken}).Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
			return "", errGrantRefused
		}
		return "", err
	}
	if subject != "" && rt.grantSubject(ctx, tok, subject) != subject {
		return "", errGrantRefused
	}
	if tok.RefreshToken == "" {
		return refreshToken, nil
	}
	return tok.RefreshToken, nil
}

// grantSubject names who a refreshed token belongs to: from the new id_token
// when the provider sends one, else from userinfo. When neither can be had it
// returns want, so that not knowing never reads as a mismatch.
func (rt *oidcRuntime) grantSubject(ctx context.Context, tok *oauth2.Token, want string) string {
	if rawID, _ := tok.Extra("id_token").(string); rawID != "" {
		if idTok, err := rt.verifier.Verify(ctx, rawID); err == nil {
			return idTok.Subject
		}
		return want
	}
	if ui, err := rt.provider.UserInfo(ctx, oauth2.StaticTokenSource(tok)); err == nil && ui.Subject != "" {
		return ui.Subject
	}
	return want
}

// oidcClaims holds the subset of ID-token claims we care about. Providers
// vary in which name fields they populate, so we read all the common ones.
type oidcClaims struct {
	Email             string `json:"email"`
	EmailVerified     bool   `json:"email_verified"`
	PreferredUsername string `json:"preferred_username"`
	Username          string `json:"username"`
	Nickname          string `json:"nickname"`
	Name              string `json:"name"`
	Sub               string `json:"sub"`
}

// names returns the candidate display names, most-preferred first.
func (c oidcClaims) names() []string {
	return []string{c.PreferredUsername, c.Username, c.Nickname, c.Name}
}

// userName picks the canonical local username from the claims: the first
// non-empty name field, falling back to the email. Returns "" if nothing is
// usable.
func (c oidcClaims) userName() string {
	if n := firstNonEmpty(c.names()); n != "" {
		return n
	}
	return strings.TrimSpace(c.Email)
}

// exchangeIDTokenForUsername verifies the ID token, runs the allowlist check,
// and returns the canonical username and the provider's subject. On failure it returns an HTTP status
// suitable for surfacing to the client.
//
// Some providers (e.g. Ory/Hydra) return only "sub" in the ID token and expose
// email/profile at the userinfo endpoint. When the verified ID token has no
// email and an access token is supplied, we fetch userinfo to fill the gaps,
// binding the result to the ID token via the "sub" claim.
func exchangeIDTokenForUsername(ctx context.Context, rt *oidcRuntime, rawID, accessToken string) (string, string, int, error) {
	idTok, err := rt.verifier.Verify(ctx, rawID)
	if err != nil {
		return "", "", http.StatusUnauthorized, errors.New("id_token verify failed: " + err.Error())
	}
	var claims oidcClaims
	if err := idTok.Claims(&claims); err != nil {
		return "", "", http.StatusBadRequest, errors.New("claims parse failed")
	}

	// Fall back to userinfo when the ID token didn't carry an email.
	if claims.Email == "" && accessToken != "" && rt.provider != nil {
		ui, err := rt.provider.UserInfo(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: accessToken}))
		if err != nil {
			return "", "", http.StatusBadGateway, errors.New("userinfo lookup failed: " + err.Error())
		}
		// Security: the userinfo response must describe the same subject as the
		// verified ID token, otherwise a mismatched access token could inject a
		// different identity.
		if claims.Sub != "" && ui.Subject != "" && ui.Subject != claims.Sub {
			return "", "", http.StatusUnauthorized, errors.New("userinfo subject mismatch")
		}
		var uiClaims oidcClaims
		if err := ui.Claims(&uiClaims); err == nil {
			claims.Email = firstNonEmpty([]string{claims.Email, uiClaims.Email})
			claims.PreferredUsername = firstNonEmpty([]string{claims.PreferredUsername, uiClaims.PreferredUsername})
			claims.Username = firstNonEmpty([]string{claims.Username, uiClaims.Username})
			claims.Nickname = firstNonEmpty([]string{claims.Nickname, uiClaims.Nickname})
			claims.Name = firstNonEmpty([]string{claims.Name, uiClaims.Name})
		}
	}

	username := claims.userName()
	if username == "" {
		return "", "", http.StatusBadRequest, errors.New("provider did not return email or username")
	}
	if !AllowlistMatch(claims.Email, claims.names()...) {
		utils.Log("[Auth] OIDC: user (email=%s, username=%s, nickname=%s) rejected by allowlist", claims.Email, claims.Username, claims.Nickname)
		return "", "", http.StatusForbidden, errors.New("Access denied: user not in allowlist")
	}
	return sanitizeUsername(username), claims.Sub, http.StatusOK, nil
}

// firstNonEmpty returns the first trimmed-non-empty string, or "".
func firstNonEmpty(vals []string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// sanitizeUsername strips characters unsafe for use as a directory name.
func sanitizeUsername(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "..", "_")
	if s == "" {
		s = "openid_user"
	}
	return s
}

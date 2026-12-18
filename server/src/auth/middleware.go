package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/azukaar/plurality/src/utils"
)

// AuthMiddleware verifies a JWT in the Authorization header and injects
// userID=username into the request context.
func AuthMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			http.Error(w, "Authorization header is required", http.StatusUnauthorized)
			return
		}
		token := strings.TrimPrefix(authHeader, "Bearer ")
		if token == authHeader {
			http.Error(w, "Authorization header must be in the format 'Bearer {token}'", http.StatusUnauthorized)
			return
		}

		c, err := verifyToken(token)
		if err != nil {
			utils.Debug("[Auth] token verify failed: %v", err)
			http.Error(w, "Invalid token", http.StatusUnauthorized)
			return
		}
		// An OpenID sign-in is only as good as the provider's word for it, which
		// is re-checked here now and then. A 401 sends the client back to the
		// login screen, where signing in again works for anyone still welcome.
		if c.SessionID != "" && !openIDSessionValid(c.SessionID, c.Subject) {
			http.Error(w, "OpenID session expired", http.StatusUnauthorized)
			return
		}

		ctx := context.WithValue(r.Context(), "userID", c.Subject)
		ctx = context.WithValue(ctx, "sessionID", c.SessionID)
		next(w, r.WithContext(ctx))
	}
}

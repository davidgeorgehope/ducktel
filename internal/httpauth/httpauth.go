// Package httpauth provides token middleware shared by ducktel's HTTP
// surfaces.
//
// The OTLP receiver and the MCP server are separate trust domains — one grants
// write access to senders, the other read access to consumers — so each has its
// own token, but both check a bearer token identically. The dashboard, which
// shares the MCP read token, also accepts HTTP Basic so a browser can prompt
// for the password (the token) without a separate cookie session.
//
// Besides those shared (legacy) tokens, a request may present a per-client key
// from a keys.Store; the key must grant the scope the surface requires, and the
// resulting keys.Principal is put on the request context for the handlers that
// enforce tenants.
package httpauth

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/davidgeorgehope/ducktel/internal/keys"
)

// DashboardChallenge is the WWW-Authenticate value Browser sends on 401, so a
// browser will show a login prompt. The realm is informational only.
const DashboardChallenge = `Basic realm="ducktel dashboard"`

type ctxKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p *keys.Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// PrincipalFrom returns the principal a request authenticated as. A request
// that passed through no auth (auth disabled) is treated as legacy, which is
// exactly today's unrestricted behaviour.
func PrincipalFrom(ctx context.Context) *keys.Principal {
	if p, ok := ctx.Value(ctxKey{}).(*keys.Principal); ok && p != nil {
		return p
	}
	return keys.LegacyPrincipal
}

// Bearer wraps a handler with an RFC 6750 bearer-token check.
//
// It is a no-op when token is empty, and fails closed (401) when a token is
// configured but the request does not present it. The `Bearer ` prefix is
// required; the scheme name is case-insensitive. A bare token is rejected.
// HTTP Basic is rejected here: the OTLP receiver and the MCP endpoint stay
// bearer-only so existing senders and MCP clients do not change.
func Bearer(token string, next http.Handler) http.Handler {
	return Authenticate(token, nil, "", next)
}

// Browser is the check for the dashboard SPA and its /api routes. It accepts
// the same token as Bearer, or as the password in HTTP Basic (the username is
// ignored). A 401 includes a Basic WWW-Authenticate challenge so a browser
// will prompt. MCP clients should keep using Bearer on /mcp, which is wrapped
// with Bearer instead.
func Browser(token string, next http.Handler) http.Handler {
	return BrowserAuthenticate(token, nil, "", next)
}

// Authenticate accepts either the shared legacy token or a key from store that
// grants scope, as a bearer token. With neither a token nor any keys
// configured it is a no-op, as Bearer always was.
func Authenticate(token string, store *keys.Store, scope string, next http.Handler) http.Handler {
	return check(token, store, scope, false, "", next)
}

// BrowserAuthenticate is Authenticate that also accepts the token or key as the
// HTTP Basic password and sends a Basic challenge on 401, for the dashboard.
func BrowserAuthenticate(token string, store *keys.Store, scope string, next http.Handler) http.Handler {
	return check(token, store, scope, true, DashboardChallenge, next)
}

func check(token string, store *keys.Store, scope string, allowBasic bool, challenge string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if token == "" && store == nil {
			next.ServeHTTP(w, req)
			return
		}
		if p := principal(token, store, scope, allowBasic, req); p != nil {
			next.ServeHTTP(w, req.WithContext(WithPrincipal(req.Context(), p)))
			return
		}
		if challenge != "" {
			w.Header().Set("WWW-Authenticate", challenge)
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// principal returns who the request authenticates as, or nil.
func principal(token string, store *keys.Store, scope string, allowBasic bool, req *http.Request) *keys.Principal {
	cred := credential(allowBasic, req)
	if cred == "" {
		return nil
	}
	// Constant-time compare so the token cannot be recovered by timing.
	if token != "" && subtle.ConstantTimeCompare([]byte(cred), []byte(token)) == 1 {
		return keys.LegacyPrincipal
	}
	// Keys are looked up by the SHA-256 of the presented token, so there is
	// no secret-dependent comparison to time.
	if p := store.Lookup(cred); p != nil && (scope == "" || p.Has(scope)) {
		return p
	}
	return nil
}

// credential is the presented secret: the bearer token, or with allowBasic the
// Basic password.
func credential(allowBasic bool, req *http.Request) string {
	scheme, cred, ok := strings.Cut(req.Header.Get("Authorization"), " ")
	if !ok {
		return ""
	}
	if strings.EqualFold(scheme, "Bearer") {
		return cred
	}
	if allowBasic && strings.EqualFold(scheme, "Basic") {
		if _, pass, ok := req.BasicAuth(); ok {
			return pass
		}
	}
	return ""
}

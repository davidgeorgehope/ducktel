package httpauth

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/davidgeorgehope/ducktel/internal/keys"
)

const testToken = "s3cr3t-token"

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
}

func get(t *testing.T, h http.Handler, auth string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestBearerRejectsMissingAndWrong(t *testing.T) {
	h := Bearer(testToken, okHandler())
	cases := []string{
		"",
		testToken, // bare token, no scheme
		"Basic " + base64.StdEncoding.EncodeToString([]byte(":"+testToken)),
		"Bearer",
		"Bearer  " + testToken,
		"Bearer not-the-token",
		"Bearer " + testToken + "x",
	}
	for _, auth := range cases {
		rec := get(t, h, auth)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("auth %q = %d, want 401", auth, rec.Code)
		}
		if rec.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("auth %q set WWW-Authenticate on Bearer surface", auth)
		}
	}
}

func TestBearerAcceptsCorrectToken(t *testing.T) {
	h := Bearer(testToken, okHandler())
	for _, auth := range []string{"Bearer " + testToken, "bearer " + testToken} {
		rec := get(t, h, auth)
		if rec.Code != http.StatusOK {
			t.Errorf("auth %q = %d, want 200", auth, rec.Code)
		}
	}
}

func TestBearerDisabledWhenNoToken(t *testing.T) {
	h := Bearer("", okHandler())
	rec := get(t, h, "")
	if rec.Code != http.StatusOK {
		t.Errorf("empty token = %d, want 200", rec.Code)
	}
}

func TestBrowserAcceptsBearerAndBasic(t *testing.T) {
	h := Browser(testToken, okHandler())
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("ducktel:"+testToken))
	emptyUser := "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+testToken))
	for _, auth := range []string{"Bearer " + testToken, "bearer " + testToken, basic, emptyUser} {
		rec := get(t, h, auth)
		if rec.Code != http.StatusOK {
			t.Errorf("auth %q = %d, want 200", auth, rec.Code)
		}
	}
}

func TestBrowserRejectsWrongAndChallenges(t *testing.T) {
	h := Browser(testToken, okHandler())
	wrongBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("ducktel:wrong"))
	cases := []string{"", "Bearer wrong", wrongBasic, testToken}
	for _, auth := range cases {
		rec := get(t, h, auth)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("auth %q = %d, want 401", auth, rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != DashboardChallenge {
			t.Errorf("auth %q WWW-Authenticate = %q, want %q", auth, got, DashboardChallenge)
		}
	}
}

func testStore(t *testing.T, entries ...keys.Entry) *keys.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys.json")
	data, _ := json.Marshal(entries)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := keys.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAuthenticate(t *testing.T) {
	store := testStore(t,
		keys.Entry{Name: "reader", SHA256: keys.Hash("read-key"), Scopes: []string{keys.ScopeRead}, Tenants: []string{"acme"}},
		keys.Entry{Name: "sender", SHA256: keys.Hash("ingest-key"), Scopes: []string{keys.ScopeIngest}, Tenants: []string{"acme"}},
	)
	var got *keys.Principal
	h := Authenticate("shared", store, keys.ScopeRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = PrincipalFrom(r.Context())
	}))

	cases := []struct {
		auth string
		code int
		name string
	}{
		{"", http.StatusUnauthorized, ""},
		{"Bearer nope", http.StatusUnauthorized, ""},
		{"read-key", http.StatusUnauthorized, ""},          // bare token, no scheme
		{"Bearer ingest-key", http.StatusUnauthorized, ""}, // wrong scope
		{"Bearer shared", http.StatusOK, "legacy"},
		{"bearer read-key", http.StatusOK, "reader"},
	}
	for _, c := range cases {
		got = nil
		req := httptest.NewRequest("GET", "/", nil)
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code {
			t.Errorf("%q: status %d, want %d", c.auth, rec.Code, c.code)
		}
		if c.code == http.StatusOK && (got == nil || got.Name != c.name) {
			t.Errorf("%q: principal %+v, want %s", c.auth, got, c.name)
		}
	}
}

func TestAuthenticateKeysOnly(t *testing.T) {
	store := testStore(t, keys.Entry{Name: "reader", SHA256: keys.Hash("read-key"), Scopes: []string{keys.ScopeRead}, Tenants: []string{"*"}})
	h := Authenticate("", store, keys.ScopeRead, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("keys-only without a token: %d, want 401 (empty shared token must not mean open)", rec.Code)
	}
}

func TestNoAuthConfiguredIsOpenAndLegacy(t *testing.T) {
	var got *keys.Principal
	h := Authenticate("", nil, keys.ScopeRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = PrincipalFrom(r.Context())
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK || got == nil || !got.Legacy {
		t.Fatalf("status %d principal %+v", rec.Code, got)
	}
}

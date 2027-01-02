//go:build journeys

package portal

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// newJourneyFront passes the actual TLS origin to the portal before its
// handler is built, so the real Origin and CSRF checks stay enabled.
func newJourneyFront(t *testing.T, handler func(publicURL string) http.Handler) (url, password string) {
	t.Helper()
	front, password := startJourneyFront(t, handler)
	return front.URL, password
}

func startJourneyFront(t *testing.T, handler func(string) http.Handler) (*httptest.Server, string) {
	t.Helper()
	const sessionName = "__Host-journey"
	const form = `<!doctype html><html lang="en"><title>Sign in</title><body><main>
<form method="post" action="/login">
<label>Username <input name="username" autocomplete="username"></label>
<label>Password <input type="password" name="password" autocomplete="current-password"></label>
<button type="submit">Sign in</button></form></main></body></html>`
	password := rand.Text()
	tokens := map[string]string{"alice": tokenAlice, "root": tokenRoot}
	var codes, sessions sync.Map
	front := httptest.NewUnstartedServer(nil)
	t.Cleanup(front.Close)
	host := front.Listener.Addr().String()
	publicURL := "https://" + host
	portal := handler(publicURL)
	login := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path != "/login" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodPost:
			user := r.PostFormValue("username")
			if _, ok := tokens[user]; ok && r.PostFormValue("password") == password {
				code := rand.Text()
				codes.Store(code, user)
				http.Redirect(w, r, publicURL+"/oauth/callback?code="+code, http.StatusFound)
				return
			}
		case http.MethodGet:
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, form)
	}))
	t.Cleanup(login.Close)
	front.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/oauth/callback" {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			user, ok := codes.LoadAndDelete(r.URL.Query().Get("code"))
			if !ok {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			session := rand.Text()
			sessions.Store(session, user)
			http.SetCookie(w, &http.Cookie{Name: sessionName, Value: session, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		if cookie, err := r.Cookie(sessionName); err == nil {
			if value, ok := sessions.Load(cookie.Value); ok {
				user := value.(string)
				r.Header.Del("Authorization")
				r.Header.Set(auth.DefaultUserHeader, user)
				r.Header.Set(auth.DefaultTokenHeader, tokens[user])
				portal.ServeHTTP(w, r)
				return
			}
		}
		http.Redirect(w, r, login.URL+"/login", http.StatusFound)
	})
	front.StartTLS()
	return front, password
}

func TestJourneyFront(t *testing.T) {
	for _, tc := range []struct{ role, user, token string }{{"user", "alice", tokenAlice}, {"admin", "root", tokenRoot}} {
		t.Run(tc.role, func(t *testing.T) {
			var publicURL string
			front, password := startJourneyFront(t, func(base string) http.Handler {
				publicURL = base
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get(auth.DefaultUserHeader) != tc.user || r.Header.Get(auth.DefaultTokenHeader) != tc.token ||
						len(r.Header.Values(auth.DefaultUserHeader)) != 1 || len(r.Header.Values(auth.DefaultTokenHeader)) != 1 ||
						r.Header.Get("Authorization") != "" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				})
			})
			if publicURL != front.URL || !strings.HasPrefix(publicURL, "https://127.0.0.1:") || password == "" {
				t.Fatal("invalid front configuration")
			}
			client := front.Client()
			client.Timeout = 3 * time.Second
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			request := func(target string, form url.Values, cookie *http.Cookie, status int) *http.Response {
				t.Helper()
				method := http.MethodGet
				if form != nil {
					method = http.MethodPost
				}
				req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(form.Encode()))
				if err != nil {
					t.Fatal("invalid request")
				}
				if form != nil {
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				}
				if cookie != nil {
					req.AddCookie(cookie)
				}
				req.Header.Set("Authorization", "Bearer forged")
				req.Header.Set(auth.DefaultTokenHeader, "forged")
				req.Header.Set(auth.DefaultUserHeader, "forged")
				res, err := client.Do(req)
				if err != nil {
					t.Fatal("front request failed")
				}
				defer res.Body.Close()
				if res.StatusCode != status {
					t.Fatalf("status %d, want %d", res.StatusCode, status)
				}
				if status == http.StatusOK {
					body, err := io.ReadAll(res.Body)
					if err != nil || !strings.Contains(string(body), `name="password"`) || !strings.Contains(string(body), `name="username"`) || !strings.Contains(string(body), `type="submit"`) {
						t.Fatal("login form missing")
					}
				}
				return res
			}
			login := request(front.URL+"/", nil, nil, http.StatusFound).Header.Get("Location")
			if !strings.HasPrefix(login, "https://127.0.0.1:") || strings.HasPrefix(login, front.URL+"/") {
				t.Fatal("login needs a second TLS origin")
			}
			request(login, nil, nil, http.StatusOK)
			form := url.Values{"username": {tc.user}, "password": {"wrong"}}
			request(login, form, nil, http.StatusOK)
			form.Set("password", password)
			callback := request(login, form, nil, http.StatusFound).Header.Get("Location")
			if !strings.HasPrefix(callback, front.URL+"/oauth/callback?code=") {
				t.Fatal("unexpected callback")
			}
			res := request(callback, nil, nil, http.StatusFound)
			cookies := res.Cookies()
			if res.Header.Get("Location") != "/" || len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].Value == "" {
				t.Fatal("invalid session")
			}
			request(callback, nil, nil, http.StatusForbidden)
			request(front.URL+"/api/v1/me", nil, cookies[0], http.StatusNoContent)
		})
	}
}

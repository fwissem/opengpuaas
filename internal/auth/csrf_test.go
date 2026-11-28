package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func issue(t *testing.T) (string, *http.Cookie) {
	t.Helper()
	rec := httptest.NewRecorder()
	token, err := CSRFToken(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %d, want 1", len(cookies))
	}
	return token, cookies[0]
}

func post(cookie *http.Cookie, field string, header map[string]string) *http.Request {
	form := url.Values{}
	if field != "" {
		form.Set(CSRFFieldName, field)
	}
	r := httptest.NewRequest(http.MethodPost, "/assign", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for k, v := range header {
		r.Header.Set(k, v)
	}
	return r
}

func TestCSRFIssue(t *testing.T) {
	token, c := issue(t)
	if c.Name != CSRFCookieName || c.Value != token || !c.Secure || !c.HttpOnly || c.Path != "/" ||
		c.SameSite != http.SameSiteStrictMode || c.Domain != "" {
		t.Fatalf("cookie = %+v", c)
	}
	other, _ := issue(t)
	if other == token {
		t.Fatal("two issued tokens are equal")
	}

	// A request carrying a valid token keeps it.
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(c)
	again, err := CSRFToken(rec, r)
	if err != nil || again != token || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("existing token not reused: %q, %v", again, err)
	}
}

func TestVerifyCSRF(t *testing.T) {
	token, cookie := issue(t)
	other, _ := issue(t)
	tests := []struct {
		name string
		r    *http.Request
		want error
	}{
		{"form field", post(cookie, token, nil), nil},
		{"header", post(cookie, "", map[string]string{CSRFHeaderName: token}), nil},
		{"same-origin fetch", post(cookie, token, map[string]string{"Sec-Fetch-Site": "same-origin"}), nil},
		{"wrong token", post(cookie, other, nil), ErrCSRFMismatch},
		{"wrong header beats right field", post(cookie, token, map[string]string{CSRFHeaderName: other}), ErrCSRFMismatch},
		{"missing token", post(cookie, "", nil), ErrCSRFMissingToken},
		{"missing cookie", post(nil, token, nil), ErrCSRFMissingCookie},
		{"malformed cookie", post(&http.Cookie{Name: CSRFCookieName, Value: "short"}, "short", nil), ErrCSRFMissingCookie},
		{"cross-site", post(cookie, token, map[string]string{"Sec-Fetch-Site": "cross-site"}), ErrCSRFCrossSite},
		{"same-site", post(cookie, token, map[string]string{"Sec-Fetch-Site": "same-site"}), ErrCSRFCrossSite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := VerifyCSRF(tt.r); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

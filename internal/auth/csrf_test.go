package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

var bob = Identity{User: "bob", Groups: []string{"system:authenticated"}}

func newCSRF(t *testing.T) *CSRF {
	t.Helper()
	c, err := NewCSRF()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func issue(t *testing.T, c *CSRF, id Identity) (string, *http.Cookie) {
	t.Helper()
	rec := httptest.NewRecorder()
	token, err := c.Token(rec, httptest.NewRequest(http.MethodGet, "/", nil), id)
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
	t.Parallel()
	c := newCSRF(t)
	token, ck := issue(t, c, alice)
	if ck.Name != CSRFCookieName || ck.Value != token || !ck.Secure || !ck.HttpOnly || ck.Path != "/" ||
		ck.SameSite != http.SameSiteStrictMode || ck.Domain != "" {
		t.Fatalf("cookie = %+v", ck)
	}
	if other, _ := issue(t, c, alice); other == token {
		t.Fatal("two issued tokens are equal")
	}

	// A request carrying a token valid for the user keeps it.
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(ck)
	again, err := c.Token(rec, r, alice)
	if err != nil || again != token || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("existing token not reused: %q, %v", again, err)
	}
	// Another user's token is replaced.
	rec = httptest.NewRecorder()
	if mine, _ := c.Token(rec, r, bob); mine == token || len(rec.Result().Cookies()) != 1 {
		t.Fatal("another user's token was reused")
	}
}

func TestCSRFVerify(t *testing.T) {
	t.Parallel()
	c := newCSRF(t)
	token, ck := issue(t, c, alice)
	other, otherCk := issue(t, c, alice)
	bobToken, bobCk := issue(t, c, bob)
	foreign, foreignCk := issue(t, newCSRF(t), alice)

	long := &http.Cookie{Name: CSRFCookieName, Value: token + "AA"}
	nonce, _, _ := strings.Cut(token, ".")
	short := &http.Cookie{Name: CSRFCookieName, Value: nonce + ".AAAA"}

	tests := []struct {
		name string
		r    *http.Request
		id   Identity
		want error
	}{
		{"form field", post(ck, token, nil), alice, nil},
		{"header", post(ck, "", map[string]string{CSRFHeaderName: token}), alice, nil},
		{"same-origin fetch", post(ck, token, map[string]string{"Sec-Fetch-Site": "same-origin"}), alice, nil},
		{"user-initiated fetch (none)", post(ck, token, map[string]string{"Sec-Fetch-Site": "none"}), alice, nil},
		{"wrong token", post(ck, other, nil), alice, ErrCSRFMismatch},
		{"other cookie, other token", post(otherCk, other, nil), alice, nil},
		{"wrong header beats right field", post(ck, token, map[string]string{CSRFHeaderName: other}), alice, ErrCSRFMismatch},
		{"missing token", post(ck, "", nil), alice, ErrCSRFMissingToken},
		{"missing cookie", post(nil, token, nil), alice, ErrCSRFMissingCookie},
		{"another user's token", post(bobCk, bobToken, nil), alice, ErrCSRFMissingCookie},
		{"token for the user it was issued to", post(bobCk, bobToken, nil), bob, nil},
		{"token from another key", post(foreignCk, foreign, nil), alice, ErrCSRFMissingCookie},
		{"right prefix, too long", post(long, long.Value, nil), alice, ErrCSRFMissingCookie},
		{"right prefix, too short", post(short, short.Value, nil), alice, ErrCSRFMissingCookie},
		{"no separator", post(&http.Cookie{Name: CSRFCookieName, Value: nonce}, nonce, nil), alice, ErrCSRFMissingCookie},
		{"cross-site", post(ck, token, map[string]string{"Sec-Fetch-Site": "cross-site"}), alice, ErrCSRFCrossSite},
		{"same-site", post(ck, token, map[string]string{"Sec-Fetch-Site": "same-site"}), alice, ErrCSRFCrossSite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := c.Verify(tt.r, tt.id); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

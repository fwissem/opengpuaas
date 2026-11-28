package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func request(headers map[string][]string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	for k, vs := range headers {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	return r
}

func manyGroups(n int) string {
	gs := make([]string, n)
	for i := range gs {
		gs[i] = "g" + strconv.Itoa(i)
	}
	return strings.Join(gs, ",")
}

func TestFromRequest(t *testing.T) {
	tests := []struct {
		name       string
		headers    map[string][]string
		wantUser   string
		wantGroups []string
		wantErr    bool
	}{
		{name: "user and groups", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "X-Forwarded-Groups": {" team-b , ,team-a,team-a"}},
			wantUser: "alice", wantGroups: []string{"system:authenticated", "team-a", "team-b"}},
		{name: "no groups header", headers: map[string][]string{"X-Forwarded-User": {"alice"}},
			wantUser: "alice", wantGroups: []string{"system:authenticated"}},
		{name: "authenticated group not added twice", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "X-Forwarded-Groups": {"system:authenticated"}},
			wantUser: "alice", wantGroups: []string{"system:authenticated"}},
		{name: "header name case-insensitive", headers: map[string][]string{"x-forwarded-user": {"alice"}},
			wantUser: "alice", wantGroups: []string{"system:authenticated"}},
		{name: "user of maximum length", headers: map[string][]string{"X-Forwarded-User": {strings.Repeat("a", MaxUserLength)}},
			wantUser: strings.Repeat("a", MaxUserLength), wantGroups: []string{"system:authenticated"}},
		{name: "256 groups accepted", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "X-Forwarded-Groups": {manyGroups(MaxGroups)}},
			wantUser: "alice"},
		{name: "missing user", headers: map[string][]string{"X-Forwarded-Groups": {"team-a"}}, wantErr: true},
		{name: "empty user", headers: map[string][]string{"X-Forwarded-User": {""}}, wantErr: true},
		{name: "control character in user", headers: map[string][]string{"X-Forwarded-User": {"ali\x01ce"}}, wantErr: true},
		{name: "tab in user", headers: map[string][]string{"X-Forwarded-User": {"ali\tce"}}, wantErr: true},
		{name: "invalid UTF-8 in user", headers: map[string][]string{"X-Forwarded-User": {"ali\xffce"}}, wantErr: true},
		{name: "oversized user", headers: map[string][]string{"X-Forwarded-User": {strings.Repeat("a", MaxUserLength+1)}}, wantErr: true},
		{name: "duplicate user header", headers: map[string][]string{"X-Forwarded-User": {"alice", "bob"}}, wantErr: true},
		{name: "duplicate user header, different case", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "x-forwarded-user": {"alice"}}, wantErr: true},
		{name: "duplicate groups header", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "X-Forwarded-Groups": {"a", "b"}}, wantErr: true},
		{name: "control character in group", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "X-Forwarded-Groups": {"a,b\x7fc"}}, wantErr: true},
		{name: "oversized group", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "X-Forwarded-Groups": {strings.Repeat("g", MaxGroupLength+1)}}, wantErr: true},
		{name: "300 groups rejected", headers: map[string][]string{"X-Forwarded-User": {"alice"}, "X-Forwarded-Groups": {manyGroups(300)}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := FromRequest(request(tt.headers), DefaultUserHeader, DefaultGroupsHeader)
			if tt.wantErr {
				if !errors.Is(err, ErrUnauthenticated) {
					t.Fatalf("err = %v, want ErrUnauthenticated", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if id.User != tt.wantUser {
				t.Errorf("user = %q, want %q", id.User, tt.wantUser)
			}
			if tt.wantGroups != nil && !slices.Equal(id.Groups, tt.wantGroups) {
				t.Errorf("groups = %q, want %q", id.Groups, tt.wantGroups)
			}
			if !slices.Contains(id.Groups, GroupAuthenticated) || !slices.IsSorted(id.Groups) {
				t.Errorf("groups %q must be sorted and hold %s", id.Groups, GroupAuthenticated)
			}
		})
	}
}

func TestIdentityKeyDependsOnGroups(t *testing.T) {
	a := Identity{User: "alice", Groups: []string{"system:authenticated"}}
	b := Identity{User: "alice", Groups: []string{"admins", "system:authenticated"}}
	if a.Key() == b.Key() {
		t.Fatal("identities with different groups share a cache key")
	}
	if a.Key() != (Identity{User: "alice", Groups: []string{"system:authenticated"}}).Key() {
		t.Fatal("equal identities have different keys")
	}
}

func TestMiddleware(t *testing.T) {
	var got Identity
	h := Middleware(DefaultUserHeader, DefaultGroupsHeader, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = FromContext(r.Context())
	}))

	t.Run("valid identity reaches the handler", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, request(map[string][]string{"X-Forwarded-User": {"alice"}}))
		if rec.Code != http.StatusOK || got.User != "alice" {
			t.Fatalf("code %d, user %q", rec.Code, got.User)
		}
	})
	for name, headers := range map[string]map[string][]string{
		"missing":   {},
		"empty":     {"X-Forwarded-User": {""}},
		"duplicate": {"X-Forwarded-User": {"alice", "bob"}},
		"control":   {"X-Forwarded-User": {"a\nb"}},
	} {
		t.Run(name+" identity is 401", func(t *testing.T) {
			got = Identity{}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, request(headers))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("code = %d, want 401", rec.Code)
			}
			if got.User != "" {
				t.Fatal("handler ran without an identity")
			}
			body := rec.Body.String()
			if body != "unauthorized\n" || strings.Contains(strings.ToLower(body), "header") {
				t.Fatalf("body %q must be plain and say nothing about headers", body)
			}
		})
	}
}

// Package auth reads the user's identity from the headers the authenticating
// proxy sets and checks the user's rights with SubjectAccessReviews.
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultUserHeader and DefaultGroupsHeader are the headers the
	// oauth-proxy sidecar sets.
	DefaultUserHeader   = "X-Forwarded-User"
	DefaultGroupsHeader = "X-Forwarded-Groups"

	// GroupAuthenticated is the group every authenticated user belongs to.
	GroupAuthenticated = "system:authenticated"

	// MaxUserLength is the longest user name accepted, in bytes.
	MaxUserLength = 253
	// MaxGroupLength is the longest group name accepted, in bytes.
	MaxGroupLength = 1024
	// MaxGroups is the largest number of groups accepted in the header.
	MaxGroups = 256
)

// ErrUnauthenticated is returned, wrapped, for a missing or invalid identity.
var ErrUnauthenticated = errors.New("unauthenticated")

// Identity is the user on whose behalf a request runs.
type Identity struct {
	User string `json:"user"`
	// Groups is sorted, without duplicates, and always holds
	// GroupAuthenticated.
	Groups []string `json:"groups"`
}

// Key identifies the identity in caches: the user name and a hash of the
// groups. The groups take part because a SubjectAccessReview's answer
// depends on them.
func (id Identity) Key() string {
	h := sha256.Sum256([]byte(strings.Join(id.Groups, "\n")))
	return id.User + "\x00" + hex.EncodeToString(h[:])
}

// FromRequest reads the identity from the user and groups headers.
//
// The headers are trusted only because the portal's user listener is bound to
// the loopback interface and its only client is the oauth-proxy sidecar in
// the same pod, which authenticates the user and overwrites these headers.
// Anyone who can reach the listener directly can claim any identity, which is
// why the server refuses a non-loopback listen address unless told otherwise.
//
// The user header is required: one value, non-empty, at most MaxUserLength
// bytes of valid UTF-8 without control characters. The groups header is
// optional: one comma-separated value, each group trimmed, empty ones dropped,
// at most MaxGroups groups of at most MaxGroupLength bytes each, without
// control characters. A header given more than once is refused.
// GroupAuthenticated is added when absent.
func FromRequest(r *http.Request, userHeader, groupsHeader string) (Identity, error) {
	users := r.Header.Values(userHeader)
	switch {
	case len(users) == 0:
		return Identity{}, fmt.Errorf("%w: no user", ErrUnauthenticated)
	case len(users) > 1:
		return Identity{}, fmt.Errorf("%w: user header given %d times", ErrUnauthenticated, len(users))
	}
	user := users[0]
	if user == "" {
		return Identity{}, fmt.Errorf("%w: empty user", ErrUnauthenticated)
	}
	if len(user) > MaxUserLength {
		return Identity{}, fmt.Errorf("%w: user longer than %d bytes", ErrUnauthenticated, MaxUserLength)
	}
	if !printable(user) {
		return Identity{}, fmt.Errorf("%w: user holds invalid characters", ErrUnauthenticated)
	}

	values := r.Header.Values(groupsHeader)
	if len(values) > 1 {
		return Identity{}, fmt.Errorf("%w: groups header given %d times", ErrUnauthenticated, len(values))
	}
	var groups []string
	if len(values) == 1 {
		for g := range strings.SplitSeq(values[0], ",") {
			g = strings.TrimSpace(g)
			if g == "" {
				continue
			}
			if len(g) > MaxGroupLength {
				return Identity{}, fmt.Errorf("%w: group longer than %d bytes", ErrUnauthenticated, MaxGroupLength)
			}
			if !printable(g) {
				return Identity{}, fmt.Errorf("%w: group holds invalid characters", ErrUnauthenticated)
			}
			groups = append(groups, g)
			if len(groups) > MaxGroups {
				return Identity{}, fmt.Errorf("%w: more than %d groups", ErrUnauthenticated, MaxGroups)
			}
		}
	}
	if !slices.Contains(groups, GroupAuthenticated) {
		groups = append(groups, GroupAuthenticated)
	}
	slices.Sort(groups)
	return Identity{User: user, Groups: slices.Compact(groups)}, nil
}

// printable reports whether s is valid UTF-8 without control characters.
func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

type identityKey struct{}

// WithIdentity returns a context carrying id.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// FromContext returns the identity WithIdentity stored.
func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// Middleware places the request's identity in its context, or answers 401
// with a plain body that says nothing about the headers.
func Middleware(userHeader, groupsHeader string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := FromRequest(r, userHeader, groupsHeader)
		if err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized\n"))
			return
		}
		next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
	})
}

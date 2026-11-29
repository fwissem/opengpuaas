package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// fakeTokenObjects serves OAuthAccessToken objects by name.
type fakeTokenObjects struct {
	mu      sync.Mutex
	objects map[string]map[string]any // name -> fields
	err     error
	gets    int
	names   []string
}

func (f *fakeTokenObjects) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	f.names = append(f.names, key.Name)
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u.GroupVersionKind() != accessTokenGVK || key.Namespace != "" {
		return errors.New("unexpected object kind or namespace")
	}
	if f.err != nil {
		return f.err
	}
	fields, ok := f.objects[key.Name]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Group: "oauth.openshift.io", Resource: "oauthaccesstokens"}, key.Name)
	}
	u.Object = map[string]any{"apiVersion": "oauth.openshift.io/v1", "kind": "OAuthAccessToken", "metadata": map[string]any{"name": key.Name}}
	for k, v := range fields {
		u.Object[k] = v
	}
	return nil
}

func objectName(t *testing.T, token string) string {
	t.Helper()
	name, ok := AccessTokenObjectName(token)
	if !ok {
		t.Fatalf("no object name for a sha256~ token")
	}
	return name
}

func TestAccessTokenObjectName(t *testing.T) {
	t.Parallel()
	sum := sha256.Sum256([]byte("abc"))
	want := "sha256~" + base64.RawURLEncoding.EncodeToString(sum[:])
	if got, ok := AccessTokenObjectName("sha256~abc"); !ok || got != want {
		t.Fatalf("got %q %v, want %q", got, ok, want)
	}
	if strings.Contains(want, "=") {
		t.Fatal("padding in the object name")
	}
	for _, tok := range []string{"abc", "sha256~", "SHA256~abc", ""} {
		if _, ok := AccessTokenObjectName(tok); ok {
			t.Errorf("token %q has an object name", tok)
		}
	}
}

func TestAuthenticateOAuthClient(t *testing.T) {
	t.Parallel()
	const legacyToken = "legacy-token-0123456789"
	reviewer := func() *fakeTokenReviewer {
		r := newReviewer()
		r.users[legacyToken] = authenticationv1.UserInfo{Username: "alice"}
		return r
	}
	tests := []struct {
		name    string
		token   string
		objects map[string]map[string]any
		err     error
		want    error
	}{
		{name: "token of the portal's client", token: aliceToken,
			objects: map[string]map[string]any{objectName(t, aliceToken): {"clientName": "dra-gpu-portal", "userName": "alice"}}},
		{name: "token of another client", token: aliceToken,
			objects: map[string]map[string]any{objectName(t, aliceToken): {"clientName": "openshift-challenging-client", "userName": "alice"}},
			want:    ErrUnauthenticated},
		{name: "object names another user", token: aliceToken,
			objects: map[string]map[string]any{objectName(t, aliceToken): {"clientName": "dra-gpu-portal", "userName": "bob"}},
			want:    ErrUnauthenticated},
		{name: "object without client", token: aliceToken,
			objects: map[string]map[string]any{objectName(t, aliceToken): {"userName": "alice"}},
			want:    ErrUnauthenticated},
		{name: "object missing", token: aliceToken, objects: map[string]map[string]any{}, want: ErrUnauthenticated},
		{name: "legacy token format", token: legacyToken, objects: map[string]map[string]any{}, want: ErrUnauthenticated},
		{name: "reading fails", token: aliceToken, err: apierrors.NewServiceUnavailable("down"), want: ErrUnavailable},
		{name: "reading forbidden", token: aliceToken,
			err:  apierrors.NewForbidden(schema.GroupResource{Group: "oauth.openshift.io", Resource: "oauthaccesstokens"}, "x", errors.New("no")),
			want: ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			objs := &fakeTokenObjects{objects: tt.objects, err: tt.err}
			a := NewAuthenticator(reviewer(), AuthenticatorOptions{CacheTTL: time.Minute, OAuthClient: "dra-gpu-portal", Tokens: objs, Now: newFakeClock().Now})
			id, err := a.Authenticate(tokenRequest(DefaultTokenHeader, tt.token))
			if tt.want == nil {
				if err != nil || id.User != "alice" {
					t.Fatalf("identity %+v, err %v; want alice", id, err)
				}
			} else if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if err != nil && (strings.Contains(err.Error(), tt.token) || (len(objs.names) > 0 && strings.Contains(err.Error(), objs.names[0]))) {
				t.Fatalf("error %q holds the token or its object name", err)
			}
			if tt.token == legacyToken && objs.gets != 0 {
				t.Fatal("a legacy token was looked up")
			}
		})
	}
}

// TestAuthenticateOAuthClientCached checks that the client check is cached
// with the identity, and repeated for a fresh authentication.
func TestAuthenticateOAuthClientCached(t *testing.T) {
	t.Parallel()
	objs := &fakeTokenObjects{objects: map[string]map[string]any{objectName(t, aliceToken): {"clientName": "dra-gpu-portal", "userName": "alice"}}}
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{CacheTTL: time.Minute, OAuthClient: "dra-gpu-portal", Tokens: objs, Now: newFakeClock().Now})
	for range 3 {
		if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil {
			t.Fatal(err)
		}
	}
	if objs.gets != 1 {
		t.Fatalf("%d lookups for cached authentications, want 1", objs.gets)
	}
	if _, err := a.AuthenticateFresh(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil {
		t.Fatal(err)
	}
	if objs.gets != 2 {
		t.Fatalf("%d lookups after a fresh authentication, want 2", objs.gets)
	}
	// A refused check is not cached as an identity.
	objs.objects = map[string]map[string]any{}
	if _, err := a.AuthenticateFresh(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v after the token object disappeared", err)
	}
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v: a refused token served from the cache", err)
	}
}

func TestAuthenticateOAuthClientWithoutReader(t *testing.T) {
	t.Parallel()
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{CacheTTL: time.Minute, OAuthClient: "dra-gpu-portal"})
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable without a reader", err)
	}
}

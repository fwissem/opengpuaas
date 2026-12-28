package operator

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestWriteLimitIsSent: a write behind a last look carries what is left of its
// time, and is not sent when nothing is; any other request goes out as before.
func TestWriteLimitIsSent(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"resource.k8s.io/v1","kind":"DeviceClass","metadata":{"name":"a"}}`)
	}))
	defer srv.Close()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(resourcev1.SchemeGroupVersion.WithKind("DeviceClass"), meta.RESTScopeRoot)
	c, err := client.New(SendWriteLimit(&rest.Config{Host: srv.URL}), client.Options{Scheme: clientgoscheme.Scheme, Mapper: mapper})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/apis/resource.k8s.io/v1/deviceclasses"
	now := time.Now()
	r := &Reconciler{Now: func() time.Time { return now }}
	class := func() *resourcev1.DeviceClass {
		return &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	}
	patch := client.RawPatch("application/merge-patch+json", []byte("{}"))

	ctx, cancel := r.limitWrite(t.Context())
	defer cancel()
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > classWriteLimit {
		t.Errorf("the operator goes on until %v, %v", deadline, ok)
	}
	now = now.Add(5 * time.Second)
	if err := errors.Join(c.Create(ctx, class()), c.Delete(ctx, class()), c.Patch(ctx, class(), patch), c.Create(t.Context(), class())); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST " + path + "?timeout=10s", "DELETE " + path + "/a?timeout=10s", "PATCH " + path + "/a?timeout=10s", "POST " + path}
	if !slices.Equal(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}

	// Stopped after a good look. The timer of the context has not run out here:
	// it alone would let the requests go.
	asked, now = nil, now.Add(10*time.Second)
	for what, err := range map[string]error{"create": c.Create(ctx, class()), "delete": c.Delete(ctx, class()), "patch": c.Patch(ctx, class(), patch)} {
		if !errors.Is(err, errWriteTooLate) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if len(asked) > 0 {
		t.Errorf("sent too late: %q", asked)
	}
}

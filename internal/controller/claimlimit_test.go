package controller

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

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestClaimLimitIsSent: the request for the claim of a managed pool carries its
// time limit, any other request goes out as before.
func TestClaimLimitIsSent(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"apiVersion":"resource.k8s.io/v1","kind":"ResourceClaim","metadata":{"name":"x","namespace":"team"}}`)
	}))
	defer srv.Close()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(resourcev1.SchemeGroupVersion.WithKind("ResourceClaim"), meta.RESTScopeNamespace)
	c, err := client.New(SendClaimLimit(&rest.Config{Host: srv.URL}), client.Options{Scheme: clientgoscheme.Scheme, Mapper: mapper})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/apis/resource.k8s.io/v1/namespaces/team/resourceclaims"
	now := time.Now()
	slots := &poolSlots{now: func() time.Time { return now }}
	for _, managed := range []bool{false, true} {
		asked = nil
		var class *v1alpha1.GPUPoolClass
		if managed {
			class = &v1alpha1.GPUPoolClass{}
		}
		ctx, cancel := slots.limitClaim(t.Context(), class)
		claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "team"}}
		if err := c.Create(ctx, claim); err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(claim), claim); err != nil {
			t.Fatal(err)
		}
		want := []string{"POST " + path, "GET " + path + "/x"}
		if managed {
			want[0] += "?timeout=30s"
		}
		if !slices.Equal(asked, want) {
			t.Errorf("managed %v: asked %q, want %q", managed, asked, want)
		}
		if deadline, limited := ctx.Deadline(); limited != managed || limited && time.Until(deadline) > claimTimeout {
			t.Errorf("managed %v: the controller goes on until %v, %v", managed, deadline, limited)
		}
	}
	// The last try, and the server's work on it, end before the slot is freed.
	if 2*claimTimeout >= slotSettle {
		t.Errorf("the slot is freed after %s, a claim can come until %s", slotSettle, 2*claimTimeout)
	}

	// Stopped between the slot and the request. The timer of the context has
	// not run out here: it alone would let the request go.
	asked = nil
	ctx, cancel := slots.limitClaim(t.Context(), &v1alpha1.GPUPoolClass{})
	defer cancel()
	now = now.Add(claimTimeout)
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "team"}}
	if err := c.Create(ctx, claim); !errors.Is(err, errClaimTooLate) || refused(err) || len(asked) > 0 {
		t.Errorf("stopped for %s: %v, asked %q", claimTimeout, err, asked)
	}
}

package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/internal/attach"
)

func TestRunRefusesBadArguments(t *testing.T) {
	t.Parallel()
	config := func() (*rest.Config, error) { return nil, errors.New("read the configuration") }
	for _, args := range [][]string{{}, {"--cert-dir=x", "more"}, {"--unknown"}, {"--cert-dir=x"}} {
		if err := run(t.Context(), args, io.Discard, config); err == nil {
			t.Errorf("run(%q) succeeded", args)
		}
	}
}

// TestReaderAsksOnlyForReservations: one request, for the reservations of one
// claim in one namespace, bounded, and no discovery before it.
func TestReaderAsksOnlyForReservations(t *testing.T) {
	t.Parallel()
	var asked []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path+" "+r.URL.Query().Encode())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"opengpuaas.io/v1alpha1","kind":"GPUReservationList","items":[
			{"metadata":{"name":"x","namespace":"a"},"spec":{"openshiftAI":true},"status":{"claimName":"gpur-x","phase":"Reserved"}}]}`)
	}))
	defer api.Close()
	reader, err := newReader(&rest.Config{Host: api.URL})
	if err != nil {
		t.Fatal(err)
	}
	got, err := attach.FromCluster(reader, time.Minute)(t.Context(), "a", "gpur-x")
	if err != nil || len(got) != 1 || got[0].ClaimName != "gpur-x" || !got[0].Marked || !got[0].Reserved {
		t.Errorf("read %+v, %v", got, err)
	}
	if want := "GET /apis/opengpuaas.io/v1alpha1/namespaces/a/gpureservations fieldSelector=status.claimName%3Dgpur-x&limit=5"; len(asked) != 1 || asked[0] != want {
		t.Errorf("asked %q, want %q alone", asked, want)
	}
}

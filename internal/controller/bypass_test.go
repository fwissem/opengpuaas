package controller

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// lineSink is a logr.LogSink that keeps every message with its key-value
// pairs, one line each.
type lineSink struct {
	mu    *sync.Mutex
	lines *[]string
	kv    []any
}

func (s lineSink) Init(logr.RuntimeInfo)        {}
func (s lineSink) Enabled(int) bool             { return true }
func (s lineSink) WithName(string) logr.LogSink { return s }
func (s lineSink) WithValues(kv ...any) logr.LogSink {
	s.kv = append(append([]any{}, s.kv...), kv...)
	return s
}
func (s lineSink) Info(_ int, msg string, kv ...any) { s.add(msg, kv) }
func (s lineSink) Error(err error, msg string, kv ...any) {
	s.add(msg+": "+err.Error(), kv)
}
func (s lineSink) add(msg string, kv []any) {
	var b strings.Builder
	b.WriteString(msg)
	for _, v := range append(append([]any{}, s.kv...), kv...) {
		b.WriteString(" ")
		if str, ok := v.(string); ok {
			b.WriteString(str)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.lines = append(*s.lines, b.String())
}

// TestWarnBypassingClassesProtected (code review of #159, n2): the start-up
// warning skips the protected classes of the parameter ConfigMap, and skips
// none when the ConfigMap cannot be read or is not configured.
func TestWarnBypassingClassesProtected(t *testing.T) {
	ctx := testCtx(t)
	broad := &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: "warn-" + randomSuffix(t) + "." + testDriver},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{
			Expression: `device.driver == "` + testDriver + `"`,
		}}}},
	}
	if err := adminClient.Create(ctx, broad); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), broad) })
	ns := policyNamespace(t, false, nil)
	params := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "params", Namespace: ns},
		Data: map[string]string{ParamProtectedDeviceClasses: "gpu.nvidia.com, " + broad.Name}}
	if err := adminClient.Create(ctx, params); err != nil {
		t.Fatal(err)
	}

	warned := func(t *testing.T, p types.NamespacedName) []string {
		t.Helper()
		var mu sync.Mutex
		var lines []string
		r := &GPUReservationReconciler{apiReader: adminClient, cfg: Config{Pools: testPools, PolicyParams: p}}
		if err := r.warnBypassingClasses(logr.NewContext(ctx, logr.New(lineSink{mu: &mu, lines: &lines}))); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return lines
	}
	names := func(lines []string) bool {
		for _, l := range lines {
			if strings.Contains(l, "bypass the GPU portal") && strings.Contains(l, broad.Name) {
				return true
			}
		}
		return false
	}
	lines := warned(t, types.NamespacedName{Namespace: ns, Name: "params"})
	if names(lines) {
		t.Errorf("the protected class %s is warned about:\n%s", broad.Name, strings.Join(lines, "\n"))
	}
	// Audit C-6: the skip is logged, naming the policy literals the class must
	// be in too, so a class added to the ConfigMap only stays visible.
	if !slices.ContainsFunc(lines, func(l string) bool {
		return strings.Contains(l, broad.Name) && strings.Contains(l, "gpu-claim-write-protection")
	}) {
		t.Errorf("the skip of the protected class %s is not logged:\n%s", broad.Name, strings.Join(lines, "\n"))
	}
	missing := warned(t, types.NamespacedName{Namespace: ns, Name: "absent"})
	if !names(missing) || !strings.Contains(strings.Join(missing, "\n"), "every class outside the pools is checked") {
		t.Errorf("an unreadable parameter ConfigMap: want the read error and %s warned about:\n%s", broad.Name, strings.Join(missing, "\n"))
	}
	if lines := warned(t, types.NamespacedName{}); !names(lines) {
		t.Errorf("no parameter ConfigMap: want %s warned about:\n%s", broad.Name, strings.Join(lines, "\n"))
	}
}

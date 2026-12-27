package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Unit tests of the deletion after expiry (expiry.go).

func TestDeleteAfter(t *testing.T) {
	exp := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		grace time.Duration
		want  time.Time
	}{
		{DefaultExpiryGrace, exp.Add(72 * time.Hour)},
		{0, exp},
		{90 * time.Second, exp.Add(90 * time.Second)},
		// Kept to the second, as the API stores it.
		{1500 * time.Millisecond, exp.Add(time.Second)},
	} {
		if got := DeleteAfter(exp, tc.grace); !got.Equal(tc.want) {
			t.Errorf("DeleteAfter(%s, %s) = %s, want %s", exp, tc.grace, got, tc.want)
		}
	}
}

func TestExpiryGraceBounds(t *testing.T) {
	for _, tc := range []struct {
		grace *time.Duration
		want  time.Duration
		bad   bool
	}{
		{nil, DefaultExpiryGrace, false},
		{ptr.To(time.Duration(0)), 0, false},
		{ptr.To(2 * time.Minute), 2 * time.Minute, false},
		{ptr.To(MaxExpiryGrace), MaxExpiryGrace, false},
		{ptr.To(MaxExpiryGrace + time.Second), 0, true},
		{ptr.To(-time.Second), 0, true},
	} {
		cfg := Config{Pools: []string{"gpu.example.com"}, AllocationPodImage: "img", ExpiryGrace: tc.grace}
		err := cfg.Validate()
		switch {
		case tc.bad && (err == nil || !strings.Contains(err.Error(), "expiry grace must be between 0 and 720h0m0s")):
			t.Errorf("grace %v: err = %v, want the bounds", tc.grace, err)
		case !tc.bad && err != nil:
			t.Errorf("grace %v: %v", tc.grace, err)
		case !tc.bad && *cfg.ExpiryGrace != tc.want:
			t.Errorf("grace %v resolved to %s, want %s", tc.grace, *cfg.ExpiryGrace, tc.want)
		}
	}
}

func TestParseStopGracePeriod(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        time.Duration
		bad         bool
	}{
		{name: "absent is the default", value: "", want: DefaultStopGracePeriod},
		{name: "the minimum", value: "1m", want: time.Minute},
		{name: "a few minutes", value: "2m30s", want: 150 * time.Second},
		{name: "the maximum", value: "720h", want: MaxStopGracePeriod},
		{name: "below the minimum", value: "59s", bad: true},
		{name: "zero", value: "0s", bad: true},
		{name: "negative", value: "-5m", bad: true},
		{name: "above the maximum", value: "721h", bad: true},
		{name: "not a duration", value: "600", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseStopGracePeriod(tc.value)
			switch {
			case tc.bad && (err == nil || !strings.Contains(err.Error(), "want a duration from 1m0s to 720h0m0s")):
				t.Errorf("ParseStopGracePeriod(%q) = %s, %v, want the bounds", tc.value, got, err)
			case !tc.bad && (err != nil || got != tc.want):
				t.Errorf("ParseStopGracePeriod(%q) = %s, %v, want %s", tc.value, got, err, tc.want)
			}
		})
	}
}

func TestPodConsumers(t *testing.T) {
	alloc := types.UID("alloc")
	reservedFor := []resourcev1.ResourceClaimConsumerReference{
		{APIGroup: ReservationAPIGroup, Resource: ReservationResource, Name: "ga", UID: "ga-uid"},
		podEntry("gpur-ga-alloc", alloc),
		podEntry("web-1", "w1"),
		{APIGroup: "example.com", Resource: "pods", Name: "not-a-pod", UID: "x"},
		podEntry("web-2", "w2"),
	}
	got := podConsumers(reservedFor, alloc)
	if want := []resourcev1.ResourceClaimConsumerReference{podEntry("web-1", "w1"), podEntry("web-2", "w2")}; !slices.Equal(got, want) {
		t.Errorf("podConsumers = %v, want %v", got, want)
	}
	// Without the allocation pod's UID nothing is left out for its name.
	if got := podConsumers(reservedFor, ""); len(got) != 3 {
		t.Errorf("podConsumers without the allocation UID = %v, want 3 pods", got)
	}
}

func TestPodUsesClaimAndOwnerNote(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{ResourceClaims: []corev1.PodResourceClaim{
		{Name: "tpl", ResourceClaimTemplateName: ptr.To("gpur-x")},
		{Name: "gpu", ResourceClaimName: ptr.To("gpur-x")},
	}}}
	if !podUsesClaim(pod, "gpur-x") || podUsesClaim(pod, "gpur-y") {
		t.Error("podUsesClaim: want the claim referenced by name only")
	}
	pod.Spec.ResourceClaims = pod.Spec.ResourceClaims[:1]
	if podUsesClaim(pod, "gpur-x") {
		t.Error("podUsesClaim: a template of the same name is not the claim")
	}
	if note := ownerNote(pod, true); note != "" {
		t.Errorf("ownerNote of a bare pod = %q", note)
	}
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-7d", UID: "rs", Controller: ptr.To(true)}}
	// Decision 68: gpureservation-ended-claim refuses the replacement, so
	// the owner shows FailedCreate.
	if note := ownerNote(pod, true); !strings.Contains(note, "ReplicaSet web-7d") || !strings.Contains(note, "shows FailedCreate") ||
		!strings.Contains(note, "a replacement made anyway cannot start without the claim") {
		t.Errorf("ownerNote = %q", note)
	}
	// Decision 65: at an expiry's stop date the claim stays; a replacement
	// that takes it anyway (the policy not installed) is stopped in turn,
	// paced, until a renewal.
	if note := ownerNote(pod, false); !strings.Contains(note, "ReplicaSet web-7d") || strings.Contains(note, "cannot start") ||
		!strings.Contains(note, "shows FailedCreate while the reservation stays expired") ||
		!strings.Contains(note, "a replacement that takes the claim anyway is stopped too, within a minute; renew the reservation or scale it down") {
		t.Errorf("ownerNote at an expiry stop = %q", note)
	}
}

func TestStopRequeue(t *testing.T) {
	at := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	ga := &v1alpha1.GPUReservation{}
	for _, tc := range []struct {
		since time.Duration
		want  time.Duration
	}{{0, minStopRequeue}, {time.Minute, 15 * time.Second}, {time.Hour, maxStopRequeue}} {
		if got := stopRequeue(ga, at, at.Add(tc.since)); got != tc.want {
			t.Errorf("stopRequeue after %s = %s, want %s", tc.since, got, tc.want)
		}
	}
	// A deletion later than the date restarts the backoff.
	ga.DeletionTimestamp = &metav1.Time{Time: at.Add(time.Hour)}
	if got := stopRequeue(ga, at, at.Add(time.Hour)); got != minStopRequeue {
		t.Errorf("stopRequeue right after the deletion = %s, want %s", got, minStopRequeue)
	}
}

func TestMinNotice(t *testing.T) {
	for _, tc := range []struct{ grace, want time.Duration }{
		{0, 0},
		{time.Minute, time.Minute},
		{24 * time.Hour, 24 * time.Hour},
		{DefaultExpiryGrace, DefaultExpiryGrace},
		{MaxExpiryGrace, MaxExpiryGrace},
	} {
		if got := MinNotice(tc.grace); got != tc.want {
			t.Errorf("MinNotice(%s) = %s, want %s", tc.grace, got, tc.want)
		}
	}
}

// TestNextDeleteAfter: the published date is the latest of the previous
// date, the expiry plus the grace and the first publication plus the
// minimum notice. It never moves earlier.
func TestNextDeleteAfter(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time {
		m := metav1.NewTime(now.Add(d))
		return &m
	}
	for _, tc := range []struct {
		name        string
		prev        *metav1.Time
		publishedAt time.Time
		expiresAt   time.Time
		grace       time.Duration
		want        time.Time
	}{
		{"expires now, default grace", nil, time.Time{}, now, DefaultExpiryGrace, now.Add(72 * time.Hour)},
		{"expiry seen late: the notice counts from now", nil, time.Time{}, now.Add(-time.Hour), DefaultExpiryGrace, now.Add(72 * time.Hour)},
		// The first rollout, or a limit lowered under a running assignment:
		// long expired, no date yet.
		{"upgrade, expired ten days ago", nil, time.Time{}, now.Add(-240 * time.Hour), DefaultExpiryGrace, now.Add(72 * time.Hour)},
		{"upgrade, short grace", nil, time.Time{}, now.Add(-240 * time.Hour), time.Hour, now.Add(time.Hour)},
		{"grace 0: no notice", nil, time.Time{}, now.Add(-time.Hour), 0, now},
		{"grace 0, expiry ahead", nil, time.Time{}, now.Add(time.Hour), 0, now.Add(time.Hour)},
		// Published: only later.
		{"flag lowered", at(48 * time.Hour), now.Add(-24 * time.Hour), now.Add(-24 * time.Hour), time.Hour, now.Add(48 * time.Hour)},
		{"flag lowered, date passed long ago stays", at(-time.Hour), now.Add(-80 * time.Hour), now.Add(-80 * time.Hour), time.Hour, now.Add(-time.Hour)},
		{"flag lowered to 0", at(48 * time.Hour), now.Add(-24 * time.Hour), now.Add(-24 * time.Hour), 0, now.Add(48 * time.Hour)},
		{"expiry moved earlier (limit lowered)", at(48 * time.Hour), now.Add(-24 * time.Hour), now.Add(-200 * time.Hour), DefaultExpiryGrace, now.Add(48 * time.Hour)},
		{"flag raised", at(48 * time.Hour), now.Add(-24 * time.Hour), now.Add(-24 * time.Hour), 100 * time.Hour, now.Add(76 * time.Hour)},
		{"notice raised counts from the first publication", at(time.Hour), now.Add(-23 * time.Hour), now.Add(-200 * time.Hour), 48 * time.Hour, now.Add(25 * time.Hour)},
		{"publication unknown", at(time.Hour), time.Time{}, now.Add(-200 * time.Hour), 48 * time.Hour, now.Add(time.Hour)},
		{"passed and unchanged", at(-time.Minute), now.Add(-25 * time.Hour), now.Add(-25 * time.Hour), 24 * time.Hour, now.Add(-time.Minute)},
	} {
		got := NextDeleteAfter(tc.prev, tc.publishedAt, tc.expiresAt, tc.grace, now)
		if !got.Equal(tc.want) {
			t.Errorf("%s: NextDeleteAfter = %s, want %s", tc.name, got, tc.want)
		}
		if tc.prev != nil && got.Before(tc.prev.Time) {
			t.Errorf("%s: moved earlier, from %s to %s", tc.name, tc.prev, got)
		}
	}
	// Rounded up to the second: never shorter than the notice.
	odd := now.Add(300 * time.Millisecond)
	if got := NextDeleteAfter(nil, time.Time{}, odd.Add(-time.Hour), time.Hour, odd); !got.Equal(now.Add(time.Hour + time.Second)) {
		t.Errorf("rounding: %s", got)
	}
}

// TestStopDelayBounds (decision 65): both stop delays default (15m after a
// release, 24h after an expiry), accept 0 to 720h and refuse the rest.
func TestStopDelayBounds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		release, expiry  *time.Duration
		wantRel, wantExp time.Duration
		bad              string
	}{
		{"defaults", nil, nil, 15 * time.Minute, 24 * time.Hour, ""},
		{"zero", ptr.To(time.Duration(0)), ptr.To(time.Duration(0)), 0, 0, ""},
		{"maximum", ptr.To(MaxStopDelay), ptr.To(MaxStopDelay), MaxStopDelay, MaxStopDelay, ""},
		{"release too long", ptr.To(MaxStopDelay + time.Second), nil, 0, 0, "release stop delay must be between 0 and 720h0m0s"},
		{"release negative", ptr.To(-time.Second), nil, 0, 0, "release stop delay must be between 0 and 720h0m0s"},
		{"expiry too long", nil, ptr.To(MaxStopDelay + time.Second), 0, 0, "expiry stop delay must be between 0 and 720h0m0s"},
		{"expiry negative", nil, ptr.To(-time.Second), 0, 0, "expiry stop delay must be between 0 and 720h0m0s"},
	} {
		cfg := Config{Pools: []string{"gpu.example.com"}, AllocationPodImage: "img", ReleaseStopDelay: tc.release, ExpiryStopDelay: tc.expiry}
		err := cfg.Validate()
		switch {
		case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)):
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.bad)
		case tc.bad == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.bad == "" && (*cfg.ReleaseStopDelay != tc.wantRel || *cfg.ExpiryStopDelay != tc.wantExp):
			t.Errorf("%s: resolved to %s and %s, want %s and %s", tc.name, *cfg.ReleaseStopDelay, *cfg.ExpiryStopDelay, tc.wantRel, tc.wantExp)
		}
	}
}

// TestExpiryStopAt (decision 65): the pods of an expired reservation are
// stopped the expiry stop delay after its expiry, never later than its
// deletion date; the date only moves later once published and gives at
// least the delay as notice from its first publication.
func TestExpiryStopAt(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time {
		m := metav1.NewTime(now.Add(d))
		return &m
	}
	for _, tc := range []struct {
		name        string
		prev        *metav1.Time
		publishedAt time.Time
		expiresAt   time.Time
		delay       time.Duration
		deleteAfter time.Time
		want        time.Time
	}{
		{"expires now, defaults", nil, time.Time{}, now, DefaultExpiryStopDelay, now.Add(72 * time.Hour), now.Add(24 * time.Hour)},
		{"delay longer than the grace: at the deletion", nil, time.Time{}, now, 96 * time.Hour, now.Add(72 * time.Hour), now.Add(72 * time.Hour)},
		{"delay equal to the grace", nil, time.Time{}, now, time.Hour, now.Add(time.Hour), now.Add(time.Hour)},
		{"delay 0: at the expiry", nil, time.Time{}, now.Add(-time.Hour), 0, now.Add(time.Hour), now},
		{"upgrade, expired two days ago: the delay as notice", nil, time.Time{}, now.Add(-48 * time.Hour), DefaultExpiryStopDelay, now.Add(24 * time.Hour), now.Add(24 * time.Hour)},
		{"upgrade, deletion sooner than the notice", nil, time.Time{}, now.Add(-48 * time.Hour), DefaultExpiryStopDelay, now.Add(time.Hour), now.Add(time.Hour)},
		{"published, delay lowered: stays", at(20 * time.Hour), now.Add(-4 * time.Hour), now.Add(-4 * time.Hour), time.Hour, now.Add(68 * time.Hour), now.Add(20 * time.Hour)},
		{"published, delay raised: later", at(20 * time.Hour), now.Add(-4 * time.Hour), now.Add(-4 * time.Hour), 48 * time.Hour, now.Add(68 * time.Hour), now.Add(44 * time.Hour)},
		{"passed and unchanged", at(-time.Minute), now.Add(-25 * time.Hour), now.Add(-25 * time.Hour), 24 * time.Hour, now.Add(47 * time.Hour), now.Add(-time.Minute)},
	} {
		got := ExpiryStopAt(tc.prev, tc.publishedAt, tc.expiresAt, tc.delay, tc.deleteAfter, now)
		if !got.Equal(tc.want) {
			t.Errorf("%s: ExpiryStopAt = %s, want %s", tc.name, got, tc.want)
		}
		if got.After(tc.deleteAfter) {
			t.Errorf("%s: %s is after the deletion date %s", tc.name, got, tc.deleteAfter)
		}
	}
}

// TestReleaseStopAt (decision 65): a release stops the pods the release
// stop delay after it, rounded up to the second, unless a stop date or
// deletion date already published comes sooner.
func TestReleaseStopAt(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 300_000_000, time.UTC)
	sec := now.Truncate(time.Second)
	at := func(d time.Duration) *metav1.Time {
		m := metav1.NewTime(sec.Add(d))
		return &m
	}
	for _, tc := range []struct {
		name                  string
		podsStopAt, deleteAft *metav1.Time
		delay                 time.Duration
		want                  time.Time
	}{
		{"active reservation, default delay", nil, nil, DefaultReleaseStopDelay, sec.Add(15*time.Minute + time.Second)},
		{"delay 0: now, to the second", nil, nil, 0, sec.Add(time.Second)},
		{"expired, its stop date sooner", at(5 * time.Minute), at(48 * time.Hour), DefaultReleaseStopDelay, sec.Add(5 * time.Minute)},
		{"expired, its stop date later", at(20 * time.Hour), at(48 * time.Hour), DefaultReleaseStopDelay, sec.Add(15*time.Minute + time.Second)},
		{"expired, its stop date passed", at(-time.Hour), at(48 * time.Hour), DefaultReleaseStopDelay, sec.Add(-time.Hour)},
		{"deleted at its deletion date (or Reclaim now)", nil, at(-time.Second), DefaultReleaseStopDelay, sec.Add(-time.Second)},
		{"a release date already published", at(3 * time.Minute), at(3 * time.Minute), DefaultReleaseStopDelay, sec.Add(3 * time.Minute)},
	} {
		ga := &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{PodsStopAt: tc.podsStopAt, DeleteAfter: tc.deleteAft}}
		if got := ReleaseStopAt(ga, tc.delay, now); !got.Equal(tc.want) {
			t.Errorf("%s: ReleaseStopAt = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestStopWarningLead: the warning comes half the delay before the stop, at
// most a day, as for the idle release; no delay, no warning.
func TestStopWarningLead(t *testing.T) {
	for d, want := range map[time.Duration]time.Duration{
		0:                       0,
		DefaultReleaseStopDelay: 7*time.Minute + 30*time.Second,
		DefaultExpiryStopDelay:  12 * time.Hour,
		72 * time.Hour:          24 * time.Hour,
	} {
		if got := StopWarningLead(d); got != want {
			t.Errorf("StopWarningLead(%s) = %s, want %s", d, got, want)
		}
	}
}

func expiredAssignment(exp time.Time) *v1alpha1.GPUReservation {
	e := metav1.NewTime(exp.Truncate(time.Second))
	return &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: v1alpha1.GPUReservationStatus{ExpiresAt: &e, Phase: v1alpha1.PhaseReserved, Device: "gpu-0"}}
}

func newGraceReconciler(grace time.Duration) *GPUReservationReconciler {
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(16), grace: &atomic.Int64{}}
	r.setExpiryGrace(grace)
	return r
}

func TestApplyExpirySetsDeleteAfter(t *testing.T) {
	r := newGraceReconciler(DefaultExpiryGrace)
	// The pods stopped at the deletion (decision 65: a stop delay at least
	// the grace), as before the stop delay existed.
	r.setStopDelays(DefaultReleaseStopDelay, DefaultExpiryGrace)
	now := time.Now()
	ga := expiredAssignment(now.Add(-time.Minute))
	orig := ga.DeepCopy()
	r.applyExpiry(ga, true)
	want := ga.Status.ExpiresAt.Add(DefaultExpiryGrace)
	if n := ceilSecond(now.Add(DefaultExpiryGrace)); n.After(want) {
		want = n
	}
	if ga.Status.DeleteAfter == nil || ga.Status.DeleteAfter.Time.Before(want) || ga.Status.DeleteAfter.Time.After(want.Add(2*time.Second)) {
		t.Fatalf("deleteAfter = %v, want %s", ga.Status.DeleteAfter, want)
	}
	date := ga.Status.DeleteAfter.Time
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	if c == nil || !strings.Contains(c.Message, "it will be deleted at "+date.UTC().Format(time.RFC3339)) ||
		!strings.Contains(c.Message, "pods still using claim gpur-a are stopped then") {
		t.Errorf("Expired condition = %+v", c)
	}
	// Set by this reconcile: never acted on in it, even once passed.
	if dueForDeletion(orig, ga, date.Add(time.Hour)) {
		t.Error("due for deletion in the reconcile that published the date")
	}
	if d := deletionRequeue(orig, ga, now); d <= 0 || d > DefaultExpiryGrace+time.Minute {
		t.Errorf("deletionRequeue = %s, want the time to the date", d)
	}
	// Read back by the next reconcile, the condition's time as the API
	// stores it.
	stored := ga.DeepCopy()
	stored.Status.Conditions[0].LastTransitionTime = metav1.NewTime(stored.Status.Conditions[0].LastTransitionTime.Truncate(time.Second))
	next := stored.DeepCopy()
	r.applyExpiry(next, true)
	if !next.Status.DeleteAfter.Equal(stored.Status.DeleteAfter) {
		t.Fatalf("the date moved on the next reconcile: %s, then %s", stored.Status.DeleteAfter, next.Status.DeleteAfter)
	}
	if dueForDeletion(stored, next, time.Now()) {
		t.Error("due for deletion before the date")
	}
	if !dueForDeletion(stored, next, date) {
		t.Error("not due for deletion at the stored date")
	}

	// H1: a lower grace, and an earlier expiry (a lower namespace or cluster
	// maximum), move no date earlier.
	r.setExpiryGrace(0)
	lowered := stored.DeepCopy()
	earlier := metav1.NewTime(lowered.Status.ExpiresAt.Add(-100 * time.Hour))
	lowered.Status.ExpiresAt = &earlier
	r.applyExpiry(lowered, true)
	if !lowered.Status.DeleteAfter.Equal(stored.Status.DeleteAfter) {
		t.Errorf("grace 0 and an earlier expiry moved the date from %s to %s", stored.Status.DeleteAfter, lowered.Status.DeleteAfter)
	}
	if dueForDeletion(stored, lowered, time.Now()) {
		t.Error("due for deletion after the grace was lowered")
	}
	// Raised: later, and not acted on in the reconcile that moved it.
	r.setExpiryGrace(10 * DefaultExpiryGrace)
	raised := stored.DeepCopy()
	r.applyExpiry(raised, true)
	if !raised.Status.DeleteAfter.After(stored.Status.DeleteAfter.Time) {
		t.Errorf("a raised grace did not move the date later: %s", raised.Status.DeleteAfter)
	}
	if dueForDeletion(stored, raised, raised.Status.DeleteAfter.Time) {
		t.Error("due for deletion in the reconcile that moved the date")
	}

	// Renewed: the date goes with the flag.
	renewed := stored.DeepCopy()
	later := metav1.NewTime(time.Now().Add(time.Hour))
	renewed.Status.ExpiresAt = &later
	r.applyExpiry(renewed, false)
	if renewed.Status.DeleteAfter != nil || dueForDeletion(stored, renewed, date) {
		t.Errorf("after renewal: deleteAfter = %v", renewed.Status.DeleteAfter)
	}
}

// TestIdleReleaseExpiry: a reservation released for inactivity is Expired
// (IdleReleased) with its deletion date at the release date and no grace
// added; the flag is sticky against an expiry in the future (a renewal), the
// date is acted on once read back, and the deletion is worded and counted as
// a release for inactivity, not as an expiry.
func TestIdleReleaseExpiry(t *testing.T) {
	r := newGraceReconciler(DefaultExpiryGrace)
	now := time.Now()
	releaseAt := now.Add(-time.Minute).Truncate(time.Second)
	idleSince := releaseAt.Add(-48 * time.Hour)
	ga := expiredAssignment(now.Add(time.Hour)) // its timed expiry still ahead
	ga.Spec.Pool = "pool-idle"
	ga.Status.ClaimName = ClaimName(ga.Name)
	ga.Status.Usage = &v1alpha1.GPUReservationUsage{IdleSince: statusTime(idleSince), ReleaseAt: statusTime(releaseAt)}
	orig := ga.DeepCopy()

	r.releaseForInactivity(testCtx(t), ga, releaseAt, idleSince, 48*time.Hour)
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	if ga.Status.Phase != v1alpha1.PhaseExpired || c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonIdleReleased {
		t.Fatalf("after the release: %s, want Expired with Expired True (IdleReleased)", describe(ga))
	}
	if want := "released for inactivity: no GPU activity since " + idleSince.UTC().Format(time.RFC3339); !strings.Contains(c.Message, want) {
		t.Errorf("Expired message %q, want it to say %q", c.Message, want)
	}
	if ga.Status.DeleteAfter == nil || !ga.Status.DeleteAfter.Time.Equal(releaseAt) {
		t.Errorf("deleteAfter = %v, want the release date %s (no grace added)", ga.Status.DeleteAfter, releaseAt)
	}
	if e := <-r.recorder.(*record.FakeRecorder).Events; !strings.Contains(e, "Normal "+eventIdleReleased+" released for inactivity") {
		t.Errorf("event = %q, want a Normal %s", e, eventIdleReleased)
	}
	if dueForDeletion(orig, ga, now) {
		t.Error("due for deletion in the reconcile that released it")
	}

	// The next reconcile: still expired although its expiry is ahead, the
	// reason kept, the date read back unmoved by the 72 h grace.
	stored := ga.DeepCopy()
	if !isExpired(stored, now) {
		t.Fatal("an idle-released reservation with an expiry in the future is not expired")
	}
	next := stored.DeepCopy()
	r.applyExpiry(next, isExpired(next, now))
	if !hasCondition(next, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonIdleReleased) || next.Status.Phase != v1alpha1.PhaseExpired {
		t.Errorf("applyExpiry changed the idle release: %s", describe(next))
	}
	if got := r.nextDeleteAfter(next, now); !got.Equal(releaseAt) {
		t.Errorf("nextDeleteAfter = %s, want the release date %s", got, releaseAt)
	}
	if !dueForDeletion(stored, next, now) {
		t.Error("not due for deletion once the release date is read back")
	}
	// status.usage cleared (the source switched off) and no expiry: the
	// stored date stands, never the expiry plus the grace, and no panic.
	cleared := next.DeepCopy()
	cleared.Status.Usage, cleared.Status.ExpiresAt = nil, nil
	if got := r.nextDeleteAfter(cleared, now); !got.Equal(releaseAt) {
		t.Errorf("nextDeleteAfter without status.usage = %s, want the stored date %s", got, releaseAt)
	}
	r.applyExpiry(cleared, isExpired(cleared, now))
	if !cleared.Status.DeleteAfter.Time.Equal(releaseAt) {
		t.Errorf("applyExpiry without status.usage moved the date to %s", cleared.Status.DeleteAfter)
	}

	// A renewal does not revive it.
	renewed := stored.DeepCopy()
	later := metav1.NewTime(now.Add(30 * 24 * time.Hour))
	renewed.Status.ExpiresAt = &later
	r.applyExpiry(renewed, isExpired(renewed, now))
	if renewed.Status.Phase != v1alpha1.PhaseExpired || renewed.Status.DeleteAfter == nil {
		t.Errorf("a renewal revived an idle-released reservation: %s", describe(renewed))
	}

	// The deletion: worded for inactivity, counted as an idle release.
	idleBefore, expiryBefore := counterValue(t, idleReleased, ga.Spec.Pool), counterValue(t, expiryDeleted, ga.Spec.Pool)
	r.client = stubClient{delete: func() error { return nil }}
	if _, err := r.deleteExpired(testCtx(t), next); err != nil {
		t.Fatalf("deleteExpired: %v", err)
	}
	if e := <-r.recorder.(*record.FakeRecorder).Events; !strings.Contains(e, "Normal "+eventDeletedAfterIdleRelease+" ") ||
		strings.Contains(e, eventDeletedAfterExpiry) ||
		!strings.Contains(e, "released for inactivity at "+releaseAt.UTC().Format(time.RFC3339)) {
		t.Errorf("deletion event = %q, want %s worded for inactivity (not %s)", e, eventDeletedAfterIdleRelease, eventDeletedAfterExpiry)
	}
	if d := counterValue(t, idleReleased, ga.Spec.Pool) - idleBefore; d != 1 {
		t.Errorf("%s grew by %v, want 1", metricIdleReleased, d)
	}
	if d := counterValue(t, expiryDeleted, ga.Spec.Pool) - expiryBefore; d != 0 {
		t.Errorf("%s grew by %v, want 0: an idle release is not an expiry", metricExpiryDeleted, d)
	}

	// The pods stopped on its release are told why.
	deleting := next.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: now}
	if got := endedNote(deleting); got != "was released for inactivity" {
		t.Errorf("endedNote = %q, want it released for inactivity", got)
	}
}

// TestApprovalDoesNotReviveIdleRelease: a Lifetime request released for
// inactivity, approved before its deletion, stays Expired (IdleReleased)
// with its deletion date: the approval activates nothing.
func TestApprovalDoesNotReviveIdleRelease(t *testing.T) {
	// Room in the team's lifetime limit: without the guard it would activate.
	r, _ := lifetimeReconciler("40Gi")
	r.grace = &atomic.Int64{}
	r.setExpiryGrace(DefaultExpiryGrace)
	now := time.Now()
	releaseAt := now.Add(-time.Minute).Truncate(time.Second)
	life := approvedLifetime("life", "gate.example.com", "ns", "gate-team", 0)
	ga := &life
	expires := metav1.NewTime(now.Add(time.Hour).Truncate(time.Second))
	ga.Status.ExpiresAt = &expires
	ga.Status.Usage = &v1alpha1.GPUReservationUsage{ReleaseAt: statusTime(releaseAt)}
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "reserved")
	r.releaseForInactivity(testCtx(t), ga, releaseAt, releaseAt.Add(-48*time.Hour), 48*time.Hour)

	out := applyLifetimeOf(t, r, ga, "")
	r.applyExpiry(ga, isExpired(ga, now))
	if out.activated {
		t.Error("an idle-released request was activated")
	}
	if ga.Status.Phase != v1alpha1.PhaseExpired || !isIdleReleased(ga) ||
		ga.Status.DeleteAfter == nil || !ga.Status.DeleteAfter.Time.Equal(releaseAt) ||
		meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionLifetime) {
		t.Errorf("an approval revived an idle-released request: %s, deleteAfter %v", describe(ga), ga.Status.DeleteAfter)
	}
}

// TestUpgradeGivesNotice: an assignment expired long before this version
// ran (no deletion date) gets the full notice from now; with grace 0 the
// date is the first reconcile that sees it, acted on by the next.
func TestUpgradeGivesNotice(t *testing.T) {
	r := newGraceReconciler(DefaultExpiryGrace)
	now := time.Now()
	ga := expiredAssignment(now.Add(-30 * 24 * time.Hour))
	// Flagged by the previous version, without a date.
	setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, "the assignment expired")
	ga.Status.Phase = v1alpha1.PhaseExpired
	orig := ga.DeepCopy()
	r.applyExpiry(ga, true)
	if ga.Status.DeleteAfter == nil || ga.Status.DeleteAfter.Time.Before(now.Add(DefaultExpiryGrace)) {
		t.Fatalf("deleteAfter = %v, want at least %s from now", ga.Status.DeleteAfter, DefaultExpiryGrace)
	}
	if dueForDeletion(orig, ga, now.Add(1000*time.Hour)) {
		t.Error("an upgraded assignment is due in the reconcile that gave it a date")
	}

	r.setExpiryGrace(0)
	zero := orig.DeepCopy()
	r.applyExpiry(zero, true)
	if zero.Status.DeleteAfter == nil || zero.Status.DeleteAfter.Time.After(time.Now().Add(time.Second)) {
		t.Fatalf("grace 0: deleteAfter = %v, want now", zero.Status.DeleteAfter)
	}
	if dueForDeletion(orig, zero, time.Now().Add(time.Second)) {
		t.Error("grace 0: due in the reconcile that published the date")
	}
	if d := deletionRequeue(orig, zero, time.Now().Add(2*time.Second)); d != publishedRequeue {
		t.Errorf("grace 0: deletionRequeue = %s, want %s", d, publishedRequeue)
	}
	if !dueForDeletion(zero.DeepCopy(), zero, time.Now().Add(2*time.Second)) {
		t.Error("grace 0: not due once read back")
	}
}

// TestReleaseClaimStopDate (M2): a deleted assignment whose claim pods
// still use waits with ClaimInUse and gets a stored stop date, the expiry
// plus the grace and at least the notice from now, and requeues at it.
func TestReleaseClaimStopDate(t *testing.T) {
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "gpur-a", Namespace: "ns"},
		Status: resourcev1.ResourceClaimStatus{
			Allocation:  &resourcev1.AllocationResult{},
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{podEntry("web", "w")},
		},
	}
	for _, tc := range []struct {
		name  string
		delay time.Duration
		exp   time.Duration
		// stopAt is an expiry's stop date already published, from now.
		stopAt time.Duration
		want   time.Duration
	}{
		// Decision 65: the release delay from the release, whatever the
		// expiry and the grace (it was the expiry plus the grace).
		{"released before expiry", DefaultReleaseStopDelay, 1000 * time.Hour, 0, DefaultReleaseStopDelay},
		{"released after expiry, no date yet", DefaultReleaseStopDelay, -time.Hour, 0, DefaultReleaseStopDelay},
		{"short delay", time.Minute, time.Hour, 0, time.Minute},
		{"delay 0", 0, time.Hour, 0, 0},
		{"expired, its stop date sooner", DefaultReleaseStopDelay, -time.Hour, 5 * time.Minute, 5 * time.Minute},
		{"expired, its stop date later", DefaultReleaseStopDelay, -time.Hour, 20 * time.Hour, DefaultReleaseStopDelay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGraceReconciler(DefaultExpiryGrace)
			r.setStopDelays(tc.delay, DefaultExpiryStopDelay)
			now := time.Now()
			ga := expiredAssignment(now.Add(tc.exp))
			ga.DeletionTimestamp = &metav1.Time{Time: now}
			if tc.stopAt != 0 {
				stop, del := metav1.NewTime(now.Add(tc.stopAt).Truncate(time.Second)), metav1.NewTime(now.Add(48*time.Hour).Truncate(time.Second))
				ga.Status.Phase, ga.Status.PodsStopAt, ga.Status.DeleteAfter = v1alpha1.PhaseExpired, &stop, &del
			}
			res, done, err := r.releaseClaim(context.Background(), ga, claim.DeepCopy(), "")
			if err != nil || done {
				t.Fatalf("releaseClaim: done=%v err=%v", done, err)
			}
			if !hasCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse) {
				t.Fatalf("conditions %+v, want ClaimInUse", ga.Status.Conditions)
			}
			if ga.Status.DeleteAfter == nil {
				t.Fatal("no stop date")
			}
			if got := ga.Status.DeleteAfter.Sub(now); got < tc.want-2*time.Second || got > tc.want+2*time.Second {
				t.Errorf("stop date in %s, want %s", got, tc.want)
			}
			// The exact stop time is published (decision 65).
			if !ga.Status.PodsStopAt.Equal(ga.Status.DeleteAfter) {
				t.Errorf("podsStopAt %v, want the stop date %s", ga.Status.PodsStopAt, ga.Status.DeleteAfter)
			}
			msg := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReleased).Message
			if !strings.Contains(msg, "the controller stops them at "+ga.Status.DeleteAfter.UTC().Format(time.RFC3339)+
				"; the slice stays counted in the team's quota until then") {
				t.Errorf("ClaimInUse message %q lacks the date or the quota", msg)
			}
			// Requeued at the date when it comes before the usual poll.
			wantWait := min(inUseRequeue, max(time.Until(ga.Status.DeleteAfter.Time), publishedRequeue))
			if res.RequeueAfter > wantWait+time.Second || res.RequeueAfter < wantWait-time.Second {
				t.Errorf("RequeueAfter = %s, want about %s", res.RequeueAfter, wantWait)
			}
			if tc.want == 0 {
				return // passed at once: acted on by the next reconcile
			}
			// L4: the stored date stays, whatever the expiry, grace or delay become.
			stored := *ga.Status.DeleteAfter
			r.setExpiryGrace(10 * DefaultExpiryGrace)
			r.setStopDelays(10*DefaultReleaseStopDelay, DefaultExpiryStopDelay)
			later := metav1.NewTime(now.Add(1000 * time.Hour))
			ga.Status.ExpiresAt = &later
			if _, _, err := r.releaseClaim(context.Background(), ga, claim.DeepCopy(), ""); err != nil {
				t.Fatal(err)
			}
			if !ga.Status.DeleteAfter.Equal(&stored) {
				t.Errorf("the stop date moved from %s to %s", stored, ga.Status.DeleteAfter)
			}
			// Nor earlier: a release delay lowered later (even to 0) does not
			// pull in a date the release published (review of #191).
			r.setStopDelays(0, DefaultExpiryStopDelay)
			if _, _, err := r.releaseClaim(context.Background(), ga, claim.DeepCopy(), ""); err != nil {
				t.Fatal(err)
			}
			if !ga.Status.DeleteAfter.Equal(&stored) || !ga.Status.PodsStopAt.Equal(&stored) {
				t.Errorf("a lowered delay moved the stop date from %s to %s (podsStopAt %s)", stored, ga.Status.DeleteAfter, ga.Status.PodsStopAt)
			}
		})
	}

	// A release that was waiting before decision 65 (its date stored, no
	// podsStopAt) takes the release delay when that is sooner.
	r := newGraceReconciler(DefaultExpiryGrace)
	now := time.Now()
	ga := expiredAssignment(now.Add(time.Hour))
	ga.DeletionTimestamp = &metav1.Time{Time: now.Add(-time.Hour)}
	old := metav1.NewTime(now.Add(70 * time.Hour).Truncate(time.Second))
	ga.Status.DeleteAfter = &old
	setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse, "waiting")
	if _, _, err := r.releaseClaim(context.Background(), ga, claim.DeepCopy(), ""); err != nil {
		t.Fatal(err)
	}
	if got := ga.Status.DeleteAfter.Sub(now); got > DefaultReleaseStopDelay+2*time.Second || !ga.Status.PodsStopAt.Equal(ga.Status.DeleteAfter) {
		t.Errorf("a pre-65 release: stop date in %s (podsStopAt %v), want the release delay", got, ga.Status.PodsStopAt)
	}
}

// TestStopConsumersOnlyWhileDeleting (M1): an assignment that is not being
// deleted never stops a pod, whatever its date, unless it is expired and
// its own stop date (status.podsStopAt, decision 65) has passed before its
// deletion date. The reconciler has no client: any API call would panic.
func TestStopConsumersOnlyWhileDeleting(t *testing.T) {
	r := newGraceReconciler(0)
	now := time.Now()
	at := func(d time.Duration) *metav1.Time {
		m := metav1.NewTime(now.Add(d))
		return &m
	}
	for _, tc := range []struct {
		name                    string
		phase                   v1alpha1.GPUReservationPhase
		deleteAfter, podsStopAt *metav1.Time
	}{
		{"deletion date passed, no stop date", v1alpha1.PhaseExpired, at(-time.Hour), nil},
		{"stop date ahead", v1alpha1.PhaseExpired, at(time.Hour), at(time.Minute)},
		{"stop date at the deletion date: the deletion stops them", v1alpha1.PhaseExpired, at(-time.Hour), at(-time.Hour)},
		{"not expired", v1alpha1.PhaseReserved, at(time.Hour), at(-time.Minute)},
	} {
		ga := expiredAssignment(now.Add(-1000 * time.Hour))
		ga.Status.Phase, ga.Status.DeleteAfter, ga.Status.PodsStopAt = tc.phase, tc.deleteAfter, tc.podsStopAt
		claim := &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{ReservedFor: []resourcev1.ResourceClaimConsumerReference{podEntry("web", "w")}}}
		res, done, err := r.stopConsumers(context.Background(), ga, claim, "", []string{"web"}, now.Add(-time.Hour))
		if err != nil || done || res.RequeueAfter != 0 || len(ga.Status.Conditions) != 0 {
			t.Errorf("%s: stopConsumers on an assignment not being deleted: res=%v done=%v err=%v conditions=%v", tc.name, res, done, err, ga.Status.Conditions)
		}
	}
}

// TestApplyExpirySetsPodsStopAt (decision 65): an expired reservation that
// held a device publishes when its pods are stopped, the expiry stop delay
// after its expiry and before its deletion date, and says that it stays
// renewable and counted until the deletion; the date only moves later, is
// capped by the deletion date and goes with a renewal, with its warning.
func TestApplyExpirySetsPodsStopAt(t *testing.T) {
	r := newGraceReconciler(DefaultExpiryGrace)
	now := time.Now()
	ga := expiredAssignment(now.Add(-time.Minute))
	r.applyExpiry(ga, true)
	if ga.Status.PodsStopAt == nil || ga.Status.DeleteAfter == nil {
		t.Fatalf("podsStopAt %v, deleteAfter %v, want both", ga.Status.PodsStopAt, ga.Status.DeleteAfter)
	}
	stop, del := ga.Status.PodsStopAt.Time, ga.Status.DeleteAfter.Time
	if want := now.Add(DefaultExpiryStopDelay); stop.Before(want.Add(-time.Second)) || stop.After(want.Add(2*time.Second)) {
		t.Errorf("podsStopAt %s, want about %s (the delay from the first publication)", stop, want)
	}
	if !stop.Before(del) {
		t.Errorf("podsStopAt %s not before deleteAfter %s", stop, del)
	}
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	text := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	// A renewal cancels the stop too (review of #191).
	if want := "unless renewed, the pods still using claim gpur-a are stopped at " + text(stop) + " and it will be deleted at " + text(del) +
		"; its slice stays counted in the team's quota until then"; c == nil || !strings.Contains(c.Message, want) {
		t.Errorf("Expired condition = %+v", c)
	}

	// Read back: it stays; a lower delay moves nothing earlier.
	stored := ga.DeepCopy()
	stored.Status.Conditions[0].LastTransitionTime = metav1.NewTime(stored.Status.Conditions[0].LastTransitionTime.Truncate(time.Second))
	next := stored.DeepCopy()
	r.applyExpiry(next, true)
	r.setStopDelays(DefaultReleaseStopDelay, 0)
	lowered := stored.DeepCopy()
	r.applyExpiry(lowered, true)
	for _, g := range []*v1alpha1.GPUReservation{next, lowered} {
		if !g.Status.PodsStopAt.Equal(stored.Status.PodsStopAt) {
			t.Errorf("the stop date moved from %s to %s", stored.Status.PodsStopAt, g.Status.PodsStopAt)
		}
	}
	// A delay longer than the grace: the pods stop at the deletion.
	r.setStopDelays(DefaultReleaseStopDelay, 10*DefaultExpiryGrace)
	raised := stored.DeepCopy()
	r.applyExpiry(raised, true)
	if !raised.Status.PodsStopAt.Equal(raised.Status.DeleteAfter) {
		t.Errorf("podsStopAt %s, want the deletion date %s", raised.Status.PodsStopAt, raised.Status.DeleteAfter)
	}
	if c := meta.FindStatusCondition(raised.Status.Conditions, v1alpha1.ConditionExpired); !strings.Contains(c.Message, "the pods still using claim gpur-a are stopped then; its slice stays counted in the team's quota until then") {
		t.Errorf("Expired message %q", c.Message)
	}

	// Renewed: the date and its warning go with the flag.
	renewed := stored.DeepCopy()
	setCondition(renewed, v1alpha1.ConditionPodsStopWarning, metav1.ConditionTrue, v1alpha1.ReasonStopSoon, "warned")
	later := metav1.NewTime(now.Add(time.Hour))
	renewed.Status.ExpiresAt = &later
	r.applyExpiry(renewed, false)
	if renewed.Status.PodsStopAt != nil || meta.FindStatusCondition(renewed.Status.Conditions, v1alpha1.ConditionPodsStopWarning) != nil {
		t.Errorf("after renewal: podsStopAt %v, conditions %v", renewed.Status.PodsStopAt, renewed.Status.Conditions)
	}

	// No device held: no pods, no stop date.
	unplaced := expiredAssignment(now.Add(-time.Minute))
	unplaced.Status.Device, unplaced.Status.Phase = "", v1alpha1.PhasePending
	r.applyExpiry(unplaced, true)
	if unplaced.Status.PodsStopAt != nil {
		t.Errorf("unplaced: podsStopAt %v, want none", unplaced.Status.PodsStopAt)
	}
}

// TestWarnBeforeStop (decision 65): the users are warned once, half the
// delay (at most a day) before the stop date, while pods use the claim.
func TestWarnBeforeStop(t *testing.T) {
	rec := record.NewFakeRecorder(8)
	r := &GPUReservationReconciler{recorder: rec}
	now := time.Now().Truncate(time.Second)
	stop := metav1.NewTime(now.Add(20 * time.Hour))
	ga := expiredAssignment(now.Add(-4 * time.Hour))
	ga.Status.Phase, ga.Status.PodsStopAt, ga.Status.Consumers = v1alpha1.PhaseExpired, &stop, []string{"web"}
	del := metav1.NewTime(now.Add(68 * time.Hour))
	ga.Status.DeleteAfter = &del

	// Before the lead (12 hours for a day): nothing, the wait to it.
	if w := r.warnBeforeStop(ga, DefaultExpiryStopDelay, now); w != 8*time.Hour {
		t.Errorf("wait = %s, want 8h", w)
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPodsStopWarning); c != nil || len(rec.Events) != 0 {
		t.Fatalf("warned before the lead: %+v, %d events", c, len(rec.Events))
	}
	// Within it: once, whatever the reconciles.
	for _, at := range []time.Time{stop.Add(-time.Hour), stop.Add(-30 * time.Minute)} {
		if w := r.warnBeforeStop(ga, DefaultExpiryStopDelay, at); w != 0 {
			t.Errorf("wait = %s within the lead", w)
		}
	}
	if !hasCondition(ga, v1alpha1.ConditionPodsStopWarning, metav1.ConditionTrue, v1alpha1.ReasonStopSoon) {
		t.Fatalf("conditions %+v, want PodsStopWarning True", ga.Status.Conditions)
	}
	msg := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPodsStopWarning).Message
	want := "unless renewed, the pods still using claim gpur-a are stopped at " + stop.UTC().Format(time.RFC3339) + " unless they stop first"
	if !strings.Contains(msg, want) || !strings.Contains(msg, "counted in the team's quota until its deletion at "+del.UTC().Format(time.RFC3339)) {
		t.Errorf("message %q, want %q and the quota until the deletion", msg, want)
	}
	if n := len(rec.Events); n != 1 {
		t.Fatalf("%d events, want 1", n)
	}
	if e := <-rec.Events; !strings.HasPrefix(e, "Warning "+eventPodsStopSoon+" ") {
		t.Errorf("event %q", e)
	}

	// No pod uses the claim, or no delay: no warning.
	for _, tc := range []struct {
		name      string
		consumers []string
		delay     time.Duration
	}{{"no pods", nil, DefaultExpiryStopDelay}, {"no delay", []string{"web"}, 0}} {
		g := ga.DeepCopy()
		g.Status.Conditions, g.Status.Consumers = nil, tc.consumers
		r.warnBeforeStop(g, tc.delay, stop.Add(-time.Second))
		if len(g.Status.Conditions) != 0 || len(rec.Events) != 0 {
			t.Errorf("%s: conditions %v, %d events", tc.name, g.Status.Conditions, len(rec.Events))
		}
	}
}

// TestActionEventsSurviveDroppedWrite: an event of an action already taken
// is emitted even when the status write fails; the others are not.
func TestActionEventsSurviveDroppedWrite(t *testing.T) {
	rec := record.NewFakeRecorder(4)
	b := &eventBuffer{target: rec}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	b.Eventf(pod, corev1.EventTypeNormal, "Gated", "gated")
	b.actionf(pod, corev1.EventTypeNormal, eventPodStopped, "stopped %s", "p")
	counted := false
	b.count(func() { counted = true })
	b.dropped = true
	b.flush(nil)
	if got := len(rec.Events); got != 1 {
		t.Fatalf("%d events, want 1", got)
	}
	if e := <-rec.Events; !strings.Contains(e, "PodStopped stopped p") {
		t.Errorf("event = %q", e)
	}
	if counted {
		t.Error("a metric update was applied with a dropped status write")
	}
}

// Envtest: deletion after expiry, with the controller acting as its
// ServiceAccount under controller-restrictions-pods.

func counterValue(t *testing.T, c *prometheus.CounterVec, pool string) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := c.WithLabelValues(pool).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// consumerPod is a pod on a node (so its deletion is graceful) that uses
// the claim by name.
func consumerPod(ns, name, claim string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			NodeName:                      "envtest-node",
			TerminationGracePeriodSeconds: ptr.To[int64](17),
			ResourceClaims:                []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}},
			Containers: []corev1.Container{{Name: "c", Image: testImage,
				Resources: corev1.ResourceRequirements{Claims: []corev1.ResourceClaim{{Name: "gpu"}}}}},
		},
	}
}

func createPod(t *testing.T, pod *corev1.Pod) *corev1.Pod {
	t.Helper()
	if err := k8sClient.Create(testCtx(t), pod); err != nil {
		t.Fatalf("create pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	return pod
}

func podEvents(ctx context.Context, pod *corev1.Pod, reason string) (int, error) {
	var list corev1.EventList
	if err := k8sClient.List(ctx, &list, client.InNamespace(pod.Namespace)); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range list.Items {
		if e.InvolvedObject.UID == pod.UID && e.Reason == reason {
			n++
		}
	}
	return n, nil
}

// setDeleteAfter stores a deletion or stop date as an administrator would:
// the controller treats the stored date as authoritative.
func setDeleteAfter(t *testing.T, ga *v1alpha1.GPUReservation, at time.Time) {
	t.Helper()
	ctx := testCtx(t)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur, err := getAssignment(ctx, ga)
		if err != nil {
			return err
		}
		cur.Status.DeleteAfter = &metav1.Time{Time: at.Truncate(time.Second)}
		return k8sClient.Status().Update(ctx, cur)
	})
	if err != nil {
		t.Fatalf("set deleteAfter: %v", err)
	}
}

// poke changes an annotation of the assignment's claim, which makes the
// controller reconcile the assignment that owns it. An annotation of the
// assignment itself no longer does: the cache drops it, and an update that
// changes nothing the controller reads is not reconciled (audit C-5).
func poke(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	key := claimKey(ga)
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"test.opengpuaas.io/poke":"`+randomSuffix(t)+`"}}}`))
	if err := k8sClient.Patch(testCtx(t), claim, patch); err != nil {
		t.Fatalf("annotate claim %s: %v", key.Name, err)
	}
}

// assertUntouched fails for each pod that is gone or terminating.
func assertUntouched(t *testing.T, what string, pods ...*corev1.Pod) {
	t.Helper()
	if c := podsUntouched(testCtx(t), pods...); c != "" {
		t.Errorf("%s: %s", what, c)
	}
}

// TestExpiryDeletion: an expired assignment is left alone until its
// published deletion date, which a lower --expiry-grace does not move
// earlier and a higher one moves later; at the stored date the controller
// deletes it, stops the pod that uses its claim (gracefully, by UID), keeps
// new pods off the claim, and once no pod is left releases the claim and
// lets the assignment go. Pods that do not use the claim, a pod listed in
// reservedFor that does not reference the claim, a pod recreated under a
// consumer's name, and a pod using another assignment's claim elsewhere are
// untouched.
func TestExpiryDeletion(t *testing.T) {
	testReconciler.setExpiryGrace(time.Hour)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	ctx := testCtx(t)
	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)
	deletedBefore := counterValue(t, expiryDeleted, testDeviceClass)

	ns := newNamespace(t, true)
	other := newNamespace(t, true)
	ga := createAssignment(t, ns, "ends", time.Hour)
	reserve(t, ga)
	claimName := ClaimName(ga.Name)
	// The scheduler's delete-protection finalizer, which the controller
	// relies on to delete the claim before its pods are gone.
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })

	user := createPod(t, consumerPod(ns, "user", claimName))
	// A stale entry: its pod went, another pod took its name.
	recreated := createPod(t, consumerPod(ns, "recreated", claimName))
	// Listed in reservedFor but not referencing the claim.
	listedOnly := plainPod(ns, "listed-only")
	listedOnly.Spec.NodeName = "envtest-node"
	createPod(t, listedOnly)
	bystander := createPod(t, plainPod(ns, "bystander"))
	elsewhere := createPod(t, consumerPod(other, "user", claimName))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID),
			podEntry(recreated.Name, "gone-"+types.UID(randomSuffix(t))), podEntry(listedOnly.Name, listedOnly.UID))
	})

	// Expire it: the duration shortened to one second.
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	published := time.Now()
	expired := waitForAssignment(t, ga, "phase Expired with a deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil
	})
	// The minimum notice is the grace: an hour from the publication.
	first := expired.Status.DeleteAfter.Time
	if earliest := published.Add(MinNotice(time.Hour)).Add(-time.Second); first.Before(earliest) || !first.After(expired.Status.ExpiresAt.Add(time.Hour)) {
		t.Errorf("deleteAfter = %s, want at least 1h after the publication (%s) and after expiresAt + 1h", first, earliest)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventExpired)

	// Lowering the flag moves nothing earlier: nothing is deleted.
	testReconciler.setExpiryGrace(0)
	poke(t, ga)
	consistently(t, 2*time.Second, "after the grace was lowered", func(ctx context.Context) string {
		cur, err := getAssignment(ctx, ga)
		if err != nil || !cur.DeletionTimestamp.IsZero() {
			return fmt.Sprintf("assignment: %v, deletion %v", err, cur.DeletionTimestamp)
		}
		if cur.Status.DeleteAfter == nil || !cur.Status.DeleteAfter.Time.Equal(first) {
			return fmt.Sprintf("lowering the grace moved the date from %s to %v", first, cur.Status.DeleteAfter)
		}
		return podsUntouched(ctx, user, recreated, listedOnly)
	})

	// Raising it moves the date later.
	testReconciler.setExpiryGrace(48 * time.Hour)
	poke(t, ga)
	waitForAssignment(t, ga, "a later deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.DeleteAfter != nil && g.Status.DeleteAfter.After(first.Add(23*time.Hour))
	})

	// The stored date is authoritative: once it has passed (an
	// administrator moves it to now), the controller deletes the assignment.
	testReconciler.setExpiryGrace(0)
	setDeleteAfter(t, ga, time.Now().Add(-time.Second))
	waitForEvent(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry)
	eventually(t, waitTimeout, "the consumer is terminating, with its own grace period", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &cur); err != nil {
			return false, err.Error()
		}
		return !cur.DeletionTimestamp.IsZero() && cur.DeletionGracePeriodSeconds != nil && *cur.DeletionGracePeriodSeconds == 17,
			fmt.Sprintf("deletion=%v grace=%v", cur.DeletionTimestamp, cur.DeletionGracePeriodSeconds)
	})
	stopping := waitForAssignment(t, ga, "Released false, StoppingPods", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods)
	})
	if msg := meta.FindStatusCondition(stopping.Status.Conditions, v1alpha1.ConditionReleased).Message; !strings.Contains(msg, "user") {
		t.Errorf("StoppingPods message %q does not name the pod", msg)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventPodStopped)
	eventually(t, waitTimeout, "a PodStopped event on the pod", func(ctx context.Context) (bool, string) {
		n, err := podEvents(ctx, user, eventPodStopped)
		return err == nil && n == 1, fmt.Sprintf("%d events, %v", n, err)
	})
	// New pods are kept off: the claim is being deleted, still allocated
	// and reserved while pods use it.
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if claim.DeletionTimestamp.IsZero() || claim.Status.Allocation == nil || ourEntry(claim, ga) == nil {
		t.Errorf("claim while pods stop: deletion=%v allocated=%v reservedFor=%v", claim.DeletionTimestamp, claim.Status.Allocation != nil, claim.Status.ReservedFor)
	}

	// The kubelet ends the pod; nobody drops its entry but the controller
	// (decision 46).
	kubelet := clientAs(t, nodeIdentity)
	if err := kubelet.Delete(testCtx(t), user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	// The stale entry (its pod went, another took its name) is pruned by
	// the controller itself (decision 46); the pod that does not reference
	// the claim still holds it. Neither the pod that took the stale entry's
	// name nor the listed pod is stopped.
	eventually(t, waitTimeout, "the stale entry pruned, the listed pod's kept", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		names := make([]string, 0, len(c.Status.ReservedFor))
		for _, r := range c.Status.ReservedFor {
			names = append(names, r.Name)
		}
		return !slices.Contains(names, recreated.Name) && slices.Contains(names, listedOnly.Name), fmt.Sprint(names)
	})
	consistently(t, time.Second, "a pod recreated under a consumer's name, or listed without referencing the claim", func(ctx context.Context) string {
		return podsUntouched(ctx, recreated, listedOnly)
	})
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = slices.DeleteFunc(c.Status.ReservedFor, func(r resourcev1.ResourceClaimConsumerReference) bool {
			return r.Name == listedOnly.Name
		})
	})

	// No consumer left: the reservation and the allocation go, then the
	// claim (once the resourceclaim controller drops its finalizer) and the
	// assignment.
	eventually(t, waitTimeout, "reservation removed and allocation cleared", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 0 && c.Status.Allocation == nil, fmt.Sprintf("reservedFor=%v allocated=%v", c.Status.ReservedFor, c.Status.Allocation != nil)
	})
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
	eventually(t, waitTimeout, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})

	assertUntouched(t, "after the release", recreated, listedOnly, bystander, elsewhere)
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 1 {
		t.Errorf("%s grew by %v, want 1", metricExpiryPodsStopped, got)
	}
	if got := counterValue(t, expiryDeleted, testDeviceClass) - deletedBefore; got != 1 {
		t.Errorf("%s grew by %v, want 1", metricExpiryDeleted, got)
	}
}

// TestExpiryDeletionWithoutConsumers: with grace 0 an assignment no pod
// uses is deleted right after its expiry, once the date published at the
// expiry is read back, and released through the allocation pod's usual
// path, with no pod stopped.
func TestExpiryDeletionWithoutConsumers(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)

	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "idle-ends", 5*time.Second)
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	// Nobody drops the allocation pod's entry but the controller (decision 46).
	eventually(t, waitTimeout, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
	if n := countEvents(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry); n != 1 {
		t.Errorf("%s events = %d, want 1", eventDeletedAfterExpiry, n)
	}
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 0 {
		t.Errorf("%s grew by %v, want 0", metricExpiryPodsStopped, got)
	}
}

// waitForDurationAllowed waits for the DurationAllowed condition of ga.
func waitForDurationAllowed(t *testing.T, ga *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason string) *v1alpha1.GPUReservation {
	t.Helper()
	return waitForAssignment(t, ga, fmt.Sprintf("DurationAllowed=%s/%s", status, reason), func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionDurationAllowed, status, reason)
	})
}

// TestLevelMaximumLoweredKeepsExpiry (decision 20, replaces
// TestExpiryLimitLoweredGivesNotice, the H1 test of the namespace maximum):
// the maximum of a level lowered under a running reservation leaves its end
// date as it is (DurationAllowed False, MaximumLowered): it is not expired,
// no pod is stopped and nothing is deleted. An extension above the lowered
// maximum moves nothing; a shortening applies.
func TestLevelMaximumLoweredKeepsExpiry(t *testing.T) {
	testReconciler.setExpiryGrace(time.Hour)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "lowered", 4*time.Hour)
	reserved := reserve(t, ga)
	user := createPod(t, consumerPod(ns, "user", ClaimName(ga.Name)))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	waitForDurationAllowed(t, ga, metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum)

	// The default first: a default above the maximum is refused as a whole.
	setParamKey(t, "timedDefault."+testLevel, "1h")
	setParamKey(t, "timedMaximum."+testLevel, "2h")
	got := waitForDurationAllowed(t, ga, metav1.ConditionFalse, v1alpha1.ReasonMaximumLowered)
	want := reserved.Status.ExpiresAt
	if !got.Status.ExpiresAt.Equal(want) || got.Status.Phase != v1alpha1.PhaseReserved || got.Status.DeleteAfter != nil {
		t.Errorf("after the maximum was lowered: %s, expiresAt %s, deleteAfter %v; want Reserved, %s, none",
			describe(got), got.Status.ExpiresAt, got.Status.DeleteAfter, want)
	}
	wantMsg := fmt.Sprintf("keeps its end date %s; the maximum of level %s is now 2h, so it cannot be extended",
		want.UTC().Format(time.RFC3339), testLevel)
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionDurationAllowed); c.Message != wantMsg {
		t.Errorf("DurationAllowed message %q, want %q", c.Message, wantMsg)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonMaximumLowered)

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 5 * time.Hour} }); err != nil {
		t.Fatal(err)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonRenewalCapped)
	consistently(t, 2*time.Second, "after the maximum was lowered", func(ctx context.Context) string {
		g, err := getAssignment(ctx, ga)
		if err != nil || !g.DeletionTimestamp.IsZero() || !g.Status.ExpiresAt.Equal(want) || g.Status.Phase != v1alpha1.PhaseReserved {
			return fmt.Sprintf("assignment: %v, deletion %v, %s, expiresAt %v", err, g.DeletionTimestamp, describe(g), g.Status.ExpiresAt)
		}
		return podsUntouched(ctx, user)
	})

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 3 * time.Hour} }); err != nil {
		t.Fatal(err)
	}
	shortened := heldDurationAnchor(t, reserved).Add(3 * time.Hour)
	waitForAssignment(t, ga, "the shortening applied", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(shortened)
	})
}

// TestExtensionHeldWhileMaximumUnknown: with the maximum of the level
// removed under a running reservation, an extension is held
// (DurationAllowed Unknown, SettingsUnreadable, the end date unchanged);
// once the maximum is back, the held extension applies.
func TestExtensionHeldWhileMaximumUnknown(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "unknown-max", time.Hour)
	reserved := reserve(t, ga)
	waitForDurationAllowed(t, ga, metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum)

	key := "timedMaximum." + testLevel
	setParamKey(t, key, nil)
	waitForDurationAllowed(t, ga, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable)
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour} }); err != nil {
		t.Fatal(err)
	}
	got := waitForAssignment(t, ga, "the extension held", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Generation > reserved.Generation &&
			hasCondition(g, v1alpha1.ConditionDurationAllowed, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable)
	})
	if !got.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("expiresAt = %s while the maximum is unknown, want %s", got.Status.ExpiresAt, reserved.Status.ExpiresAt)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionDurationAllowed); !strings.Contains(c.Message, "renewals are held (spec.duration asks for an expiry at") {
		t.Errorf("DurationAllowed message %q does not name the held extension", c.Message)
	}

	if err := patchParams(testCtx(t), adminClient, map[string]any{key: initialParams[key]}); err != nil {
		t.Fatal(err)
	}
	extended := heldDurationAnchor(t, reserved).Add(2 * time.Hour)
	waitForAssignment(t, ga, "the held extension applied", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(extended) &&
			hasCondition(g, v1alpha1.ConditionDurationAllowed, metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum)
	})
}

// TestDeleteExpiredLosesToRenewal (L3): the controller's delete carries the
// UID and version it read; a renewal written in between makes it fail with
// a conflict and nothing is deleted.
func TestDeleteExpiredLosesToRenewal(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "renewed", time.Second)
	stale := waitForAssignment(t, ga, "phase Expired with a deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil
	})
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour} }); err != nil {
		t.Fatal(err)
	}
	before := countEvents(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry)
	res, err := testReconciler.deleteExpired(testCtx(t), stale.DeepCopy())
	if err != nil || res.RequeueAfter != conflictRequeue {
		t.Errorf("deleteExpired with a stale version: %v, %v; want a conflict requeue", res, err)
	}
	if g, err := getAssignment(testCtx(t), ga); err != nil || !g.DeletionTimestamp.IsZero() {
		t.Fatalf("assignment after the stale delete: %v, deletion %v", err, g.DeletionTimestamp)
	}
	if n := countEvents(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry); n != before {
		t.Errorf("%s events went from %d to %d", eventDeletedAfterExpiry, before, n)
	}
	waitForAssignment(t, ga, "renewed: Expired false, no deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.DeleteAfter == nil && hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonRenewed)
	})
}

// TestReleaseBeforeExpiryStopsPods (M2, L3, L4, decision 65): an assignment
// deleted by its user before its expiry, with a pod still using its claim,
// waits with ClaimInUse and a stored stop date, the release stop delay
// after the release (6s here; not the expiry plus the grace), published in
// status.podsStopAt; a Warning PodsStopSoon comes once, half the delay
// before it; a later spec change does not move that date; the controller
// requeues at it and then stops the pod. The claim lacks the scheduler's
// delete-protection finalizer, so it is not deleted before the pod is gone.
func TestReleaseBeforeExpiryStopsPods(t *testing.T) {
	const delay = 6 * time.Second
	testReconciler.setStopDelays(delay, DefaultExpiryStopDelay)
	t.Cleanup(func() { testReconciler.setStopDelays(DefaultReleaseStopDelay, DefaultExpiryStopDelay) })
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "released", time.Hour)
	reserve(t, ga)
	user := createPod(t, consumerPod(ns, "user", ClaimName(ga.Name)))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	released := time.Now()
	if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waiting := waitForAssignment(t, ga, "ClaimInUse with a stop date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.DeleteAfter != nil && hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
	})
	date := waiting.Status.DeleteAfter.Time
	if earliest := released.Add(delay).Truncate(time.Second); date.Before(earliest) || date.After(earliest.Add(3*time.Second)) {
		t.Errorf("stop date %s, want the release delay after the release, about %s", date, earliest)
	}
	if !waiting.Status.PodsStopAt.Equal(waiting.Status.DeleteAfter) {
		t.Errorf("podsStopAt %v, want the stop date %s", waiting.Status.PodsStopAt, date)
	}
	if msg := meta.FindStatusCondition(waiting.Status.Conditions, v1alpha1.ConditionReleased).Message; !strings.Contains(msg, date.UTC().Format(time.RFC3339)) {
		t.Errorf("ClaimInUse message %q lacks the stop date", msg)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventPodsStopSoon)
	warned := waitForAssignment(t, ga, "PodsStopWarning True", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionPodsStopWarning, metav1.ConditionTrue, v1alpha1.ReasonStopSoon)
	})
	if at := meta.FindStatusCondition(warned.Status.Conditions, v1alpha1.ConditionPodsStopWarning).LastTransitionTime; at.Time.Before(date.Add(-StopWarningLead(delay) - time.Second)) {
		t.Errorf("warned at %s, more than the lead %s before the stop date %s", at, StopWarningLead(delay), date)
	}
	// L4: a terminating assignment's date does not follow its spec.
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	consistently(t, time.Second, "after a spec change", func(ctx context.Context) string {
		if g, err := getAssignment(ctx, ga); err != nil || g.Status.DeleteAfter == nil || !g.Status.DeleteAfter.Time.Equal(date) {
			return fmt.Sprintf("%v, deleteAfter %v, want %s", err, g.Status.DeleteAfter, date)
		}
		if time.Now().Before(date) {
			return podsUntouched(ctx, user)
		}
		return ""
	})

	// At the date: stopped, requeued at the date rather than at the next
	// ClaimInUse poll (inUseRequeue).
	var stopped time.Time
	eventually(t, time.Until(date)+waitTimeout, "the consumer is terminating", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &cur); err != nil {
			return false, err.Error()
		}
		if cur.DeletionTimestamp.IsZero() {
			return false, "not deleted"
		}
		// The deletion timestamp is the stop plus the pod's grace.
		stopped = cur.DeletionTimestamp.Add(-time.Duration(*cur.DeletionGracePeriodSeconds) * time.Second)
		return true, ""
	})
	if late := stopped.Sub(date); late < -time.Second || late > inUseRequeue/2 {
		t.Errorf("stopped %s after the stop date, want within %s", late, inUseRequeue/2)
	}
	waitForAssignment(t, ga, "StoppingPods", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods)
	})
	if claim, err := getClaim(testCtx(t), ga); err != nil || !claim.DeletionTimestamp.IsZero() || claim.Status.Allocation == nil {
		t.Errorf("claim without the finalizer while its pod stops: %v, deletion %v, allocated %v", err, claim.DeletionTimestamp, claim.Status.Allocation != nil)
	}

	kubelet := clientAs(t, nodeIdentity)
	if err := kubelet.Delete(testCtx(t), user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	removeEntry(t, ga, user.UID)
	eventually(t, waitTimeout, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
	if n := countEvents(t, ga, corev1.EventTypeNormal, eventPodStopped); n != 1 {
		t.Errorf("%s events = %d, want 1", eventPodStopped, n)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventPodsStopSoon); n != 1 {
		t.Errorf("%s events = %d, want 1 (once, not at each reconcile)", eventPodsStopSoon, n)
	}
}

// TestExpiryStopsPodsBeforeDeletion (decision 65): with an expiry stop delay
// (4s) shorter than the grace (1h), an expired reservation publishes its
// stop date in status.podsStopAt before its deletion date, warns once
// (PodsStopWarning, a Warning PodsStopSoon half the delay before), and at
// that date the controller stops the pods using its claim while the
// reservation stays, Expired and renewable, with its claim allocated and
// reserved (still counted in the quota) until its deletion date. A
// renewal then clears the stop date and its warning.
func TestExpiryStopsPodsBeforeDeletion(t *testing.T) {
	const delay = 4 * time.Second
	testReconciler.setExpiryGrace(time.Hour)
	testReconciler.setStopDelays(DefaultReleaseStopDelay, delay)
	t.Cleanup(func() {
		testReconciler.setExpiryGrace(DefaultExpiryGrace)
		testReconciler.setStopDelays(DefaultReleaseStopDelay, DefaultExpiryStopDelay)
	})
	ctx := testCtx(t)
	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "stops", time.Hour)
	reserve(t, ga)
	claimName := ClaimName(ga.Name)
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
	user := createPod(t, consumerPod(ns, "user", claimName))
	bystander := createPod(t, plainPod(ns, "bystander"))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	waitForAssignment(t, ga, "the pod listed", func(g *v1alpha1.GPUReservation) bool { return slices.Contains(g.Status.Consumers, user.Name) })

	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	expired := waitForAssignment(t, ga, "Expired with a stop date and a deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.PodsStopAt != nil && g.Status.DeleteAfter != nil
	})
	stop, del := expired.Status.PodsStopAt.Time, expired.Status.DeleteAfter.Time
	if !stop.Before(del) || del.Sub(stop) < 50*time.Minute {
		t.Errorf("podsStopAt %s, deleteAfter %s: want the stop about an hour before the deletion", stop, del)
	}
	msg := meta.FindStatusCondition(expired.Status.Conditions, v1alpha1.ConditionExpired).Message
	if !strings.Contains(msg, "are stopped at "+stop.UTC().Format(time.RFC3339)) || !strings.Contains(msg, "its slice stays counted in the team's quota until then") {
		t.Errorf("Expired message %q", msg)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventPodsStopSoon)

	// At the stop date: the pod is stopped with its own grace period, the
	// reservation and its claim stay.
	eventually(t, time.Until(stop)+waitTimeout, "the consumer is terminating", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &cur); err != nil {
			return false, err.Error()
		}
		return !cur.DeletionTimestamp.IsZero() && ptr.Deref(cur.DeletionGracePeriodSeconds, -1) == 17,
			fmt.Sprintf("deletion=%v grace=%v", cur.DeletionTimestamp, cur.DeletionGracePeriodSeconds)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, eventPodStopped)
	consistently(t, 2*time.Second, "the reservation and its claim kept until the deletion date", func(ctx context.Context) string {
		g, err := getAssignment(ctx, ga)
		if err != nil || !g.DeletionTimestamp.IsZero() || g.Status.Phase != v1alpha1.PhaseExpired {
			return fmt.Sprintf("assignment: %v, deletion %v, phase %s", err, g.DeletionTimestamp, g.Status.Phase)
		}
		c, err := getClaim(ctx, ga)
		if err != nil || !c.DeletionTimestamp.IsZero() || c.Status.Allocation == nil || ourEntry(c, ga) == nil {
			return fmt.Sprintf("claim: %v, deletion %v, allocated %v", err, c.DeletionTimestamp, c.Status.Allocation != nil)
		}
		return podsUntouched(ctx, bystander)
	})
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 1 {
		t.Errorf("%s grew by %v, want 1", metricExpiryPodsStopped, got)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventPodsStopSoon); n != 1 {
		t.Errorf("%s events = %d, want 1", eventPodsStopSoon, n)
	}

	// The kubelet ends the pod; a renewal clears the stop date and its warning.
	if err := clientAs(t, nodeIdentity).Delete(ctx, user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	removeEntry(t, ga, user.UID)
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour} }); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "renewed: no stop date, no warning", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.PodsStopAt == nil && g.Status.DeleteAfter == nil && g.Status.Phase == v1alpha1.PhaseReserved &&
			meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionPodsStopWarning) == nil
	})
}

// TestExpiryStopLosesToRenewal (review of #191, as L3 for the deletion): the
// expiry stop acts only on the version the reconcile read, checked against
// the API server; a renewal written in between wins, nothing is stopped, and
// the reconcile looks again shortly.
func TestExpiryStopLosesToRenewal(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "renewed-stop", time.Hour)
	reserve(t, ga)
	user := createPod(t, consumerPod(ns, "user", ClaimName(ga.Name)))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	stale, err := getAssignment(ctx, ga)
	if err != nil {
		t.Fatal(err)
	}
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour} }); err != nil {
		t.Fatal(err)
	}
	// As a reconcile that read the reservation expired, past its stop date
	// and before its deletion date, just before the renewal.
	now := time.Now()
	past, later := metav1.NewTime(now.Add(-time.Minute).Truncate(time.Second)), metav1.NewTime(now.Add(time.Hour).Truncate(time.Second))
	stale.Status.Phase, stale.Status.PodsStopAt, stale.Status.DeleteAfter = v1alpha1.PhaseExpired, &past, &later
	stale.Status.Consumers = []string{user.Name}
	claim, err := getClaim(ctx, ga)
	if err != nil {
		t.Fatal(err)
	}
	if d := testReconciler.expiryStop(ctx, stale, claim, past.DeepCopy(), now); d != conflictRequeue {
		t.Errorf("expiryStop with a stale version: requeue %s, want %s", d, conflictRequeue)
	}
	if msg := podsUntouched(ctx, user); msg != "" {
		t.Errorf("a renewal written in between: %s", msg)
	}
}

// TestExpiryStopPacesLaterPods (lab gate of #191): past an expiry's stop
// date, pods made since (a Deployment's replacements) are stopped at the
// paced re-check, not as soon as they take the claim, and each such stop is
// recorded on the pod only. Recorded on the reservation too, a replacement
// stopped about once a second drained the event recorder's spam filter (25
// events per object and type, then one per 5 minutes) and the
// DeletedAfterExpiry event was lost.
func TestExpiryStopPacesLaterPods(t *testing.T) {
	const pods = 30
	testReconciler.setExpiryGrace(time.Hour)
	testReconciler.setStopDelays(DefaultReleaseStopDelay, 2*time.Second)
	t.Cleanup(func() {
		testReconciler.setExpiryGrace(DefaultExpiryGrace)
		testReconciler.setStopDelays(DefaultReleaseStopDelay, DefaultExpiryStopDelay)
	})
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "paced", time.Hour)
	reserve(t, ga)
	claimName := ClaimName(ga.Name)
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	expired := waitForAssignment(t, ga, "Expired with a stop date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.PodsStopAt != nil && g.Status.DeleteAfter != nil
	})
	time.Sleep(time.Until(expired.Status.PodsStopAt.Add(time.Second)))

	// Replacements made after the stop date take the claim.
	var later []*corev1.Pod
	for i := range pods {
		later = append(later, createPod(t, consumerPod(ns, fmt.Sprintf("replacement-%d", i), claimName)))
	}
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		for _, p := range later {
			c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(p.Name, p.UID))
		}
	})
	terminating := func(ctx context.Context) (int, error) {
		n := 0
		for _, p := range later {
			var cur corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &cur); err != nil {
				return 0, err
			}
			if !cur.DeletionTimestamp.IsZero() {
				n++
			}
		}
		return n, nil
	}
	time.Sleep(2 * time.Second)
	if n, err := terminating(ctx); err != nil || n != 0 {
		t.Errorf("2s after they took the claim: %d of %d pods stopping (%v), want none before the paced re-check (%s)", n, pods, err, minStopRequeue)
	}
	eventually(t, maxStopRequeue+waitTimeout, "the later pods stopped at the paced re-check", func(ctx context.Context) (bool, string) {
		n, err := terminating(ctx)
		return err == nil && n == pods, fmt.Sprintf("%d of %d stopping, %v", n, pods, err)
	})

	// The deletion date (moved to now, as an administrator would, with no
	// grace to move it later again): the reservation's DeletedAfterExpiry
	// event is recorded.
	testReconciler.setExpiryGrace(0)
	setDeleteAfter(t, ga, time.Now().Add(-time.Second))
	waitForEvent(t, ga, corev1.EventTypeNormal, eventDeletedAfterExpiry)
	if n := countEvents(t, ga, corev1.EventTypeNormal, eventPodStopped); n != 0 {
		t.Errorf("%d %s events on the reservation for pods made after the stop date, want none", n, eventPodStopped)
	}
	for _, p := range later {
		if n, err := podEvents(ctx, p, eventPodStopped); err != nil || n != 1 {
			t.Errorf("pod %s: %d %s events (%v), want 1", p.Name, n, eventPodStopped, err)
		}
	}

	// The kubelet ends the pods; the reservation is removed from the claim.
	kubelet := clientAs(t, nodeIdentity)
	for _, p := range later {
		if err := kubelet.Delete(ctx, p, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = slices.DeleteFunc(c.Status.ReservedFor, func(r resourcev1.ResourceClaimConsumerReference) bool {
			return r.Resource == "pods"
		})
	})
	eventually(t, waitTimeout, "allocation cleared", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		return err == nil && c.Status.Allocation == nil, fmt.Sprintf("%v, reservedFor=%v", err, c.Status.ReservedFor)
	})
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
}

// stubClient is a client whose reads and writes are replaced one by one; any
// call not replaced panics on the nil embedded client.
type stubClient struct {
	client.Client
	get    func(client.ObjectKey, client.Object) error
	delete func() error
	// deleted, when set, receives the options of each delete.
	deleted *client.DeleteOptions
}

func (c stubClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return c.get(key, obj)
}

func (c stubClient) Delete(_ context.Context, _ client.Object, opts ...client.DeleteOption) error {
	if c.deleted != nil {
		*c.deleted = client.DeleteOptions{}
		c.deleted.ApplyOptions(opts)
	}
	return c.delete()
}

func (c stubClient) Status() client.SubResourceWriter { return stubStatus{} }

type stubStatus struct{ client.SubResourceWriter }

func (stubStatus) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return nil
}

// stubReader serves one pod.
type stubReader struct {
	client.Reader
	pod corev1.Pod
}

func (r stubReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	*obj.(*corev1.Pod) = r.pod
	return nil
}

// TestStopConsumersFailingDeleteKeepsPacing: controller-runtime drops
// RequeueAfter when a reconcile also returns an error, so a release whose pod
// deletes keep failing would back off to 1000 s instead of the paced 5 s to
// 1 min. The failure is logged and the paced result returned with no error.
func TestStopConsumersFailingDeleteKeepsPacing(t *testing.T) {
	r := newGraceReconciler(0)
	r.client = stubClient{delete: func() error { return errors.New("delete refused") }}
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "gpur-a", DeletionTimestamp: ptr.To(metav1.Now())},
		Status:     resourcev1.ResourceClaimStatus{ReservedFor: []resourcev1.ResourceClaimConsumerReference{podEntry("web", "w")}},
	}
	r.apiReader = stubReader{pod: corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "w"},
		Spec:       corev1.PodSpec{ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To("gpur-a")}}},
	}}
	ga := expiredAssignment(time.Now().Add(-1000 * time.Hour))
	ga.DeletionTimestamp = ptr.To(metav1.NewTime(time.Now().Add(-time.Hour)))
	past := metav1.NewTime(time.Now().Add(-time.Hour))
	ga.Status.DeleteAfter = &past
	res, done, err := r.stopConsumers(context.Background(), ga, claim, "", []string{"web"}, past.Time)
	if err != nil || done || res.RequeueAfter < minStopRequeue || res.RequeueAfter > maxStopRequeue {
		t.Errorf("stopConsumers with a failing delete: res=%v done=%v err=%v, want the paced requeue, not done and no error", res, done, err)
	}
	// The error metric of controller-runtime no longer shows the failure, so
	// the assignment carries a Warning event naming the pods.
	select {
	case e := <-r.recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(e, "Warning PodStopFailed") || !strings.Contains(e, "web") || !strings.Contains(e, "delete refused") {
			t.Errorf("event = %q, want a Warning PodStopFailed naming pod web and the error", e)
		}
	default:
		t.Error("no event on the assignment for the failing pod delete")
	}
}

// TestStopConsumersGracePeriod: the grace period stopConsumers asks for, and
// whether it announces a forced stop. A pod the API server deletes at once
// (on no node, or finished) is neither capped nor announced; with no stop
// grace period read (--policy-params "" before the fix left it 0, which the
// policy refuses), the default applies.
func TestStopConsumersGracePeriod(t *testing.T) {
	unread := &TeamPublisher{}
	unread.settings.Store(&Settings{})
	for _, tc := range []struct {
		name        string
		publisher   *TeamPublisher
		node        string
		phase       corev1.PodPhase
		own         int64
		terminating bool
		want        *int64
	}{
		{name: "a year on a node is capped", node: "n", own: yearGrace, want: ptr.To[int64](600)},
		{name: "no stop grace period read: the default", publisher: unread, node: "n", own: yearGrace, want: ptr.To[int64](600)},
		{name: "its own grace period when shorter", node: "n", own: 17},
		{name: "on no node: deleted at once, not capped", own: yearGrace},
		{name: "finished: deleted at once, not capped", node: "n", phase: corev1.PodSucceeded, own: yearGrace},
		// The immediate rule holds for a first deletion only (L3).
		{name: "terminating and finished: capped once", node: "n", phase: corev1.PodSucceeded, own: yearGrace, terminating: true,
			want: ptr.To[int64](600)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGraceReconciler(0)
			r.teamPublisher = tc.publisher
			var opts client.DeleteOptions
			r.client = stubClient{delete: func() error { return nil }, deleted: &opts}
			claim := &resourcev1.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "gpur-a", DeletionTimestamp: ptr.To(metav1.Now())},
				Status:     resourcev1.ResourceClaimStatus{ReservedFor: []resourcev1.ResourceClaimConsumerReference{podEntry("web", "w")}},
			}
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "w"},
				Spec: corev1.PodSpec{NodeName: tc.node, TerminationGracePeriodSeconds: ptr.To(tc.own),
					ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To("gpur-a")}}},
				Status: corev1.PodStatus{Phase: tc.phase},
			}
			if tc.terminating {
				pod.DeletionTimestamp = ptr.To(metav1.Now())
				pod.DeletionGracePeriodSeconds = ptr.To(tc.own)
			}
			r.apiReader = stubReader{pod: pod}
			ga := expiredAssignment(time.Now().Add(-1000 * time.Hour))
			ga.DeletionTimestamp = ptr.To(metav1.NewTime(time.Now().Add(-time.Hour)))
			past := metav1.NewTime(time.Now().Add(-time.Hour))
			if _, _, err := r.stopConsumers(context.Background(), ga, claim, "", []string{"web"}, past.Time); err != nil {
				t.Fatal(err)
			}
			if got := opts.GracePeriodSeconds; !ptr.Equal(got, tc.want) {
				t.Errorf("delete grace period = %v, want %v", ptr.Deref(got, -1), ptr.Deref(tc.want, -1))
			}
			forced := false
			for done := false; !done; {
				select {
				case e := <-r.recorder.(*record.FakeRecorder).Events:
					forced = forced || strings.Contains(e, "Warning "+eventForcedStop)
				default:
					done = true
				}
			}
			if forced != (tc.want != nil) {
				t.Errorf("ForcedStop event: %v, want %v", forced, tc.want != nil)
			}
		})
	}
}

// TestNoParamsStopGracePeriod (H1): without a parameter ConfigMap
// (--policy-params ""), the stop grace period in force is the default.
func TestNoParamsStopGracePeriod(t *testing.T) {
	if got := NewTeamPublisher(nil, nil, types.NamespacedName{}).Settings().StopGracePeriod; got != DefaultStopGracePeriod {
		t.Errorf("stop grace period without parameters = %s, want %s", got, DefaultStopGracePeriod)
	}
}

// TestRemoveAllocationPodFailedDeleteGoesOn (H2, L5): a pod with the
// allocation pod's name that is not the labelled allocation pod, whose delete
// fails, never holds back the reconcile: no UID, no error, a Warning
// NameConflict event naming it.
func TestRemoveAllocationPodFailedDeleteGoesOn(t *testing.T) {
	r := newGraceReconciler(0)
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "ga-uid"}}
	// A label-less pod with the allocation pod's bounds and claim: chosen for
	// deletion (selfBoundedPod), and the delete fails.
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: AllocationPodName(ga.Name), Namespace: ga.Namespace, UID: "pod-uid",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
				Name: ga.Name, UID: ga.UID, Controller: ptr.To(true)}}},
		Spec: corev1.PodSpec{ActiveDeadlineSeconds: ptr.To(allocationPodDeadline), TerminationGracePeriodSeconds: ptr.To[int64](1),
			ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(ClaimName(ga.Name))}}},
	}
	deletes := 0
	r.client = stubClient{
		get: func(_ client.ObjectKey, obj client.Object) error {
			*obj.(*corev1.Pod) = pod
			return nil
		},
		delete: func() error {
			deletes++
			return errors.New("delete refused")
		},
	}
	uid, err := r.removeAllocationPod(context.Background(), ga)
	if uid != "" || err != nil {
		t.Errorf("removeAllocationPod = %q, %v, want no UID and no error", uid, err)
	}
	if deletes != 1 {
		t.Errorf("%d deletes, want 1 (the pod is chosen for deletion)", deletes)
	}
	select {
	case e := <-r.recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(e, "Warning "+eventNameConflict) || !strings.Contains(e, pod.Name) || !strings.Contains(e, "delete refused") {
			t.Errorf("event = %q, want a Warning %s naming the pod and the error", e, eventNameConflict)
		}
	default:
		t.Error("no event for the failed delete")
	}
}

// TestReconcileErrorCarriesNoRequeue: the reconcile of an active assignment
// whose reads fail returns the error alone; the workqueue's backoff paces the
// retry, and controller-runtime would drop a RequeueAfter and log a warning.
func TestReconcileErrorCarriesNoRequeue(t *testing.T) {
	r := newGraceReconciler(0)
	expires := metav1.NewTime(time.Now().Add(time.Hour))
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Finalizers: []string{Finalizer}},
		Spec:       v1alpha1.GPUReservationSpec{Pool: "p"},
		Status:     v1alpha1.GPUReservationStatus{ExpiresAt: &expires, Phase: v1alpha1.PhaseReserved},
	}
	r.client = stubClient{get: func(_ client.ObjectKey, obj client.Object) error {
		if g, ok := obj.(*v1alpha1.GPUReservation); ok {
			ga.DeepCopyInto(g)
			return nil
		}
		return errors.New("read refused")
	}}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ga)})
	if err == nil || res != (ctrl.Result{}) {
		t.Errorf("Reconcile with failing reads: res=%v err=%v, want the error and a zero result", res, err)
	}
}

// TestReconcileRateLimiterCapsBackoff: controller-runtime's default backoff
// grows to 1000 s; a persistent failure of any reconcile step must retry
// within a minute.
func TestReconcileRateLimiterCapsBackoff(t *testing.T) {
	rl := reconcileRateLimiter()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "a"}}
	var last time.Duration
	for range 30 {
		last = rl.When(req)
		if last > time.Minute {
			t.Fatalf("delay %s after repeated failures, want at most 1m", last)
		}
	}
	if last != time.Minute {
		t.Errorf("delay after 30 failures = %s, want the 1m cap", last)
	}

	// The overall bucket of controller-runtime's default limiter stays: a
	// burst of different items past its 100 tokens is paced at 10 per second.
	bursty := reconcileRateLimiter()
	var burst time.Duration
	for i := range 200 {
		burst = bursty.When(ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: fmt.Sprint("b", i)}})
	}
	if burst < 5*time.Second {
		t.Errorf("delay of the 200th item of a burst = %s, want it paced by the 10/s bucket (about 10 s)", burst)
	}
}

// yearGrace is a tenant's terminationGracePeriodSeconds of one year.
const yearGrace = int64(365 * 24 * 3600)

// tenantNamespace is a namespace with a team where alice may create pods, as
// a tenant of the portal may.
func tenantNamespace(t *testing.T) (string, client.Client) {
	t.Helper()
	ns := newNamespace(t, true)
	bindClusterRole(t, ns, testWorkloadsRole, userSubject(aliceIdentity.UserName))
	waitForAccess(t, aliceIdentity.UserName, ns, "create", "", "pods")
	return ns, clientAs(t, aliceIdentity)
}

// stopNow deletes the assignment and moves its stored stop date to the past,
// as an expiry or a Reclaim now does: its consumers are stopped at once.
func stopNow(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	if err := k8sClient.Delete(testCtx(t), ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "a stop date", func(g *v1alpha1.GPUReservation) bool { return g.Status.DeleteAfter != nil })
	setDeleteAfter(t, ga, time.Now().Add(-time.Second))
	poke(t, ga)
}

// waitForGrace waits until pod is terminating with the grace period want.
func waitForGrace(t *testing.T, pod *corev1.Pod, want int64) {
	t.Helper()
	eventually(t, waitTimeout, fmt.Sprintf("pod %s terminating with grace %d", pod.Name, want), func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &cur); err != nil {
			return false, err.Error()
		}
		return !cur.DeletionTimestamp.IsZero() && cur.DeletionGracePeriodSeconds != nil && *cur.DeletionGracePeriodSeconds == want,
			fmt.Sprintf("deletion=%v grace=%d", cur.DeletionTimestamp, ptr.Deref(cur.DeletionGracePeriodSeconds, -1))
	})
}

// TestStopCapsGracePeriod (F4): a consumer whose own grace period is longer
// than stopGracePeriod (10m by default) is stopped with the cap, not with its
// own year, and so is one its tenant deleted first with that year; the
// forced stop is announced by a ForcedStop event on the reservation and on
// the pod. The policy controller-restrictions-pods admits the capped delete.
func TestStopCapsGracePeriod(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	ns, alice := tenantNamespace(t)
	ga := createAssignment(t, ns, "capped", time.Hour)
	reserve(t, ga)
	claimName := ClaimName(ga.Name)
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })

	long := consumerPod(ns, "long", claimName)
	long.Spec.TerminationGracePeriodSeconds = ptr.To(yearGrace)
	self := consumerPod(ns, "self-stopped", claimName)
	self.Spec.TerminationGracePeriodSeconds = ptr.To(yearGrace)
	for _, p := range []*corev1.Pod{long, self} {
		if err := alice.Create(testCtx(t), p); err != nil {
			t.Fatalf("create pod %s as a tenant: %v", p.Name, err)
		}
	}
	// The tenant stops one first, within its own year.
	if err := alice.Delete(testCtx(t), self); err != nil {
		t.Fatal(err)
	}
	waitForGrace(t, self, yearGrace)
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(long.Name, long.UID), podEntry(self.Name, self.UID))
	})

	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)
	forcedBefore := counterValue(t, expiryPodsForceStopped, testDeviceClass)
	stopNow(t, ga)
	// 600: stopGracePeriod's default, 10m.
	waitForGrace(t, long, 600)
	waitForGrace(t, self, 600)
	waitForEvent(t, ga, corev1.EventTypeWarning, "ForcedStop")
	for _, p := range []*corev1.Pod{long, self} {
		eventually(t, waitTimeout, "a ForcedStop event on pod "+p.Name, func(ctx context.Context) (bool, string) {
			n, err := podEvents(ctx, p, "ForcedStop")
			return err == nil && n >= 1, fmt.Sprintf("%d events, %v", n, err)
		})
	}
	// Each deletion counts once in the pods stopped, the capped re-deletion
	// of the pod its tenant stopped too; both were capped.
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 2 {
		t.Errorf("%s grew by %v, want 2", metricExpiryPodsStopped, got)
	}
	if got := counterValue(t, expiryPodsForceStopped, testDeviceClass) - forcedBefore; got != 2 {
		t.Errorf("%s grew by %v, want 2", metricExpiryPodsForced, got)
	}
}

// TestStopForgedOwnerReference (F9): a tenant's pod that names the
// reservation as its controller in its ownerReferences is still a consumer
// and is stopped at the stop date; so is one that also takes the allocation
// pod's name. Only the controller's own allocation pod, labelled
// opengpuaas.io/role=allocation (a label no tenant may set), is left to the
// release.
func TestStopForgedOwnerReference(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	ns, alice := tenantNamespace(t)
	ga := reserve(t, createAssignment(t, ns, "forged", time.Hour))
	claimName := ClaimName(ga.Name)
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })

	// A controller reference anyone may write (no blockOwnerDeletion).
	owner := metav1.OwnerReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
		Name: ga.Name, UID: ga.UID, Controller: ptr.To(true)}
	forged := consumerPod(ns, "forged", claimName)
	forged.OwnerReferences = []metav1.OwnerReference{owner}
	if err := alice.Create(testCtx(t), forged); err != nil {
		t.Fatalf("create pod %s with a forged owner reference as a tenant: %v", forged.Name, err)
	}
	// The allocation pod's name, without its label: created by a Kubernetes
	// identity, which pod-access-protection lets do so (F5), with a year's
	// grace period.
	named := consumerPod(ns, AllocationPodName(ga.Name), claimName)
	named.Spec.TerminationGracePeriodSeconds = ptr.To(yearGrace)
	named.OwnerReferences = []metav1.OwnerReference{owner}
	createPod(t, named)
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(forged.Name, forged.UID), podEntry(named.Name, named.UID))
	})
	// Not the allocation pod: the release does not delete it with its own
	// year before the stop date.
	waitForAssignment(t, ga, "both pods counted as consumers", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, forged.Name) && slices.Contains(g.Status.Consumers, named.Name)
	})
	poke(t, ga)
	consistently(t, 2*time.Second, "before the stop date", func(ctx context.Context) string {
		return podsUntouched(ctx, forged, named)
	})

	stopNow(t, ga)
	waitForGrace(t, forged, 17)
	// 600: stopGracePeriod's default, 10m.
	waitForGrace(t, named, 600)
	waitForAssignment(t, ga, "both pods counted as consumers", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, forged.Name) && slices.Contains(g.Status.Consumers, named.Name)
	})
}

// TestStopGracePeriodReadLive: stopGracePeriod is read live from the
// parameter ConfigMap; an invalid value keeps the last valid one.
func TestStopGracePeriodReadLive(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	readStopGrace := func(want time.Duration) {
		t.Helper()
		eventually(t, waitTimeout, "the controller reads stopGracePeriod "+want.String(), func(context.Context) (bool, string) {
			testReconciler.teamPublisher.Notify()
			got := testReconciler.teamPublisher.Settings().StopGracePeriod
			return got == want, got.String()
		})
	}
	// Registered first, so it runs after setParamKey's restore.
	t.Cleanup(func() { readStopGrace(DefaultStopGracePeriod) })
	setParamKey(t, ParamStopGracePeriod, "2m")
	readStopGrace(2 * time.Minute)
	setParamKey(t, ParamStopGracePeriod, "5s")
	// The invalid value was read (and logged), and the last valid one stays.
	eventually(t, waitTimeout, "the controller reads the invalid stopGracePeriod", func(context.Context) (bool, string) {
		p := testReconciler.teamPublisher
		p.Notify()
		p.readMu.Lock()
		bad := p.badStopGrace
		p.readMu.Unlock()
		got := p.Settings().StopGracePeriod
		return bad == "5s" && got == 2*time.Minute, fmt.Sprintf("last invalid value %q, in force %s", bad, got)
	})

	ns, alice := tenantNamespace(t)
	ga := reserve(t, createAssignment(t, ns, "live-cap", time.Hour))
	long := consumerPod(ns, "long", ClaimName(ga.Name))
	long.Spec.TerminationGracePeriodSeconds = ptr.To(yearGrace)
	if err := alice.Create(testCtx(t), long); err != nil {
		t.Fatal(err)
	}
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(long.Name, long.UID))
	})
	stopNow(t, ga)
	waitForGrace(t, long, 120)
}

// forgedAllocationPod is a pod with the allocation pod's name, a forged
// controller reference to ga and the allocation pod's bounds, but no claim:
// created by a Kubernetes identity, which pod-access-protection lets do so.
func forgedAllocationPod(t *testing.T, ga *v1alpha1.GPUReservation) *corev1.Pod {
	t.Helper()
	pod := plainPod(ga.Namespace, AllocationPodName(ga.Name))
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
		Name: ga.Name, UID: ga.UID, Controller: ptr.To(true)}}
	pod.Spec.ActiveDeadlineSeconds = ptr.To(allocationPodDeadline)
	pod.Spec.TerminationGracePeriodSeconds = ptr.To[int64](1)
	return createPod(t, pod)
}

// TestForgedAllocationPodBlocksNothing (H2): a pod with the allocation pod's
// name, a forged controller reference and its bounds, which the controller
// may not delete, never holds back the reservation: it still expires, is
// deleted at its date and released, its consumer stopped; and Reclaim now
// still stops the consumer of another such reservation at once.
func TestForgedAllocationPodBlocksNothing(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	ctx := testCtx(t)
	ns := newNamespace(t, true)

	expiring := reserve(t, createAssignment(t, ns, "expiring", time.Hour))
	forged := forgedAllocationPod(t, expiring)
	user := createPod(t, consumerPod(ns, "user", ClaimName(expiring.Name)))
	updateClaimStatus(t, expiring, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	if err := updateAssignment(ctx, expiring, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	waitForEvent(t, expiring, corev1.EventTypeNormal, eventDeletedAfterExpiry)
	waitForGrace(t, user, 17)
	// It uses no claim: the controller never sent a delete for it.
	assertUntouched(t, "the forged allocation pod after the expiry", forged)

	reclaimed := reserve(t, createAssignment(t, ns, "reclaimed", time.Hour))
	forgedAllocationPod(t, reclaimed)
	other := createPod(t, consumerPod(ns, "other", ClaimName(reclaimed.Name)))
	updateClaimStatus(t, reclaimed, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(other.Name, other.UID))
	})
	value, err := ReclaimValue(time.Now(), "forged allocation pod")
	if err != nil {
		t.Fatal(err)
	}
	patch := client.RawPatch("application/merge-patch+json",
		[]byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, v1alpha1.AnnotationReclaim, value)))
	if err := k8sClient.Patch(ctx, reclaimed.DeepCopy(), patch); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(ctx, reclaimed.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waitForGrace(t, other, 17)
}

// TestExpiredMessageNamesNoPodsWithoutClaim (C3-6): a reservation that
// expired before it held a device never had pods on a claim; its message
// says when it is deleted and nothing about pods.
func TestExpiredMessageNamesNoPodsWithoutClaim(t *testing.T) {
	r := newGraceReconciler(DefaultExpiryGrace)
	ga := expiredAssignment(time.Now().Add(-time.Minute))
	ga.Status.Device, ga.Status.Phase = "", v1alpha1.PhasePending
	r.applyExpiry(ga, true)
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	if c == nil || !strings.Contains(c.Message, "it will be deleted at ") || strings.Contains(c.Message, "pods") {
		t.Errorf("Expired condition = %+v, want a deletion date and no pods", c)
	}
}

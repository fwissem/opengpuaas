package controller

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Many requests in the same second (feature F2). quota_test.go decides two
// requests at once and TestQuotaGateConcurrent eight without an API server;
// these send a crowd through the API server and the running controller, and
// count the claims the whole time, not only at the end: a claim over the limit
// that goes again later would have given a GPU away all the same.
//
// The controller's copy of the claims is quick here, so most of these crowds
// would not notice a controller that forgets the claims it has just made, or
// decides two requests of a pool at once: TestQuotaCrowdLateCopy is the one
// that does. None of them shows a new controller that starts with an old
// copy: a fresh start reads a current one.

// crowdTeam is one team of a crowd in one pool.
type crowdTeam struct {
	pool       string
	size       string // of each request
	limit      int    // claims the team's quota holds
	requests   int
	namespaces []string
}

// newCrowdTeam makes a team with a quota of limit requests in the pool, in as
// many namespaces as asked. It returns its name besides.
func newCrowdTeam(t *testing.T, pool, size string, limit, requests, namespaces int) (string, crowdTeam) {
	t.Helper()
	team := newTeamName(t)
	c := crowdTeam{pool: pool, size: size, limit: limit, requests: requests}
	setTeamPools(t, team, teamPool(pool, times(size, limit)))
	for range namespaces {
		c.namespaces = append(c.namespaces, namespaceOfTeam(t, team))
	}
	return team, c
}

// times is n times the size, as a quantity in the size's unit.
func times(size string, n int) string {
	q := *sliceOf(size)
	q.Set(q.Value() * int64(n))
	return q.String()
}

// sendCrowd creates every request of every team at once and returns them by
// team.
func sendCrowd(t *testing.T, prefix string, crowd map[string]crowdTeam) map[string][]*v1alpha1.GPUReservation {
	t.Helper()
	sent := map[string][]*v1alpha1.GPUReservation{}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for team, c := range crowd {
		for i := range c.requests {
			ga := &v1alpha1.GPUReservation{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", prefix, i), Namespace: c.namespaces[i%len(c.namespaces)]},
				Spec: v1alpha1.GPUReservationSpec{Pool: c.pool, Memory: sliceOf(c.size),
					Duration: &metav1.Duration{Duration: time.Hour}, Requester: "tester"},
			}
			sent[team] = append(sent[team], ga)
			wg.Go(func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := k8sClient.Create(ctx, ga); err != nil {
					t.Errorf("create %s/%s: %v", ga.Namespace, ga.Name, err)
				}
			})
		}
	}
	close(start)
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	return sent
}

// claimsOf counts the claims of a team's namespaces on the API server, not
// in a cache.
func claimsOf(ctx context.Context, c crowdTeam) (int, error) {
	n := 0
	for _, ns := range c.namespaces {
		var list resourcev1.ResourceClaimList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return 0, err
		}
		n += len(list.Items)
	}
	return n, nil
}

// watchLimits counts the claims of every team over and over until stop is
// called, and once more then; stop reports the most it saw of each. The last
// count must work: without it "never above the limit" would say nothing.
func watchLimits(t *testing.T, crowd map[string]crowdTeam) (stop func() map[string]int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan map[string]int, 1)
	go func() {
		most := map[string]int{}
		count := func(ctx context.Context) error {
			for team, c := range crowd {
				n, err := claimsOf(ctx, c)
				if err != nil {
					return err
				}
				most[team] = max(most[team], n)
			}
			return nil
		}
		for ctx.Err() == nil {
			_ = count(ctx) // a look that failed is made up for by the next
			time.Sleep(10 * time.Millisecond)
		}
		last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := count(last); err != nil {
			t.Errorf("count the claims at the end: %v", err)
		}
		done <- most
	}()
	var once sync.Once
	var most map[string]int
	stop = func() map[string]int {
		once.Do(func() { cancel(); most = <-done })
		return most
	}
	t.Cleanup(func() { stop() })
	return stop
}

// waitDecided waits until every request either has a claim or was refused
// over the quota, and returns the claims of each team.
func waitDecided(t *testing.T, sent map[string][]*v1alpha1.GPUReservation) map[string]int {
	t.Helper()
	var claims map[string]int
	eventually(t, 2*time.Minute, "every request decided", func(ctx context.Context) (bool, string) {
		claims = map[string]int{}
		refused, waiting := 0, ""
		for team, gas := range sent {
			for _, ga := range gas {
				got, err := getAssignment(ctx, ga)
				if err != nil {
					return false, err.Error()
				}
				_, err = getClaim(ctx, ga)
				isRefused := got.Status.Phase == v1alpha1.PhaseFailed &&
					hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)
				switch {
				case err == nil && isRefused:
					return false, fmt.Sprintf("%s/%s is refused and has a claim", ga.Namespace, ga.Name)
				case err == nil:
					claims[team]++
				case isRefused:
					refused++
				default:
					waiting = describe(got)
				}
			}
		}
		return waiting == "", fmt.Sprintf("claims %v, refused %d, one still waiting: %s", claims, refused, waiting)
	})
	return claims
}

// checkCrowd: every team got exactly its limit, and never more at any look.
func checkCrowd(t *testing.T, crowd map[string]crowdTeam, claims, most map[string]int) {
	t.Helper()
	want := map[string]int{}
	for team, c := range crowd {
		want[team] = min(c.limit, c.requests)
	}
	if !maps.Equal(claims, want) {
		t.Errorf("claims by team %v, want %v", claims, want)
	}
	for team, c := range crowd {
		if most[team] < claims[team] {
			t.Errorf("team %s: the most ever counted is %d, and it has %d claims: the count did not work", team, most[team], claims[team])
		}
		if most[team] > c.limit {
			t.Errorf("team %s held %d claims at one moment, its quota is %d", team, most[team], c.limit)
		}
	}
}

// TestQuotaCrowd: 60 requests in the same second from three teams, one in two
// namespaces, one in another pool. Each team gets exactly its quota, whatever
// the others do.
func TestQuotaCrowd(t *testing.T) {
	serializeOff(t)
	crowd := map[string]crowdTeam{}
	for _, c := range []struct {
		pool, size                  string
		limit, requests, namespaces int
	}{
		{testDeviceClass, "20Gi", 5, 26, 2},
		{testDeviceClass, "20Gi", 3, 14, 1},
		{testPoolB, "40Gi", 4, 20, 2},
	} {
		team, ct := newCrowdTeam(t, c.pool, c.size, c.limit, c.requests, c.namespaces)
		crowd[team] = ct
	}
	stop := watchLimits(t, crowd)
	claims := waitDecided(t, sendCrowd(t, "crowd", crowd))
	checkCrowd(t, crowd, claims, stop())
}

// lateClaims is a client whose copy shows a new claim only some time after it
// was made. With noAnswer, the API server makes the claim but its answer is
// lost.
type lateClaims struct {
	client.Client
	delay    time.Duration
	noAnswer bool

	mu   sync.Mutex
	made map[client.ObjectKey]time.Time
}

func (l *lateClaims) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	err := l.Client.Create(ctx, obj, opts...)
	if _, ok := obj.(*resourcev1.ResourceClaim); ok && err == nil {
		l.mu.Lock()
		l.made[client.ObjectKeyFromObject(obj)] = time.Now()
		l.mu.Unlock()
		if l.noAnswer {
			return context.DeadlineExceeded
		}
	}
	return err
}

func (l *lateClaims) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*resourcev1.ResourceClaim); ok {
		l.mu.Lock()
		at, made := l.made[key]
		l.mu.Unlock()
		if made && time.Since(at) < l.delay {
			return apierrors.NewNotFound(resourcev1.Resource("resourceclaims"), key.Name)
		}
	}
	return l.Client.Get(ctx, key, obj, opts...)
}

// TestQuotaCrowdLateCopy: the controller sees each claim 200 ms after it made
// it, later than it needs for the next decision. Only the pool's lock and the
// controller's memory of the claims it has just made keep the team within its
// quota.
func TestQuotaCrowdLateCopy(t *testing.T) {
	quotaCrowdLate(t, &lateClaims{delay: 200 * time.Millisecond})
}

// TestQuotaCrowdNoAnswer: every claim is made, but the controller is not told
// and sees it only two seconds later. A claim that may exist counts at once,
// and one found on the API server still counts until the copy shows it.
func TestQuotaCrowdNoAnswer(t *testing.T) {
	quotaCrowdLate(t, &lateClaims{delay: 2 * time.Second, noAnswer: true})
}

func quotaCrowdLate(t *testing.T, late *lateClaims) {
	t.Helper()
	testClient = func(c client.Client) client.Client {
		late.Client, late.made = c, map[client.ObjectKey]time.Time{}
		return late
	}
	restartManager(t)
	t.Cleanup(func() {
		testClient = nil
		restartManager(t)
	})
	serializeOff(t)
	team, ct := newCrowdTeam(t, testDeviceClass, "20Gi", 6, 40, 2)
	crowd := map[string]crowdTeam{team: ct}
	stop := watchLimits(t, crowd)
	claims := waitDecided(t, sendCrowd(t, "late", crowd))
	checkCrowd(t, crowd, claims, stop())
}

// TestQuotaCrowdControllerReplaced: the controller stops while it decides the
// crowd and a new one takes over, with nothing of what the first one kept in
// memory: still exactly the quota.
func TestQuotaCrowdControllerReplaced(t *testing.T) {
	serializeOff(t)
	team, ct := newCrowdTeam(t, testDeviceClass, "20Gi", 24, 48, 2)
	crowd := map[string]crowdTeam{team: ct}
	stop := watchLimits(t, crowd)
	sent := sendCrowd(t, "crowd", crowd)
	eventually(t, waitTimeout, "the first claim", func(ctx context.Context) (bool, string) {
		n, err := claimsOf(ctx, ct)
		return n > 0, fmt.Sprintf("claims %d, %v", n, err)
	})
	before, err := claimsOf(testCtx(t), ct)
	if err != nil {
		t.Fatal(err)
	}
	if before >= ct.limit {
		t.Fatalf("all %d claims were made before the controller was replaced: the crowd is too small to show anything", before)
	}
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	claims := waitDecided(t, sent)
	t.Logf("%d of %d claims were made when the controller was stopped", before, ct.limit)
	checkCrowd(t, crowd, claims, stop())
}

// TestQuotaCrowdLimitLowered: the quota is lowered while the crowd is being
// decided. The team never passes the old quota, keeps what it has (nothing
// running is stopped), and gets nothing more once the controller knows.
func TestQuotaCrowdLimitLowered(t *testing.T) {
	serializeOff(t)
	team, ct := newCrowdTeam(t, testDeviceClass, "20Gi", 10, 24, 2)
	const lowered = 2
	crowd := map[string]crowdTeam{team: ct}
	stop := watchLimits(t, crowd)
	sent := sendCrowd(t, "crowd", crowd)
	setTeamPools(t, team, teamPool(ct.pool, times(ct.size, lowered)))
	claims := waitDecided(t, sent)[team]
	if claims < lowered || claims > ct.limit {
		t.Errorf("claims %d, want between the new quota %d and the old one %d", claims, lowered, ct.limit)
	}
	// The next crowd finds the new quota used up, also when the first one was
	// decided wholly under the old one.
	eventually(t, waitTimeout, "the controller knows the new quota", func(ctx context.Context) (bool, string) {
		access, _, err := testReconciler.poolAccess(ctx, testReconciler.teamPublisher.Settings(), ct.pool, team, 0)
		return err == nil && access.Limit != nil && access.Limit.Cmp(*sliceOf(times(ct.size, lowered))) == 0, fmt.Sprintf("%+v, %v", access.Limit, err)
	})
	if more := waitDecided(t, sendCrowd(t, "late", crowd))[team]; more != 0 {
		t.Errorf("%d more claims after the quota was lowered below what the team holds", more)
	}
	if most := stop()[team]; most < claims || most > ct.limit {
		t.Errorf("the most ever counted is %d claims, want at least the %d it has and at most the old quota %d", most, claims, ct.limit)
	}
}

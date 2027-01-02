package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/test/pagescript"
)

// Tests of restore-pools.sh of docs/admin/backup-and-restore.md: a pool that was
// lost is in service again only when it charges what it charged, in the same
// currency. They run the page's own commands with bash; restoreCluster is their
// oc, and after each write of a pool the controller's applyPricing looks at it,
// as the publisher does, and applyDiscounts at a team.

// restoreCluster is what the API server has, and the state of the controller.
type restoreCluster struct {
	Now      time.Time                 // of the API server and of the controller
	Currency string                    // the parameter billingCurrency
	Unread   bool                      // the controller cannot read it
	Down     bool                      // the controller does not run
	FailAt   int                       // the write of a pool that fails, counted down; 0: none
	Clash    bool                      // somebody else writes a pool before the next write of the script
	Pools    map[string]map[string]any // as the API server has them
	Teams    map[string]map[string]any
	Records  []v1alpha1.GPUUsageRecord
}

// stored is c as an API server gives it back: only what JSON says.
func (c restoreCluster) stored() (s restoreCluster, err error) {
	b, err := json.Marshal(c)
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	return s, err
}

func (c restoreCluster) pool(name string) (*v1alpha1.GPUPool, error) {
	b, err := json.Marshal(c.Pools[name])
	if err != nil {
		return nil, err
	}
	var p v1alpha1.GPUPool
	return &p, json.Unmarshal(b, &p)
}

// control is one pass of the controller over the pool name.
func (c restoreCluster) control(name string) error {
	p, err := c.pool(name)
	if err != nil || c.Down {
		return err
	}
	st := v1alpha1.GPUPoolStatus{Conditions: p.Status.Conditions, PricingByServerClock: p.Status.PricingByServerClock}
	applyPricing(p, &st, c.Now, pricingSite{currency: func() (string, bool) { // as liveCurrency
		currency, err := billing.ParseCurrency(c.Currency)
		return currency, err == nil && !c.Unread
	}})
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var status map[string]any
	if err := json.Unmarshal(b, &status); err != nil {
		return err
	}
	c.Pools[name]["status"] = status
	return nil
}

// controlTeam is one pass of the controller over the team name.
func (c restoreCluster) controlTeam(name string) error {
	b, err := json.Marshal(c.Teams[name])
	if err != nil || c.Down {
		return err
	}
	var gt v1alpha1.GPUTeam
	if err := json.Unmarshal(b, &gt); err != nil {
		return err
	}
	st := gt.Status
	applyDiscounts(&gt, &st, c.Now)
	c.Teams[name] = newTeamObject(name, string(gt.UID), gt.Spec)
	c.Teams[name]["status"] = newTeamObject("", "", st)["spec"] // as JSON has it
	return nil
}

// put is a write of the spec of the pool name.
func (c restoreCluster) put(name string, spec any) error {
	c.Pools[name]["spec"] = spec
	return c.wrote(name, 1)
}

// wrote is what follows a write of the pool name: a new version, more
// generations, and a pass of the controller.
func (c restoreCluster) wrote(name string, generations float64) error {
	meta := field(c.Pools[name], "metadata").(map[string]any)      //nolint:errcheck,forcetypeassert // written by this test
	version, err := strconv.Atoi(meta["resourceVersion"].(string)) //nolint:errcheck,forcetypeassert // written by this test
	if err != nil {
		return err
	}
	meta["resourceVersion"], meta["generation"] = strconv.Itoa(version+1), meta["generation"].(float64)+generations //nolint:errcheck,forcetypeassert // written by this test
	return c.control(name)
}

// field is o.path, nil when it is missing, as oc reads it.
func field(o any, path string) any {
	for _, name := range strings.Split(path, ".") {
		m, ok := o.(map[string]any)
		if !ok {
			return nil
		}
		o = m[name]
	}
	return o
}

var jsonPathPart = regexp.MustCompile(`(?s)\{range \.items\[\*\]\}(.*?)\{end\}|\{"((?:[^"\\]|\\.)*)"\}|\{\.([A-Za-z.]*)\}`)

// jsonPath is what oc prints of o for the few forms the page uses.
func jsonPath(tmpl string, o any) string {
	return jsonPathPart.ReplaceAllStringFunc(tmpl, func(part string) string {
		m := jsonPathPart.FindStringSubmatch(part)
		switch {
		case m[1] != "":
			var out strings.Builder
			items, _ := field(o, "items").([]any)
			for _, item := range items {
				out.WriteString(jsonPath(m[1], item))
			}
			return out.String()
		case m[2] != "":
			s, _ := strconv.Unquote(`"` + m[2] + `"`)
			return s
		}
		switch v := field(o, m[3]).(type) {
		case nil:
			return ""
		case string:
			return v
		default:
			b, _ := json.Marshal(v)
			return string(b)
		}
	})
}

// oc answers one call of oc.
func (c *restoreCluster) oc(args []string, in []byte, out io.Writer) error {
	var words []string
	flags := map[string]string{}
	for i := 0; i < len(args); i++ {
		if slices.Contains([]string{"-f", "-o", "-n", "-p"}, args[i]) {
			flags[args[i]] = args[i+1]
			i++
		} else {
			words = append(words, args[i])
		}
	}
	var o any
	switch call := strings.Join(words, " "); {
	case call == "auth whoami":
		o = map[string]any{"metadata": map[string]any{"creationTimestamp": c.Now.Format(time.RFC3339)}}
	case call == "get configmap opengpuaas-policy-params":
		o = map[string]any{"data": map[string]any{"billingCurrency": c.Currency}}
	case call == "get gpupools.opengpuaas.io":
		items := []any{}
		for _, name := range sortedKeys(c.Pools) {
			items = append(items, c.Pools[name])
		}
		o = map[string]any{"items": items}
	case call == "get gputeams.opengpuaas.io":
		items := []any{}
		for _, name := range sortedKeys(c.Teams) {
			items = append(items, c.Teams[name])
		}
		o = map[string]any{"items": items}
	case call == "get gpuusagerecords.opengpuaas.io":
		b, err := json.Marshal(map[string]any{"items": c.Records})
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &o); err != nil {
			return err
		}
	case call == "get gpureservations.opengpuaas.io -A":
		o = map[string]any{"items": []any{}}
	case strings.HasPrefix(call, "get gputeams.opengpuaas.io "):
		if o = c.Teams[words[2]]; c.Teams[words[2]] == nil {
			return nil // --ignore-not-found
		}
	case strings.HasPrefix(call, "get gpupools.opengpuaas.io "):
		if o = c.Pools[words[2]]; c.Pools[words[2]] == nil {
			return errors.New("not found")
		}
	case strings.HasPrefix(call, "patch gpupools.opengpuaas.io ") && strings.HasSuffix(call, " --type=merge"):
		return c.patch(words[2], flags["-p"], words[3] == "--subresource=status")
	case strings.HasPrefix(call, "create "):
		if err := json.Unmarshal(in, &o); err != nil {
			return err
		}
		if words[1] != "--dry-run=client" {
			name := fmt.Sprint(field(o, "metadata.name"))
			c.Teams[name] = newTeamObject(name, "new-"+name, field(o, "spec"))
			return c.controlTeam(name)
		}
	default:
		return fmt.Errorf("unexpected call: %q", args)
	}
	kind, text, _ := strings.Cut(flags["-o"], "=")
	switch kind {
	case "go-template":
		tmpl, err := template.New("").Parse(text)
		if err != nil {
			return err
		}
		return tmpl.Execute(out, o)
	case "jsonpath":
		_, err := io.WriteString(out, jsonPath(text, o))
		return err
	}
	return fmt.Errorf("unexpected output of %q", args)
}

// patch is a merge patch of a pool: of its status alone, or of the rest, and then
// a pass of the controller.
func (c *restoreCluster) patch(name, body string, status bool) error {
	if c.FailAt--; c.FailAt == 0 {
		return errors.New("injected")
	}
	pool := c.Pools[name]
	if c.Clash {
		c.Clash = false
		if err := c.put(name, pool["spec"]); err != nil {
			return err
		}
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		return err
	}
	if field(p, "metadata.resourceVersion") != field(pool, "metadata.resourceVersion") {
		return errors.New("conflict")
	}
	if status {
		merge(pool, map[string]any{"status": p["status"]})
		return c.wrote(name, 0)
	}
	delete(p, "status")
	merge(pool, p)
	return c.wrote(name, 1)
}

// merge is a JSON merge patch.
func merge(into, patch map[string]any) {
	for k, v := range patch {
		m, isMap := v.(map[string]any)
		switch old, _ := into[k].(map[string]any); {
		case v == nil:
			delete(into, k)
		case !isMap:
			into[k] = v
		default:
			if old == nil {
				old = map[string]any{}
			}
			into[k] = old
			merge(old, m)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// lostPools is one restore: a cluster with pools, its backup, and the cluster
// after the loss.
type lostPools struct {
	*testing.T
	dir     string
	charged map[string]*v1alpha1.GPUPool // each pool at the backup
	c       restoreCluster
	before  func(call string) // before oc answers a call, nil: nothing
}

// newLostPools is a cluster at 10:00 with the pools of prices, each seen by the
// controller at 08:00, by when the currency was that of the site.
func newLostPools(t *testing.T, currency string, prices map[string][]v1alpha1.PriceWeight) *lostPools {
	t.Helper()
	l := &lostPools{T: t, dir: t.TempDir(), charged: map[string]*v1alpha1.GPUPool{}}
	l.c = restoreCluster{Now: poolTime("08:00"), Currency: currency, Pools: map[string]map[string]any{}, Teams: map[string]map[string]any{"red": newTeamObject("red", "old-red", v1alpha1.GPUTeamSpec{Team: "red"})}}
	for name, p := range prices {
		l.c.Pools[name] = newPoolObject("old-"+name, v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false), DisplayName: "Pool & <" + name + ">", Pricing: p})
		l.control(name)
	}
	l.c.Now = poolTime("10:00")
	return l
}

func poolTime(clock string) time.Time {
	at, err := time.Parse(time.RFC3339, "2026-12-20T"+clock+":00Z")
	if err != nil {
		panic(err)
	}
	return at
}

func newPoolObject(uid string, spec v1alpha1.GPUPoolSpec) map[string]any {
	b, err := json.Marshal(spec)
	if err != nil {
		panic(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		panic(err)
	}
	return map[string]any{"metadata": map[string]any{"name": spec.DeviceClassName, "uid": uid, "generation": float64(1), "resourceVersion": "1"}, "spec": s}
}

// newTeamObject is a team as an API server gives it back.
func newTeamObject(name, uid string, spec any) map[string]any {
	b, err := json.Marshal(map[string]any{"metadata": map[string]any{"name": name, "uid": uid}, "spec": spec})
	if err != nil {
		panic(err)
	}
	var o map[string]any
	if err := json.Unmarshal(b, &o); err != nil {
		panic(err)
	}
	return o
}

func (l *lostPools) pool(name string) *v1alpha1.GPUPool {
	l.Helper()
	p, err := l.c.pool(name)
	if err != nil {
		l.Fatal(err)
	}
	return p
}

func (l *lostPools) control(name string) {
	l.Helper()
	if err := l.c.control(name); err != nil {
		l.Fatal(err)
	}
}

// edit is an edit of the prices of a pool at the time and in the currency of
// the cluster now.
func (l *lostPools) edit(name string, prices ...v1alpha1.PriceWeight) {
	l.Helper()
	p := l.pool(name)
	p.Spec.Pricing = prices
	if err := l.c.put(name, field(newPoolObject("", p.Spec), "spec")); err != nil {
		l.Fatal(err)
	}
}

// asMade gives the pool name the generation of one that nobody changed.
func (l *lostPools) asMade(name string) {
	field(l.c.Pools[name], "metadata").(map[string]any)["generation"] = 1 //nolint:errcheck,forcetypeassert // written by this test
}

// team gives the team red these discounts, as an edit now does; uid is that of
// the object, a new one when it is not the one that is there.
func (l *lostPools) team(uid string, discounts ...v1alpha1.TeamDiscount) {
	l.Helper()
	o := newTeamObject("red", uid, v1alpha1.GPUTeamSpec{Team: "red", Discounts: discounts})
	if field(l.c.Teams["red"], "metadata.uid") == uid {
		o["status"] = l.c.Teams["red"]["status"]
	}
	l.c.Teams["red"] = o
	if err := l.c.controlTeam("red"); err != nil {
		l.Fatal(err)
	}
}

// backup saves the pools and the teams with the page's own commands, then they
// are lost at 11:00, and the pools made again by the controller: open, and
// without a price.
func (l *lostPools) backup() {
	l.Helper()
	for name := range l.c.Pools {
		l.charged[name] = l.pool(name)
	}
	page := pagescript.Page(l.T)
	i := strings.Index(page, "oc get gpupools.opengpuaas.io -o jsonpath=")
	save, _, found := strings.Cut(page[max(i, 0):], " > teams.txt")
	if i < 0 || !found {
		l.Fatal("the page does not save the pools and the teams")
	}
	l.file("save.sh", save+" > teams.txt\n")
	l.file("backup-time.txt", l.c.Now.Format(time.RFC3339))
	l.file("sleep", "#!/bin/bash\n")
	l.file("restore-pools.sh", pagescript.Script(l.T, "restore-pools.sh"))
	if out, failed := l.bash("save.sh"); failed {
		l.Fatalf("the backup failed: %s", out)
	}
	l.c.Now = poolTime("11:00")
	for name := range l.c.Pools {
		l.c.Pools[name] = newPoolObject("new-"+name, v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false)})
	}
	clear(l.c.Teams)
}

func (l *lostPools) file(name, body string) {
	l.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, name), []byte(body), 0o700); err != nil { //nolint:gosec // executable stubs of the test
		l.Fatal(err)
	}
}

// saved changes the saved pools, as an administrator does with an editor.
func (l *lostPools) saved(change func(string) string) {
	l.Helper()
	b, err := os.ReadFile(filepath.Join(l.dir, "pools.txt"))
	if err != nil {
		l.Fatal(err)
	}
	l.file("pools.txt", change(string(b)))
}

func (l *lostPools) bash(args ...string) (out string, failed bool) {
	l.Helper()
	c, err := l.c.stored()
	if err != nil {
		l.Fatal(err)
	}
	l.c = c
	return pagescript.Run(l.T, l.dir, func(args []string, in []byte, out io.Writer) error {
		if l.before != nil {
			l.before(strings.Join(args, " "))
		}
		return l.c.oc(args, in, out)
	}, args...)
}

// restore runs restore-pools.sh and checks what holds after every run, whatever
// happened: a pool that is open charges, from now on, what it charged at the
// backup, in the same currency; and DONE is said only when all are open.
func (l *lostPools) restore(args ...string) (out string, open []string) {
	l.Helper()
	out, failed := l.bash(append([]string{"restore-pools.sh"}, args...)...)
	for _, name := range sortedKeys(l.c.Pools) {
		if l.pool(name).Spec.SwitchedOn(false) {
			open = append(open, name)
			l.sameCharge(name, out)
		}
	}
	if done := strings.HasSuffix(out, "\nDONE\n"); done == failed || done != (len(open) == len(l.c.Pools)) {
		l.Errorf("failed = %v with %v open of %d pools, says:\n%s", failed, open, len(l.c.Pools), out)
	}
	return out, open
}

func (l *lostPools) sameCharge(name, out string) {
	l.Helper()
	for at := l.c.Now.Add(time.Minute); at.Before(l.c.Now.AddDate(0, 0, 40)); at = at.Add(12 * time.Hour) {
		if got, want := charge(l.pool(name), at), charge(l.charged[name], at); got != want {
			l.Errorf("pool %s is in service and charges %s at %s, want %s as at the backup; the script says:\n%s", name, got, at.Format(time.RFC3339), want, out)
			return
		}
	}
}

// charge is what an hour of a slice and of a card costs on p at the time at, for
// a namespace of no level and of each level that the tests name, as the product
// writes it in a billing record: by both clocks, and by the rule of a price whose
// currency was not known.
func charge(p *v1alpha1.GPUPool, at time.Time) string {
	var held []string
	for i, hold := range []billing.Record{aSlice, aCard} {
		for _, level := range []string{"", "gold", "free.tier"} {
			w := billedAt(p, hold, level, at)
			held = append(held, fmt.Sprintf("%s of level %q: %v a GB-hour, %v a card-hour x %v in %q",
				[]string{"a slice", "a card"}[i], level, w.PerGBHour, w.PerCardHour, w.Factor, w.Currency))
		}
	}
	return strings.Join(held, "; ")
}

// billedAt is the price in the billing record of hold, of level, on p at the time at.
func billedAt(p *v1alpha1.GPUPool, hold billing.Record, level string, at time.Time) billing.Weights {
	r, _ := billing.Next(hold, billing.Observation{Now: at, Holding: true, HeldSince: at, AttrsKnown: true,
		Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed, Level: level}, Tariff: billing.PoolTariff(p)})
	return r.Intervals[len(r.Intervals)-1].Weights
}

// seenAt is a price as the controller stores it: seen at the time at, in currency
// ("?": it could not be read).
func seenAt(at string, p v1alpha1.PriceWeight, currency string) v1alpha1.AppliedPriceWeight {
	a := v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: metav1.NewTime(poolTime(at)), Currency: currency}
	if currency == "?" {
		a.Currency, a.CurrencyUnread = "", true
	}
	return a
}

// lists gives the pool gpu the applied prices node, and server by the other clock
// when there are any, with settings that say the same.
func (l *lostPools) lists(node, server []v1alpha1.AppliedPriceWeight) {
	l.Helper()
	l.listsOf("gpu", node, server)
}

func (l *lostPools) listsOf(name string, node, server []v1alpha1.AppliedPriceWeight) {
	l.Helper()
	p := l.pool(name)
	p.Spec.Pricing, p.Status.AppliedPricing, p.Status.PricingByServerClock = nil, node, nil
	if server != nil {
		p.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: server}
	}
	for _, a := range slices.Concat(node, server) {
		if !slices.ContainsFunc(p.Spec.Pricing, func(w v1alpha1.PriceWeight) bool { return w.From.Equal(&a.From) }) {
			p.Spec.Pricing = append(p.Spec.Pricing, a.PriceWeight)
		}
	}
	l.c.Pools[name]["spec"], l.c.Pools[name]["status"] = asJSON(p.Spec), asJSON(p.Status)
}

func asJSON(v any) (m map[string]any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	return m
}

func gbPrice(from time.Time, gb string) v1alpha1.PriceWeight {
	return v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: gb}
}

// withFactors is p with factors, as gold=1.5.
func withFactors(p v1alpha1.PriceWeight, factors ...string) v1alpha1.PriceWeight {
	p.LevelFactors = nil
	for _, f := range factors {
		level, factor, _ := strings.Cut(f, "=")
		p.LevelFactors = append(p.LevelFactors, v1alpha1.LevelFactor{Level: level, Factor: factor})
	}
	return p
}

func (l *lostPools) says(out string, want ...string) {
	l.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			l.Errorf("the script does not say %q:\n%s", w, out)
		}
	}
}

// Prices of the tests: since the summer, since the autumn, and to come.
var (
	summer, autumn, january = poolTime("00:00").AddDate(0, -6, 0), poolTime("00:00").AddDate(0, -2, 0), poolTime("00:00").AddDate(0, 0, 12)
)

func onePool(prices ...v1alpha1.PriceWeight) map[string][]v1alpha1.PriceWeight {
	return map[string][]v1alpha1.PriceWeight{"gpu": prices}
}

// TestRestorePoolsKeepsTheCurrency: the currency of the installation was
// changed after the price of a pool, and the pool is lost. Its prices come back
// in their own currency, whatever is set now, and nobody has to set anything.
func TestRestorePoolsKeepsTheCurrency(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, was, is string }{
		{"the same", "EUR", "EUR"},
		{"another currency", "EUR", "USD"},
		{"cost units before", "", "EUR"},
		{"another installation, without a currency", "EUR", ""},
		{"the setting is no currency", "EUR", "euro"},
		{"the setting has a space", "EUR", "EUR USD"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, tt.was, onePool(gbPrice(summer, "3"), gbPrice(autumn, "2"), gbPrice(january, "2.5")))
			l.backup()
			l.c.Currency = tt.is
			out, open := l.restore()
			if len(open) != 1 || strings.Contains(out, "CHECK") {
				t.Fatalf("open: %v, want it back in service without a question:\n%s", open, out)
			}
			// From its old date the older price would count for the hours since the loss.
			if got := charge(l.pool("gpu"), poolTime("10:59")); got != charge(&v1alpha1.GPUPool{}, l.c.Now) {
				t.Errorf("before the restore it charges %s, want no price: the hours in between are billed by hand", got)
			}
			// The settings are the saved ones: a tool that applies them again changes nothing.
			if got, want := l.pool("gpu").Spec, l.charged["gpu"].Spec; !equality.Semantic.DeepEqual(got, want) {
				t.Errorf("settings %+v, want %+v", got, want)
			}
			l.c.Now = poolTime("12:00")
			l.control("gpu")
			l.sameCharge("gpu", out)
			out, _ = l.restore()
			l.says(out, "same       pool gpu")
		})
	}
}

// TestRestorePoolsPrices: what a pool charged can be other than its settings
// say, and comes back all the same.
func TestRestorePoolsPrices(t *testing.T) {
	t.Parallel()
	card := gbPrice(autumn, "2")
	card.CostPerCardHour = "7"
	for name, change := range map[string]func(l *lostPools){
		"no price":         func(*lostPools) {},
		"a card price too": func(l *lostPools) { l.edit("gpu", card) },
		"a card price alone": func(l *lostPools) {
			l.edit("gpu", v1alpha1.PriceWeight{From: metav1.NewTime(summer), CostPerCardHour: "7"})
		},
		"one in force, one before, to come": func(l *lostPools) { l.edit("gpu", gbPrice(january, "4"), gbPrice(summer, "3"), gbPrice(autumn, "2")) },
		"only one to come":                  func(l *lostPools) { l.edit("gpu", gbPrice(january, "4")) },
		"factors, one free": func(l *lostPools) {
			l.edit("gpu", withFactors(gbPrice(summer, "3"), "gold=2"), withFactors(card, "gold=1.5", "free.tier=0"), withFactors(gbPrice(january, "4"), "gold=0.5"))
		},
		"a price to come, for its factors alone": func(l *lostPools) {
			l.edit("gpu", withFactors(gbPrice(autumn, "2"), "gold=1.5"), withFactors(gbPrice(january, "2"), "gold=2"))
		},
		"factors taken away by the price in force": func(l *lostPools) { l.edit("gpu", withFactors(gbPrice(summer, "2"), "gold=1.5"), gbPrice(autumn, "2")) },
		"an edit of the factors in force, ignored": func(l *lostPools) {
			l.edit("gpu", withFactors(gbPrice(summer, "2"), "gold=1.5"))
			l.edit("gpu", withFactors(gbPrice(summer, "2"), "gold=3"))
		},
		"one that came since": func(l *lostPools) { l.edit("gpu", gbPrice(summer, "3"), gbPrice(poolTime("10:30"), "2")) },
		"two currencies": func(l *lostPools) {
			l.edit("gpu", gbPrice(summer, "2"))
			l.c.Currency = "GBP"
			l.edit("gpu", gbPrice(summer, "2"), gbPrice(january, "9"))
		},
		"an edit of the price in force, ignored": func(l *lostPools) {
			l.edit("gpu", gbPrice(summer, "2"))
			l.edit("gpu", gbPrice(summer, "5"))
		},
		"the price in force taken out of the settings": func(l *lostPools) {
			l.edit("gpu", gbPrice(summer, "2"))
			l.edit("gpu")
		},
		"a price replaced within a second": func(l *lostPools) {
			l.edit("gpu", gbPrice(summer, "3"))
			l.edit("gpu", gbPrice(summer, "3"), gbPrice(autumn, "2"))
		},
		"a price that is over, of an unknown currency": func(l *lostPools) {
			l.c.Unread = true
			l.edit("gpu", gbPrice(summer, "3"))
			l.c.Unread, l.c.Now = false, poolTime("10:10")
			l.edit("gpu", gbPrice(summer, "3"), gbPrice(autumn, "2"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool())
			change(l)
			if name != "one that came since" {
				l.c.Now = poolTime("10:20")
			}
			l.backup()
			l.c.Currency = "USD"
			if out, open := l.restore(); len(open) != 1 {
				t.Errorf("the pool stays closed:\n%s", out)
			}
			l.c.Now = poolTime("12:00")
			l.control("gpu")
			l.sameCharge("gpu", "")
		})
	}
}

// TestRestorePoolsOldPriceInForce: an older date was added after another, so its
// price replaced it. In one second the controller takes the later date, so the
// settings cannot come back as they are: the script names the date to take out.
func TestRestorePoolsOldPriceInForce(t *testing.T) {
	t.Parallel()
	l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "5")))
	l.edit("gpu", gbPrice(autumn, "5"), gbPrice(summer, "2"))
	l.c.Now = poolTime("10:10")
	l.backup()
	out, open := l.restore()
	if len(open) != 0 || len(l.pool("gpu").Spec.Pricing) != 0 {
		t.Fatalf("open: %v, want it closed and without a price", open)
	}
	date := autumn.Format(time.RFC3339)
	l.says(out, "take the prices of these dates out of its settings in pools.txt", date, "in force: 2 a GB-hour")
	l.saved(func(s string) string { return strings.Replace(s, `{"costPerGBHour":"5","from":"`+date+`"},`, "", 1) })
	if out, open = l.restore(); len(open) != 1 {
		t.Errorf("without the old price it stays closed:\n%s", out)
	}
}

// TestRestorePoolsCurrencyNotKnown: a backup that does not say the currency, or
// a price whose currency the controller had not been able to read. Nothing is
// guessed: the administrator names it.
func TestRestorePoolsCurrencyNotKnown(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(l *lostPools){
		"a backup without the applied prices": func(l *lostPools) {
			l.backup()
			l.saved(func(s string) string {
				return strings.Join(strings.Split(strings.TrimSuffix(s, "\n"), "\t")[:3], "\t") + "\n"
			})
		},
		"saved before the controller saw the price": func(l *lostPools) {
			delete(l.c.Pools["gpu"], "status")
			l.backup()
		},
		"the currency was not read": func(l *lostPools) {
			l.c.Unread = true
			l.edit("gpu", gbPrice(summer, "2"), gbPrice(poolTime("09:00"), "1"), gbPrice(january, "9"))
			l.backup()
			l.c.Unread = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(summer, "2")))
			lose(l)
			l.c.Currency = "USD"
			for _, args := range [][]string{nil, {"other=EUR"}} {
				out, open := l.restore(args...)
				if len(open) != 0 || len(l.pool("gpu").Status.AppliedPricing) != 0 {
					t.Fatalf("a price in a currency that nobody knows, open: %v:\n%s", open, out)
				}
				l.says(out, "bash restore-pools.sh gpu=EUR", "in a currency that is not known")
			}
			for arg, currency := range map[string]string{"gpu=EUR": "EUR", "gpu=none": ""} {
				c, err := l.c.stored()
				if err != nil {
					t.Fatal(err)
				}
				want := &v1alpha1.GPUPool{Spec: l.charged["gpu"].Spec}
				for _, p := range want.Spec.Pricing {
					want.Status.AppliedPricing = append(want.Status.AppliedPricing, v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From, Currency: currency})
				}
				named := &lostPools{T: t, dir: l.dir, charged: map[string]*v1alpha1.GPUPool{"gpu": want}, c: c}
				if name == "the currency was not read" { // it counted only where it costs less
					arg += ":full"
				}
				if out, open := named.restore(arg); len(open) != 1 {
					t.Errorf("with %s it stays closed:\n%s", arg, out)
				}
			}
		})
	}
	t.Run("not a currency", func(t *testing.T) {
		t.Parallel()
		l := newLostPools(t, "EUR", onePool(gbPrice(summer, "2")))
		l.backup()
		for _, arg := range []string{"gpu", "gpu=euro", "gpu=", "=EUR", "gpu=EUR:all", "gpu:full"} {
			out, failed := l.bash("restore-pools.sh", arg)
			if !failed || !l.pool("gpu").Spec.SwitchedOn(false) {
				t.Errorf("%s: failed = %v, want a stop before anything is written:\n%s", arg, failed, out)
			}
			l.says(out, "STOPPED: '"+arg+"' is not")
		}
	})
}

// TestRestorePoolsOfTwoClocks: the clocks differed when the prices were changed,
// and the pool had two lists of prices: an hour costs the lower, now as then.
func TestRestorePoolsOfTwoClocks(t *testing.T) {
	t.Parallel()
	for name, other := range map[string][]v1alpha1.AppliedPriceWeight{
		"the same from now on": {{PriceWeight: gbPrice(autumn, "2"), EffectiveFrom: metav1.NewTime(poolTime("08:20")), Currency: "EUR"}},
		"another factor":       {{PriceWeight: withFactors(gbPrice(autumn, "2"), "gold=2"), EffectiveFrom: metav1.NewTime(poolTime("08:20")), Currency: "EUR"}},
		"no price by one":      {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
			field(l.c.Pools["gpu"], "status").(map[string]any)["pricingByServerClock"] = v1alpha1.PricingByClock{Applied: other} //nolint:errcheck,forcetypeassert // written by this test
			l.backup()
			l.c.Currency = "USD"
			if name == "no price by one" { // its settings have a price that this clock had not seen: its currency is not known
				out, open := l.restore()
				if len(open) != 0 {
					t.Errorf("open:\n%s", out)
				}
				l.says(out, "bash restore-pools.sh gpu=EUR", "by the other clock")
				return
			}
			out, open := l.restore()
			if two := l.pool("gpu").Status.PricingByServerClock != nil; len(open) != 1 || two != (name != "the same from now on") {
				t.Errorf("open: %v, two lists: %v:\n%s", open, two, out)
			}
		})
	}
}

// TestRestorePoolsOfTwoClocksInTwoCurrencies: a slice paid by the price of one clock,
// a whole card by that of the other, in another currency. The restore gives both the
// same start, which would change what the card pays, so nothing is written until the
// administrator names one of the two; then its list alone is charged.
// TestRestorePoolsSettlesAsTheProduct has every other case.
func TestRestorePoolsOfTwoClocksInTwoCurrencies(t *testing.T) {
	t.Parallel()
	free, card, next := gbPrice(autumn, "0"), gbPrice(autumn, "3"), gbPrice(january, "9")
	free.CostPerCardHour, card.CostPerCardHour = "8", "7"
	card = withFactors(card, "gold=1.5", "free.tier=0")
	node := []v1alpha1.AppliedPriceWeight{seenAt("08:20", free, "USD"), seenAt("08:00", next, "USD")}
	server := []v1alpha1.AppliedPriceWeight{seenAt("08:00", card, ""), seenAt("08:00", next, "")}
	node[1].EffectiveFrom, server[1].EffectiveFrom = next.From, next.From
	l := newLostPools(t, "EUR", onePool())
	l.lists(node, server)
	l.backup()
	l.c.Currency = "GBP"
	out, open := l.restore("gpu=GBP")
	if p := l.pool("gpu"); len(open) != 0 || len(p.Status.AppliedPricing) != 0 || len(p.Spec.Pricing) != 0 {
		t.Fatalf("a price is written, and what the product charged is not kept, open: %v:\n%s", open, out)
	}
	l.says(out, "pool gpu stays closed", "for a slice 0 a GB-hour in USD, and for a whole card 7 a card-hour in cost units; of level free.tier for a slice 0 a GB-hour in USD, and for a whole card 7 a card-hour x 0 in cost units.", "Neither currency alone charges all of that", "gpu=USD or bash restore-pools.sh gpu=none")
	for name, one := range map[string][]v1alpha1.AppliedPriceWeight{"USD": node, "none": server} {
		named := l.again(v1alpha1.GPUPoolStatus{AppliedPricing: one})
		if out, open := named.restore("gpu=" + name); len(open) != 1 || named.pool("gpu").Status.PricingByServerClock != nil {
			t.Errorf("named %s: open %v:\n%s", name, open, out)
		}
		named.runsAgain("gpu=" + name)
	}
}

// runsAgain is a second run half an hour later with the same answer: the hours since
// the restore are at the prices that the administrator chose, so nothing is said of them.
func (l *lostPools) runsAgain(args ...string) {
	l.Helper()
	l.c.Now = l.c.Now.Add(30 * time.Minute)
	if out, _ := l.restore(args...); strings.Contains(out, "CHECK") {
		l.Errorf("a second run finds fault with the first:\n%s", out)
	}
}

// again is the same backup before another restore, after which the pool gpu has
// to charge what the status want does.
func (l *lostPools) again(want v1alpha1.GPUPoolStatus) *lostPools {
	l.Helper()
	c, err := l.c.stored()
	if err != nil {
		l.Fatal(err)
	}
	return &lostPools{T: l.T, dir: l.dir, c: c, charged: map[string]*v1alpha1.GPUPool{"gpu": {Spec: l.charged["gpu"].Spec, Status: want}}}
}

// waiting are applied prices the last of which waits for its currency, with what
// counts until then.
type waiting struct {
	name         string
	node, server []v1alpha1.AppliedPriceWeight
	unseen       []v1alpha1.PriceWeight // only in the settings: the controller did not see them
	says         string                 // at the backup
	named        bool                   // restore it too: told that it counts in full, and without it (one clock)
}

func waitingPrices() []waiting {
	type list = []v1alpha1.AppliedPriceWeight
	one, three := gbPrice(summer, "1"), gbPrice(autumn, "3")
	half := gbPrice(autumn.AddDate(0, 0, -7), "0.5")
	cards, dear := gbPrice(summer, "1"), gbPrice(autumn, "3")
	cards.CostPerCardHour, dear.CostPerCardHour = "10", "5"
	const eur = " a GB-hour, none a card-hour, in EUR"
	const orThree = ", or 3 a GB-hour, none a card-hour where that costs less"
	return []waiting{
		{"a rise", list{seenAt("08:00", one, "EUR"), seenAt("09:00", three, "?")}, nil, nil, "1" + eur + orThree, true},
		{"a rise from cost units", list{seenAt("08:00", one, ""), seenAt("09:00", three, "?")}, nil, nil, "1 a GB-hour, none a card-hour, in cost units" + orThree, false},
		{"a fall", list{seenAt("08:00", three, "EUR"), seenAt("09:00", gbPrice(autumn.AddDate(0, 0, 7), "1"), "?")}, nil, nil, "3" + eur + ", or 1 a GB-hour, none a card-hour where that costs less", false},
		{"several in a row", list{seenAt("08:00", one, "EUR"), seenAt("08:30", half, "?"), seenAt("09:00", three, "?")}, nil, nil,
			"1" + eur + ", or 0.5 a GB-hour, none a card-hour where that costs less" + orThree, false},
		{"only cards pay less", list{seenAt("08:00", cards, "EUR"), seenAt("09:00", dear, "?")}, nil, nil,
			"1 a GB-hour, 10 a card-hour, in EUR, or 3 a GB-hour, 5 a card-hour where that costs less", false},
		{"only a level pays less", list{seenAt("08:00", withFactors(gbPrice(summer, "2"), "gold=3"), "EUR"), seenAt("09:00", withFactors(three, "gold=1"), "?")}, nil, nil,
			"2 a GB-hour, none a card-hour, in EUR, x 3 for level gold, or 3 a GB-hour, none a card-hour, x 1 for level gold where that costs less", false},
		{"the controller never saw it", list{seenAt("08:00", one, "EUR")}, nil, []v1alpha1.PriceWeight{three}, "1" + eur + orThree, true},
		{"by both clocks", list{seenAt("08:00", one, "EUR"), seenAt("09:00", three, "?")}, list{seenAt("08:20", one, "EUR"), seenAt("09:00", three, "?")}, nil, "1" + eur + orThree, false},
		{"by both clocks, in two currencies", list{seenAt("08:20", one, "USD"), seenAt("09:00", three, "?")}, list{seenAt("08:00", one, "EUR"), seenAt("09:00", three, "?")}, nil,
			"1 a GB-hour, none a card-hour, in USD since 2026-12-20T08:20:00Z, or 3 a GB-hour, none a card-hour since 2026-12-20T09:00:00Z where that costs less", true},
	}
}

// TestRestorePoolsWaitingPrice: a price whose currency could not be read costs an
// hour only where it is less than the price before. A restore that is told the
// currency would make it count in full, also a rise: it does so only when the
// administrator says that too, or puts the price before back without it.
func TestRestorePoolsWaitingPrice(t *testing.T) {
	t.Parallel()
	for _, tt := range waitingPrices() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool())
			l.lists(tt.node, tt.server)
			if tt.unseen != nil {
				p := l.pool("gpu")
				p.Spec.Pricing = append(p.Spec.Pricing, tt.unseen...)
				l.c.Pools["gpu"]["spec"] = asJSON(p.Spec)
			}
			l.backup()
			out, open := l.restore("gpu=EUR")
			if p := l.pool("gpu"); len(open) != 0 || len(p.Status.AppliedPricing) != 0 || len(p.Spec.Pricing) != 0 {
				t.Fatalf("a price that did not count in full is written, open: %v:\n%s", open, out)
			}
			l.says(out, "pool gpu stays closed", "bash restore-pools.sh gpu=EUR:full", "in force: "+tt.says)
			if !tt.named {
				return
			}
			last := slices.MaxFunc(l.charged["gpu"].Spec.Pricing, func(a, b v1alpha1.PriceWeight) int { return a.From.Compare(b.From.Time) })
			full := l.again(v1alpha1.GPUPoolStatus{AppliedPricing: []v1alpha1.AppliedPriceWeight{seenAt("09:00", last, "EUR")}})
			if out, open := full.restore("gpu=EUR:full"); len(open) != 1 {
				t.Errorf("told that it counts in full it stays closed:\n%s", out)
			}
			full.runsAgain("gpu=EUR:full")
			if tt.server != nil {
				return
			}
			before := l.again(l.charged["gpu"].Status)
			before.saved(func(s string) string {
				return regexp.MustCompile(`,\{[^{}]*"from":"`+last.From.UTC().Format(time.RFC3339)+`"[^{}]*\}`).ReplaceAllString(s, "")
			})
			if out, open := before.restore(); len(open) != 1 {
				t.Errorf("without the price that waited it stays closed:\n%s", out)
			}
		})
	}
}

// TestRestorePoolsPriceReadBefore: a price that waited and was read before the
// backup counts in full there, and one that is still to come had no hour yet:
// neither needs more than its currency.
func TestRestorePoolsPriceReadBefore(t *testing.T) {
	t.Parallel()
	one, three, nine := seenAt("08:00", gbPrice(summer, "1"), "EUR"), gbPrice(autumn, "3"), seenAt("08:00", gbPrice(january, "9"), "?")
	nine.EffectiveFrom = nine.From
	for name, tt := range map[string]struct {
		node []v1alpha1.AppliedPriceWeight
		args []string
	}{
		"read since": {[]v1alpha1.AppliedPriceWeight{one, seenAt("09:00", three, "?"), seenAt("09:10", three, "EUR")}, nil},
		"to come":    {[]v1alpha1.AppliedPriceWeight{one, nine}, []string{"gpu=EUR"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool())
			l.lists(tt.node, nil)
			l.backup()
			if name == "to come" { // it has its currency now
				a := &l.charged["gpu"].Status.AppliedPricing[1]
				a.Currency, a.CurrencyUnread = "EUR", false
			}
			if out, open := l.restore(tt.args...); len(open) != 1 {
				t.Errorf("it stays closed:\n%s", out)
			}
		})
	}
}

// TestRestorePoolsPricedAgainBefore: a tool that applies the settings from Git
// makes the lost pool again with its prices, and the controller gives them the
// currency of today, before anybody restores. The pool gets the saved prices, and
// the script says which hours were billed at the others.
func TestRestorePoolsPricedAgainBefore(t *testing.T) {
	t.Parallel()
	for _, down := range []bool{false, true} {
		l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2"), gbPrice(january, "4")))
		l.backup()
		l.c.Currency = "USD"
		l.edit("gpu", gbPrice(autumn, "2"), gbPrice(january, "9"))
		l.asMade("gpu")
		l.c.Now, l.c.Down = poolTime("11:20"), down
		out, open := l.restore()
		if len(open) != 1 {
			t.Fatalf("it stays closed:\n%s", out)
		}
		l.says(out, wrongPeriods, period("11:00", "11:20", "2", "USD", "2", "EUR"))
	}
}

const wrongPeriods = "CHECK      pool gpu was billed at other prices than those of the backup. All it was billed at until now:\n"

// period is a line of CHECK: the price that was billed, and the saved one, "" when
// that is the same.
func period(from, to, billed, currency, saved, savedCurrency string) string {
	at := func(clock string) string {
		if len(clock) == len("11:00") {
			return poolTime(clock).Format(time.RFC3339)
		}
		return clock
	}
	price := func(gb, currency string) string { return gb + " a GB-hour, none a card-hour, in " + currency }
	line := "             " + at(from) + " to " + at(to) + ": billed " + price(billed, currency) + "; at the backup "
	if saved == "" {
		return line + "the same\n"
	}
	return line + price(saved, savedCurrency) + "\n"
}

// TestRestorePoolsNamesTheWrongHours: a pool was billed before the restore, and
// not at one price only. CHECK has each period with the price billed and the one
// of the backup at that time: the administrator corrects a bill with it.
func TestRestorePoolsNamesTheWrongHours(t *testing.T) {
	t.Parallel()
	half := poolTime("11:30")
	two, four := gbPrice(autumn, "2"), gbPrice(half, "4")
	silent := func(l *lostPools) { // the first half hour in USD, then the right price in EUR
		l.edit("gpu", two)
		l.c.Now, l.c.Currency = poolTime("11:10"), "EUR"
		l.edit("gpu", two, four)
	}
	older := func(l *lostPools) {
		l.edit("gpu", two)
		l.c.Now = half
		l.edit("gpu", two, gbPrice(summer, "7"))
	}
	olderWant := period("11:00", "11:30", "2", "USD", "2", "EUR") + period("11:30", "12:00", "7", "USD", "2", "EUR")
	silentWant := period("11:00", "11:30", "2", "USD", "2", "EUR") + period("11:30", "12:00", "4", "EUR", "", "")
	for _, tt := range []struct {
		name  string
		saved []v1alpha1.PriceWeight
		bill  func(l *lostPools)
		kept  bool // somebody changed the new pool: it is not a lost one
		want  string
	}{
		{"two prices, both wrong", []v1alpha1.PriceWeight{two, four}, func(l *lostPools) { l.edit("gpu", two, four) }, false,
			period("11:00", "11:30", "2", "USD", "2", "EUR") + period("11:30", "12:00", "4", "USD", "4", "EUR")},
		{"only the first is wrong", []v1alpha1.PriceWeight{two, four}, silent, false, silentWant},
		{"only the first is wrong, in a pool that is kept", []v1alpha1.PriceWeight{two, four}, silent, true, silentWant},
		{"the saved price changes, the one billed does not", []v1alpha1.PriceWeight{two, four}, func(l *lostPools) { l.edit("gpu", two) }, false,
			period("11:00", "11:30", "2", "USD", "2", "EUR") + period("11:30", "12:00", "2", "USD", "4", "EUR")},
		{"an older date, seen later", []v1alpha1.PriceWeight{two}, older, false, olderWant},
		{"an older date, seen later, in a pool that is kept", []v1alpha1.PriceWeight{two}, older, true, olderWant},
		{"only a factor is wrong", []v1alpha1.PriceWeight{withFactors(two, "gold=1.5", "free.tier=0")}, func(l *lostPools) {
			l.c.Currency = "EUR"
			l.edit("gpu", withFactors(two, "gold=2", "free.tier=0"))
		}, false, strings.NewReplacer("EUR; at", "EUR, x 0 for level free.tier, x 2 for level gold; at", "EUR\n", "EUR, x 0 for level free.tier, x 1.5 for level gold\n").
			Replace(period("11:00", "12:00", "2", "EUR", "2", "EUR"))},
		{"the factors are gone for a while", []v1alpha1.PriceWeight{withFactors(two, "gold=1.5")}, func(l *lostPools) {
			l.c.Currency = "EUR"
			l.edit("gpu", two)
			l.c.Now = half
			l.edit("gpu", two, withFactors(gbPrice(half, "2"), "gold=1.5"))
		}, true, strings.Replace(period("11:00", "11:30", "2", "EUR", "2", "EUR"), "EUR\n", "EUR, x 1.5 for level gold\n", 1) +
			strings.Replace(period("11:30", "12:00", "2", "EUR", "", ""), "; at", ", x 1.5 for level gold; at", 1)},
		{"the same factors in another order", []v1alpha1.PriceWeight{withFactors(two, "gold=1.5", "free.tier=0")}, func(l *lostPools) {
			l.c.Currency = "EUR"
			l.edit("gpu", withFactors(two, "free.tier=0", "gold=1.5"))
		}, false, ""},
		{"no price yet at the backup", []v1alpha1.PriceWeight{four}, func(l *lostPools) { l.edit("gpu", two) }, false,
			strings.Replace(period("11:00", "11:30", "2", "USD", "2", "EUR"), "backup 2 a GB-hour, none a card-hour, in EUR", "backup no price", 1) +
				period("11:30", "12:00", "2", "USD", "4", "EUR")},
		{"the backup does not say the currency, the command does", []v1alpha1.PriceWeight{two}, func(l *lostPools) {
			l.saved(func(s string) string { return strings.Replace(s, `"currency":"EUR"`, `"currencyUnread":true`, 1) })
			l.edit("gpu", two)
			l.c.Now, l.c.Currency = half, "EUR"
			l.edit("gpu", two, four)
		}, false, strings.ReplaceAll(period("11:00", "11:30", "2", "USD", "2", "EUR")+period("11:30", "12:00", "4", "EUR", "2", "EUR"),
			"backup 2 a GB-hour, none a card-hour, in EUR", "backup no price")}, // the lost pool charged nothing before its currency was read
		{"billed at a rise that was not read", []v1alpha1.PriceWeight{two}, func(l *lostPools) {
			l.c.Currency = "EUR"
			l.edit("gpu", gbPrice(summer, "1"))
			l.c.Now, l.c.Unread = half, true
			l.edit("gpu", gbPrice(summer, "1"), gbPrice(autumn, "3"))
		}, false, period("11:00", "11:30", "1", "EUR", "2", "EUR") +
			strings.Replace(period("11:30", "12:00", "1", "EUR", "2", "EUR"), ";", ", or 3 a GB-hour, none a card-hour where that costs less;", 1)},
		{"billed in a currency that was not read", []v1alpha1.PriceWeight{two}, func(l *lostPools) {
			l.c.Unread = true
			l.edit("gpu", two)
		}, false, strings.Replace(period("11:00", "12:00", "2", "EUR", "2", "EUR"), "billed 2 a GB-hour, none a card-hour, in EUR", "billed no price", 1)},
		{"the saved price waited for its currency, in a pool that is kept", []v1alpha1.PriceWeight{gbPrice(summer, "1"), gbPrice(poolTime("09:00"), "3")}, func(l *lostPools) {
			l.saved(func(s string) string {
				i := strings.LastIndex(s, `"currency":"EUR"`)
				return s[:i] + `"currencyUnread":true` + s[i+len(`"currency":"EUR"`):]
			})
			l.edit("gpu", gbPrice(summer, "3"))
		}, true, strings.Replace(period("11:00", "12:00", "3", "USD", "1", "EUR"), "EUR\n", "EUR, or 3 a GB-hour, none a card-hour where that costs less\n", 1)},
		{"the saved prices were in two currencies, in a pool that is kept", []v1alpha1.PriceWeight{two}, func(l *lostPools) {
			l.saved(func(s string) string {
				return regexp.MustCompile(`"appliedPricing":\[[^]]*\]`).ReplaceAllString(s, `$0,"pricingByServerClock":{"applied":[{"costPerGBHour":"5","currency":"GBP","effectiveFrom":"2026-12-20T07:00:00Z","from":"`+two.From.UTC().Format(time.RFC3339)+`"}]}`)
			})
			l.edit("gpu", two)
		}, true, strings.Replace(period("11:00", "12:00", "2", "USD", "2", "EUR"), "EUR\n", "EUR since 2026-12-20T08:00:00Z, or 5 a GB-hour, none a card-hour, in GBP since 2026-12-20T07:00:00Z by the other clock\n", 1)},
		{"the clock of the controller was ahead", []v1alpha1.PriceWeight{two}, func(l *lostPools) {
			l.c.Now = poolTime("12:05")
			l.edit("gpu", two)
		}, false, period("12:05", "the restore", "2", "USD", "2", "EUR")},
		{"all were right", []v1alpha1.PriceWeight{two, four}, func(l *lostPools) {
			l.c.Currency = "EUR"
			l.edit("gpu", two, four)
		}, false, ""},
		{"by two clocks", []v1alpha1.PriceWeight{two}, func(l *lostPools) {
			l.c.Currency = "EUR"
			l.edit("gpu", two)
			field(l.c.Pools["gpu"], "status").(map[string]any)["pricingByServerClock"] = v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{ //nolint:errcheck,forcetypeassert // written by this test
				{PriceWeight: gbPrice(autumn, "1"), EffectiveFrom: metav1.NewTime(poolTime("11:00")), Currency: "EUR"},
				{PriceWeight: gbPrice(half, "2"), EffectiveFrom: metav1.NewTime(half), Currency: "EUR"},
			}}
		}, false, strings.Replace(period("11:00", "11:30", "2", "EUR", "2", "EUR"), ";", ", or 1 a GB-hour, none a card-hour, in EUR by the other clock;", 1) +
			period("11:30", "12:00", "2", "EUR", "", "")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(tt.saved...))
			l.backup()
			l.c.Currency = "USD"
			tt.bill(l)
			if !tt.kept {
				l.asMade("gpu")
			}
			l.c.Now = poolTime("12:00")
			if !strings.Contains(tt.name, "ahead") {
				l.control("gpu")
			}
			var out string
			if tt.kept { // in service at its own price
				out, _ = l.bash("restore-pools.sh", "gpu=EUR")
			} else {
				out, _ = l.restore("gpu=EUR")
			}
			_, got, _ := strings.Cut(out, wrongPeriods)
			for i, line := range strings.SplitAfter(got, "\n") {
				if !strings.HasPrefix(line, "   ") {
					got = strings.Join(strings.SplitAfter(got, "\n")[:i], "")
					break
				}
			}
			if !strings.HasSuffix(out, "\nDONE\n") || got != tt.want || strings.Contains(out, "CHECK") != (tt.want != "") {
				t.Errorf("CHECK names\n%swant\n%sthe script says:\n%s", got, tt.want, out)
			}
		})
	}
}

// TestRestorePoolsOpenedMeanwhile: somebody opens the closed pool, or it is made
// again, before the script has put it back. It is closed before anything else.
func TestRestorePoolsOpenedMeanwhile(t *testing.T) {
	t.Parallel()
	for _, madeAgain := range []bool{false, true} {
		t.Run(fmt.Sprintf("made again: %v", madeAgain), func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
			l.backup()
			opened := false
			l.before = func(call string) {
				spec := l.pool("gpu").Spec
				if !opened && !spec.SwitchedOn(false) {
					opened, spec.Enabled = true, new(true)
					if madeAgain {
						l.c.Pools["gpu"] = newPoolObject("third", spec)
					} else if err := l.c.put("gpu", field(newPoolObject("", spec), "spec")); err != nil {
						t.Error(err)
					}
				}
				if strings.Contains(call, "--subresource=status") && l.pool("gpu").Spec.SwitchedOn(false) {
					t.Error("it writes the status of a pool that is open")
				}
			}
			if out, open := l.restore(); len(open) != 1 || !opened {
				t.Errorf("opened meanwhile: %v, open at the end: %v:\n%s", opened, open, out)
			}
		})
	}
}

// TestRestorePoolsPricedAndChanged: the same, and somebody has changed the new
// pool since: it is not a lost one any more, and is in service. The script
// leaves it alone, and says that its prices are not those of the backup.
func TestRestorePoolsPricedAndChanged(t *testing.T) {
	t.Parallel()
	l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
	l.backup()
	l.c.Currency = "USD"
	l.edit("gpu", gbPrice(autumn, "2"))
	out, failed := l.bash("restore-pools.sh")
	if failed {
		t.Errorf("a pool that is left alone stops the restore:\n%s", out)
	}
	l.says(out, "CHECK      pool gpu", "in EUR", "in USD")
}

// TestRestorePoolsAtEveryPoint: a pool comes back while the controller stops,
// starts or runs and somebody sets another currency. Each of these happens
// before and after every write of the script in turn. A running reservation of
// the closed pool never has another price than the saved one.
func TestRestorePoolsAtEveryPoint(t *testing.T) {
	t.Parallel()
	// It is closed, gets its prices, its settings, its price to come again when
	// the controller has seen that first, and opens; nothing follows the last.
	const points = 2*5 - 1
	for name, happens := range map[string]func(c *restoreCluster){
		"the currency changes":                         func(c *restoreCluster) { c.Currency = "USD" },
		"the controller stops":                         func(c *restoreCluster) { c.Down = true },
		"the controller starts, in the other currency": func(c *restoreCluster) { c.Down, c.Currency = false, "USD" },
	} {
		for at := 1; at <= points; at++ {
			t.Run(fmt.Sprintf("%s at %d", name, at), func(t *testing.T) {
				t.Parallel()
				l := newLostPools(t, "EUR", onePool(gbPrice(summer, "3"), gbPrice(autumn, "2"), gbPrice(january, "4")))
				l.backup()
				l.c.Down = strings.Contains(name, "starts")
				point, wrote := 0, false
				var since metav1.Time // the prices count, in the pool as first written
				l.before = func(call string) {
					l.c.Now = l.c.Now.Add(time.Second)
					write := strings.HasPrefix(call, "patch")
					if write || wrote {
						if point++; point == at {
							happens(&l.c)
						}
					}
					wrote = write
					if point >= at {
						l.control("gpu")
					}
					if got, want := charge(l.pool("gpu"), l.c.Now), charge(l.charged["gpu"], l.c.Now); got != want && got != charge(&v1alpha1.GPUPool{}, l.c.Now) {
						t.Errorf("before %.60q it bills %s, want %s", call, got, want)
					}
					if applied := l.pool("gpu").Status.AppliedPricing; since.IsZero() && len(applied) > 0 {
						since = applied[0].EffectiveFrom
					}
				}
				if out, open := l.restore(); len(open) != 1 || strings.Contains(out, "CHECK") {
					t.Errorf("open: %v:\n%s", open, out)
				}
				if got := l.pool("gpu").Status.AppliedPricing[0].EffectiveFrom; !got.Equal(&since) {
					t.Errorf("the prices count from %s, then from %s: that splits every running record once more", since, got)
				}
				if point != points && point != points-2 {
					t.Errorf("%d points, want %d, or 2 less when the prices are written once", point, points)
				}
			})
		}
	}
}

// TestRestorePoolsOfTwoCurrencies: two lost pools, each with its own currency,
// and a missing team come back in one run.
func TestRestorePoolsOfTwoCurrencies(t *testing.T) {
	t.Parallel()
	l := newLostPools(t, "EUR", map[string][]v1alpha1.PriceWeight{"eur": {gbPrice(autumn, "2"), gbPrice(january, "4")}, "usd": nil})
	l.c.Currency = "USD"
	l.edit("usd", gbPrice(autumn, "2"), gbPrice(january, "4"))
	l.backup()
	l.c.Currency = "GBP"
	if out, open := l.restore(); len(open) != 2 || len(l.c.Teams) != 1 {
		t.Errorf("open: %v, teams: %v:\n%s", open, l.c.Teams, out)
	}
}

// TestRestorePoolsEditedMeanwhile: somebody gives a closed pool another price,
// or opens it, after the script has put it back. The script opens it only with
// what it checked: the settings, and the applied prices, each also alone.
func TestRestorePoolsEditedMeanwhile(t *testing.T) {
	t.Parallel()
	edit := func(l *lostPools) { l.edit("gpu", gbPrice(autumn, "2"), gbPrice(l.c.Now, "20")) }
	const looks, opens = "get gpureservations.opengpuaas.io", "patch gpupools.opengpuaas.io gpu"
	for _, tt := range []struct {
		name, point string
		change      func(l *lostPools)
		billed      bool // the other price was applied
	}{
		{"before the last look", looks, edit, true},
		{"after the last look", opens, edit, true},
		{"the settings alone, the controller does not run", looks, func(l *lostPools) {
			l.c.Down = true
			edit(l)
		}, false},
		{"the applied prices alone", looks, func(l *lostPools) {
			l.c.Down = true
			field(l.c.Pools["gpu"], "status").(map[string]any)["appliedPricing"].([]any)[0].(map[string]any)["costPerGBHour"] = "20" //nolint:errcheck,forcetypeassert // written by this test
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
			l.backup()
			l.before = func(call string) {
				if strings.HasPrefix(call, tt.point) && (tt.point == looks || strings.Contains(call, `/restore":null`)) {
					l.before = nil
					tt.change(l)
				}
			}
			out, open := l.restore()
			if len(open) != 0 {
				t.Errorf("open with a price that nobody checked:\n%s", out)
			}
			l.says(out, "pool gpu stays closed: it was changed while this script ran")
			l.c.Now = poolTime("11:20")
			if out, open = l.restore(); len(open) != 1 {
				t.Errorf("the next run leaves it closed:\n%s", out)
			}
			if strings.Contains(out, wrongPeriods) != tt.billed || strings.Contains(out, "billed 20 a GB-hour") != tt.billed {
				t.Errorf("CHECK, want one: %v:\n%s", tt.billed, out)
			}
		})
	}
}

// TestRestorePoolsSwitchedOff: a pool that was switched off at the backup is
// put back, and stays off.
func TestRestorePoolsSwitchedOff(t *testing.T) {
	t.Parallel()
	l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
	spec := l.pool("gpu").Spec
	spec.Enabled = new(false)
	if err := l.c.put("gpu", field(newPoolObject("", spec), "spec")); err != nil {
		t.Fatal(err)
	}
	l.backup()
	out, failed := l.bash("restore-pools.sh")
	if p := l.pool("gpu"); failed || p.Spec.SwitchedOn(false) || len(p.Annotations) != 0 {
		t.Errorf("failed: %v, enabled: %v, marks: %v, want it back, switched off:\n%s", failed, p.Spec.Enabled, p.Annotations, out)
	}
	l.sameCharge("gpu", out)
}

// TestRestorePoolsInterrupted: a write that fails, or a pool that somebody
// else writes meanwhile, leaves nothing wrong at any point (restore checks
// it), and the next run finishes.
func TestRestorePoolsInterrupted(t *testing.T) {
	t.Parallel()
	for at := range 9 { // 0: another writer; two pools have four writes each
		t.Run(strconv.Itoa(at), func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", map[string][]v1alpha1.PriceWeight{"a": {gbPrice(autumn, "2")}, "b": {gbPrice(summer, "3"), gbPrice(autumn, "1")}})
			l.backup()
			l.c.Currency = "USD"
			l.c.FailAt, l.c.Clash = at, at == 0
			out, failed := l.bash("restore-pools.sh")
			if closing := at <= 2; closing && !failed || failed == strings.HasSuffix(out, "\nDONE\n") {
				t.Fatalf("failed = %v after an error, says:\n%s", failed, out)
			}
			for name := range l.c.Pools {
				// Not reached yet: as the controller made it, open and without a price.
				if p := l.pool(name); p.Spec.SwitchedOn(false) && len(p.Spec.Pricing) > 0 {
					l.sameCharge(name, out)
				}
			}
			if at == 0 { // the other writer has it now: it is kept, and shown
				out, failed := l.bash("restore-pools.sh")
				if failed {
					t.Errorf("the next run fails:\n%s", out)
				}
				l.says(out, "DIFFERENT  pool a: kept", "CHECK      pool a", "put back   pool b")
				return
			}
			if out, open := l.restore(); len(open) != 2 {
				t.Errorf("the next run leaves %v open, want both:\n%s", open, out)
			}
		})
	}
}

// TestRestorePoolsRefusals: without a right time, with a date that cannot be
// compared, or when the pool does not take its settings, nothing opens.
func TestRestorePoolsRefusals(t *testing.T) {
	t.Parallel()
	l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
	l.backup()
	l.file("backup-time.txt", "2026-12-21T10:00:00Z")
	if out, _ := l.bash("restore-pools.sh"); !strings.Contains(out, "STOPPED: the time of the backup") {
		t.Errorf("a backup of tomorrow: %s", out)
	}
	l.file("backup-time.txt", "2026-12-20T10:00:00Z")
	utc, zone := autumn.Format(time.RFC3339), autumn.In(time.FixedZone("", 7200)).Format(time.RFC3339)
	l.saved(func(s string) string { return strings.Replace(s, utc, zone, 1) })
	out, open := l.restore()
	if len(open) != 0 {
		t.Error("open with a date that cannot be compared")
	}
	l.says(out, "write these dates of pools.txt in UTC", zone)
	l.saved(func(s string) string { return strings.Replace(s, zone, utc, 1) })
	l.before = func(call string) { // another tool takes its settings away again
		if strings.HasPrefix(call, "get gpupools.opengpuaas.io gpu") {
			spec := l.pool("gpu").Spec
			spec.DisplayName = "of the tool"
			l.c.Pools["gpu"]["spec"] = field(newPoolObject("", spec), "spec")
		}
	}
	if out, open = l.restore(); len(open) != 0 {
		t.Errorf("open without its saved settings:\n%s", out)
	}
	l.says(out, "its settings or its prices do not stay as they were saved")
	l.before = nil
	if out, open := l.restore(); len(open) != 1 {
		t.Errorf("with the date in UTC it stays closed:\n%s", out)
	}
}

// off is a discount from a date.
func off(from time.Time, percent string) v1alpha1.TeamDiscount {
	return v1alpha1.TeamDiscount{From: metav1.NewTime(from), Percent: percent}
}

// TestRestorePoolsTeamDiscounts: a team that was lost, or made again, has less
// off for a while, or something else. The script says so for each period since
// the backup, since the hours have a price and no other list has them.
func TestRestorePoolsTeamDiscounts(t *testing.T) {
	t.Parallel()
	const check = "CHECK      team red did not have the discounts of the backup. All it had off since the backup:\n"
	period := func(from, to, had, saved string) string {
		return "             " + poolTime(from).Format(time.RFC3339) + " to " + poolTime(to).Format(time.RFC3339) + ": " + had + "; at the backup " + saved + "\n"
	}
	now := func(had, saved string) string {
		return "             from now on: " + had + "; at the backup " + saved + "\n"
	}
	half := poolTime("11:30")
	again := func(discounts ...v1alpha1.TeamDiscount) func(l *lostPools) {
		return func(l *lostPools) { l.team("new-red", discounts...) }
	}
	for _, tt := range []struct {
		name  string
		saved []v1alpha1.TeamDiscount
		after func(l *lostPools) // from the loss, 11:00, to the restore, 12:00
		says  string             // of the team
		want  string             // of CHECK
	}{
		{"none", nil, nil, "added      team red", ""},
		{"nothing off is no discount", []v1alpha1.TeamDiscount{off(autumn, "0")}, nil, "added      team red", ""},
		{"one, lost", []v1alpha1.TeamDiscount{off(autumn, "12.5")}, nil, "added      team red",
			period("10:00", "12:00", "nothing off", "12.5 % off") + now("12.5 % off", "the same")},
		{"all of it, lost", []v1alpha1.TeamDiscount{off(autumn, "100")}, nil, "added      team red",
			period("10:00", "12:00", "nothing off", "100 % off") + now("100 % off", "the same")},
		{"one to come, lost", []v1alpha1.TeamDiscount{off(january, "20")}, nil, "added      team red", ""},
		{"one that began since, lost", []v1alpha1.TeamDiscount{off(summer, "10"), off(half, "20"), off(january, "0")}, nil, "added      team red",
			period("10:00", "11:30", "nothing off", "10 % off") + period("11:30", "12:00", "nothing off", "20 % off") +
				now("20 % off, 0 % off from 2027-01-01T00:00:00Z", "the same")},
		{"made again as it was", []v1alpha1.TeamDiscount{off(autumn, "12.5")}, again(off(autumn, "12.5")), "same       team red",
			period("10:00", "11:00", "nothing off", "12.5 % off") + period("11:00", "12:00", "12.5 % off", "the same") + now("12.5 % off", "the same")},
		{"made again with another", []v1alpha1.TeamDiscount{off(autumn, "12.5")}, again(off(autumn, "5")), "DIFFERENT  team red: kept",
			period("10:00", "11:00", "nothing off", "12.5 % off") + period("11:00", "12:00", "5 % off", "12.5 % off") + now("5 % off", "12.5 % off")},
		{"made again without", []v1alpha1.TeamDiscount{off(autumn, "12.5")}, again(), "DIFFERENT  team red: kept",
			period("10:00", "12:00", "nothing off", "12.5 % off") + now("nothing off", "12.5 % off")},
		{"made again with one that it did not have", nil, again(off(autumn, "5")), "DIFFERENT  team red: kept",
			period("10:00", "11:00", "nothing off", "the same") + period("11:00", "12:00", "5 % off", "nothing off") + now("5 % off", "nothing off")},
		{"made again, one to come is missing", []v1alpha1.TeamDiscount{off(january, "20")}, again(), "DIFFERENT  team red: kept",
			period("10:00", "12:00", "nothing off", "the same") + now("nothing off", "nothing off, 20 % off from 2027-01-01T00:00:00Z")},
		{"made again, written another way", []v1alpha1.TeamDiscount{off(autumn, "12.5")}, again(off(autumn, "12.50")), "DIFFERENT  team red: kept",
			period("10:00", "11:00", "nothing off", "12.5 % off") + period("11:00", "12:00", "12.5 % off", "the same") + now("12.5 % off", "the same")},
		{"never lost, changed since", []v1alpha1.TeamDiscount{off(autumn, "12.5")}, func(l *lostPools) { l.team("old-red", off(autumn, "12.5"), off(half, "50")) },
			"DIFFERENT  team red: kept", ""},
		{"made again, by two clocks", []v1alpha1.TeamDiscount{off(autumn, "12.5")}, func(l *lostPools) {
			l.team("new-red")
			l.c.Teams["red"]["status"] = v1alpha1.GPUTeamStatus{DiscountsByServerClock: &v1alpha1.DiscountsByClock{Applied: []v1alpha1.AppliedTeamDiscount{
				{TeamDiscount: off(autumn, "12.5"), EffectiveFrom: metav1.NewTime(half)}}}}
		}, "DIFFERENT  team red: kept",
			period("10:00", "11:30", "nothing off", "12.5 % off") + period("11:30", "12:00", "12.5 % off", "the same") + now("12.5 % off", "the same")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "", onePool())
			l.team("old-red", tt.saved...)
			l.backup()
			if tt.after != nil {
				tt.after(l)
			}
			l.c.Now = poolTime("12:00")
			out, open := l.restore()
			_, got, _ := strings.Cut(out, check)
			got, _, _ = strings.Cut(got, "enabled=")
			if len(open) != 1 || got != tt.want || strings.Contains(out, "CHECK") != (tt.want != "") {
				t.Errorf("CHECK names\n%swant\n%sthe script says:\n%s", got, tt.want, out)
			}
			l.says(out, tt.says)
		})
	}
}

// TestRestorePoolsFactorAndDiscount: a pool billed at another factor and a team
// without its discount: each has its own list, and neither hides the other.
func TestRestorePoolsFactorAndDiscount(t *testing.T) {
	t.Parallel()
	l := newLostPools(t, "EUR", onePool(withFactors(gbPrice(autumn, "2"), "gold=1.5")))
	l.team("old-red", off(autumn, "12.5"))
	l.backup()
	l.edit("gpu", withFactors(gbPrice(autumn, "2"), "gold=3"))
	l.asMade("gpu")
	l.c.Now = poolTime("12:00")
	out, open := l.restore()
	if len(open) != 1 {
		t.Errorf("open: %v, want the pool", open)
	}
	l.says(out, wrongPeriods+strings.NewReplacer("EUR; at", "EUR, x 3 for level gold; at", "EUR\n", "EUR, x 1.5 for level gold\n").Replace(period("11:00", "12:00", "2", "EUR", "2", "EUR")),
		"All it had off since the backup:\n             2026-12-20T10:00:00Z to 2026-12-20T12:00:00Z: nothing off; at the backup 12.5 % off\n             from now on: 12.5 % off; at the backup the same\n")
}

// TestRestorePoolsUnpricedDiscount: a pool and its team are lost together. The
// record has no discount for the hours without a price, so the line of
// unpriced.sh has none: the right bill takes the one that CHECK has "at the
// backup", and the guide says so.
func TestRestorePoolsUnpricedDiscount(t *testing.T) {
	t.Parallel()
	l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
	l.team("old-red", off(autumn, "12.5"))
	l.backup()
	l.c.Now = poolTime("12:00")
	end := metav1.NewTime(l.c.Now)
	l.c.Records = []v1alpha1.GPUUsageRecord{{Spec: v1alpha1.GPUUsageRecordSpec{
		Reservation: v1alpha1.UsageReservationRef{Namespace: "ns", Name: "r"}, Pool: "gpu", Memory: resource.MustParse("20Gi"),
		Intervals: []v1alpha1.UsageInterval{{Start: metav1.NewTime(poolTime("11:00")), End: &end, Team: "red"}},
	}}}
	out, open := l.restore()
	if len(open) != 1 {
		t.Errorf("open: %v, want the pool", open)
	}
	l.says(out, "2026-12-20T10:00:00Z to 2026-12-20T12:00:00Z: nothing off; at the backup 12.5 % off")
	l.file("unpriced.sh", pagescript.Script(t, "unpriced.sh"))
	out, _ = l.bash("unpriced.sh")
	if want := "BY HAND  ns/r, team red: 2026-12-20T11:00:00Z to 2026-12-20T12:00:00Z, 1.0000 hours, memory 20Gi, saved price 2 a GB-hour, in EUR\nDONE\n"; out != want {
		t.Errorf("unpriced.sh says:\n%s\nwant:\n%s", out, want)
	}
	if rule := `bill the hours of that period with the discount "at the backup", whatever the line shows`; !strings.Contains(pagescript.Page(t), rule) {
		t.Errorf("the guide does not say: %s", rule)
	}
}

// TestRestorePoolsTeamStopped: a team whose settings alone would give it another
// discount than it had is not added, and one whose discounts the controller does
// not take over is not passed over: the pools stay closed until that is settled.
func TestRestorePoolsTeamStopped(t *testing.T) {
	t.Parallel()
	const notAdded = "STOPPED    team red is not added: with its settings in teams.txt it would not have what it had off"
	for _, tt := range []struct {
		name        string
		saved, then []v1alpha1.TeamDiscount // then: an edit at 09:00
		old, right  string                  // what the administrator changes in teams.txt
	}{
		{"an edit that was ignored", []v1alpha1.TeamDiscount{off(autumn, "10")}, []v1alpha1.TeamDiscount{off(autumn, "20")}, `"percent":"20"`, `"percent":"10"`},
		{"an older date, added later", []v1alpha1.TeamDiscount{off(autumn, "20")}, []v1alpha1.TeamDiscount{off(summer, "5"), off(autumn, "20")},
			`,{"from":"` + autumn.Format(time.RFC3339) + `","percent":"20"}`, ""},
		{"a removal that was ignored", []v1alpha1.TeamDiscount{off(autumn, "10")}, nil, `"team":"red"`,
			`"team":"red","discounts":[{"from":"` + autumn.Format(time.RFC3339) + `","percent":"10"}]`},
		{"a date with a time zone", []v1alpha1.TeamDiscount{off(autumn, "10")}, []v1alpha1.TeamDiscount{off(autumn, "10")}, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "", onePool())
			l.team("old-red", tt.saved...)
			l.c.Now = poolTime("09:00")
			l.team("old-red", tt.then...)
			l.c.Now = poolTime("10:00")
			l.backup()
			change := func(old, right string) {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(l.dir, "teams.txt"))
				spec, status, _ := strings.Cut(string(b), "\t{\"appliedDiscounts\"")
				if err != nil || !strings.Contains(spec, old) {
					t.Fatalf("%v, teams.txt has no %s:\n%s", err, old, b)
				}
				l.file("teams.txt", strings.Replace(spec, old, right, 1)+"\t{\"appliedDiscounts\""+status)
			}
			want := notAdded
			if tt.old == "" {
				tt.old, tt.right = autumn.In(time.FixedZone("", 7200)).Format(time.RFC3339), autumn.Format(time.RFC3339)
				change(tt.right, tt.old)
				want = "STOPPED    team red is not added: write these dates of teams.txt in UTC, as 2026-12-31T00:00:00Z, and run it again: " + tt.old
			}
			out, open := l.restore()
			if len(open) != 0 || len(l.c.Teams) != 0 {
				t.Errorf("open: %v, teams: %v:\n%s", open, l.c.Teams, out)
			}
			l.says(out, want)
			change(tt.old, tt.right)
			if out, open = l.restore(); len(open) != 1 || len(l.c.Teams) != 1 {
				t.Errorf("with the settings corrected, open: %v, teams: %v:\n%s", open, l.c.Teams, out)
			}
			l.says(out, "added      team red", "from now on: ", "; at the backup the same")
		})
	}
	t.Run("the controller does not run", func(t *testing.T) {
		t.Parallel()
		l := newLostPools(t, "", onePool())
		l.team("old-red", off(autumn, "12.5"))
		l.backup()
		l.c.Down = true
		out, open := l.restore()
		if len(open) != 0 {
			t.Errorf("open: %v", open)
		}
		l.says(out, "STOPPED    team red: the controller does not take over its discounts")
		l.c.Down, l.c.Now = false, poolTime("11:20")
		if err := l.c.controlTeam("red"); err != nil {
			t.Fatal(err)
		}
		l.c.Now = poolTime("12:00")
		if out, open = l.restore(); len(open) != 1 {
			t.Errorf("open: %v, want the pool", open)
		}
		l.says(out, "2026-12-20T10:00:00Z to 2026-12-20T11:20:00Z: nothing off; at the backup 12.5 % off")
	})
}

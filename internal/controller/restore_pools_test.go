package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// Tests of restore-pools.sh of docs/admin/backup-and-restore.md: a pool that was
// lost is in service again only when it charges what it charged, in the same
// currency. They run the page's own commands with bash; oc is this test binary
// (restoreStub), which keeps the cluster in files, and after each write the
// controller's applyPricing looks at the pool, as the publisher does.

// restoreCluster is that cluster: cluster.json in the folder of the backup.
type restoreCluster struct {
	Now      time.Time                 // of the API server and of the controller
	Currency string                    // the parameter billingCurrency
	Unread   bool                      // the controller cannot read it
	Down     bool                      // the controller does not run
	FailAt   int                       // the write of a pool that fails, counted down; 0: none
	Clash    bool                      // somebody else writes a pool before the next write of the script
	Pools    map[string]map[string]any // as the API server has them
	Teams    map[string]any
}

func readCluster(dir string) (c restoreCluster, err error) {
	b, err := os.ReadFile(filepath.Join(dir, "cluster.json"))
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	return c, err
}

func (c restoreCluster) write(dir string) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "cluster.json"), b, 0o600)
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
	applyPricing(p, &st, c.Now, func() (string, bool) { // as liveCurrency
		currency, err := billing.ParseCurrency(c.Currency)
		return currency, err == nil && !c.Unread
	})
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

// put is a write of the spec of the pool name, then a pass of the controller.
func (c restoreCluster) put(name string, spec any) error {
	meta := field(c.Pools[name], "metadata").(map[string]any)      //nolint:errcheck,forcetypeassert // written by this test
	version, err := strconv.Atoi(meta["resourceVersion"].(string)) //nolint:errcheck,forcetypeassert // written by this test
	if err != nil {
		return err
	}
	meta["resourceVersion"], meta["generation"] = strconv.Itoa(version+1), meta["generation"].(float64)+1 //nolint:errcheck,forcetypeassert // written by this test
	c.Pools[name]["spec"] = spec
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

// restoreStub answers one call of oc from cluster.json of its folder.
func restoreStub(args []string) error {
	c, err := readCluster(".")
	if err != nil {
		return err
	}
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
	case call == "get gpureservations.opengpuaas.io -A":
		o = map[string]any{"items": []any{}}
	case strings.HasPrefix(call, "get gputeams.opengpuaas.io "):
		if o = c.Teams[words[2]]; o == nil {
			return nil // --ignore-not-found
		}
	case strings.HasPrefix(call, "get gpupools.opengpuaas.io "):
		if o = c.Pools[words[2]]; c.Pools[words[2]] == nil {
			return errors.New("not found")
		}
	case strings.HasPrefix(call, "patch gpupools.opengpuaas.io ") && words[3] == "--type=merge":
		return c.patch(words[2], flags["-p"])
	case strings.HasPrefix(call, "create "):
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &o); err != nil {
			return err
		}
		if words[1] != "--dry-run=client" {
			c.Teams[fmt.Sprint(field(o, "metadata.name"))] = o
			return c.write(".")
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
		return tmpl.Execute(os.Stdout, o)
	case "jsonpath":
		_, err := fmt.Print(jsonPath(text, o))
		return err
	}
	return fmt.Errorf("unexpected output of %q", args)
}

func (c restoreCluster) patch(name, body string) error {
	if c.FailAt--; c.FailAt == 0 {
		return errors.Join(errors.New("injected"), c.write("."))
	}
	var p struct {
		Metadata struct {
			ResourceVersion string
			Annotations     map[string]any
		}
		Spec map[string]any
	}
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		return err
	}
	pool := c.Pools[name]
	if c.Clash {
		c.Clash = false
		if err := c.put(name, pool["spec"]); err != nil {
			return err
		}
	}
	if p.Metadata.ResourceVersion != field(pool, "metadata.resourceVersion") {
		return errors.Join(errors.New("conflict"), c.write("."))
	}
	marks, _ := field(pool, "metadata.annotations").(map[string]any)
	if marks == nil {
		marks = map[string]any{}
	}
	for k, v := range p.Metadata.Annotations {
		if marks[k] = v; v == nil {
			delete(marks, k)
		}
	}
	pool["metadata"].(map[string]any)["annotations"] = marks //nolint:errcheck,forcetypeassert // written by this test
	spec := pool["spec"].(map[string]any)                    //nolint:errcheck,forcetypeassert // written by this test
	for k, v := range p.Spec {
		spec[k] = v
	}
	return errors.Join(c.put(name, spec), c.write("."))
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
	charged map[string]*billing.Tariff // what each pool charged at the backup
	c       restoreCluster
}

// newLostPools is a cluster at 10:00 with the pools of prices, each seen by the
// controller at 08:00, by when the currency was that of the site.
func newLostPools(t *testing.T, currency string, prices map[string][]v1alpha1.PriceWeight) *lostPools {
	t.Helper()
	l := &lostPools{T: t, dir: t.TempDir(), charged: map[string]*billing.Tariff{}}
	l.c = restoreCluster{Now: poolTime("08:00"), Currency: currency, Pools: map[string]map[string]any{}, Teams: map[string]any{}}
	for name, p := range prices {
		l.c.Pools[name] = newPoolObject("old-"+name, v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: true, DisplayName: "Pool & <" + name + ">", Pricing: p})
		if err := l.c.control(name); err != nil {
			t.Fatal(err)
		}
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

// edit is an edit of the prices of a pool at the time and in the currency of
// the cluster now.
func (l *lostPools) edit(name string, prices ...v1alpha1.PriceWeight) {
	l.Helper()
	p, err := l.c.pool(name)
	if err != nil {
		l.Fatal(err)
	}
	p.Spec.Pricing = prices
	if err := l.c.put(name, field(newPoolObject("", p.Spec), "spec")); err != nil {
		l.Fatal(err)
	}
}

// backup saves the pools with the page's own command, then they are lost at
// 11:00, and made again by the controller: open, and without a price.
func (l *lostPools) backup() {
	l.Helper()
	for name := range l.c.Pools {
		p, err := l.c.pool(name)
		if err != nil {
			l.Fatal(err)
		}
		l.charged[name] = billing.PoolTariff(p)
	}
	page := restorePage(l.T)
	i := strings.Index(page, "oc get gpupools.opengpuaas.io -o jsonpath=")
	save, _, found := strings.Cut(page[max(i, 0):], " > pools.txt")
	if i < 0 || !found {
		l.Fatal("the page does not save the pools")
	}
	l.file("save.sh", save+" > pools.txt\n")
	l.file("backup-time.txt", l.c.Now.Format(time.RFC3339))
	l.file("teams.txt", "red\t{\"pools\":[]}\n")
	l.file("oc", "#!/bin/bash\nMSYS2_ARG_CONV_EXCL='*' OC_STUB=1 exec \"$OC_STUB_BIN\" \"$@\"\n")
	l.file("sleep", "#!/bin/bash\n")
	l.file("restore-pools.sh", pageHeredoc(l.T, "restore-pools.sh"))
	if out, failed := l.bash("save.sh"); failed {
		l.Fatalf("the backup failed: %s", out)
	}
	l.c.Now = poolTime("11:00")
	for name := range l.c.Pools {
		l.c.Pools[name] = newPoolObject("new-"+name, v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: true})
	}
}

func (l *lostPools) file(name, body string) {
	l.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, name), []byte(body), 0o700); err != nil { //nolint:gosec // executable stubs of the test
		l.Fatal(err)
	}
}

func restorePage(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("..", "..", "docs", "admin", "backup-and-restore.md"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(page), "\r\n", "\n")
}

// pageHeredoc is the script name as the page prints it.
func pageHeredoc(t *testing.T, name string) string {
	t.Helper()
	_, script, found := strings.Cut(restorePage(t), "cat > "+name+" <<'EOF'\n")
	script, _, ended := strings.Cut(script, "\n   EOF\n")
	if !found || !ended {
		t.Fatalf("the page does not print %s", name)
	}
	return strings.ReplaceAll("\n"+script+"\n", "\n   ", "\n")
}

func (l *lostPools) bash(args ...string) (out string, failed bool) {
	l.Helper()
	if err := l.c.write(l.dir); err != nil {
		l.Fatal(err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		l.Fatalf("bash is needed to run the page's script: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		l.Fatal(err)
	}
	cmd := exec.CommandContext(l.Context(), bash, args...)
	cmd.Dir = l.dir
	cmd.Env = append(os.Environ(), "OC_STUB_BIN="+self, "PATH="+l.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	b, err := cmd.CombinedOutput()
	c, readErr := readCluster(l.dir)
	if readErr != nil {
		l.Fatal(readErr)
	}
	l.c = c
	return strings.ReplaceAll(string(b), "\r\n", "\n"), err != nil
}

// restore runs restore-pools.sh and checks what holds after every run, whatever
// happened: a pool that is open charges, from now on, what it charged at the
// backup, in the same currency; and DONE is said only when all are open.
func (l *lostPools) restore(args ...string) (out string, open []string) {
	l.Helper()
	out, failed := l.bash(append([]string{"restore-pools.sh"}, args...)...)
	for _, name := range sortedKeys(l.c.Pools) {
		p, err := l.c.pool(name)
		if err != nil {
			l.Fatal(err)
		}
		if !p.Spec.Enabled {
			continue
		}
		open = append(open, name)
		l.sameCharge(name, billing.PoolTariff(p), out)
	}
	if done := strings.HasSuffix(out, "\nDONE\n"); done == failed || done != (len(open) == len(l.c.Pools)) {
		l.Errorf("failed = %v with %v open of %d pools, says:\n%s", failed, open, len(l.c.Pools), out)
	}
	return out, open
}

func (l *lostPools) sameCharge(name string, now *billing.Tariff, out string) {
	l.Helper()
	for at := l.c.Now.Add(time.Minute); at.Before(l.c.Now.AddDate(0, 0, 40)); at = at.Add(12 * time.Hour) {
		if got, want := charge(now, at), charge(l.charged[name], at); got != want {
			l.Errorf("pool %s is in service and charges %s at %s, want %s as at the backup; the script says:\n%s", name, got, at.Format(time.RFC3339), want, out)
			return
		}
	}
}

func charge(t *billing.Tariff, at time.Time) string {
	w, _ := t.At(at)
	return fmt.Sprintf("%v a GB-hour, %v a card-hour in %q", w.PerGBHour, w.PerCardHour, w.Currency)
}

func gbPrice(from time.Time, gb string) v1alpha1.PriceWeight {
	return v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: gb}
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
// changed after the price of a pool, and the pool is lost. Its price must not
// become one in the new currency: the pool stays closed until the currency is
// the old one, and once it is in service the setting changes nothing any more.
func TestRestorePoolsKeepsTheCurrency(t *testing.T) {
	for _, tt := range []struct{ name, was, is, says string }{
		{"another currency", "EUR", "USD", "Set the currency to EUR"},
		{"cost units before", "", "EUR", "Set the currency to none (cost units)"},
		{"another installation, without a currency", "EUR", "", "Set the currency to EUR"},
		{"the setting is no currency", "EUR", "euro", "Set the currency to EUR"},
		{"the setting has a space", "EUR", "EUR USD", "Set the currency to EUR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, tt.was, onePool(gbPrice(summer, "3"), gbPrice(autumn, "2"), gbPrice(january, "2.5")))
			l.backup()
			l.c.Currency = tt.is
			out, open := l.restore()
			p, _ := l.c.pool("gpu")
			if len(open) != 0 || len(p.Spec.Pricing) != 0 {
				t.Errorf("open: %v with the prices %v, want it closed and without a price: a running reservation would be billed by it", open, p.Spec.Pricing)
			}
			l.says(out, tt.says, "STOPPED: these pools stay closed: gpu")
			l.c.Currency = tt.was
			if out, open := l.restore(); len(open) != 1 {
				t.Fatalf("with the currency set back it stays closed:\n%s", out)
			}
			l.c.Currency = tt.is
			l.c.Now = poolTime("12:00")
			out, _ = l.restore() // again, with the other currency back
			l.says(out, "same       pool gpu")
		})
	}
}

// TestRestorePoolsWithTheSameCurrency: what comes back by itself.
func TestRestorePoolsWithTheSameCurrency(t *testing.T) {
	card := gbPrice(autumn, "2")
	card.CostPerCardHour = "7"
	for name, prices := range map[string][]v1alpha1.PriceWeight{
		"one price":                         {gbPrice(summer, "2")},
		"a card price too":                  {card},
		"a card price alone":                {{From: metav1.NewTime(summer), CostPerCardHour: "7"}},
		"one in force, one before, to come": {gbPrice(january, "4"), gbPrice(summer, "3"), gbPrice(autumn, "2")},
		"only one to come":                  {gbPrice(january, "4")},
		"a price that came since":           {gbPrice(summer, "3"), gbPrice(poolTime("10:30"), "2")},
		"no price":                          nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(prices...))
			l.backup()
			if out, open := l.restore(); len(open) != 1 {
				t.Errorf("the pool stays closed:\n%s", out)
			}
		})
	}
	t.Run("units before the currency", func(t *testing.T) {
		t.Parallel()
		l := newLostPools(t, "", onePool(gbPrice(summer, "3")))
		l.c.Currency = "EUR"
		l.edit("gpu", gbPrice(summer, "3"), gbPrice(poolTime("09:00"), "2")) // in EUR from 10:00
		l.backup()
		if out, open := l.restore(); len(open) != 1 {
			t.Errorf("a price that is over needs no currency, and the pool stays closed:\n%s", out)
		}
	})
}

// TestRestorePoolsByHand: the settings of these pools do not give back what
// they charged, whatever the currency is. The script opens none and shows what
// each charged; the administrator puts the prices in, each with its currency,
// and names the pool.
func TestRestorePoolsByHand(t *testing.T) {
	type step struct { // of the administrator, in the closed pool
		currency string
		prices   []v1alpha1.PriceWeight
	}
	now := gbPrice(poolTime("11:00"), "2")
	inForce := []step{{"EUR", []v1alpha1.PriceWeight{now}}}
	for _, tt := range []struct {
		name  string
		pool  func(l *lostPools)
		says  string
		steps []step
	}{
		{"two currencies", func(l *lostPools) {
			l.edit("gpu", gbPrice(summer, "2"))
			l.c.Currency = "USD"
			l.edit("gpu", gbPrice(summer, "2"), gbPrice(january, "9"))
		}, "from 2027-01-01T00:00:00Z: 9 a GB-hour, none a card-hour, in USD", []step{{"EUR", []v1alpha1.PriceWeight{now}}, {"USD", []v1alpha1.PriceWeight{now, gbPrice(january, "9")}}}},
		{"an edit of the price in force, ignored", func(l *lostPools) {
			l.edit("gpu", gbPrice(summer, "2"))
			l.edit("gpu", gbPrice(summer, "5"))
		}, "in force: 2 a GB-hour", inForce},
		{"the price in force taken out of the settings", func(l *lostPools) {
			l.edit("gpu", gbPrice(summer, "2"))
			l.edit("gpu")
		}, "in force: 2 a GB-hour", inForce},
		{"a price dated before the one it replaced", func(l *lostPools) {
			l.edit("gpu", gbPrice(autumn, "5"))
			l.c.Now = poolTime("10:10")
			l.edit("gpu", gbPrice(autumn, "5"), gbPrice(summer, "2"))
		}, "in force: 2 a GB-hour", inForce},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool())
			tt.pool(l)
			l.backup()
			l.c.Currency = "EUR"
			out, open := l.restore()
			if p, _ := l.c.pool("gpu"); len(open) != 0 || len(p.Spec.Pricing) != 0 {
				t.Fatalf("open: %v with the prices %v, want it closed and without a price", open, p.Spec.Pricing)
			}
			l.says(out, "bash restore-pools.sh gpu", tt.says)
			for _, s := range tt.steps {
				l.c.Currency = s.currency
				l.edit("gpu", s.prices...)
			}
			if out, open := l.restore("gpu"); len(open) != 1 {
				t.Errorf("with its prices put in by hand it stays closed:\n%s", out)
			}
			if p, _ := l.c.pool("gpu"); p.Spec.DisplayName != "Pool & <gpu>" || len(p.Spec.Pricing) != len(tt.steps[len(tt.steps)-1].prices) {
				t.Errorf("restored as %+v, want its saved settings with the prices put in by hand", p.Spec)
			}
		})
	}
}

// TestRestorePoolsCurrencyNotKnown: a backup that does not say the currency, or
// a price whose currency the controller had not been able to read. Nothing is
// guessed.
func TestRestorePoolsCurrencyNotKnown(t *testing.T) {
	for name, lose := range map[string]func(l *lostPools){
		"a backup without the applied prices": func(l *lostPools) {
			l.backup()
			b, err := os.ReadFile(filepath.Join(l.dir, "pools.txt"))
			if err != nil {
				l.Fatal(err)
			}
			l.file("pools.txt", strings.Join(strings.Split(strings.TrimSuffix(string(b), "\n"), "\t")[:3], "\t")+"\n")
		},
		"saved before the controller saw the price": func(l *lostPools) {
			delete(l.c.Pools["gpu"], "status")
			l.backup()
		},
		"the currency was not read": func(l *lostPools) {
			l.c.Unread = true
			l.edit("gpu", gbPrice(summer, "2"), gbPrice(poolTime("09:00"), "1"))
			l.backup()
			l.c.Unread = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(summer, "2")))
			lose(l)
			out, open := l.restore()
			if len(open) != 0 {
				t.Fatalf("open with a currency that nobody knows:\n%s", out)
			}
			l.says(out, "bash restore-pools.sh gpu")
			out, open = l.restore("gpu") // named without a price put in
			if len(open) != 0 {
				t.Errorf("open without a price:\n%s", out)
			}
			l.c.Unread = true
			l.edit("gpu", gbPrice(poolTime("11:00"), "2"))
			if out, open = l.restore("gpu"); len(open) != 0 {
				t.Errorf("open with a price whose currency was not read:\n%s", out)
			}
			l.c.Unread, l.c.Now = false, poolTime("11:05")
			if err := l.c.control("gpu"); err != nil {
				t.Fatal(err)
			}
			p, err := l.c.pool("gpu")
			if err != nil {
				t.Fatal(err)
			}
			l.charged["gpu"] = billing.PoolTariff(p) // the administrator decides here
			if got := charge(l.charged["gpu"], poolTime("12:00")); got != "2 a GB-hour, <nil> a card-hour in \"EUR\"" {
				t.Fatalf("the price put in by hand charges %s", got)
			}
			if out, open = l.restore("gpu"); len(open) != 1 {
				t.Errorf("with a price put in by hand it stays closed:\n%s", out)
			}
		})
	}
}

// TestRestorePoolsByHandChecked: naming a pool does not open it by itself. Its
// own prices must be those of the backup, with a currency that is known.
func TestRestorePoolsByHandChecked(t *testing.T) {
	for _, tt := range []struct {
		name  string
		wrong func(l *lostPools)
	}{
		{"no price put in", func(*lostPools) {}},
		{"another currency", func(l *lostPools) { l.c.Currency = "USD"; l.edit("gpu", gbPrice(poolTime("11:00"), "2")) }},
		{"another number", func(l *lostPools) { l.edit("gpu", gbPrice(poolTime("11:00"), "20")) }},
		{"a currency that cannot be read", func(l *lostPools) { l.c.Unread = true; l.edit("gpu", gbPrice(poolTime("11:00"), "2")) }},
		{"only from tomorrow", func(l *lostPools) { l.edit("gpu", gbPrice(poolTime("11:00").AddDate(0, 0, 1), "2")) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
			l.edit("gpu") // taken out of the settings, still in force
			l.backup()
			if out, open := l.restore(); len(open) != 0 {
				t.Fatalf("open with settings that have no price:\n%s", out)
			}
			tt.wrong(l)
			out, open := l.restore("gpu")
			if len(open) != 0 {
				t.Errorf("open:\n%s", out)
			}
			l.says(out, "its own prices are not those of the backup")
			l.c.Currency, l.c.Unread, l.c.Now = "EUR", false, poolTime("11:05")
			l.edit("gpu", gbPrice(poolTime("11:00"), "2"), gbPrice(poolTime("11:05"), "2"))
			if out, open := l.restore("gpu"); len(open) != 1 {
				t.Errorf("with the right price it stays closed:\n%s", out)
			}
		})
	}
}

// TestRestorePoolsAnnouncedPrice: the pool that was made again has another
// number for a date still to come. The saved settings replace it.
func TestRestorePoolsAnnouncedPrice(t *testing.T) {
	l := newLostPools(t, "EUR", onePool(gbPrice(january, "4")))
	l.backup()
	l.edit("gpu", gbPrice(january, "9"))
	field(l.c.Pools["gpu"], "metadata").(map[string]any)["generation"] = 1 //nolint:errcheck,forcetypeassert // written by this test
	if out, open := l.restore(); len(open) != 1 {
		t.Errorf("the pool stays closed:\n%s", out)
	}
}

// TestRestorePoolsOfTwoClocks: the clocks differed when the prices were changed,
// and the pool had two lists of prices: an hour cost the lower.
func TestRestorePoolsOfTwoClocks(t *testing.T) {
	for _, tt := range []struct {
		name, other string
		open        int
	}{{"the same from now on", "2", 1}, {"another price", "1", 0}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
			other := v1alpha1.AppliedPriceWeight{PriceWeight: gbPrice(autumn, tt.other), EffectiveFrom: metav1.NewTime(poolTime("08:20")), Currency: "EUR"}
			field(l.c.Pools["gpu"], "status").(map[string]any)["pricingByServerClock"] = v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{other}} //nolint:errcheck,forcetypeassert // written by this test
			l.backup()
			out, open := l.restore()
			if len(open) != tt.open {
				t.Errorf("%d pools open, want %d:\n%s", len(open), tt.open, out)
			}
			if tt.open == 0 {
				l.says(out, "by the other clock", "in force: 1 a GB-hour")
			}
		})
	}
}

// TestRestorePoolsPricedAgainBefore: a tool that applies the settings from Git
// makes the lost pool again with its prices, and the controller gives them the
// currency of today, before anybody restores. They are frozen: the pool goes
// into service only with a new price in the right currency.
func TestRestorePoolsPricedAgainBefore(t *testing.T) {
	l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
	l.backup()
	l.c.Currency = "USD"
	l.edit("gpu", gbPrice(autumn, "2"))
	field(l.c.Pools["gpu"], "metadata").(map[string]any)["generation"] = 1 //nolint:errcheck,forcetypeassert // written by this test
	out, open := l.restore()
	if len(open) != 0 {
		t.Fatal("open with a price in USD")
	}
	l.says(out, "bash restore-pools.sh gpu", "in USD", "in EUR")
	l.c.Currency = "EUR"
	if out, open = l.restore(); len(open) != 0 { // the currency alone does not help
		t.Fatalf("open with a price in USD:\n%s", out)
	}
	pricing := []any{map[string]any{"from": autumn.Format(time.RFC3339), "costPerGBHour": "2"}, map[string]any{"from": "2026-12-20T13:00:00+02:00", "costPerGBHour": "2"}}
	field(l.c.Pools["gpu"], "spec").(map[string]any)["pricing"] = pricing //nolint:errcheck,forcetypeassert // written by this test
	if err := l.c.control("gpu"); err != nil {
		t.Fatal(err)
	}
	if out, open = l.restore("gpu"); len(open) != 0 {
		t.Fatalf("open with a date that cannot be compared:\n%s", out)
	}
	l.says(out, "write these dates of its own prices in UTC", "2026-12-20T13:00:00+02:00")
	l.edit("gpu", gbPrice(autumn, "2"), gbPrice(poolTime("11:00"), "2"))
	if out, open = l.restore("gpu"); len(open) != 1 {
		t.Errorf("with the new price it stays closed:\n%s", out)
	}
}

// TestRestorePoolsPricedAndChanged: the same, and somebody has changed the new
// pool since: it is not a lost one any more, and is in service. The script
// leaves it alone, and says that its prices are not those of the backup.
func TestRestorePoolsPricedAndChanged(t *testing.T) {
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

// TestRestorePoolsOfTwoCurrencies: two pools, each with its own currency. The
// one that fits comes back, the other waits for its currency; neither run
// undoes the other.
func TestRestorePoolsOfTwoCurrencies(t *testing.T) {
	l := newLostPools(t, "EUR", map[string][]v1alpha1.PriceWeight{"eur": {gbPrice(autumn, "2")}, "usd": nil})
	l.c.Currency = "USD"
	l.edit("usd", gbPrice(autumn, "2"))
	l.backup()
	l.c.Currency = "EUR"
	out, open := l.restore()
	if !slices.Equal(open, []string{"eur"}) {
		t.Fatalf("open: %v, want eur alone:\n%s", open, out)
	}
	l.says(out, "Set the currency to USD")
	l.c.Currency = "USD"
	if out, open = l.restore(); len(open) != 2 {
		t.Errorf("open: %v, want both:\n%s", open, out)
	}
	if len(l.c.Teams) != 1 {
		t.Errorf("teams: %v, want the missing one added", l.c.Teams)
	}
}

// TestRestorePoolsControllerNotReady: the prices are written, but the
// controller does not run, or cannot read the currency. The pool stays closed
// until it has them, and the next run goes on.
func TestRestorePoolsControllerNotReady(t *testing.T) {
	for name, set := range map[string]func(c *restoreCluster, broken bool){
		"it does not run":              func(c *restoreCluster, broken bool) { c.Down = broken },
		"it cannot read the parameter": func(c *restoreCluster, broken bool) { c.Unread = broken },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", onePool(gbPrice(summer, "3"), gbPrice(autumn, "2"), gbPrice(january, "4")))
			l.backup()
			set(&l.c, true)
			out, open := l.restore()
			if len(open) != 0 {
				t.Fatalf("open before the controller has its prices:\n%s", out)
			}
			l.says(out, "run it again")
			if out, open = l.restore(); len(open) != 0 {
				t.Fatalf("open before the controller has its prices:\n%s", out)
			}
			set(&l.c, false)
			l.c.Now = poolTime("11:30")
			if err := l.c.control("gpu"); err != nil {
				t.Fatal(err)
			}
			l.c.Now = poolTime("11:31")
			if out, open = l.restore(); len(open) != 1 {
				t.Errorf("it stays closed once the controller has its prices:\n%s", out)
			}
		})
	}
}

// TestRestorePoolsInterrupted: a write that fails, or a pool that somebody
// else writes meanwhile, stops the script at any point. What is open is right
// (restore checks it), and the next run finishes.
func TestRestorePoolsInterrupted(t *testing.T) {
	for at := range 7 { // 0: another writer; two pools have three writes each
		t.Run(strconv.Itoa(at), func(t *testing.T) {
			t.Parallel()
			l := newLostPools(t, "EUR", map[string][]v1alpha1.PriceWeight{"a": {gbPrice(autumn, "2")}, "b": {gbPrice(summer, "3"), gbPrice(autumn, "1")}})
			l.backup()
			l.c.FailAt, l.c.Clash = at, at == 0
			if out, failed := l.bash("restore-pools.sh"); !failed || strings.Contains(out, "DONE") {
				t.Fatalf("failed = %v after an error, says:\n%s", failed, out)
			}
			for name := range l.c.Pools {
				p, err := l.c.pool(name)
				if err != nil {
					t.Fatal(err)
				}
				// Not reached yet: as the controller made it, open and without a price.
				if p.Spec.Enabled && len(p.Spec.Pricing) > 0 {
					l.sameCharge(name, billing.PoolTariff(p), "")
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

// TestRestorePoolsRefusals: without a right time or with a date that cannot be
// compared the script stops before it opens anything.
func TestRestorePoolsRefusals(t *testing.T) {
	l := newLostPools(t, "EUR", onePool(gbPrice(autumn, "2")))
	l.backup()
	l.file("backup-time.txt", "2026-12-21T10:00:00Z")
	if out, _ := l.bash("restore-pools.sh"); !strings.Contains(out, "STOPPED: the time of the backup") {
		t.Errorf("a backup of tomorrow: %s", out)
	}
	l.file("backup-time.txt", "2026-12-20T10:00:00Z")
	b, err := os.ReadFile(filepath.Join(l.dir, "pools.txt"))
	if err != nil {
		t.Fatal(err)
	}
	utc := autumn.Format(time.RFC3339)
	l.file("pools.txt", strings.Replace(string(b), utc, autumn.In(time.FixedZone("", 7200)).Format(time.RFC3339), 1))
	out, open := l.restore()
	if len(open) != 0 {
		t.Error("open with a date that cannot be compared")
	}
	l.says(out, "write these dates of pools.txt in UTC")
	l.file("pools.txt", string(b))
	if out, open := l.restore(); len(open) != 1 {
		t.Errorf("with the date in UTC it stays closed:\n%s", out)
	}
}

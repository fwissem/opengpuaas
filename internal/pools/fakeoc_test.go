package pools

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"

	"sigs.k8s.io/yaml"
)

// The fake oc of the tests of scripts/grant-rights.sh: this test binary,
// started by the stub oc with FAKE_OC naming a cluster file. It keeps real
// objects and renders the script's own templates on them, so that a test
// says what is in the cluster, not what oc prints.

// jsonObj is an object as JSON decodes it.
type jsonObj = map[string]any

// fakeCluster is the content of the cluster file.
type fakeCluster struct {
	Objects []jsonObj
	// Rules act on the calls whose arguments hold On.
	Rules []fakeRule
	Next  int  // the next uid and resourceVersion
	Dead  bool // no call is answered any more
	// others is the stub that answers the calls of the other scripts, which
	// run grant-rights.sh with OC=oc.
	others string
}

type fakeRule struct {
	On string
	// Do: "fail" the call; "dead", the call is done and then the API is gone;
	// "add" Object after the call; "swap", put it in the place of the one of
	// its kind and name after the call; "touch", change what the call deletes
	// just before it; "answer" Text.
	Do, Text string
	Object   jsonObj
	Skip     int // calls let through first
}

func TestMain(m *testing.M) {
	if file := os.Getenv("FAKE_OC"); file != "" {
		os.Exit(fakeOC(file, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func at(o any, keys ...string) any {
	for _, k := range keys {
		m, _ := o.(jsonObj)
		o = m[k]
	}
	return o
}

func str(o any, keys ...string) string { s, _ := at(o, keys...).(string); return s }

func (c *fakeCluster) stamp(o jsonObj, uid bool) {
	c.Next++
	meta := o["metadata"].(jsonObj)
	meta["resourceVersion"] = fmt.Sprint(1000 + c.Next)
	if uid {
		meta["uid"] = fmt.Sprintf("uid-%d", c.Next)
	}
}

func (c *fakeCluster) index(kind, ns, name string) int {
	return slices.IndexFunc(c.Objects, func(o jsonObj) bool {
		return strings.EqualFold(str(o, "kind"), kind) && str(o, "metadata", "namespace") == ns && str(o, "metadata", "name") == name
	})
}

// kindOf is the kind of a resource argument, lower case: roles,
// daemonsets.apps, opengpuaas.opengpuaas.io.
func kindOf(resource string) string {
	r, _, _ := strings.Cut(resource, ".")
	if r == "opengpuaas" {
		return r
	}
	if strings.HasSuffix(r, "policies") {
		return strings.TrimSuffix(r, "ies") + "y"
	}
	return strings.TrimSuffix(r, "s")
}

// allowed is RBAC: may user do verb on the resource, of that name, in ns;
// ns is empty for a resource of the cluster.
func (c *fakeCluster) allowed(user, verb, resource, ns, name string) bool {
	groups := []string{"system:authenticated"}
	if p := strings.Split(user, ":"); len(p) == 4 && p[1] == "serviceaccount" {
		groups = append(groups, "system:serviceaccounts", "system:serviceaccounts:"+p[2])
	}
	has := func(list any, want string) bool { l, _ := list.([]any); return slices.Contains(l, any(want)) }
	for _, b := range c.Objects {
		if kind := str(b, "kind"); kind != "ClusterRoleBinding" && (kind != "RoleBinding" || str(b, "metadata", "namespace") != ns) {
			continue
		}
		subjects, _ := b["subjects"].([]any)
		roleNS := ns
		if str(b, "roleRef", "kind") == "ClusterRole" {
			roleNS = ""
		}
		role := c.index(str(b, "roleRef", "kind"), roleNS, str(b, "roleRef", "name"))
		if role < 0 || !slices.ContainsFunc(subjects, func(s any) bool {
			switch str(s, "kind") {
			case "User":
				return str(s, "name") == user
			case "Group":
				return slices.Contains(groups, str(s, "name"))
			}
			return "system:serviceaccount:"+str(s, "namespace")+":"+str(s, "name") == user
		}) {
			continue
		}
		rules, _ := c.Objects[role]["rules"].([]any)
		if slices.ContainsFunc(rules, func(r any) bool {
			return has(at(r, "verbs"), verb) && has(at(r, "resources"), resource) && (at(r, "resourceNames") == nil || has(at(r, "resourceNames"), name))
		}) {
			return true
		}
	}
	return false
}

func fakeOC(file string, args []string) int {
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "Error from server "+format+"\n", a...)
		return 1
	}
	b, err := os.ReadFile(file) //nolint:gosec // the test's own file
	if err != nil {
		return refuse("(test): %v", err)
	}
	var c fakeCluster
	if err := json.Unmarshal(b, &c); err != nil {
		return refuse("(test): %v", err)
	}
	if c.Dead {
		return refuse("(ServiceUnavailable): the API does not answer")
	}
	line := strings.Join(args, " ")
	var after []func()
	touch, skipped := false, false
	for i := range c.Rules {
		r := &c.Rules[i]
		if !strings.Contains(line, r.On) {
			continue
		}
		if r.Skip > 0 {
			r.Skip--
			skipped = true
			continue
		}
		switch r.Do {
		case "fail":
			return refuse("(Timeout): %s", line)
		case "answer":
			fmt.Print(r.Text)
			return 0
		case "dead":
			after = append(after, func() { c.Dead = true })
		case "add":
			after = append(after, func() { c.Objects = append(c.Objects, r.Object) })
		case "swap":
			after = append(after, func() {
				c.Objects[c.index(str(r.Object, "kind"), str(r.Object, "metadata", "namespace"), str(r.Object, "metadata", "name"))] = r.Object
			})
		case "touch":
			touch = true
		}
	}
	var words []string
	flags := map[string]string{}
	for i := 0; i < len(args); i++ {
		k, v, eq := strings.Cut(args[i], "=")
		switch {
		case !strings.HasPrefix(k, "-"):
			words = append(words, args[i])
		case eq || k == "-A" || k == "--ignore-not-found":
			flags[k] = v
		default: // -n NS, -o TEMPLATE, -f -, --raw PATH
			i++
			flags[k] = args[i]
		}
	}
	render := func(o any) int {
		text, ok := strings.CutPrefix(flags["-o"], "go-template=")
		if !ok {
			return refuse("(test): no template: %s", line)
		}
		if err := template.Must(template.New("t").Parse(text)).Execute(os.Stdout, o); err != nil {
			return refuse("(template): %v", err)
		}
		return 0
	}
	code := 0
	switch words[0] {
	case "get":
		if len(words) == 3 {
			i := c.index(kindOf(words[1]), flags["-n"], words[2])
			if i >= 0 {
				code = render(c.Objects[i])
			} else if _, ok := flags["--ignore-not-found"]; !ok {
				code = refuse("(NotFound): %s %q not found", words[1], words[2])
			}
			break
		}
		items := []any{}
		for _, r := range strings.Split(words[1], ",") {
			for _, o := range c.Objects {
				if _, all := flags["-A"]; strings.EqualFold(str(o, "kind"), kindOf(r)) && (all || str(o, "metadata", "namespace") == flags["-n"]) {
					items = append(items, o)
				}
			}
		}
		code = render(jsonObj{"items": items})
	case "create":
		in, _ := io.ReadAll(os.Stdin)
		var o jsonObj
		if err := yaml.UnmarshalStrict(in, &o); err != nil {
			return refuse("(BadRequest): %v\n%s", err, in)
		}
		if c.index(str(o, "kind"), str(o, "metadata", "namespace"), str(o, "metadata", "name")) >= 0 {
			return refuse("(AlreadyExists): %s", str(o, "metadata", "name"))
		}
		c.stamp(o, true)
		c.Objects = append(c.Objects, o)
		code = render(o)
	case "delete": // --raw /apis/rbac.authorization.k8s.io/v1/namespaces/NS/roles/NAME
		var body struct {
			Preconditions struct{ UID, ResourceVersion string }
		}
		in, _ := io.ReadAll(os.Stdin)
		p := strings.Split(flags["--raw"], "/")
		if err := json.Unmarshal(in, &body); err != nil || len(p) != 8 || body.Preconditions.UID == "" || body.Preconditions.ResourceVersion == "" {
			return refuse("(BadRequest): %s: %s", line, in)
		}
		i := c.index(kindOf(p[6]), p[5], p[7])
		if i < 0 {
			return refuse("(NotFound): %s", line)
		}
		if touch {
			c.stamp(c.Objects[i], false)
		}
		if str(c.Objects[i], "metadata", "uid") != body.Preconditions.UID || str(c.Objects[i], "metadata", "resourceVersion") != body.Preconditions.ResourceVersion {
			return refuse("(Conflict): Precondition failed: %s", line)
		}
		c.Objects = slices.Delete(c.Objects, i, i+1)
	case "auth": // can-i VERB RESOURCE[.GROUP][/NAME] [-n NS] --as=USER
		resource, name, _ := strings.Cut(words[3], "/")
		resource, _, _ = strings.Cut(resource, ".")
		if c.allowed(flags["--as"], words[2], resource, flags["-n"], name) {
			fmt.Println("yes")
		} else {
			fmt.Println("no")
			code = 1
		}
	default:
		return refuse("(test): the fake oc does not know: %s", line)
	}
	if len(after) == 0 && !skipped && words[0] != "create" && words[0] != "delete" {
		return code // nothing changed
	}
	for _, f := range after {
		f()
	}
	if b, err = json.Marshal(c); err == nil {
		err = os.WriteFile(file, b, 0o600)
	}
	if err != nil {
		return refuse("(test): %v", err)
	}
	return code
}

// fakeRun runs scripts/<name> against the cluster and reads it back: the
// output, the exit status and the calls that change the cluster.
func (c *fakeCluster) run(t *testing.T, name string, args ...string) (out string, code int, writes []string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stub := `FAKE_OC="$STUB_DIR/cluster.json" exec "$FAKE_OC_BIN" "$@"` + "\n"
	if c.others != "" {
		stub = `if [ "${OC:-}" = oc ]; then ` + strings.TrimSpace(stub) + "; fi\n" + c.others
	}
	cmd, dir := scriptCmd(t, name, stub, args...)
	file := filepath.Join(dir, "cluster.json")
	b, err := json.Marshal(c)
	if err == nil {
		err = os.WriteFile(file, b, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(cmd.Env, "FAKE_OC_BIN="+filepath.ToSlash(self))
	r := runCmd(t, cmd, dir)
	for _, l := range strings.Split(r.log, "\n") {
		if strings.HasPrefix(l, "create ") || strings.HasPrefix(l, "delete ") || strings.HasPrefix(l, "apply ") {
			writes = append(writes, l)
		}
	}
	if b, err = os.ReadFile(file); err == nil { //nolint:gosec // the test's own file
		*c = fakeCluster{others: c.others}
		err = json.Unmarshal(b, c)
	}
	if err != nil {
		t.Fatal(err)
	}
	return r.stdout + r.stderr, r.code, writes
}

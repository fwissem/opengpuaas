// Package fakeoc is the oc of the tests of scripts/grant-rights.sh. It keeps
// real objects in a cluster file and renders the script's own templates on
// them, so that a test says what is in the cluster, not what oc prints. A
// program of its own (cmd): a script calls it many times, and it starts much
// faster than the test binary, above all with the race detector.
package fakeoc

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/template"

	"sigs.k8s.io/yaml"
)

// Object is an object as JSON decodes it.
type Object = map[string]any

// Cluster is the content of the cluster file.
type Cluster struct {
	Objects []Object
	// Rules act on the calls whose arguments hold On.
	Rules []Rule
	Next  int  // the next uid and resourceVersion
	Dead  bool // no call is answered any more
}

// Rule changes what one call does.
type Rule struct {
	On string
	// Do: "fail" the call; "dead", the call is done and then the API is gone;
	// "add" Object after the call; "swap", put it in the place of the one of
	// its kind and name after the call; "touch", change what the call deletes
	// just before it; "answer" Text.
	Do, Text string
	Object   Object
	Skip     int // calls let through first
}

// At is the value under keys.
func At(o any, keys ...string) any {
	for _, k := range keys {
		m, _ := o.(Object)
		o = m[k]
	}
	return o
}

// Str is the string under keys, or "".
func Str(o any, keys ...string) string { s, _ := At(o, keys...).(string); return s }

// Stamp gives o a new version and, with uid, a new uid.
func (c *Cluster) Stamp(o Object, uid bool) {
	c.Next++
	meta := o["metadata"].(Object)
	meta["resourceVersion"] = fmt.Sprint(1000 + c.Next)
	if uid {
		meta["uid"] = fmt.Sprintf("uid-%d", c.Next)
	}
}

// Index is the place of an object, or -1.
func (c *Cluster) Index(kind, ns, name string) int {
	return slices.IndexFunc(c.Objects, func(o Object) bool {
		return strings.EqualFold(Str(o, "kind"), kind) && Str(o, "metadata", "namespace") == ns && Str(o, "metadata", "name") == name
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
// ns is empty for a resource of the cluster. groups are those asked for; a
// ServiceAccount has its own.
func (c *Cluster) allowed(user string, groups []string, verb, resource, ns, name string) bool {
	groups = append([]string{"system:authenticated"}, groups...)
	if p := strings.Split(user, ":"); len(p) == 4 && p[1] == "serviceaccount" {
		groups = append(groups, "system:serviceaccounts", "system:serviceaccounts:"+p[2])
	}
	has := func(list any, want string) bool { l, _ := list.([]any); return slices.Contains(l, any(want)) }
	for _, b := range c.Objects {
		if kind := Str(b, "kind"); kind != "ClusterRoleBinding" && (kind != "RoleBinding" || Str(b, "metadata", "namespace") != ns) {
			continue
		}
		subjects, _ := b["subjects"].([]any)
		roleNS := ns
		if Str(b, "roleRef", "kind") == "ClusterRole" {
			roleNS = ""
		}
		role := c.Index(Str(b, "roleRef", "kind"), roleNS, Str(b, "roleRef", "name"))
		if role < 0 || !slices.ContainsFunc(subjects, func(s any) bool {
			switch Str(s, "kind") {
			case "User":
				return Str(s, "name") == user
			case "Group":
				return slices.Contains(groups, Str(s, "name"))
			}
			return "system:serviceaccount:"+Str(s, "namespace")+":"+Str(s, "name") == user
		}) {
			continue
		}
		rules, _ := c.Objects[role]["rules"].([]any)
		if slices.ContainsFunc(rules, func(r any) bool {
			return has(At(r, "verbs"), verb) && has(At(r, "resources"), resource) && (At(r, "resourceNames") == nil || has(At(r, "resourceNames"), name))
		}) {
			return true
		}
	}
	return false
}

// Run is one call of oc on the cluster file; it returns the exit status.
func Run(file string, args []string) int {
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "Error from server "+format+"\n", a...)
		return 1
	}
	b, err := os.ReadFile(file) //nolint:gosec // the test's own file
	if err != nil {
		return refuse("(test): %v", err)
	}
	var c Cluster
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
				c.Objects[c.Index(Str(r.Object, "kind"), Str(r.Object, "metadata", "namespace"), Str(r.Object, "metadata", "name"))] = r.Object
			})
		case "touch":
			touch = true
		}
	}
	var words, groups []string
	flags := map[string]string{}
	for i := 0; i < len(args); i++ {
		k, v, eq := strings.Cut(args[i], "=")
		switch {
		case !strings.HasPrefix(k, "-"):
			words = append(words, args[i])
		case k == "--as-group":
			groups = append(groups, v)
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
			i := c.Index(kindOf(words[1]), flags["-n"], words[2])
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
				if _, all := flags["-A"]; strings.EqualFold(Str(o, "kind"), kindOf(r)) && (all || Str(o, "metadata", "namespace") == flags["-n"]) {
					items = append(items, o)
				}
			}
		}
		code = render(Object{"items": items})
	case "create":
		in, _ := io.ReadAll(os.Stdin)
		var o Object
		if err := yaml.UnmarshalStrict(in, &o); err != nil {
			return refuse("(BadRequest): %v\n%s", err, in)
		}
		if c.Index(Str(o, "kind"), Str(o, "metadata", "namespace"), Str(o, "metadata", "name")) >= 0 {
			return refuse("(AlreadyExists): %s", Str(o, "metadata", "name"))
		}
		c.Stamp(o, true)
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
		i := c.Index(kindOf(p[6]), p[5], p[7])
		if i < 0 {
			return refuse("(NotFound): %s", line)
		}
		if touch {
			c.Stamp(c.Objects[i], false)
		}
		if Str(c.Objects[i], "metadata", "uid") != body.Preconditions.UID || Str(c.Objects[i], "metadata", "resourceVersion") != body.Preconditions.ResourceVersion {
			return refuse("(Conflict): Precondition failed: %s", line)
		}
		c.Objects = slices.Delete(c.Objects, i, i+1)
	case "auth": // can-i VERB RESOURCE[.GROUP][/NAME] [-n NS] --as=USER
		resource, name, _ := strings.Cut(words[3], "/")
		resource, _, _ = strings.Cut(resource, ".")
		if c.allowed(flags["--as"], groups, words[2], resource, flags["-n"], name) {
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

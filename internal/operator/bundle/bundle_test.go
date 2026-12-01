package bundle

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/internal/operator"
)

var (
	root        = filepath.Join("..", "..", "..")
	releaseFile = filepath.Join(root, "hack", "bundlegen", "release.yaml")
	bundleDir   = filepath.Join(root, "bundle")
)

func generate(t *testing.T) (Release, map[string][]byte) {
	t.Helper()
	r, err := ReadRelease(releaseFile)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Generate(r, filepath.Join(root, "deploy", "base", "crd"))
	if err != nil {
		t.Fatal(err)
	}
	return r, files
}

// TestBundleIsCurrent fails when bundle/ is not what make bundle writes.
func TestBundleIsCurrent(t *testing.T) {
	_, files := generate(t)
	var onDisk []string
	err := filepath.WalkDir(bundleDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(bundleDir, path)
		onDisk = append(onDisk, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for p := range files {
		want = append(want, p)
	}
	slices.Sort(want)
	slices.Sort(onDisk)
	if !slices.Equal(onDisk, want) {
		t.Errorf("bundle/ holds %v, make bundle writes %v", onDisk, want)
	}
	for p, data := range files {
		got, err := os.ReadFile(filepath.Join(bundleDir, filepath.FromSlash(p)))
		if err != nil {
			continue
		}
		if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), data) {
			t.Errorf("bundle/%s is stale: run make bundle", p)
		}
	}
}

type csvDoc struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Version      string `json:"version"`
		InstallModes []struct {
			Type      string `json:"type"`
			Supported bool   `json:"supported"`
		} `json:"installModes"`
		Install struct {
			Spec struct {
				ClusterPermissions []struct {
					ServiceAccountName string              `json:"serviceAccountName"`
					Rules              []rbacv1.PolicyRule `json:"rules"`
				} `json:"clusterPermissions"`
				Permissions []struct {
					ServiceAccountName string              `json:"serviceAccountName"`
					Rules              []rbacv1.PolicyRule `json:"rules"`
				} `json:"permissions"`
				Deployments []struct {
					Name string                `json:"name"`
					Spec appsv1.DeploymentSpec `json:"spec"`
				} `json:"deployments"`
			} `json:"spec"`
		} `json:"install"`
		RelatedImages []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
		} `json:"relatedImages"`
	} `json:"spec"`
}

// TestClusterServiceVersion checks what the security review relies on: the
// operator's ClusterRole is exactly operator.OperatorRules, and its Role in
// its own namespace exactly operator.OperatorNamespaceRules; only
// AllNamespaces; every image the
// operator renders is in relatedImages and is the default it runs with.
func TestClusterServiceVersion(t *testing.T) {
	r, files := generate(t)
	var csv csvDoc
	if err := yaml.Unmarshal(files["manifests/"+Package+".clusterserviceversion.yaml"], &csv); err != nil {
		t.Fatal(err)
	}
	if csv.Metadata.Name != CSVName(r.Version) || csv.Spec.Version != r.Version {
		t.Errorf("CSV %s version %s", csv.Metadata.Name, csv.Spec.Version)
	}
	for _, m := range csv.Spec.InstallModes {
		if m.Supported != (m.Type == "AllNamespaces") {
			t.Errorf("install mode %s supported=%v", m.Type, m.Supported)
		}
	}
	rules, err := operator.OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	perms := csv.Spec.Install.Spec.ClusterPermissions
	if len(perms) != 1 || perms[0].ServiceAccountName != OperatorServiceAccount || !reflect.DeepEqual(perms[0].Rules, rules) {
		t.Errorf("clusterPermissions are not exactly operator.OperatorRules")
	}
	ns := csv.Spec.Install.Spec.Permissions
	if len(ns) != 1 || ns[0].ServiceAccountName != OperatorServiceAccount || !reflect.DeepEqual(ns[0].Rules, operator.OperatorNamespaceRules()) {
		t.Errorf("permissions are not exactly operator.OperatorNamespaceRules: %+v", ns)
	}
	images := map[string]string{}
	for _, ri := range csv.Spec.RelatedImages {
		images[ri.Name] = ri.Image
	}
	want := map[string]string{"operator": r.Images.Operator, "application": r.Images.Application, "oauth-proxy": r.Images.OAuthProxy}
	if !reflect.DeepEqual(images, want) {
		t.Errorf("relatedImages %v, want %v", images, want)
	}
	deps := csv.Spec.Install.Spec.Deployments
	if len(deps) != 1 {
		t.Fatalf("%d deployments", len(deps))
	}
	c := deps[0].Spec.Template.Spec.Containers[0]
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	for name, img := range map[string]string{"RELATED_IMAGE_APPLICATION": r.Images.Application, "RELATED_IMAGE_OAUTH_PROXY": r.Images.OAuthProxy} {
		if env[name] != img {
			t.Errorf("operator env %s=%q, want %q", name, env[name], img)
		}
	}
	// The allocation pod runs the application image: no image of its own.
	if _, ok := env["RELATED_IMAGE_ALLOCATION_POD"]; ok {
		t.Error("operator env still sets RELATED_IMAGE_ALLOCATION_POD")
	}
	if c.Image != r.Images.Operator || deps[0].Spec.Template.Spec.ServiceAccountName != OperatorServiceAccount {
		t.Errorf("operator image %s, ServiceAccount %s", c.Image, deps[0].Spec.Template.Spec.ServiceAccountName)
	}
	sc := c.SecurityContext
	if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Errorf("operator security context %+v", sc)
	}
}

func TestReleaseCheck(t *testing.T) {
	r, _ := generate(t)
	if err := r.Check(true); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Errorf("final check of a release with placeholder digests: %v", err)
	}
	r.Images.Operator = "quay.io/x/y:latest"
	if err := r.Check(false); err == nil {
		t.Error("tag accepted")
	}
}

// TestCatalogNamesTheBundle checks the hand-written file-based catalog
// against the release: package, both channels and the bundle stub.
func TestCatalogNamesTheBundle(t *testing.T) {
	r, _ := generate(t)
	data, err := os.ReadFile(filepath.Join(root, "catalog", Package, "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	channels := map[string][]string{}
	var pkg, bundle string
	for _, doc := range bytes.Split(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), []byte("\n---\n")) {
		var d struct {
			Schema         string `json:"schema"`
			Name           string `json:"name"`
			Package        string `json:"package"`
			DefaultChannel string `json:"defaultChannel"`
			Entries        []struct {
				Name string `json:"name"`
			} `json:"entries"`
		}
		if err := yaml.Unmarshal(doc, &d); err != nil {
			t.Fatal(err)
		}
		switch d.Schema {
		case "olm.package":
			pkg = d.Name
			if d.DefaultChannel != r.DefaultChannel {
				t.Errorf("defaultChannel %s, want %s", d.DefaultChannel, r.DefaultChannel)
			}
		case "olm.channel":
			for _, e := range d.Entries {
				channels[d.Name] = append(channels[d.Name], e.Name)
			}
		case "olm.bundle":
			bundle = d.Name
		}
	}
	if pkg != Package || bundle != CSVName(r.Version) {
		t.Errorf("package %q bundle %q", pkg, bundle)
	}
	for _, ch := range r.Channels {
		if !slices.Contains(channels[ch], CSVName(r.Version)) {
			t.Errorf("channel %s does not list %s", ch, CSVName(r.Version))
		}
	}
}

// TestCheckCatalog: the catalog in the repository carries the placeholder
// base digest and the bundle stub by tag, so make catalog-final refuses it;
// with both pinned it passes.
func TestCheckCatalog(t *testing.T) {
	err := CheckCatalog(root)
	if err == nil || !strings.Contains(err.Error(), "placeholder digest") || !strings.Contains(err.Error(), "by tag") {
		t.Fatalf("CheckCatalog of the repository = %v, want the placeholder base and the bundle tag refused", err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "catalog", Package), 0o755); err != nil {
		t.Fatal(err)
	}
	digest := "@sha256:" + strings.Repeat("ab", 32)
	cf := "FROM registry.redhat.io/openshift4/ose-operator-registry-rhel9:v4.21" + digest + "\n"
	cat := "schema: olm.package\nname: " + Package + "\n---\nschema: olm.bundle\nname: " + CSVName("0.1.0") + "\nimage: quay.io/fer_wissem/opengpuaas-bundle" + digest + "\n"
	write := func(rel, content string) {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join("catalog", "Containerfile"), cf)
	write(filepath.Join("catalog", Package, "catalog.yaml"), cat)
	if err := CheckCatalog(dir); err != nil {
		t.Fatalf("pinned catalog refused: %v", err)
	}
	write(filepath.Join("catalog", "Containerfile"), "FROM registry.redhat.io/openshift4/ose-operator-registry-rhel9:v4.21\n")
	if err := CheckCatalog(dir); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Errorf("tagged base accepted: %v", err)
	}
	// A JSON catalog file is refused, not left unchecked.
	write(filepath.Join("catalog", "Containerfile"), cf)
	write(filepath.Join("catalog", Package, "extra.json"), `{"schema":"olm.bundle","name":"x","image":"quay.io/x:latest"}`)
	if err := CheckCatalog(dir); err == nil || !strings.Contains(err.Error(), "only YAML is checked") {
		t.Errorf("JSON catalog file accepted: %v", err)
	}
}

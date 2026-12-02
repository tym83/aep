// Package gitops holds the reference platform repository read by Flux on the
// management cluster (docs/gitops.md). The tests build it the way Flux does,
// without a cluster.
package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/tym83/aep/internal/crdcheck"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

const root = "platform"

type object = map[string]any

func str(o object, path ...string) string {
	for i, k := range path {
		v := o[k]
		if i == len(path)-1 {
			s, _ := v.(string)
			return s
		}
		o, _ = v.(object)
	}
	return ""
}

func list(o object, path ...string) []any {
	for i, k := range path {
		if i == len(path)-1 {
			l, _ := o[k].([]any)
			return l
		}
		o, _ = o[k].(object)
	}
	return nil
}

func ident(o object) string {
	return fmt.Sprintf("%s %s/%s", o["kind"], str(o, "metadata", "namespace"), str(o, "metadata", "name"))
}

func readDocs(t *testing.T, path string) []object {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var out []object
	for {
		var o object
		if err := decoder.Decode(&o); errors.Is(err, io.EOF) {
			return out
		} else if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if len(o) > 0 {
			out = append(out, o)
		}
	}
}

// build renders a kustomize directory with resources only, as the examples
// use no generators or patches, and records every file it includes.
func build(t *testing.T, dir string, used map[string]int) []object {
	t.Helper()
	k := readDocs(t, filepath.Join(dir, "kustomization.yaml"))
	if len(k) != 1 || k[0]["kind"] != "Kustomization" || str(k[0], "apiVersion") != "kustomize.config.k8s.io/v1beta1" {
		t.Fatalf("%s: not a plain kustomization", dir)
	}
	for key := range k[0] {
		if key != "apiVersion" && key != "kind" && key != "resources" {
			t.Fatalf("%s: unsupported kustomization field %s", dir, key)
		}
	}
	var out []object
	for _, r := range list(k[0], "resources") {
		path := filepath.Join(dir, r.(string))
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		if info.IsDir() {
			out = append(out, build(t, path, used)...)
			continue
		}
		used[path]++
		out = append(out, readDocs(t, path)...)
	}
	return out
}

var variable = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)(:=[^}]*)?\}`)

// substitute mirrors Flux postBuild substitution on the serialized objects.
func substitute(t *testing.T, docs []object, vars map[string]string) []object {
	t.Helper()
	raw, err := sigsyaml.Marshal(docs)
	if err != nil {
		t.Fatal(err)
	}
	missing := ""
	out := variable.ReplaceAllStringFunc(string(raw), func(m string) string {
		name := variable.FindStringSubmatch(m)[1]
		v, ok := vars[name]
		if !ok {
			missing = name
		}
		return v
	})
	if missing != "" {
		t.Fatalf("undefined substitution variable %s", missing)
	}
	var res []object
	if err = sigsyaml.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

type platform struct {
	settings       map[string]string
	kustomizations map[string]object
	content        map[string][]object // Flux Kustomization name -> substituted objects
	root           []object            // applied by the root Kustomization
}

func load(t *testing.T) *platform {
	t.Helper()
	used := map[string]int{}
	top := build(t, filepath.Join(root, "clusters", "management"), used)
	p := &platform{kustomizations: map[string]object{}, content: map[string][]object{}, root: top}
	for _, o := range top {
		switch {
		case o["kind"] == "ConfigMap" && str(o, "metadata", "name") == "aep-platform-settings":
			p.settings = map[string]string{}
			for k, v := range o["data"].(object) {
				p.settings[k] = v.(string)
			}
		case o["kind"] == "Kustomization" && str(o, "apiVersion") == "kustomize.toolkit.fluxcd.io/v1":
			p.kustomizations[str(o, "metadata", "name")] = o
		}
	}
	if p.settings == nil {
		t.Fatal("no aep-platform-settings ConfigMap")
	}
	for name, k := range p.kustomizations {
		if name == "aep-platform" {
			continue
		}
		docs := build(t, filepath.Join(root, str(k, "spec", "path")), used)
		vars := map[string]string{}
		for _, s := range list(k, "spec", "postBuild", "substituteFrom") {
			if str(s.(object), "name") != "aep-platform-settings" {
				t.Fatalf("%s substitutes from an unknown source", name)
			}
			vars = p.settings
		}
		p.content[name] = substitute(t, docs, vars)
	}
	// Every manifest belongs to exactly one Kustomization; the ESO
	// alternative to the SOPS Secrets is the only unreferenced directory.
	alternative := map[string]int{}
	build(t, filepath.Join(root, "secrets", "external-secrets"), alternative)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" || d.Name() == "kustomization.yaml" || d.Name() == ".sops.yaml" {
			return err
		}
		if used[path]+alternative[path] != 1 {
			t.Errorf("%s is included %d times", path, used[path]+alternative[path])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *platform) objects(kind string) []object {
	var out []object
	for _, docs := range p.content {
		for _, o := range docs {
			if o["kind"] == kind {
				out = append(out, o)
			}
		}
	}
	return out
}

func TestPlatformKustomizations(t *testing.T) {
	p := load(t)
	known := map[string]bool{
		"Namespace": true, "ConfigMap": true, "ServiceAccount": true, "Secret": true,
		"GitRepository": true, "Kustomization": true, "HelmRepository": true, "HelmRelease": true,
		"ControlPlane": true, "RateCard": true, "Organization": true, "ExternalCluster": true,
	}
	for name, docs := range p.content {
		for _, o := range docs {
			if !known[o["kind"].(string)] {
				t.Errorf("%s: unexpected kind %s", name, o["kind"])
			}
		}
	}
	// Ordering: dependencies exist and form no cycle.
	state := map[string]int{}
	var visit func(string, []string)
	visit = func(name string, stack []string) {
		k, ok := p.kustomizations[name]
		if !ok {
			t.Fatalf("%v depends on missing Kustomization %s", stack, name)
		}
		switch state[name] {
		case 1:
			t.Fatalf("dependency cycle: %v", append(stack, name))
		case 2:
			return
		}
		state[name] = 1
		for _, d := range list(k, "spec", "dependsOn") {
			visit(str(d.(object), "name"), append(stack, name))
		}
		state[name] = 2
	}
	for name, k := range p.kustomizations {
		visit(name, nil)
		if str(k, "metadata", "namespace") != "aep-gitops" || str(k, "spec", "sourceRef", "kind") != "GitRepository" || str(k, "spec", "sourceRef", "name") != "aep-platform" {
			t.Errorf("%s must read the aep-platform GitRepository in aep-gitops", name)
		}
		if name != "aep-platform" && str(k, "spec", "path") == "./clusters/management" {
			t.Errorf("%s applies the root path", name)
		}
	}
	// Custom resources come after the operator that serves their CRDs.
	var requires func(name, dep string) bool
	requires = func(name, dep string) bool {
		for _, d := range list(p.kustomizations[name], "spec", "dependsOn") {
			if n := str(d.(object), "name"); n == dep || requires(n, dep) {
				return true
			}
		}
		return false
	}
	for name, docs := range p.content {
		for _, o := range docs {
			if strings.HasPrefix(str(o, "apiVersion"), "aep.aenix.io/") && !requires(name, "aep-operator") {
				t.Errorf("%s applies %s before the operator", name, ident(o))
			}
			if o["kind"] == "HelmRelease" && !requires(name, "aep-sources") && !requires(name, "aep-operator") {
				t.Errorf("%s applies %s before its chart source", name, ident(o))
			}
		}
	}
	// Substitution leaves no variables and uses only the settings.
	for name, docs := range p.content {
		raw, _ := sigsyaml.Marshal(docs)
		if strings.Contains(string(raw), "${") {
			t.Errorf("%s keeps unsubstituted variables", name)
		}
	}
}

var placeholder = regexp.MustCompile(`^REPLACE_WITH_[A-Z0-9_]+$`)

func TestPlatformSecretsArePlaceholders(t *testing.T) {
	p := load(t)
	alternative := build(t, filepath.Join(root, "secrets", "external-secrets"), map[string]int{})
	secrets := 0
	for _, o := range append(p.objects("Secret"), alternative...) {
		if o["kind"] == "ExternalSecret" {
			for _, d := range list(o, "spec", "data") {
				if str(d.(object), "remoteRef", "key") == "" {
					t.Errorf("%s: entry without remoteRef", ident(o))
				}
			}
			continue
		}
		if o["kind"] != "Secret" {
			t.Errorf("unexpected %s among secrets", ident(o))
			continue
		}
		secrets++
		for _, field := range []string{"data", "stringData"} {
			values, _ := o[field].(object)
			for k, v := range values {
				if s, _ := v.(string); !placeholder.MatchString(s) {
					t.Errorf("%s %s.%s is not a REPLACE_WITH_ placeholder", ident(o), field, k)
				}
			}
		}
	}
	if secrets == 0 {
		t.Fatal("no input Secrets")
	}
	// Both options provide the same Secrets.
	var sops, eso []string
	for _, o := range p.objects("Secret") {
		sops = append(sops, str(o, "metadata", "namespace")+"/"+str(o, "metadata", "name"))
	}
	for _, o := range alternative {
		eso = append(eso, str(o, "metadata", "namespace")+"/"+str(o, "spec", "target", "name"))
	}
	slices.Sort(sops)
	slices.Sort(eso)
	if !slices.Equal(sops, eso) {
		t.Errorf("SOPS Secrets %v differ from ExternalSecrets %v", sops, eso)
	}
}

func TestPlatformCustomResources(t *testing.T) {
	p := load(t)
	matches, err := filepath.Glob("../../config/crd/aep.aenix.io_*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	validators := map[string]*crdcheck.Validator{}
	for _, m := range matches {
		v, err := crdcheck.Load(m)
		if err != nil {
			t.Fatal(err)
		}
		validators[v.Kind] = v
	}
	for _, kind := range []string{"ControlPlane", "RateCard", "Organization", "ExternalCluster"} {
		objects := p.objects(kind)
		if len(objects) == 0 {
			t.Errorf("no %s example", kind)
		}
		for _, o := range objects {
			if err := validators[kind].Validate(o, nil); err != nil {
				t.Errorf("%s: %v", ident(o), err)
			}
		}
	}
}

// TestPlatformFleet checks Git-driven attachments against the operator's
// GitOps admission configuration and the Organization they serve.
func TestPlatformFleet(t *testing.T) {
	p := load(t)
	var operator object
	for _, o := range p.objects("HelmRelease") {
		if str(o, "spec", "chart", "spec", "chart") == "aep-operator" {
			operator = o
		}
	}
	admitted := map[string]bool{}
	for _, sa := range list(operator, "spec", "values", "fleet", "gitops", "serviceAccounts") {
		admitted[str(sa.(object), "namespace")+"/"+str(sa.(object), "name")] = true
	}
	accounts := map[string]bool{}
	for _, o := range p.root {
		if o["kind"] != "ServiceAccount" {
			continue
		}
		accounts[str(o, "metadata", "namespace")+"/"+str(o, "metadata", "name")] = true
	}
	orgs := map[string]object{}
	for _, o := range p.objects("Organization") {
		orgs[str(o, "metadata", "name")] = o
	}
	clusters := 0
	for name, k := range p.kustomizations {
		sa := str(k, "spec", "serviceAccountName")
		identity := str(k, "metadata", "namespace") + "/" + sa
		var external []object
		for _, o := range p.content[name] {
			if o["kind"] == "ExternalCluster" {
				external = append(external, o)
			} else if sa != "" {
				t.Errorf("%s runs as %s but also applies %s", name, sa, ident(o))
			}
		}
		if sa != "" && (!admitted[identity] || !accounts[identity]) {
			t.Errorf("%s impersonates %s, which the operator does not admit or Git does not create", name, identity)
		}
		if len(external) > 0 && sa == "" {
			t.Errorf("%s applies ExternalClusters as the controller's own identity", name)
		}
		for _, o := range external {
			clusters++
			org := str(o, "spec", "organization")
			if str(o, "spec", "source") != "GitOps" || str(o, "spec", "changeRequestRef") != "" {
				t.Errorf("%s: not a GitOps assignment", ident(o))
			}
			if str(o, "metadata", "namespace") != "tenant-"+org || str(o, "spec", "clusterProfileRef", "namespace") != "aep-"+org || str(o, "spec", "clusterProfileRef", "name") != str(o, "metadata", "name") {
				t.Errorf("%s: namespace or cluster profile does not match organization %s", ident(o), org)
			}
			declared := false
			for _, e := range list(orgs[org], "spec", "environments") {
				env := e.(object)
				declared = declared || str(env, "name") == str(o, "spec", "environment") && str(env, "tier") == str(o, "spec", "tier") && str(env, "dataPlane", "external") == str(o, "metadata", "name")
			}
			if !declared {
				t.Errorf("%s: organization %s does not declare its environment", ident(o), org)
			}
		}
	}
	if clusters == 0 {
		t.Fatal("no ExternalCluster example")
	}
}

// TestPlatformHelmReleases pins chart versions to this revision and renders
// every release with its Git values, upstream and through a mirror.
func TestPlatformHelmReleases(t *testing.T) {
	p := load(t)
	releases := p.objects("HelmRelease")
	if len(releases) == 0 {
		t.Fatal("no HelmReleases")
	}
	_, helmErr := exec.LookPath("helm")
	for _, o := range releases {
		chart := str(o, "spec", "chart", "spec", "chart")
		if str(o, "spec", "chart", "spec", "sourceRef", "kind") != "HelmRepository" || str(o, "spec", "chart", "spec", "sourceRef", "name") != "aep" {
			t.Errorf("%s: chart must come from the aep HelmRepository", ident(o))
		}
		meta := readDocs(t, filepath.Join("..", "..", "charts", chart, "Chart.yaml"))
		if want := str(meta[0], "version"); str(o, "spec", "chart", "spec", "version") != want {
			t.Errorf("%s: chart %s version %s, this revision ships %s", ident(o), chart, str(o, "spec", "chart", "spec", "version"), want)
		}
		if str(o, "spec", "releaseName") == "" || str(o, "spec", "storageNamespace") != str(o, "spec", "targetNamespace") {
			t.Errorf("%s: set releaseName and keep Helm storage in the target namespace", ident(o))
		}
		if helmErr != nil {
			continue
		}
		for _, mirror := range []string{"", "registry.example.com/aep"} {
			values, _ := o["spec"].(object)["values"].(object)
			global, _ := values["global"].(object)
			if global == nil || global["imageRegistry"] != "" && global["imageRegistry"] != nil {
				t.Fatalf("%s: global.imageRegistry must follow AEP_IMAGE_REGISTRY", ident(o))
			}
			global["imageRegistry"] = mirror
			raw, err := sigsyaml.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "values.yaml")
			if err = os.WriteFile(file, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"template", str(o, "spec", "releaseName"), filepath.Join("..", "..", "charts", chart), "--namespace", str(o, "spec", "targetNamespace"), "-f", file}
			out, err := exec.Command("helm", args...).CombinedOutput()
			if err != nil {
				t.Errorf("%s (mirror %q): %v\n%s", ident(o), mirror, err, out)
			}
			if mirror != "" && strings.Contains(string(out), "image: \"ghcr.io/") {
				t.Errorf("%s: mirror not applied to images", ident(o))
			}
		}
	}
}

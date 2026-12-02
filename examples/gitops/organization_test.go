package gitops

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/changegitops"
	"github.com/tym83/aep/internal/crdcheck"
	"github.com/tym83/aep/internal/operator"
	sigsyaml "sigs.k8s.io/yaml"
)

const organizationRoot = "organization"

// openChoreoCRDs holds the pinned OpenChoreo control plane chart, fetched
// into the release cache (see the airgap CI job).
const openChoreoCRDs = "../../release/.cache/openchoreo-control-plane/crds"

// acme returns the platform example Organization that declares the
// organization repository.
func acme(t *testing.T) *api.Organization {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "organizations", "acme.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	o := &api.Organization{}
	if err = sigsyaml.UnmarshalStrict(raw, o); err != nil {
		t.Fatal(err)
	}
	if o.Spec.GitOps == nil {
		t.Fatal("the platform example Organization declares no organization repository")
	}
	if err = operator.Validate(o); err != nil {
		t.Fatal(err)
	}
	return o
}

func resourceOf(kind string) string { return strings.ToLower(kind) + "s" }

// TestOrganizationRepository builds the reference organization repository
// as Flux does and checks that the operator's GitOps identity may apply
// every object: developer kinds only, no namespaces, non-production
// environments only.
func TestOrganizationRepository(t *testing.T) {
	o := acme(t)
	used := map[string]int{}
	docs := build(t, organizationRoot, used)
	if len(docs) == 0 {
		t.Fatal("empty organization repository")
	}
	err := filepath.WalkDir(organizationRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" || d.Name() == "kustomization.yaml" {
			return err
		}
		// Flux's artifact excludes production/; it goes through change requests.
		if strings.HasPrefix(filepath.ToSlash(path), organizationRoot+"/"+changegitops.Dir) {
			if used[path] != 0 {
				t.Errorf("%s is applied by Flux", path)
			}
			return nil
		}
		if used[path] != 1 {
			t.Errorf("%s is included %d times", path, used[path])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := operator.GitOpsIdentity("tenant-aep-cp", o.Name)
	policies := operator.GitOpsAdmission(o, identity)
	kinds := map[string]bool{}
	for _, d := range docs {
		kind, _ := d["kind"].(string)
		kinds[kind] = true
		if str(d, "apiVersion") != "openchoreo.dev/v1alpha1" {
			t.Errorf("%s: not an OpenChoreo object", ident(d))
		}
		if !slices.Contains(operator.GitOpsResources, resourceOf(kind)) {
			t.Errorf("%s: the GitOps identity may not manage %s", ident(d), kind)
		}
		if str(d, "metadata", "namespace") != "" {
			t.Errorf("%s: the namespace comes from the Kustomization, not the file", ident(d))
		}
		// Flux sets the target namespace before applying.
		applied := map[string]any{}
		for k, v := range d {
			applied[k] = v
		}
		request := map[string]any{"operation": "CREATE", "namespace": o.Name, "userInfo": map[string]any{"username": identity}, "resource": map[string]any{"group": "openchoreo.dev", "version": "v1alpha1", "resource": resourceOf(kind)}}
		denied, err := crdcheck.Admit(policies, request, applied, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(denied) > 0 {
			t.Errorf("%s: denied: %v", ident(d), denied)
		}
	}
	for _, kind := range []string{"Project", "Component", "Workload", "Resource", "SecretReference"} {
		if !kinds[kind] {
			t.Errorf("no %s example", kind)
		}
	}
	// The same repository cannot reach production: a binding of acme's prod
	// environment is denied.
	prod := map[string]any{"apiVersion": "openchoreo.dev/v1alpha1", "kind": "ReleaseBinding", "metadata": map[string]any{"name": "checkout-prod"}, "spec": map[string]any{"environment": "prod", "owner": map[string]any{"projectName": "payments", "componentName": "checkout"}}}
	request := map[string]any{"operation": "CREATE", "namespace": o.Name, "userInfo": map[string]any{"username": identity}, "resource": map[string]any{"group": "openchoreo.dev", "version": "v1alpha1", "resource": "releasebindings"}}
	if denied, err := crdcheck.Admit(policies, request, prod, nil); err != nil || len(denied) == 0 {
		t.Fatalf("production binding admitted: %v", err)
	}
}

// TestProductionDirectory checks the declared production state of the
// example the way the change service's GitOps source plans a merge request
// that adds it, and that Flux's artifact leaves it out.
func TestProductionDirectory(t *testing.T) {
	o := acme(t)
	paths, err := filepath.Glob(filepath.Join(organizationRoot, "production", "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatal("no production example", err)
	}
	var files []changegitops.FileVersions
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		name := changegitops.Dir + filepath.Base(p)
		files = append(files, changegitops.FileVersions{Path: name, Head: data, Merged: data})
	}
	planned, skipped, err := changegitops.Plan(o, files)
	if err != nil || len(skipped) != 0 || len(planned) == 0 {
		t.Fatalf("planned %d, skipped %v: %v", len(planned), skipped, err)
	}
	if !strings.Contains(operator.GitOpsIgnore, "\n/production/\n") {
		t.Fatal("the organization repository source does not exclude production/")
	}
}

// TestOrganizationRepositorySchemas validates the example against the
// pinned OpenChoreo CRDs when the release cache holds them.
func TestOrganizationRepositorySchemas(t *testing.T) {
	if _, err := os.Stat(openChoreoCRDs); err != nil {
		t.Skip("fetch the pinned openchoreo-control-plane chart into release/.cache to validate schemas")
	}
	for _, d := range build(t, organizationRoot, map[string]int{}) {
		kind, _ := d["kind"].(string)
		v, err := crdcheck.Load(filepath.Join(openChoreoCRDs, "openchoreo.dev_"+resourceOf(kind)+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if v.Kind != kind {
			t.Fatalf("CRD for %s serves %s", kind, v.Kind)
		}
		d["metadata"].(map[string]any)["namespace"] = "acme"
		if err := v.Validate(d, nil); err != nil {
			t.Errorf("%s: %v", ident(d), err)
		}
	}
}

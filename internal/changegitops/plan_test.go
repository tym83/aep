package changegitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
)

func testOrg() *api.Organization {
	o := &api.Organization{}
	o.Name = "acme"
	o.Spec.Environments = []api.Environment{{Name: "dev", Tier: "nonprod"}, {Name: "prod", Tier: "prod"}}
	return o
}

const apiRelease = `apiVersion: aep.aenix.io/v1alpha1
kind: ProductionRelease
metadata: {name: shop-api}
spec:
  target: {kind: Component, project: shop, name: api, environment: prod}
  releaseName: %s
`

func release(v string) []byte { return []byte(strings.Replace(apiRelease, "%s", v, 1)) }

func TestParseRejectsInvalidDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"unknown field":         "apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: a}\nspec:\n  target: {kind: Component, project: shop, name: api, environment: prod}\n  releaseName: v1\n  image: evil\n",
		"wrong kind":            "apiVersion: aep.aenix.io/v1alpha1\nkind: ReleaseBinding\nmetadata: {name: a}\nspec: {target: {kind: Component, project: shop, name: api, environment: prod}, releaseName: v1}\n",
		"missing release":       "apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: a}\nspec: {target: {kind: Component, project: shop, name: api, environment: prod}}\n",
		"component parameters":  "apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: a}\nspec: {target: {kind: Component, project: shop, name: api, environment: prod}, releaseName: v1, parameters: {size: 1Gi}}\n",
		"bad name":              "apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: a}\nspec: {target: {kind: Component, project: shop, name: API, environment: prod}, releaseName: v1}\n",
		"project decommission":  "apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: a}\nspec: {target: {kind: Project, name: shop, environment: prod}, state: Absent}\n",
		"deleteData on present": "apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: a}\nspec: {target: {kind: Resource, project: shop, name: db, environment: prod}, releaseName: v1, deleteData: true}\n",
		"inverted window":       "apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: a}\nspec: {target: {kind: Component, project: shop, name: api, environment: prod}, releaseName: v1, window: {start: '2026-12-02T10:00:00Z', end: '2026-12-02T09:00:00Z'}}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, e := Parse("production/x.yaml", []byte(doc)); e == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestPlan(t *testing.T) {
	db := func(extra string) []byte {
		return []byte("apiVersion: aep.aenix.io/v1alpha1\nkind: ProductionRelease\nmetadata: {name: orders-db}\nspec:\n  target: {kind: Resource, project: shop, name: orders-db, environment: prod}\n" + extra)
	}
	for _, tc := range []struct {
		name      string
		files     []FileVersions
		op        api.ChangeOperation
		desired   string
		note, why string
		err       string
	}{
		{name: "changed release promotes", files: []FileVersions{{Path: "production/shop.yaml", Base: release("api-1"), Head: release("api-2"), Merged: release("api-2")}}, op: api.OperationPromote, desired: `{"releaseName":"api-2"}`},
		{name: "new file promotes", files: []FileVersions{{Path: "production/shop.yaml", Head: release("api-2"), Merged: release("api-2")}}, op: api.OperationPromote, desired: `{"releaseName":"api-2"}`},
		{name: "unchanged entry is ignored", files: []FileVersions{{Path: "production/shop.yaml", Base: release("api-1"), Head: release("api-1"), Merged: release("api-1")}}},
		{name: "merge result differs from the reviewed head", files: []FileVersions{{Path: "production/shop.yaml", Base: release("api-1"), Head: release("api-2"), Merged: release("api-3")}}, why: "differs from the reviewed head"},
		{name: "non-production environment", files: []FileVersions{{Path: "production/shop.yaml", Head: []byte(strings.Replace(string(release("api-2")), "environment: prod", "environment: dev", 1)), Merged: []byte(strings.Replace(string(release("api-2")), "environment: prod", "environment: dev", 1))}}, why: "not a production environment"},
		{name: "removed entry", files: []FileVersions{{Path: "production/shop.yaml", Base: release("api-1")}}, why: "set state: Absent"},
		{name: "new resource is promoted first", files: []FileVersions{{Path: "production/db.yaml", Head: db("  releaseName: db-1\n  parameters: {size: 10Gi}\n"), Merged: db("  releaseName: db-1\n  parameters: {size: 10Gi}\n")}}, op: api.OperationPromote, desired: `{"releaseName":"db-1"}`, note: "next merge request"},
		{name: "existing resource is updated", files: []FileVersions{{Path: "production/db.yaml", Base: db("  releaseName: db-1\n"), Head: db("  releaseName: db-1\n  parameters: {size: 20Gi}\n  retainPolicy: Retain\n"), Merged: db("  releaseName: db-1\n  parameters: {size: 20Gi}\n  retainPolicy: Retain\n")}}, op: api.OperationResourceUpdate, desired: `{"resourceRelease":"db-1","resourceTypeEnvironmentConfigs":{"size":"20Gi"},"retainPolicy":"Retain"}`},
		{name: "absent decommissions", files: []FileVersions{{Path: "production/db.yaml", Base: db("  releaseName: db-1\n"), Head: db("  state: Absent\n  deleteData: true\n"), Merged: db("  state: Absent\n  deleteData: true\n")}}, op: api.OperationDecommission, desired: `{"deleteData":true}`},
		{name: "invalid head rejects the merge request", files: []FileVersions{{Path: "production/shop.yaml", Head: []byte("kind: Nope\n"), Merged: release("api-2")}}, err: "schema"},
		{name: "duplicate entries reject the merge request", files: []FileVersions{{Path: "production/a.yaml", Head: release("api-2"), Merged: release("api-2")}, {Path: "production/b.yaml", Head: release("api-3"), Merged: release("api-3")}}, err: "both declare"},
		{name: "invalid base counts everything as changed", files: []FileVersions{{Path: "production/shop.yaml", Base: []byte("{"), Head: release("api-2"), Merged: release("api-2")}}, op: api.OperationPromote, desired: `{"releaseName":"api-2"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planned, skipped, e := Plan(testOrg(), tc.files)
			if tc.err != "" {
				if e == nil || !strings.Contains(e.Error(), tc.err) {
					t.Fatalf("error %v, want %q", e, tc.err)
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			if tc.why != "" {
				if len(planned) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, tc.why) {
					t.Fatalf("planned %v skipped %v, want skip %q", planned, skipped, tc.why)
				}
				return
			}
			if tc.op == "" {
				if len(planned)+len(skipped) != 0 {
					t.Fatalf("planned %v skipped %v", planned, skipped)
				}
				return
			}
			if len(planned) != 1 {
				t.Fatalf("planned %v skipped %v", planned, skipped)
			}
			p := planned[0]
			if p.Spec.Operation != tc.op || string(p.Spec.Desired.Raw) != tc.desired || !strings.Contains(p.Note, tc.note) {
				t.Fatalf("got %s %s note %q", p.Spec.Operation, p.Spec.Desired.Raw, p.Note)
			}
			// Every plan must pass the change service's own validation.
			p.Spec.Requester, p.Spec.Justification = "alice", "x"
			if e := change.ValidateSpec(p.Spec, testNow); e != nil {
				t.Fatal(e)
			}
		})
	}
}

// The example organization repository must stay valid.
func TestExampleProductionFiles(t *testing.T) {
	paths, _ := filepath.Glob("../../examples/gitops/organization/production/*.yaml")
	if len(paths) == 0 {
		t.Fatal("no example production files")
	}
	var files []FileVersions
	for _, p := range paths {
		data, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		name := "production/" + filepath.Base(p)
		if !IsProductionFile(name) {
			t.Fatal(name)
		}
		files = append(files, FileVersions{Path: name, Head: data, Merged: data})
	}
	planned, skipped, e := Plan(testOrg(), files)
	if e != nil || len(skipped) != 0 || len(planned) == 0 {
		t.Fatalf("planned %d skipped %v: %v", len(planned), skipped, e)
	}
}

func TestIsProductionFile(t *testing.T) {
	for p, want := range map[string]bool{
		"production/shop.yaml": true, "production/a/b.yml": true, "production/README.md": false,
		"projects/production/x.yaml": false, "production/../x.yaml": false, "": false,
	} {
		if IsProductionFile(p) != want {
			t.Errorf("%q: want %v", p, want)
		}
	}
}

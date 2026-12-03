package changegitops

import (
	"encoding/json"
	"fmt"
	"sort"

	api "github.com/tym83/aep/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// FileVersions holds one changed production file at the three commits that
// matter: the merge request base, the reviewed head and the merge result.
// A nil slice means the file does not exist at that commit.
type FileVersions struct {
	Path                string
	Base, Head, Merged  []byte
	BasePath, MergePath string
}

// Planned is one ChangeRequest a merge request asks for, without the
// requester and source, which the caller fills in.
type Planned struct {
	Key  string
	File string
	Spec api.ChangeRequestSpec
	// Note explains a part of the declared state the change does not apply.
	Note string
}

// Skipped is an entry the merge request changed that yields no change.
type Skipped struct {
	Key, File, Reason string
}

// Plan compares the entries of the changed production files at the base and
// the reviewed head, and plans one change per entry the merge request
// changed. The desired state is the merge result, which must equal what the
// reviewers saw at the head. Errors in the head or merge result reject the
// whole merge request; an unreadable base only makes every head entry count
// as changed.
func Plan(o *api.Organization, files []FileVersions) ([]Planned, []Skipped, error) {
	base, head, merged := map[string]Entry{}, map[string]Entry{}, map[string]Entry{}
	collect := func(into map[string]Entry, file string, data []byte, strict bool) error {
		if data == nil {
			return nil
		}
		entries, e := Parse(file, data)
		if e != nil {
			if strict {
				return e
			}
			return nil
		}
		for _, entry := range entries {
			if prev, ok := into[entry.Key()]; ok {
				if !strict {
					continue
				}
				return fmt.Errorf("%s and %s both declare %s", prev.File, entry.File, entry.Key())
			}
			into[entry.Key()] = entry
		}
		return nil
	}
	for _, f := range files {
		basePath := f.BasePath
		if basePath == "" {
			basePath = f.Path
		}
		mergePath := f.MergePath
		if mergePath == "" {
			mergePath = f.Path
		}
		if e := collect(base, basePath, f.Base, false); e != nil {
			return nil, nil, e
		}
		if e := collect(head, f.Path, f.Head, true); e != nil {
			return nil, nil, e
		}
		if e := collect(merged, mergePath, f.Merged, true); e != nil {
			return nil, nil, e
		}
	}
	prod := map[string]bool{}
	for _, env := range o.Spec.Environments {
		if env.Tier != "" && env.Tier != "nonprod" {
			prod[env.Name] = true
		}
	}
	var planned []Planned
	var skipped []Skipped
	for _, key := range sortedKeys(head) {
		h := head[key]
		b, existed := base[key]
		if existed && b.Spec.equal(h.Spec) {
			continue
		}
		skip := func(reason string) { skipped = append(skipped, Skipped{Key: key, File: h.File, Reason: reason}) }
		m, ok := merged[key]
		if !ok || !m.Spec.equal(h.Spec) {
			skip("the merge result differs from the reviewed head; change this entry in a new merge request")
			continue
		}
		if h.Spec.AI == nil && !prod[h.Spec.Target.Environment] {
			skip("environment " + h.Spec.Target.Environment + " is not a production environment of the organization; non-production bindings belong in the Flux-applied part of the repository")
			continue
		}
		if existed && b.Spec.effective() == h.Spec.effective() {
			skip("only the model or window changed; nothing to apply")
			continue
		}
		p, e := plan(o.Name, b, existed, h)
		if e != nil {
			skip(e.Error())
			continue
		}
		planned = append(planned, p)
	}
	for _, key := range sortedKeys(base) {
		if _, ok := head[key]; !ok {
			skipped = append(skipped, Skipped{Key: key, File: base[key].File, Reason: "removing an entry does not change production; set state: Absent to decommission"})
		}
	}
	return planned, skipped, nil
}

func sortedKeys(m map[string]Entry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// plan maps one changed entry to an operation. A resource entry that did not
// declare a present binding before is promoted, which creates the binding;
// its parameters apply with the next change of the entry, because a promote
// carries only the release. An existing resource entry is updated with its
// full declared state.
func plan(org string, b Entry, existed bool, h Entry) (Planned, error) {
	s := h.Spec
	if s.AI != nil {
		return planAI(org, h)
	}
	model := s.Model
	if model == "" {
		model = api.ModelNormal
	}
	window, e := s.window()
	if e != nil {
		return Planned{}, e
	}
	p := Planned{Key: h.Key(), File: h.File}
	spec := api.ChangeRequestSpec{Organization: org, Model: model, Target: s.Target, Window: window}
	desired := map[string]any{}
	switch {
	case s.state() == StateAbsent:
		spec.Operation = api.OperationDecommission
		if s.DeleteData {
			desired["deleteData"] = true
		}
	case s.Target.Kind != "Resource":
		spec.Operation = api.OperationPromote
		desired["releaseName"] = s.ReleaseName
	case !existed || b.Spec.state() == StateAbsent:
		spec.Operation = api.OperationPromote
		desired["releaseName"] = s.ReleaseName
		if s.Parameters != nil || s.RetainPolicy != "" {
			p.Note = "the binding is created with the release first; parameters and retainPolicy apply with the next merge request that changes this entry"
		}
	default:
		spec.Operation = api.OperationResourceUpdate
		desired["resourceRelease"] = s.ReleaseName
		if s.Parameters != nil {
			desired["resourceTypeEnvironmentConfigs"] = s.Parameters
		}
		if s.RetainPolicy != "" {
			desired["retainPolicy"] = s.RetainPolicy
		}
	}
	if spec.Target.Kind == "Project" {
		spec.Target.Project = ""
	}
	if len(desired) > 0 {
		raw, e := json.Marshal(desired)
		if e != nil {
			return Planned{}, e
		}
		spec.Desired = &apiextensionsv1.JSON{Raw: raw}
	}
	p.Spec = spec
	return p, nil
}

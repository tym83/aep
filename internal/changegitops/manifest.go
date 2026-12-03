// Package changegitops is the GitOps source of the change service: it turns
// merged merge requests (GitLab) and pull requests (GitHub) of an
// organization repository that change the declared production state into
// ChangeRequests. The requester is the merge request author and the merge
// request approvals become approvals of the change, both mapped to identity
// provider users and checked with the same separation-of-duties rules as the
// decision API. Execution stays with the change controller.
package changegitops

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	api "github.com/tym83/aep/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	// Dir is the directory of the organization repository that declares
	// production state. Flux does not apply it.
	Dir        = "production/"
	APIVersion = "aep.aenix.io/v1alpha1"
	Kind       = "ProductionRelease"
	// StatePresent binds the release; StateAbsent decommissions the binding.
	StatePresent = "Present"
	StateAbsent  = "Absent"
	// maxFileSize bounds one production file.
	maxFileSize = 256 << 10
)

// Schema is the JSON Schema (draft 2020-12) of a ProductionRelease document.
//
//go:embed productionrelease.schema.json
var Schema []byte

var schema = func() *jsonschema.Resolved {
	var s jsonschema.Schema
	if e := json.Unmarshal(Schema, &s); e != nil {
		panic(e)
	}
	r, e := s.Resolve(nil)
	if e != nil {
		panic(e)
	}
	return r
}()

// ProductionRelease declares the production state of one binding.
type ProductionRelease struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name        string            `json:"name"`
		Labels      map[string]string `json:"labels,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec Spec `json:"spec"`
}

// Spec is the declared state. Target names the binding the same way a
// ChangeRequest does; releaseName pins the release (component, project or
// resource release); parameters and retainPolicy configure a resource
// binding; state Absent decommissions it.
type Spec struct {
	AI           *aiDeclaration   `json:"ai,omitempty"`
	Target       api.ChangeTarget `json:"target"`
	State        string           `json:"state,omitempty"`
	ReleaseName  string           `json:"releaseName,omitempty"`
	Parameters   map[string]any   `json:"parameters,omitempty"`
	RetainPolicy string           `json:"retainPolicy,omitempty"`
	DeleteData   bool             `json:"deleteData,omitempty"`
	Model        api.ChangeModel  `json:"model,omitempty"`
	Window       *struct {
		Start string `json:"start"`
		End   string `json:"end"`
	} `json:"window,omitempty"`
}

// Entry is one parsed document with the file it came from.
type Entry struct {
	File string
	Spec Spec
}

// Key identifies the binding an entry declares.
func (e Entry) Key() string { return Key(e.Spec.Target) }

// Key identifies a binding by target kind, project, name and environment.
func Key(t api.ChangeTarget) string {
	project := t.Project
	if t.Kind == "Project" {
		project = t.Name
	}
	return t.Kind + "/" + project + "/" + t.Name + "/" + t.Environment
}

func (s Spec) state() string {
	if s.State == "" {
		return StatePresent
	}
	return s.State
}

// effective is the part of the declared state that a change applies;
// model and window only shape the change itself.
func (s Spec) effective() string {
	if s.AI != nil {
		raw, _ := json.Marshal(s.AI)
		return string(raw)
	}
	raw, _ := json.Marshal(struct {
		State        string         `json:"state"`
		ReleaseName  string         `json:"releaseName,omitempty"`
		Parameters   map[string]any `json:"parameters,omitempty"`
		RetainPolicy string         `json:"retainPolicy,omitempty"`
		DeleteData   bool           `json:"deleteData,omitempty"`
	}{s.state(), s.ReleaseName, s.Parameters, s.RetainPolicy, s.DeleteData})
	return string(raw)
}

func (s Spec) equal(o Spec) bool {
	a, _ := json.Marshal(s)
	b, _ := json.Marshal(o)
	return bytes.Equal(a, b)
}

// IsProductionFile reports whether a repository path declares production
// state: a YAML file below production/.
func IsProductionFile(p string) bool {
	clean := path.Clean(p)
	if clean != p || !strings.HasPrefix(p, Dir) {
		return false
	}
	return strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml")
}

// Parse reads every document of a production file, checks it against the
// schema and the rules the schema cannot express, and returns the entries.
func Parse(file string, data []byte) ([]Entry, error) {
	if len(data) > maxFileSize {
		return nil, fmt.Errorf("%s: file larger than %d bytes", file, maxFileSize)
	}
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var out []Entry
	for i := 1; ; i++ {
		doc, e := reader.Read()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return nil, fmt.Errorf("%s: %w", file, e)
		}
		raw, e := yaml.YAMLToJSON(doc)
		if e != nil {
			return nil, fmt.Errorf("%s document %d: %w", file, i, e)
		}
		if t := bytes.TrimSpace(raw); len(t) == 0 || bytes.Equal(t, []byte("null")) {
			continue
		}
		var generic any
		if e = json.Unmarshal(raw, &generic); e != nil {
			return nil, fmt.Errorf("%s document %d: %w", file, i, e)
		}
		if obj, ok := generic.(map[string]any); ok && obj["apiVersion"] == "ai.aenix.io/v1alpha1" {
			entry, err := parseAI(file, raw)
			if err != nil {
				return nil, fmt.Errorf("%s document %d: %w", file, i, err)
			}
			out = append(out, entry)
			continue
		}
		if e = schema.Validate(generic); e != nil {
			return nil, fmt.Errorf("%s document %d does not match the ProductionRelease schema: %w", file, i, e)
		}
		var pr ProductionRelease
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if e = dec.Decode(&pr); e != nil {
			return nil, fmt.Errorf("%s document %d: %w", file, i, e)
		}
		if e = pr.Spec.validate(); e != nil {
			return nil, fmt.Errorf("%s document %d (%s): %w", file, i, pr.Metadata.Name, e)
		}
		out = append(out, Entry{File: file, Spec: pr.Spec})
	}
	return out, nil
}

// validate checks the cross-field rules the schema leaves out.
func (s Spec) validate() error {
	t := s.Target
	switch t.Kind {
	case "Project":
		if t.Project != "" && t.Project != t.Name {
			return fmt.Errorf("target.project must be empty or equal to the project name")
		}
	default:
		if t.Project == "" {
			return fmt.Errorf("target.project is required for %s targets", t.Kind)
		}
	}
	if s.state() == StatePresent && s.ReleaseName == "" {
		return fmt.Errorf("releaseName is required unless state is Absent")
	}
	if s.state() == StateAbsent {
		if t.Kind == "Project" {
			return fmt.Errorf("a project binding cannot be decommissioned from Git")
		}
		if s.ReleaseName != "" || s.Parameters != nil || s.RetainPolicy != "" {
			return fmt.Errorf("state Absent takes no releaseName, parameters or retainPolicy")
		}
		if s.DeleteData && t.Kind != "Resource" {
			return fmt.Errorf("deleteData applies only to Resource targets")
		}
	} else if s.DeleteData {
		return fmt.Errorf("deleteData requires state Absent")
	}
	if t.Kind != "Resource" && (s.Parameters != nil || s.RetainPolicy != "") {
		return fmt.Errorf("parameters and retainPolicy apply only to Resource targets")
	}
	if s.Window != nil {
		if _, e := s.window(); e != nil {
			return e
		}
	}
	return nil
}

func (s Spec) window() (*api.ChangeWindow, error) {
	if s.Window == nil {
		return nil, nil
	}
	start, e1 := time.Parse(time.RFC3339, s.Window.Start)
	end, e2 := time.Parse(time.RFC3339, s.Window.End)
	if e1 != nil || e2 != nil || !start.Before(end) {
		return nil, fmt.Errorf("window needs RFC 3339 start and end, start before end")
	}
	return &api.ChangeWindow{Start: metav1.NewTime(start), End: metav1.NewTime(end)}, nil
}

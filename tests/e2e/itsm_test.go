//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tym83/aep/internal/itsm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Namespaces overrides the default itsm-<organization> bridge namespace.
type itsmConfig struct {
	Organizations []string
	Namespaces    map[string]string
}

func TestITSM(t *testing.T) {
	if *configPath == "" {
		t.Skip("no config supplied; ITSM journey disabled")
	}
	// Even opt-in harness debugging must not expose response bodies here.
	t.Setenv("AEP_E2E_SHOW_ERRORS", "")
	c, err := loadConfig(*configPath)
	if err != nil {
		t.Fatal("cannot load acceptance config (details redacted)")
	}
	if c.ITSM == nil || len(c.ITSM.Organizations) == 0 {
		t.Skip("itsm.organizations not configured; ITSM journey disabled")
	}
	if c.ManagementKubeconfig == "" {
		t.Fatal("managementKubeconfig required for ITSM journey")
	}
	for _, name := range c.ITSM.Organizations {
		index := -1
		for i, o := range c.Organizations {
			if o.Name == name {
				index = i
			}
		}
		if index < 0 {
			t.Fatal("itsm.organizations must reference configured organizations")
		}
	}
	for _, name := range c.ITSM.Organizations {
		t.Run(name, func(t *testing.T) {
			s := newSuite(t, c)
			org := 0
			for i, o := range c.Organizations {
				if o.Name == name {
					org = i
				}
			}
			ns := c.ITSM.Namespaces[name]
			if ns == "" {
				ns = "itsm-" + name
			}
			d := (&repoJourneys{}).management(s)
			get := func(gvr schema.GroupVersionResource, namespace, name string) map[string]any {
				o, err := d.Resource(gvr).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					return nil
				}
				if err != nil {
					t.Fatal("management API read failed (details redacted)")
				}
				return o.Object
			}
			s.wait("Organization ITSMBridgeReady=True with reason Reconciled", func() bool {
				o := get(organizationGVR, "", name)
				rows, _ := field(o, "status.conditions").([]any)
				for _, row := range rows {
					r, _ := row.(map[string]any)
					if str(r, "type") == "ITSMBridgeReady" {
						return str(r, "status") == "True" && str(r, "reason") == "Reconciled"
					}
				}
				return false
			})
			s.wait("ITSM HelmRelease Ready", func() bool {
				return ready(get(schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}, ns, "itsm"))
			})
			secret := get(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, ns, "aep-itsm-"+name+"-client")
			data, _ := field(secret, "data").(map[string]any)
			for _, key := range []string{"client-id", "client-secret", "token-url"} {
				if _, ok := data[key]; !ok {
					t.Fatalf("ITSM client Secret missing key %s (details redacted)", key)
				}
			}
			// An absent run-owned target requires no resource cleanup or approval.
			// ChangeRequests are retained as audit records, as in the matrix journey.
			s.fixtures[org].project = s.name("absent-project")
			id := s.newChange(org, "developer", "change", "decommission", s.name("absent"), "")
			t.Log("ChangeRequest retained as an audit record")
			subject := "change/" + name + "/" + id
			stateName := "itsm-" + itsm.Digest([]byte(name + "/" + subject))[:48]
			// Outbound mirroring stores its vendor reference in bridge state, not
			// ChangeRequest status. A reference acknowledges the mirror; Done also
			// requires the vendor workflow to reach its target, which may need CAB.
			// This journey does not approve vendor changes.
			s.wait("ITSM change mirrored with external reference", func() bool {
				cm := get(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, ns, stateName)
				var record itsm.Record
				if json.Unmarshal([]byte(str(cm, "data.state")), &record) != nil {
					return false
				}
				return record.Failure == 0 && strings.TrimSpace(record.Ref) != "" && record.Event.Subject == subject
			})
		})
	}
}

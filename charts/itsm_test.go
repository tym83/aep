package charts

import (
	"slices"
	"testing"

	"github.com/tym83/aep/internal/crdcheck"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func itsmValues(extra ...string) []string {
	return append([]string{"credentialsSecret=itsm-acme", "config.organization=acme", "config.changeNamespace=tenant-acme"}, extra...)
}

func bridgeContainer(t *testing.T, out string) map[string]any {
	t.Helper()
	d := resources(t, out)["Deployment"]
	containers := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	return containers[0].(map[string]any)
}

func envNamed(c map[string]any, name string) map[string]any {
	env, _ := c["env"].([]any)
	for _, e := range env {
		if m := e.(map[string]any); m["name"] == name {
			return m
		}
	}
	return nil
}

// Without aepClientSecret the pod reads every credential, AEP_CLIENT_SECRET
// included, from credentialsSecret, as releases installed by hand expect.
func TestITSMBridgeCredentialsSecretOnly(t *testing.T) {
	out, err := render(t, "aep-itsm-bridge", itsmValues()...)
	if err != nil {
		t.Fatal(out, err)
	}
	c := bridgeContainer(t, out)
	if envNamed(c, "AEP_CLIENT_SECRET") != nil {
		t.Fatal("AEP_CLIENT_SECRET overridden without aepClientSecret")
	}
	from := c["envFrom"].([]any)
	if len(from) != 1 || from[0].(map[string]any)["secretRef"].(map[string]any)["name"] != "itsm-acme" {
		t.Fatal(from)
	}
}

// With aepClientSecret the operator's client Secret overrides the key, while
// vendor credentials and HMAC keys still come from credentialsSecret.
func TestITSMBridgeAEPClientSecret(t *testing.T) {
	for _, tc := range []struct {
		values []string
		key    string
	}{
		{itsmValues("aepClientSecret.name=aep-itsm-acme-client"), "client-secret"},
		{itsmValues("aepClientSecret.name=aep-itsm-acme-client", "aepClientSecret.key=secret", "caBundleConfigMap=corporate-ca"), "secret"},
	} {
		out, err := render(t, "aep-itsm-bridge", tc.values...)
		if err != nil {
			t.Fatal(out, err)
		}
		c := bridgeContainer(t, out)
		env := envNamed(c, "AEP_CLIENT_SECRET")
		if env == nil {
			t.Fatal("AEP_CLIENT_SECRET not set from aepClientSecret")
		}
		ref := env["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
		if ref["name"] != "aep-itsm-acme-client" || ref["key"] != tc.key {
			t.Fatal(ref)
		}
		if c["envFrom"].([]any)[0].(map[string]any)["secretRef"].(map[string]any)["name"] != "itsm-acme" {
			t.Fatal("credentialsSecret dropped")
		}
		if slices.Contains(tc.values, "caBundleConfigMap=corporate-ca") && envNamed(c, "SSL_CERT_FILE") == nil {
			t.Fatal("CA bundle environment lost")
		}
	}
}

// The operator may delete namespaces, but its admission policy confines it
// to the ITSM bridge namespaces it created and marked.
func TestOperatorNamespaceDeletion(t *testing.T) {
	out, err := render(t, "aep-operator", "aepcpKubeconfigSecret=cp/access")
	if err != nil {
		t.Fatal(out, err)
	}
	docs := mcpDocuments(t, out)
	deletes := false
	var policies []*unstructured.Unstructured
	for _, doc := range docs {
		switch doc["kind"] {
		case "ClusterRole":
			if doc["metadata"].(map[string]any)["name"] != "aep-operator" {
				continue
			}
			for _, r := range doc["rules"].([]any) {
				rule := r.(map[string]any)
				if slices.Contains(rule["resources"].([]any), any("namespaces")) && slices.Contains(rule["verbs"].([]any), any("delete")) {
					deletes = true
					if len(rule["resources"].([]any)) != 1 || len(rule["verbs"].([]any)) != 1 {
						t.Fatalf("namespace deletion bundled with other rights: %v", rule)
					}
				}
			}
		case "ValidatingAdmissionPolicy":
			policies = append(policies, &unstructured.Unstructured{Object: doc})
		}
	}
	if !deletes {
		t.Fatal("operator cannot delete ITSM bridge namespaces")
	}
	request := func(user string) map[string]any {
		return map[string]any{"operation": "DELETE", "userInfo": map[string]any{"username": user}, "resource": map[string]any{"group": "", "resource": "namespaces"}}
	}
	operator := "system:serviceaccount:default:aep-operator"
	ns := func(labels map[string]any) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": "x", "labels": labels}}
	}
	for _, tc := range []struct {
		name   string
		user   string
		object map[string]any
		denied bool
	}{
		{"marked agent namespace", operator, ns(map[string]any{"aep.aenix.io/sre-agent": "true", "aep.aenix.io/organization": "uid"}), false},
		{"marked bridge namespace", operator, ns(map[string]any{"aep.aenix.io/itsm-bridge": "true", "aep.aenix.io/organization": "uid"}), false},
		{"tenant namespace", operator, ns(map[string]any{"aep.aenix.io/organization": "uid"}), true},
		{"unlabelled namespace", operator, map[string]any{"metadata": map[string]any{"name": "kube-system"}}, true},
		{"other identity", "admin", map[string]any{"metadata": map[string]any{"name": "kube-system"}}, false},
	} {
		denied, err := crdcheck.Admit(policies, request(tc.user), nil, tc.object)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		if (len(denied) > 0) != tc.denied {
			t.Errorf("%s: denied %v", tc.name, denied)
		}
	}
}

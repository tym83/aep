package charts

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func alertingValues(extra ...string) []string {
	return append([]string{"config.organization=acme", "config.destinations[0].name=oncall", "config.destinations[0].type=pagerduty", "config.destinations[0].secret=pagerduty-acme"}, extra...)
}

func named(objects []map[string]any, kind, name string) map[string]any {
	for _, o := range objects {
		if o["kind"] == kind && o["metadata"].(map[string]any)["name"] == name {
			return o
		}
	}
	return nil
}

func TestAlertNotifierChart(t *testing.T) {
	out, err := render(t, "aep-alert-notifier", alertingValues("readApi.namespace=aep-system", "readApi.serviceAccount=aep-read-api")...)
	if err != nil {
		t.Fatal(out, err)
	}
	objects := renderedObjects(t, out)
	// The pod reads only the ingest Secret and the destination Secrets.
	creds := named(objects, "Role", "alert-notifier-credentials")
	names := creds["rules"].([]any)[0].(map[string]any)["resourceNames"].([]any)
	if !slices.Equal(names, []any{"alert-notifier-ingest", "pagerduty-acme"}) {
		t.Fatalf("credential Role %v", names)
	}
	// The read API reads only the read model.
	view := named(objects, "Role", "alert-notifier-view")
	rule := view["rules"].([]any)[0].(map[string]any)
	if !slices.Equal(rule["resourceNames"].([]any), []any{"alert-notifier-view"}) || !slices.Equal(rule["verbs"].([]any), []any{"get"}) {
		t.Fatalf("view Role %v", rule)
	}
	binding := named(objects, "RoleBinding", "alert-notifier-view")
	subject := binding["subjects"].([]any)[0].(map[string]any)
	if subject["name"] != "aep-read-api" || subject["namespace"] != "aep-system" {
		t.Fatal(subject)
	}
	cm := named(objects, "ConfigMap", "alert-notifier")
	var config map[string]any
	if err := json.Unmarshal([]byte(cm["data"].(map[string]any)["config.json"].(string)), &config); err != nil || config["organization"] != "acme" || config["namespace"] != "default" {
		t.Fatalf("config %v %v", config, err)
	}
	if named(objects, "ClusterRole", "default-alert-notifier-tokenreview") != nil {
		t.Fatal("TokenReview access without trusted service accounts")
	}
	out, err = render(t, "aep-alert-notifier", alertingValues("config.trustedServiceAccounts[0]=system:serviceaccount:aep-system:aep-mcp-alert-router", "tls.secret=tls", "tls.clientCASecret=ca")...)
	if err != nil {
		t.Fatal(out, err)
	}
	objects = renderedObjects(t, out)
	if named(objects, "ClusterRole", "default-alert-notifier-tokenreview") == nil || !strings.Contains(out, "--client-ca=/client-ca/ca.crt") || !strings.Contains(out, "scheme: HTTPS") {
		t.Fatal("trusted accounts or mTLS not rendered")
	}
	for name, values := range map[string][]string{
		"no organization":  {"config.destinations[0].name=x", "config.destinations[0].type=pagerduty", "config.destinations[0].secret=s"},
		"no destination":   {"config.organization=acme"},
		"no secret":        {"config.organization=acme", "config.destinations[0].name=x", "config.destinations[0].type=pagerduty"},
		"mTLS without TLS": alertingValues("tls.clientCASecret=ca"),
	} {
		if out, err := render(t, "aep-alert-notifier", values...); err == nil {
			t.Errorf("%s rendered:\n%s", name, out)
		}
	}
}

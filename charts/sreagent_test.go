package charts

import "testing"

func TestAgentSeparateOAuthSecret(t *testing.T) {
	for _, separate := range []bool{false, true} {
		values := append(agentValues(), "dev=true")
		if separate {
			values = append(values, "oauthClientSecret.name=operator-client", "oauthClientSecret.key=client-secret")
		}
		out, err := render(t, "aep-sre-agent", values...)
		if err != nil {
			t.Fatal(out, err)
		}
		d := resources(t, out)["Deployment"]
		containers := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
		for i, raw := range containers {
			c := raw.(map[string]any)
			env := envNamed(c, "OAUTH_CLIENT_SECRET")
			if !separate && i == 0 {
				if env != nil {
					t.Fatal("legacy envFrom overridden")
				}
				continue
			}
			ref := env["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
			if separate {
				if ref["name"] != "operator-client" || ref["key"] != "client-secret" {
					t.Fatal(ref)
				}
			} else if ref["key"] != "OAUTH_CLIENT_SECRET" {
				t.Fatal(ref)
			}
		}
	}
}

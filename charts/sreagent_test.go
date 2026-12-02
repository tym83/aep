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

func TestOperatorSREAgentValues(t *testing.T) {
	out, err := render(t, "aep-operator", "aepcpKubeconfigSecret=cp/access", "sreAgent.chart.version=1.2.3", "sreAgent.mcpUrl=https://mcp.example/mcp", "sreAgent.jwt.issuer=https://id.example", "sreAgent.jwt.audience=agent", "sreAgent.jwt.jwksUrl=https://id.example/keys")
	if err != nil {
		t.Fatal(out, err)
	}
	d := resources(t, out)["Deployment"]
	c := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	args := c["args"].([]any)
	for _, want := range []string{"--sre-agent-chart-version=1.2.3", "--sre-agent-chart-name=aep-sre-agent", "--sre-agent-chart-source=HelmRepository/aep-gitops/aep", "--sre-agent-mcp-url=https://mcp.example/mcp", "--sre-agent-jwt-audience=agent"} {
		found := false
		for _, arg := range args {
			if arg == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %s", want)
		}
	}
}

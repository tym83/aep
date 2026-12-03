//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}
func (s *suite) mcpCell(role string, target int, tool string, allow bool) {
	tok := s.auth(0, role, false)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// HTTP authentication failures have an explicit status, not a generic SDK error.
	if !contains([]string{"developer", "platform", "admin", "auditor", "other"}, role) {
		code, _, err := exchange(ctx, s.c.Endpoints["mcp"], "", "POST", tok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "acceptance", "version": "1"}}}, nil)
		want := 403
		if role == "anonymous" {
			want = 401
		}
		if err != nil || code != want {
			s.t.Errorf("MCP authentication: HTTP %d, want %d", code, want)
		}
		return
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "acceptance", Version: "1"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: s.c.Endpoints["mcp"], HTTPClient: &http.Client{Transport: bearerTransport{tok}, Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}, nil)
	if err != nil {
		s.t.Fatal("MCP initialization failed (details redacted)")
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: map[string]any{"org": s.c.Organizations[target].Name, "tier": "nonprod", "service": "nonprod/Postgres/" + s.fixtures[target].resource}})
	if err != nil {
		s.t.Fatal("MCP call failed (details redacted)")
	}
	raw, _ := json.Marshal(result)
	if allow && result.IsError {
		s.t.Error("MCP authorized tool returned an error")
	}
	if !allow {
		if !result.IsError || !strings.Contains(string(raw), "organization mismatch") {
			s.t.Error("MCP expected organization mismatch tool error")
		}
		s.denied(403, string(raw), target)
	}
}
func (s *suite) isolation() {
	a, b := s.c.Organizations[0], s.c.Organizations[1]
	if a.TierKubeconfig == "" || b.TierKubeconfig == "" {
		s.t.Skip("tier kubeconfigs not configured; network/kubectl checks skipped")
	}
	if a.ProbeNamespace == "" || b.ProbeNamespace == "" || s.c.Network.Image == "" || s.c.Network.ControlAddress == "" || b.PostgresAddress == "" || b.APIAddress == "" {
		s.t.Fatal("tier kubeconfigs require probe namespaces, image, positive control and B addresses")
	}
	// Literal addresses distinguish routing isolation from a DNS lookup failure.
	for _, address := range []string{s.c.Network.ControlAddress, b.PostgresAddress, b.APIAddress} {
		host, _, err := net.SplitHostPort(address)
		if err != nil || net.ParseIP(host) == nil {
			s.t.Fatal("network addresses must be literal IP:port")
		}
	}
	probe := s.name("probe")
	kube := []string{"kubectl", "--kubeconfig", a.TierKubeconfig, "--request-timeout=30s", "-n", a.ProbeNamespace}
	s.t.Cleanup(func() {
		if _, err := isolationCommand(kube, "delete", "pod", probe, "--ignore-not-found", "--wait=false"); err != nil {
			s.t.Error(err)
		}
	})
	if _, err := isolationCommand(kube, "run", probe, "--image="+s.c.Network.Image, "--restart=Never", "--override-type=strategic", "--overrides="+probeOverrides(probe), "--labels=aep.aenix.io/e2e-run="+s.run, "--command", "--", "sleep", "600"); err != nil {
		s.t.Fatal(err)
	}
	if _, err := isolationCommand(kube, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=30s"); err != nil {
		s.t.Fatalf("probe pod did not become Ready: %v", err)
	}
	check := func(address string, want bool) {
		host, port, _ := net.SplitHostPort(address)
		// Exit 1 from nc alone is insufficient: missing tools also fail. Emit a
		// marker only after validating nc and running a bounded TCP check.
		script := `command -v nc >/dev/null || exit 42; if nc -z -w 5 "$1" "$2"; then echo CONNECTED; else echo BLOCKED; fi`
		out, err := isolationCommand(kube, "exec", probe, "--", "sh", "-c", script, "probe", host, port)
		expected := "BLOCKED"
		if want {
			expected = "CONNECTED"
		}
		if err != nil || out != expected {
			s.t.Errorf("network probe expected %s: %v (stdout redacted)", expected, err)
		}
	}
	check(s.c.Network.ControlAddress, true)
	check(b.PostgresAddress, false)
	check(b.APIAddress, false)
	// B's own pod provides a positive control: inaccessible/dead targets must not
	// be mistaken for isolation. This pod has the same image and probe command.
	bkube := []string{"kubectl", "--kubeconfig", b.TierKubeconfig, "--request-timeout=30s", "-n", b.ProbeNamespace}
	s.t.Cleanup(func() {
		if _, err := isolationCommand(bkube, "delete", "pod", probe, "--ignore-not-found", "--wait=false"); err != nil {
			s.t.Error(err)
		}
	})
	if _, err := isolationCommand(bkube, "run", probe, "--image="+s.c.Network.Image, "--restart=Never", "--override-type=strategic", "--overrides="+probeOverrides(probe), "--labels=aep.aenix.io/e2e-run="+s.run, "--command", "--", "sleep", "600"); err != nil {
		s.t.Fatal(err)
	}
	if _, err := isolationCommand(bkube, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=30s"); err != nil {
		s.t.Fatal(err)
	}
	kube = bkube
	check(b.PostgresAddress, true)
	check(b.APIAddress, true)
	if s.c.ManagementKubeconfig == "" {
		s.t.Skip("management kubeconfig not configured; network checks completed, credential isolation skipped")
	}
	raw, err := isolationCommand([]string{"kubectl", "--kubeconfig", s.c.ManagementKubeconfig}, "config", "view", "--raw", "--minify", "--flatten", "-o", "json")
	if err != nil {
		s.t.Fatal(err)
	}
	var view struct {
		Clusters []struct {
			Cluster struct {
				Server string `json:"server"`
				CA     string `json:"certificate-authority-data"`
			} `json:"cluster"`
		} `json:"clusters"`
	}
	if json.Unmarshal([]byte(raw), &view) != nil || len(view.Clusters) != 1 {
		s.t.Fatal("invalid management kubeconfig")
	}
	ca, err := base64.StdEncoding.DecodeString(view.Clusters[0].Cluster.CA)
	if err != nil || len(ca) == 0 {
		s.t.Fatal("management CA required")
	}
	caPath := filepath.Join(s.t.TempDir(), "ca.crt")
	if err = os.WriteFile(caPath, ca, 0600); err != nil {
		s.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// Only endpoint and CA come from management. Authentication remains A's tier
	// identity. Explicitly disable an inherited insecure-skip-tls-verify flag.
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", a.TierKubeconfig, "--server", view.Clusters[0].Cluster.Server, "--certificate-authority", caPath, "--insecure-skip-tls-verify=false", "--request-timeout=30s", "get", "namespaces", "--field-selector=metadata.name=tenant-"+b.Name+"-nonprod", "-o", "json")
	out, err := cmd.CombinedOutput()
	if err == nil || !kubernetesDenial(string(out)) {
		s.t.Fatal("expected explicit Kubernetes authentication/authorization denial, not a transport failure")
	}
	s.t.Log(fmt.Sprintf("network and management credential isolation checked for run %s", s.run))
}

// Strategic merge retains the generated image, command and run label.
func probeOverrides(name string) string {
	v := map[string]any{"spec": map[string]any{
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65534, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"containers":      []any{map[string]any{"name": name, "securityContext": map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}}},
	}}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// Suppress the remainder after a credential marker, including quoted values.
var diagnosticSecrets = regexp.MustCompile(`(?i)(bearer[ \t]+.*|(?:--)?(?:token|access[_-]?token|refresh[_-]?token|password|client[_-]?secret|authorization)["']?(?:[ \t]*[:=]|[ \t]+).*|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|https?://[^\s/@]+:[^\s/@]+@)`)

func diagnosticLine(stderr string) string {
	line, _, _ := strings.Cut(stderr, "\n")
	line = diagnosticSecrets.ReplaceAllString(line, "[REDACTED]")
	if len(line) > 500 {
		line = line[:500] + "..."
	}
	return strings.TrimSpace(line)
}

func isolationCommand(command []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, command[0], append(append([]string{}, command[1:]...), args...)...).Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("command failed: %s", diagnosticLine(string(exit.Stderr)))
		}
		return "", fmt.Errorf("command failed: %T", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// kubectl words a 401 differently depending on where the request fails, for
// example "provide credentials" when the API server is reached in-cluster.
func kubernetesDenial(out string) bool {
	for _, marker := range []string{"Forbidden", "Unauthorized", "must be logged in", "provide credentials"} {
		if strings.Contains(out, marker) {
			return true
		}
	}
	return false
}

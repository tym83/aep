package audit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestControllerLoadsConfigurationAndPublishesStatus(t *testing.T) {
	cfg, _ := json.Marshal(OrgConfig{Organization: "acme", UID: "u1", Generation: 3, Sources: []string{CategoryKubernetes}, Destinations: []DestinationConfig{{Name: "siem", Type: TypeSyslog, Endpoint: "siem.example:6514", Format: "cef"}}})
	client := fake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: OrgConfigName("acme"), Namespace: "aep-system", Labels: map[string]string{OrganizationLabel: "acme"}}, Data: map[string]string{ConfigKey: string(cfg)}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: OrgConfigName("globex"), Namespace: "aep-system", Labels: map[string]string{OrganizationLabel: "globex"}}, Data: map[string]string{ConfigKey: string(cfg)}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: OrgStatusName("gone"), Namespace: "aep-system", Labels: map[string]string{StatusLabel: "true", OrganizationLabel: "gone"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "aep-audit-source-cp-cp2", Namespace: "aep-system", Labels: map[string]string{SourceLabel: CategoryKubernetes}}, Data: map[string][]byte{"token": []byte(strings.Repeat("t", 32)), "source": []byte("controlplane-cp2")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "short", Namespace: "aep-system", Labels: map[string]string{SourceLabel: CategoryKubernetes}}, Data: map[string][]byte{"token": []byte("short"), "source": []byte("bad")}},
	)
	registry := NewSourceRegistry(nil)
	router := NewRouter(t.TempDir(), 1<<20, registry, KubeSecrets{Client: client, Namespace: "aep-system"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Controller{Client: client, Namespace: "aep-system", Router: router, Sources: registry, followers: map[string]follower{}}
	c.load(ctx)
	c.publish(ctx)
	if got := registry.Category("controlplane-cp2"); got != CategoryKubernetes {
		t.Fatalf("registered source category %q", got)
	}
	if registry.Category("bad") != "" {
		t.Fatal("short token registered")
	}
	cm, err := client.CoreV1().ConfigMaps("aep-system").Get(ctx, OrgStatusName("acme"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var st OrgStatus
	if err = json.Unmarshal([]byte(cm.Data[StatusKey]), &st); err != nil {
		t.Fatal(err)
	}
	if st.ConfigGeneration != 3 || len(st.Destinations) != 1 || st.Destinations[0].Format != "cef" || !st.Destinations[0].Ready || len(st.Sources) != 1 {
		t.Fatalf("status %+v", st)
	}
	cm, err = client.CoreV1().ConfigMaps("aep-system").Get(ctx, OrgStatusName("globex"), metav1.GetOptions{})
	if err != nil || !strings.Contains(cm.Data[StatusKey], "names another organization") {
		t.Fatalf("refused configuration not reported: %v", err)
	}
	if _, err = client.CoreV1().ConfigMaps("aep-system").Get(ctx, OrgStatusName("gone"), metav1.GetOptions{}); err == nil {
		t.Fatal("stale status kept")
	}
	if _, err = client.CoreV1().ConfigMaps("aep-system").Get(ctx, SourcesStatusName, metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenChoreoLogTokenRotatesWithoutRestart(t *testing.T) {
	kubeconfig := func(server, token string) []byte {
		return []byte("apiVersion: v1\nkind: Config\nclusters: [{name: c, cluster: {server: " + server + "}}]\nusers: [{name: u, user: {token: " + token + "}}]\ncontexts: [{name: c, context: {cluster: c, user: u}}]\ncurrent-context: c\n")
	}
	data := func(server, token, expires string) map[string][]byte {
		return map[string][]byte{"kubeconfig": kubeconfig(server, token), "source": []byte("openchoreo-default"), "expires": []byte(expires)}
	}
	a, cfg, err := followIdentity(data("https://cp.example:6443", "one", "2026-12-03T00:00:00Z"))
	if err != nil || cfg.BearerToken != "one" {
		t.Fatal(err)
	}
	b, cfg, _ := followIdentity(data("https://cp.example:6443", "two", "2026-12-04T00:00:00Z"))
	if a != b || cfg.BearerToken != "two" {
		t.Fatal("a rotated token restarts the follower")
	}
	if c, _, _ := followIdentity(data("https://other.example:6443", "two", "")); c == a {
		t.Fatal("a changed server keeps the follower")
	}
	token := &atomic.Value{}
	token.Store("one")
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = append(got, r.Header.Get("Authorization")) }))
	defer srv.Close()
	client := &http.Client{Transport: rotatingToken{token: token, next: http.DefaultTransport}}
	for _, next := range []string{"two", ""} {
		resp, err := client.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		token.Store(next)
	}
	if strings.Join(got, ",") != "Bearer one,Bearer two" {
		t.Fatalf("%v", got)
	}
}

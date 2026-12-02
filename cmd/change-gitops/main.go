// Command change-gitops is the GitOps source of the change service: it turns
// merged merge requests of organization repositories that change production/
// into ChangeRequests. It receives VCS webhooks and rescans periodically.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	"github.com/tym83/aep/internal/changegitops"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}

func run() error {
	var kubeconfig, listen, orgNamespaceTemplate, mapping, keycloakURL, keycloakRealm, clientID, clientSecretFile string
	var resync, lookback time.Duration
	flag.StringVar(&kubeconfig, "mgmt-kubeconfig", "", "Management kubeconfig; default in-cluster")
	flag.StringVar(&listen, "listen", ":8090", "Webhook listen address")
	flag.StringVar(&orgNamespaceTemplate, "org-namespace-template", "tenant-{org}", "Maps an organization to its management namespace")
	flag.StringVar(&mapping, "identity-mapping", changegitops.MapUsername, "How VCS users map to identity provider users: username or email (public verified email, matched to a verified Keycloak email)")
	flag.StringVar(&keycloakURL, "keycloak-url", "", "Keycloak base URL (required)")
	flag.StringVar(&keycloakRealm, "keycloak-realm", "", "Keycloak realm of the AEP users (required)")
	flag.StringVar(&clientID, "keycloak-client-id", "aep-change-gitops", "Confidential client whose service account has view-users and query-groups")
	flag.StringVar(&clientSecretFile, "keycloak-client-secret-file", "", "File with the client secret (required)")
	flag.DurationVar(&resync, "resync", 5*time.Minute, "Interval of the scan that catches missed webhooks")
	flag.DurationVar(&lookback, "lookback", change.DefaultApprovalTTL, "Merges older than this are never turned into changes")
	flag.Parse()
	if keycloakURL == "" || keycloakRealm == "" || clientSecretFile == "" {
		return fmt.Errorf("keycloak-url, keycloak-realm and keycloak-client-secret-file are required")
	}
	if mapping != changegitops.MapUsername && mapping != changegitops.MapEmail {
		return fmt.Errorf("identity-mapping must be username or email")
	}
	if resync < time.Minute || lookback < time.Hour {
		return fmt.Errorf("resync must be at least 1m and lookback at least 1h")
	}
	secret, e := os.ReadFile(clientSecretFile)
	if e != nil {
		return fmt.Errorf("cannot read the Keycloak client secret: %w", e)
	}
	var mgmt *rest.Config
	if kubeconfig != "" {
		mgmt, e = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		mgmt, e = rest.InClusterConfig()
	}
	if e != nil {
		return e
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme} {
		if e := add(scheme); e != nil {
			return e
		}
	}
	c, e := client.New(mgmt, client.Options{Scheme: scheme})
	if e != nil {
		return e
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	source := &changegitops.Source{
		Client: c,
		Directory: &changegitops.Keycloak{
			URL: keycloakURL, Realm: keycloakRealm, ClientID: clientID,
			ClientSecret: strings.TrimSpace(string(secret)), HTTP: &http.Client{Timeout: 30 * time.Second},
		},
		Repositories:         changegitops.SecretRepositories(c, orgNamespaceTemplate),
		OrgNamespaceTemplate: orgNamespaceTemplate,
		Mapping:              mapping,
		Lookback:             lookback,
		Log:                  log,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		for {
			scan, cancel := context.WithTimeout(ctx, resync)
			if e := source.ScanAll(scan); e != nil {
				log.Error("scan incomplete", "error", e)
			}
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(resync):
			}
		}
	}()
	mux := http.NewServeMux()
	mux.Handle(changegitops.WebhookPath, &changegitops.Webhook{Source: source})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	server := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	if e := server.ListenAndServe(); e != nil && e != http.ErrServerClosed {
		return e
	}
	return nil
}

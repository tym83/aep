// Command alert-notifier delivers one organization's alerts to PagerDuty and
// Jira Service Management (docs/alerting.md).
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	// Suppression windows name IANA zones; the image has no zoneinfo.
	_ "time/tzdata"

	"github.com/tym83/aep/internal/alertnotifier"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	configFile := flag.String("config", "/etc/alert-notifier/config.json", "Notifier JSON configuration")
	listen := flag.String("listen", ":8080", "Listen address")
	kubeconfig := flag.String("kubeconfig", "", "Management kubeconfig; default in-cluster")
	namespace := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "State namespace; default the pod namespace")
	cert := flag.String("tls-cert", "", "Server certificate PEM; plain HTTP when empty")
	key := flag.String("tls-key", "", "Server key PEM")
	caFile := flag.String("client-ca", "", "CA PEM of senders authenticating with client certificates (mTLS)")
	flag.Parse()
	if (*cert == "") != (*key == "") {
		return errors.New("tls-cert and tls-key are required together")
	}
	if *caFile != "" && *cert == "" {
		return errors.New("client-ca requires server TLS")
	}
	raw, err := os.ReadFile(*configFile)
	if err != nil {
		return err
	}
	cfg := &alertnotifier.Config{}
	if err = json.Unmarshal(raw, cfg); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	var restConfig *rest.Config
	if *kubeconfig != "" {
		restConfig, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		restConfig, err = rest.InClusterConfig()
	}
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	n, err := alertnotifier.New(cfg, client, *namespace)
	if err != nil {
		return err
	}
	handler := &alertnotifier.Handler{N: n}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil {
			return err
		}
		handler.ClientCA = x509.NewCertPool()
		if !handler.ClientCA.AppendCertsFromPEM(pem) {
			return errors.New("invalid client CA")
		}
		// Token and HMAC senders connect without a certificate.
		tlsConfig.ClientCAs, tlsConfig.ClientAuth = handler.ClientCA, tls.VerifyClientCertIfGiven
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go n.Run(ctx)
	server := &http.Server{Addr: *listen, Handler: handler, TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("alert notifier of %s listening on %s", cfg.Organization, *listen)
	if *cert != "" {
		err = server.ListenAndServeTLS(*cert, *key)
	} else {
		err = server.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

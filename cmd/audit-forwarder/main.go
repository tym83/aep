package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/tym83/aep/internal/audit"
	"github.com/tym83/aep/internal/objectstore"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
func run() error {
	if len(os.Args) > 1 && os.Args[1] == "verify" {
		f := flag.NewFlagSet("verify", flag.ContinueOnError)
		prev := f.String("prev-hash", "", "trusted predecessor (empty = genesis)")
		last := f.String("last-hash", "", "trusted final hash")
		if e := f.Parse(os.Args[2:]); e != nil {
			return e
		}
		if f.NArg() != 1 {
			return fmt.Errorf("usage: audit-forwarder verify [flags] export.jsonl")
		}
		r, e := os.Open(f.Arg(0))
		if e != nil {
			return e
		}
		defer r.Close()
		h, e := audit.Verify(r, *prev, *last)
		if e == nil {
			fmt.Println(h)
		}
		return e
	}
	mgmt := flag.String("mgmt-kubeconfig", "", "management kubeconfig; empty = in cluster")
	dir := flag.String("spool", "/var/lib/audit", "durable PVC directory")
	stream := flag.String("stream", "management", "unique stable stream ID")
	max := flag.Int("spool-bytes", 64<<20, "maximum durable state size; requires twice this free disk space")
	listen := flag.String("listen", ":8443", "HTTPS listen address")
	cert := flag.String("tls-cert", "", "server certificate")
	key := flag.String("tls-key", "", "server key")
	credentials := flag.String("credentials-file", "", "JSON per-source token, source and allowed path credentials")
	osURL := flag.String("opensearch-url", "", "OpenSearch HTTPS URL")
	index := flag.String("opensearch-index", "aep-audit", "index")
	sys := flag.String("syslog-address", "", "TLS syslog host:port")
	endpoint := flag.String("s3-endpoint", "", "S3 HTTPS URL")
	bucket := flag.String("s3-bucket", "", "bucket")
	prefix := flag.String("s3-prefix", "audit", "prefix")
	ocKubeconfig := flag.String("openchoreo-audit-kubeconfig", "", "kubeconfig of the OpenChoreo control-plane cluster whose API audit records to collect from pod logs; disabled when empty")
	ocNamespace := flag.String("openchoreo-audit-namespace", "openchoreo-control-plane", "namespace of the OpenChoreo API pods")
	ocSelector := flag.String("openchoreo-audit-selector", "app.kubernetes.io/component=api-server", "label selector of the OpenChoreo API pods")
	ocContainer := flag.String("openchoreo-audit-container", "api-server", "OpenChoreo API container")
	ocSource := flag.String("openchoreo-audit-source", "openchoreo", "event source recorded for collected OpenChoreo records")
	ocLookback := flag.Duration("openchoreo-audit-lookback", 10*time.Minute, "log window read when a pod is first seen")
	namespace := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "forwarder namespace with organization configurations, source registrations and status; empty disables per-organization delivery")
	orgQueue := flag.Int("organization-queue-bytes", 16<<20, "durable queue capacity of each organization")
	flag.Parse()
	if *cert == "" || *key == "" || *credentials == "" || strings.ContainsAny(*stream, "/\\ \t\n") {
		return fmt.Errorf("TLS certificate, key, credentials file and safe stream ID required")
	}
	t, err := os.ReadFile(*credentials)
	if err != nil {
		return err
	}
	var sources []audit.Credential
	if err = json.Unmarshal(t, &sources); err != nil {
		return err
	}
	if err = audit.ValidateCredentials(sources); err != nil {
		return err
	}
	type namedSink struct {
		name string
		sink audit.Sink
	}
	var sinks []namedSink
	var deadLetters audit.ObjectWriter
	if *endpoint == "" {
		return fmt.Errorf("S3 required for durable dead letters")
	}
	deadLetters, err = objectstore.New(*endpoint, *bucket, *prefix)
	if err != nil {
		return err
	}
	if *osURL != "" {
		sinks = append(sinks, namedSink{"opensearch", audit.OpenSearch{URL: *osURL, Index: *index, Username: os.Getenv("OPENSEARCH_USERNAME"), Password: os.Getenv("OPENSEARCH_PASSWORD"), DeadLetters: deadLetters}})
	}
	if *sys != "" {
		sinks = append(sinks, namedSink{"syslog", audit.Syslog{Address: *sys}})
	}
	store, err := objectstore.New(*endpoint, *bucket, *prefix)
	if err != nil {
		return err
	}
	sinks = append(sinks, namedSink{"s3", audit.S3{Store: store}})
	s, err := audit.Open(*dir, *stream, *max)
	if err != nil {
		return err
	}
	defer s.Close()
	cfg, err := clientcmd.BuildConfigFromFlags("", *mgmt)
	if err != nil {
		return err
	}
	c, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	registry := audit.NewSourceRegistry(sources)
	orgIndex := &audit.OrganizationIndex{}
	var router *audit.Router
	if *namespace != "" {
		kube, e := kubernetes.NewForConfig(cfg)
		if e != nil {
			return e
		}
		router = audit.NewRouter(*dir, *orgQueue, registry, audit.KubeSecrets{Client: kube, Namespace: *namespace}, deadLetters)
		sinks = append(sinks, namedSink{"organizations", router})
		go (&audit.Controller{Client: kube, Namespace: *namespace, Router: router, Sources: registry, Spool: s}).Run(ctx)
	}
	names := make([]string, len(sinks))
	for i, n := range sinks {
		names[i] = n.name
	}
	if err = s.Register(names); err != nil {
		return err
	}
	beat := func(n int) { registry.Touch(audit.ManagementWatchSource, n) }
	observe := func(u *unstructured.Unstructured, deleted bool) {
		if u.GetKind() == "Organization" {
			orgIndex.Set(u.GetName(), !deleted)
		}
	}
	for _, r := range []string{"changerequests", "organizations"} {
		go audit.Watch(ctx, c, s, r, audit.WatchHooks{Heartbeat: beat, Observe: observe})
	}
	if *ocKubeconfig != "" {
		ocCfg, e := clientcmd.BuildConfigFromFlags("", *ocKubeconfig)
		if e != nil {
			return e
		}
		oc, e := kubernetes.NewForConfig(ocCfg)
		if e != nil {
			return e
		}
		registry.AddInternal(*ocSource, audit.CategoryOpenChoreo)
		go audit.FollowOpenChoreoAudit(ctx, oc, *ocNamespace, *ocSelector, *ocContainer, *ocSource, *ocLookback, s, func(n int) { registry.Touch(*ocSource, n) })
	}
	// Each sink has its own cursor and loop: a failing or slow sink retries
	// alone and never delays or re-sends to the others.
	for _, n := range sinks {
		go func(n namedSink) {
			failures := 0
			for ctx.Err() == nil {
				sent, e := s.Deliver(ctx, n.name, n.sink)
				wait := time.Second
				switch {
				case e != nil:
					failures++
					wait = min(time.Second<<min(failures, 6), time.Minute)
					class, _ := audit.Classify(e)
					log.Printf("audit export to %s retry (class %s): %v", n.name, class, e)
				case sent > 0:
					failures = 0
					continue
				default:
					failures = 0
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}(n)
	}
	mux := http.NewServeMux()
	receiver := audit.Receiver{Spool: s, Registry: registry, DeadLetters: deadLetters, Organizations: orgIndex.Resolve}
	mux.Handle("/kubernetes", receiver)
	mux.Handle("/openchoreo", receiver)
	mux.Handle("/cozyai", receiver)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		p := s.Pending()
		age := float64(0)
		if len(p) > 0 {
			if t, e := time.Parse(time.RFC3339Nano, p[0].RecordedAt); e == nil {
				age = time.Since(t).Seconds()
			}
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "aep_audit_dead_letters_total %d\naep_audit_invalid_webhook_items_total %d\n", audit.DeadLetterCount.Load(), audit.InvalidWebhookCount.Load())
		size, cap := s.StateSize()
		fmt.Fprintf(w, "aep_audit_state_bytes %d\naep_audit_state_capacity_bytes %d\n", size, cap)
		fmt.Fprintf(w, "aep_audit_pending_events %d\naep_audit_oldest_pending_seconds %f\n", len(p), age)
		for _, n := range sinks {
			backlog, oldest := s.Backlog(n.name)
			sinkAge := 0.0
			if t, e := time.Parse(time.RFC3339Nano, oldest); e == nil {
				sinkAge = time.Since(t).Seconds()
			}
			fmt.Fprintf(w, "aep_audit_sink_backlog_events{sink=%q} %d\naep_audit_sink_oldest_pending_seconds{sink=%q} %f\n", n.name, backlog, n.name, sinkAge)
		}
		if router != nil {
			router.WriteMetrics(w, time.Now())
		}
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 16384, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	go func() {
		<-ctx.Done()
		c, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_ = srv.Shutdown(c)
	}()
	err = srv.ListenAndServeTLS(*cert, *key)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

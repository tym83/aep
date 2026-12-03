package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// OpenChoreoLogsSource is the SourceLabel value of a Secret registering an
// OpenChoreo control plane whose API pod logs the forwarder follows. Keys:
// kubeconfig, source and optionally namespace, selector, container.
const OpenChoreoLogsSource = "openchoreo-logs"

// KubeSecrets reads Secrets of one namespace.
type KubeSecrets struct {
	Client    kubernetes.Interface
	Namespace string
}

func (k KubeSecrets) Secret(ctx context.Context, name string) (map[string][]byte, map[string]string, error) {
	s, err := k.Client.CoreV1().Secrets(k.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}
	return s.Data, s.Labels, nil
}

// Controller connects the forwarder to its namespace: it loads organization
// configurations and source registrations, follows registered OpenChoreo
// control planes, and publishes status ConfigMaps.
type Controller struct {
	Client    kubernetes.Interface
	Namespace string
	Router    *Router
	Sources   *SourceRegistry
	Spool     *Spool
	// Interval between loads and status writes; default 15s.
	Interval time.Duration

	mu        sync.Mutex
	followers map[string]follower
}

type follower struct {
	fingerprint string
	source      string
	cancel      context.CancelFunc
	token       *atomic.Value
}

// followIdentity fingerprints a log source registration without its bearer
// token, so a rotated token is handed to the running follower instead of
// restarting it (which would re-read the lookback window).
func followIdentity(data map[string][]byte) (string, *rest.Config, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig(data["kubeconfig"])
	if err != nil {
		return "", nil, err
	}
	stable := map[string][]byte{}
	for k, v := range data {
		if k != "kubeconfig" && k != "expires" {
			stable[k] = v
		}
	}
	probe := rest.AnonymousClientConfig(cfg)
	ident, _ := json.Marshal([]any{probe.Host, probe.CAData, probe.ServerName, probe.Insecure, cfg.CertData, cfg.Username})
	stable["kubeconfig"] = ident
	return fingerprint(stable), cfg, nil
}

// rotatingToken sets the current bearer token on every request.
type rotatingToken struct {
	token *atomic.Value
	next  http.RoundTripper
}

func (r rotatingToken) RoundTrip(req *http.Request) (*http.Response, error) {
	if t, _ := r.token.Load().(string); t != "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+t)
	}
	return r.next.RoundTrip(req)
}

// Run loads and publishes until ctx ends.
func (c *Controller) Run(ctx context.Context) {
	interval := c.Interval
	if interval == 0 {
		interval = 15 * time.Second
	}
	c.followers = map[string]follower{}
	for ctx.Err() == nil {
		c.load(ctx)
		c.Router.Refresh(ctx)
		c.publish(ctx)
		select {
		case <-ctx.Done():
		case <-time.After(interval):
		}
	}
}

func (c *Controller) load(ctx context.Context) {
	cms, err := c.Client.CoreV1().ConfigMaps(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: OrganizationLabel + ",!" + StatusLabel})
	if err != nil {
		log.Printf("audit: list organization configurations: %v", err)
	} else {
		var configs []OrgConfig
		refused := map[string]OrgStatus{}
		for _, cm := range cms.Items {
			org := cm.Labels[OrganizationLabel]
			var cfg OrgConfig
			if err := json.Unmarshal([]byte(cm.Data[ConfigKey]), &cfg); err != nil {
				refused[org] = OrgStatus{Organization: org, ConfigError: "configuration is not valid JSON"}
				continue
			}
			if cfg.Organization != org || cm.Name != OrgConfigName(org) {
				refused[org] = OrgStatus{Organization: org, UID: cfg.UID, ConfigGeneration: cfg.Generation, ConfigError: "configuration names another organization"}
				continue
			}
			configs = append(configs, cfg)
		}
		c.Router.Configure(ctx, configs, refused)
	}
	secrets, err := c.Client.CoreV1().Secrets(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: SourceLabel})
	if err != nil {
		log.Printf("audit: list source registrations: %v", err)
		return
	}
	var credentials []Credential
	logs := map[string]corev1.Secret{}
	for _, s := range secrets.Items {
		kind := s.Labels[SourceLabel]
		if kind == OpenChoreoLogsSource {
			logs[s.Name] = s
			continue
		}
		path := map[string]string{CategoryKubernetes: "/kubernetes", CategoryOpenChoreo: "/openchoreo", CategoryCozyAI: "/cozyai"}[kind]
		if path == "" {
			continue
		}
		credentials = append(credentials, Credential{Token: string(s.Data["token"]), Source: string(s.Data["source"]), Path: path, Organization: s.Labels[OrganizationLabel]})
	}
	sort.Slice(credentials, func(i, j int) bool { return credentials[i].Source < credentials[j].Source })
	c.Sources.SetDynamic(credentials)
	c.follow(ctx, logs)
}

// follow starts, restarts on change and stops the OpenChoreo log followers.
func (c *Controller) follow(ctx context.Context, secrets map[string]corev1.Secret) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, f := range c.followers {
		s, ok := secrets[name]
		if ok {
			if fp, cfg, err := followIdentity(s.Data); err == nil && fp == f.fingerprint {
				f.token.Store(cfg.BearerToken)
				continue
			}
		}
		f.cancel()
		c.Sources.RemoveInternal(f.source)
		delete(c.followers, name)
	}
	for name, s := range secrets {
		if _, ok := c.followers[name]; ok {
			continue
		}
		source := string(s.Data["source"])
		fp, cfg, err := followIdentity(s.Data)
		if source == "" || err != nil {
			log.Printf("audit: OpenChoreo source registration %s is incomplete", name)
			continue
		}
		token := &atomic.Value{}
		token.Store(cfg.BearerToken)
		cfg.BearerToken, cfg.BearerTokenFile = "", ""
		cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { return rotatingToken{token: token, next: rt} }
		oc, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			log.Printf("audit: OpenChoreo source registration %s: %v", name, err)
			continue
		}
		value := func(k, fallback string) string {
			if v := string(s.Data[k]); v != "" {
				return v
			}
			return fallback
		}
		fctx, cancel := context.WithCancel(ctx)
		c.followers[name] = follower{fingerprint: fp, source: source, cancel: cancel, token: token}
		c.Sources.AddInternal(source, CategoryOpenChoreo)
		go FollowOpenChoreoAudit(fctx, oc, value("namespace", "openchoreo-control-plane"), value("selector", "app.kubernetes.io/component=api-server"), value("container", "api-server"), source, 10*time.Minute, c.Spool, func(n int) { c.Sources.Touch(source, n) })
	}
}

func fingerprint(data map[string][]byte) string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write(data[k])
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// publish writes one status ConfigMap per organization and the sources
// ConfigMap, and removes status of organizations no longer configured.
func (c *Controller) publish(ctx context.Context) {
	cms := c.Client.CoreV1().ConfigMaps(c.Namespace)
	keep := map[string]bool{SourcesStatusName: true}
	sources, _ := json.Marshal(SourcesStatus{UpdatedAt: time.Now().UTC().Format(time.RFC3339), Sources: c.Sources.Status()})
	c.write(ctx, SourcesStatusName, "", sources)
	for _, st := range c.Router.Status() {
		b, _ := json.Marshal(st)
		name := OrgStatusName(st.Organization)
		keep[name] = true
		c.write(ctx, name, st.Organization, b)
	}
	list, err := cms.List(ctx, metav1.ListOptions{LabelSelector: StatusLabel})
	if err != nil {
		return
	}
	for _, cm := range list.Items {
		if !keep[cm.Name] {
			if err := cms.Delete(ctx, cm.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				log.Printf("audit: delete status %s: %v", cm.Name, err)
			}
		}
	}
}

func (c *Controller) write(ctx context.Context, name, org string, data []byte) {
	cms := c.Client.CoreV1().ConfigMaps(c.Namespace)
	labels := map[string]string{StatusLabel: "true"}
	if org != "" {
		labels[OrganizationLabel] = org
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.Namespace, Labels: labels}, Data: map[string]string{StatusKey: string(data)}}
	old, err := cms.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = cms.Create(ctx, cm, metav1.CreateOptions{FieldManager: "aep-audit-forwarder"})
	case err == nil:
		if old.Labels[StatusLabel] != "true" {
			log.Printf("audit: refusing to overwrite ConfigMap %s without %s", name, StatusLabel)
			return
		}
		cm.ResourceVersion = old.ResourceVersion
		_, err = cms.Update(ctx, cm, metav1.UpdateOptions{FieldManager: "aep-audit-forwarder"})
	}
	if err != nil {
		log.Printf("audit: write status %s: %v", name, err)
	}
}

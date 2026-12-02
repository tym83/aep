package operator

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"github.com/tym83/aep/internal/changegitops"
	"github.com/tym83/aep/internal/vcs"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// changeGitOps gives the change service's GitOps source what it needs for
// the organization repository, in the organization namespace tenant-<org>:
// a read credential that may also read merge requests, and a webhook secret
// the operator generates once. With a webhook URL the operator registers a
// merge request hook on the repository with the administrative credential.
// Without the source or the repository both Secrets are removed.
func (s *session) changeGitOps(ctx context.Context) error {
	ns := TenantNamespace(s.o.Name, "")
	v, g := s.o.Spec.VCS, s.o.Spec.GitOps
	if !s.r.Options.ChangeGitOps || g == nil || v == nil {
		for _, name := range []string{changegitops.ReadSecretName, changegitops.WebhookSecretName} {
			if e := s.deleteOwnedNamed(ctx, s.r.Management, "v1", "secrets", ns, name); e != nil {
				return e
			}
		}
		return nil
	}
	ca, e := s.vcsCA(ctx)
	if e != nil {
		return e
	}
	read, e := s.vcsNamedSecret(ctx, v.ReadCredentialsSecretRef.Name)
	if e != nil {
		return e
	}
	token := string(read["token"])
	if token == "" {
		if v.Provider != "github" {
			return fmt.Errorf("read-only VCS token is empty")
		}
		// Reviews and changed files need pull request read access on top
		// of the contents access Flux and Argo CD receive.
		if token, e = vcs.GitHubAppReview(ctx, v.URL, string(read["githubAppID"]), string(read["githubAppInstallationID"]), read["githubAppPrivateKey"], ca); e != nil {
			return e
		}
	}
	data := map[string][]byte{"token": []byte(token)}
	if len(ca) > 0 {
		data["ca.crt"] = ca
	}
	if e = s.r.Management.apply(ctx, s.o, "secrets", secretObject(ns, changegitops.ReadSecretName, data)); e != nil {
		return e
	}
	hookSecret, e := s.webhookSecret(ctx, ns)
	if e != nil {
		return e
	}
	target := s.r.Options.ChangeGitOpsWebhookURL
	if target == "" || !s.r.claimHookReconcile("change-gitops|"+string(s.o.UID)) {
		return nil
	}
	u, e := url.Parse(target)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("change GitOps webhook URL must be HTTPS without credentials, query or fragment")
	}
	admin, e := s.vcsSecret(ctx)
	if e != nil {
		return e
	}
	adminToken := string(admin["token"])
	if adminToken == "" && v.Provider == "github" {
		if adminToken, e = vcs.GitHubApp(ctx, v.URL, string(admin["githubAppID"]), string(admin["githubAppInstallationID"]), admin["githubAppPrivateKey"], ca); e != nil {
			return e
		}
	}
	c, e := vcs.New(v.Provider, v.URL, adminToken, ca)
	if e != nil {
		return e
	}
	return c.EnsureMergeWebhook(ctx, changegitops.RepositoryPath(v, g), strings.TrimRight(target, "/")+"/"+s.o.Name, hookSecret)
}

// webhookSecret returns the organization's webhook secret, generating it
// once; an existing owned value is kept so registered hooks stay valid.
func (s *session) webhookSecret(ctx context.Context, ns string) (string, error) {
	existing, e := s.r.Management.get(ctx, "v1", "secrets", ns, changegitops.WebhookSecretName)
	if e != nil && !apierrors.IsNotFound(e) {
		return "", e
	}
	if e == nil && existing.GetLabels()[OwnerLabel] == string(s.o.UID) {
		data, _ := existing.Object["data"].(map[string]any)
		if encoded, _ := data["secret"].(string); encoded != "" {
			if value, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(value) >= 32 {
				return string(value), nil
			}
		}
	}
	raw := make([]byte, 32)
	if _, e = rand.Read(raw); e != nil {
		return "", e
	}
	value := hex.EncodeToString(raw)
	if e = s.r.Management.apply(ctx, s.o, "secrets", secretObject(ns, changegitops.WebhookSecretName, map[string][]byte{"secret": []byte(value)})); e != nil {
		return "", e
	}
	return value, nil
}

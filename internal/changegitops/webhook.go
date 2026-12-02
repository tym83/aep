package changegitops

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WebhookPath is the route prefix; the organization name follows it.
const WebhookPath = "/v1/vcs-events/"

const maxWebhookBody = 10 << 20

// Webhook receives merge request (GitLab) and pull request (GitHub) events
// for organization repositories. A request is accepted only with the
// organization's webhook secret: GitLab's X-Gitlab-Token or GitHub's
// X-Hub-Signature-256 HMAC. The payload only names the merge request; what
// it contains is read again from the VCS API.
type Webhook struct {
	Source *Source
	// Process runs a merge request in the background; nil uses the source
	// with a two-minute deadline.
	Process func(org, id string)
}

func (w *Webhook) process(org, id string) {
	if w.Process != nil {
		w.Process(org, id)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, e := w.Source.ProcessMergeRequest(ctx, org, id); e != nil {
			w.Source.log().Error("merge request processing failed; the next scan retries", "organization", org, "mergeRequest", id, "error", e)
		}
	}()
}

func (w *Webhook) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	org := strings.TrimPrefix(r.URL.Path, WebhookPath)
	if org == r.URL.Path || len(validation.IsDNS1123Label(org)) > 0 {
		http.Error(rw, "not found", http.StatusNotFound)
		return
	}
	body, e := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if e != nil || len(body) > maxWebhookBody {
		http.Error(rw, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	ctx := r.Context()
	o := &api.Organization{}
	if e := w.Source.Client.Get(ctx, client.ObjectKey{Name: org}, o); e != nil || !enabled(o) {
		http.Error(rw, "not found", http.StatusNotFound)
		return
	}
	secret := &corev1.Secret{}
	ns := change.OrgNamespace(w.Source.OrgNamespaceTemplate, org)
	if e := w.Source.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: WebhookSecretName}, secret); e != nil || len(secret.Data["secret"]) == 0 {
		http.Error(rw, "not found", http.StatusNotFound)
		return
	}
	key := secret.Data["secret"]
	var id string
	switch o.Spec.VCS.Provider {
	case "github":
		if !validGitHubSignature(key, body, r.Header.Get("X-Hub-Signature-256")) {
			http.Error(rw, "invalid signature", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-GitHub-Event") != "pull_request" {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		var event struct {
			Action      string `json:"action"`
			Number      int64  `json:"number"`
			PullRequest struct {
				Merged bool `json:"merged"`
			} `json:"pull_request"`
		}
		if json.Unmarshal(body, &event) != nil {
			http.Error(rw, "invalid payload", http.StatusBadRequest)
			return
		}
		if event.Action != "closed" || !event.PullRequest.Merged || event.Number <= 0 {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		id = strconv.FormatInt(event.Number, 10)
	default:
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Gitlab-Token")), key) != 1 {
			http.Error(rw, "invalid token", http.StatusUnauthorized)
			return
		}
		var event struct {
			ObjectKind string `json:"object_kind"`
			Attributes struct {
				IID    int64  `json:"iid"`
				Action string `json:"action"`
			} `json:"object_attributes"`
		}
		if json.Unmarshal(body, &event) != nil {
			http.Error(rw, "invalid payload", http.StatusBadRequest)
			return
		}
		if event.ObjectKind != "merge_request" || event.Attributes.Action != "merge" || event.Attributes.IID <= 0 {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		id = strconv.FormatInt(event.Attributes.IID, 10)
	}
	w.process(org, id)
	rw.WriteHeader(http.StatusAccepted)
}

func validGitHubSignature(key, body []byte, header string) bool {
	given, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	sig, e := hex.DecodeString(given)
	if e != nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return hmac.Equal(sig, mac.Sum(nil))
}

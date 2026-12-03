package alertnotifier

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Ingest routes, versioned.
const (
	ObserverPath     = "/v1/ingest/observer"
	AlertmanagerPath = "/v1/ingest/alertmanager"
	// LegacyAnalyzePath accepts the Observer RCA webhook unchanged, so the
	// Observer's RCA service URL can point at the notifier.
	LegacyAnalyzePath = RCAPath
	SignatureHeader   = "X-AEP-Signature"
	TimestampHeader   = "X-AEP-Timestamp"
	maxBody           = 1 << 20
	signatureWindow   = 5 * time.Minute
	maxReplay         = 10000
)

// Signature is the HMAC-SHA256 of timestamp + "." + body, hex encoded.
func Signature(secret []byte, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(timestamp + "."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Receipt answers an accepted delivery.
type Receipt struct {
	Receipt   string   `json:"receipt"`
	Duplicate bool     `json:"duplicate"`
	DedupKeys []string `json:"dedupKeys"`
	// Routed is false when no route matched; the event is acknowledged
	// and dropped.
	Routed bool `json:"routed"`
}

// Handler serves the ingest, health and metrics endpoints.
type Handler struct {
	N *Notifier
	// ClientCA verifies mTLS client certificates; nil disables mTLS.
	ClientCA *x509.CertPool
}

type principal struct {
	method string
	// signature is the HMAC to release when the request fails.
	signature string
}

var errUnauthenticated = errors.New("authentication required")

// authenticate accepts, in order: a client certificate from ClientCA, the
// ingest bearer token, a projected token of a trusted service account, or
// an HMAC signature. A signature is used once (replay protection); a
// sender's retry signs again and gets the existing receipt instead
// (idempotency by occurrence), which are separate mechanisms.
func (h *Handler) authenticate(r *http.Request, body []byte) (principal, error) {
	if h.ClientCA != nil && r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		intermediates := x509.NewCertPool()
		for _, c := range r.TLS.PeerCertificates[1:] {
			intermediates.AddCert(c)
		}
		if _, err := r.TLS.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: h.ClientCA, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err == nil {
			return principal{method: "mtls"}, nil
		}
	}
	keys, _, err := h.N.secret(r.Context(), h.N.Config.IngestSecret)
	if err != nil {
		log.Printf("ingest credentials: %v", err)
		keys = nil
	}
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && bearer != "" {
		for _, k := range []string{IngestTokenKey, IngestTokenPreviousKey} {
			if v := keys[k]; len(v) >= 32 && subtle.ConstantTimeCompare(v, []byte(bearer)) == 1 {
				return principal{method: "token"}, nil
			}
		}
		if h.trustedServiceAccount(r.Context(), bearer) {
			return principal{method: "serviceaccount"}, nil
		}
		return principal{}, errUnauthenticated
	}
	timestamp := r.Header.Get(TimestampHeader)
	got, err := hex.DecodeString(r.Header.Get(SignatureHeader))
	unix, terr := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || terr != nil || len(got) == 0 {
		return principal{}, errUnauthenticated
	}
	t := time.Unix(unix, 0)
	now := h.N.now()
	if now.Sub(t) > signatureWindow || t.Sub(now) > signatureWindow {
		return principal{}, errUnauthenticated
	}
	valid := false
	for _, k := range []string{IngestHMACKey, IngestHMACPreviousKey} {
		if v := keys[k]; len(v) >= 32 {
			expected, _ := hex.DecodeString(Signature(v, timestamp, body))
			valid = valid || hmac.Equal(got, expected)
		}
	}
	if !valid {
		return principal{}, errUnauthenticated
	}
	sig := hex.EncodeToString(got)
	h.N.mu.Lock()
	defer h.N.mu.Unlock()
	if h.N.replay == nil {
		h.N.replay = map[string]time.Time{}
	}
	for k, v := range h.N.replay {
		if now.Sub(v) > 2*signatureWindow {
			delete(h.N.replay, k)
		}
	}
	if _, seen := h.N.replay[sig]; seen || len(h.N.replay) >= maxReplay {
		return principal{}, errReplayed
	}
	h.N.replay[sig] = now
	return principal{method: "hmac", signature: sig}, nil
}

var errReplayed = errors.New("signature already used; sign the retry again")

// release forgets a signature whose request was not accepted, so the
// sender may retry the identical request.
func (h *Handler) release(p principal) {
	if p.signature == "" {
		return
	}
	h.N.mu.Lock()
	delete(h.N.replay, p.signature)
	h.N.mu.Unlock()
}

// trustedServiceAccount validates a projected service account token.
func (h *Handler) trustedServiceAccount(ctx context.Context, token string) bool {
	cfg := h.N.Config
	if len(cfg.TrustedServiceAccounts) == 0 || strings.Count(token, ".") != 2 {
		return false
	}
	review := &authv1.TokenReview{Spec: authv1.TokenReviewSpec{Token: token}}
	if cfg.TokenAudience != "" {
		review.Spec.Audiences = []string{cfg.TokenAudience}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := h.N.Client.AuthenticationV1().TokenReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		log.Printf("token review failed: %v", err)
		return false
	}
	if !out.Status.Authenticated {
		return false
	}
	if cfg.TokenAudience != "" && !slices.Contains(out.Status.Audiences, cfg.TokenAudience) {
		return false
	}
	return slices.Contains(cfg.TrustedServiceAccounts, out.Status.User.Username)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return
	case r.URL.Path == "/metrics" && r.Method == http.MethodGet:
		h.N.ServeMetrics(w, r)
		return
	case r.URL.Path != ObserverPath && r.URL.Path != AlertmanagerPath && r.URL.Path != LegacyAnalyzePath:
		http.NotFound(w, r)
		return
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	source := "observer"
	if r.URL.Path == AlertmanagerPath {
		source = "alertmanager"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		h.N.metrics.ingest(source, "too_large")
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body too large"})
		return
	}
	p, err := h.authenticate(r, body)
	if err != nil {
		h.N.metrics.ingest(source, "unauthenticated")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	var events []*Event
	if source == "alertmanager" {
		events, err = ParseAlertmanager(h.N.Config.Organization, body)
	} else {
		var e *Event
		if e, err = ParseObserver(h.N.Config.Organization, body); err == nil {
			events = []*Event{e}
		}
	}
	if err != nil {
		h.release(p)
		code, result := http.StatusBadRequest, "invalid"
		if errors.Is(err, errWrongOrganization) {
			code, result = http.StatusForbidden, "wrong_organization"
		}
		h.N.metrics.ingest(source, result)
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	var receipts []Receipt
	for _, e := range events {
		keys, duplicate, err := h.N.Record(ctx, e)
		if err != nil {
			// Not persisted: the sender must retry; nothing was acknowledged.
			h.release(p)
			h.N.metrics.ingest(source, "unavailable")
			log.Printf("persist %s event: %v", source, err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the event could not be stored; retry"})
			return
		}
		result := "accepted"
		if duplicate {
			result = "duplicate"
		}
		h.N.metrics.ingest(source, result)
		receipts = append(receipts, Receipt{Receipt: ReceiptID(h.N.Config.Organization, e), Duplicate: duplicate, DedupKeys: append([]string{}, keys...), Routed: len(keys) > 0})
	}
	if source == "alertmanager" {
		writeJSON(w, http.StatusAccepted, map[string]any{"receipts": receipts})
		return
	}
	writeJSON(w, http.StatusAccepted, receipts[0])
}

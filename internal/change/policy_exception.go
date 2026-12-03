package change

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Policy exception contract (docs/compliance.md). An approved policy-exception
// change names one policy, its rules and a few exact workloads in one
// namespace of one tier. The change controller has no tier credentials: the
// operator creates the Kyverno PolicyException in the tier with the dedicated
// policy-exception-manager identity, records the receipt annotation below on
// the ChangeRequest, and deletes the exception at its expiry.
const (
	// PolicyExceptionReceipt is written by the operator once the exception
	// exists in the tier; its value is the exception name.
	PolicyExceptionReceipt = "aep.aenix.io/policy-exception"
	// MaxPolicyExceptionDuration bounds how long an exception may stay.
	MaxPolicyExceptionDuration = 30 * 24 * time.Hour
)

// ExceptionProtectedNamespaces are platform namespaces no exception may target.
var ExceptionProtectedNamespaces = []string{"kube-system", "kube-public", "kube-node-lease", "kyverno", "aep-system", "aep-scanning", "openchoreo-data-plane", "argocd", "external-secrets", "aep-kafka"}

// ExceptionKinds are the resource kinds an exception may match.
var ExceptionKinds = []string{"Pod", "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob"}

// ExceptionRequest is the validated desired payload of a policy-exception.
type ExceptionRequest struct {
	Tier      string
	Policy    string
	Rules     []string
	Namespace string
	Kinds     []string
	Names     []string
	Owner     string
	Expires   time.Time
}

var (
	policyName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	ruleName   = regexp.MustCompile(`^[a-zA-Z0-9]([-a-zA-Z0-9_.]{0,61}[a-zA-Z0-9])?$`)
	// A workload name, or a prefix of at least three characters ending in
	// "-*" for generated Pod names of one workload.
	workloadName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{1,251}[a-z0-9])?(-\*)?$`)
)

var exceptionKeys = []string{"tier", "policy", "rules", "namespace", "kinds", "names", "owner", "expires"}

func stringList(d map[string]any, key string) ([]string, error) {
	raw, ok := d[key]
	if !ok {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("desired.%s must be a list of strings", key)
	}
	out := []string{}
	for _, v := range list {
		s, ok := v.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("desired.%s must be a list of strings", key)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// ParsePolicyException validates a policy-exception payload and rejects
// broad exceptions: wildcards, platform namespaces, more than a handful of
// rules or workloads, and deadlines beyond MaxPolicyExceptionDuration.
func ParsePolicyException(d map[string]any, now time.Time) (ExceptionRequest, error) {
	var r ExceptionRequest
	for k := range d {
		if !slices.Contains(exceptionKeys, k) {
			return r, fmt.Errorf("desired.%s is not a policy-exception field", k)
		}
	}
	str := func(k string) string { s, _ := d[k].(string); return s }
	r.Tier, r.Policy, r.Namespace, r.Owner = str("tier"), str("policy"), str("namespace"), str("owner")
	if r.Policy == "" {
		return r, fmt.Errorf("desired.policy is required")
	}
	if r.Owner == "" {
		return r, fmt.Errorf("desired.owner is required: every exception has an owner")
	}
	expires, e := time.Parse(time.RFC3339, str("expires"))
	if e != nil || !expires.After(now) {
		return r, fmt.Errorf("desired.expires must be a future RFC 3339 timestamp: exceptions always have a deadline")
	}
	if expires.Sub(now) > MaxPolicyExceptionDuration {
		return r, fmt.Errorf("desired.expires must be at most 30 days ahead")
	}
	r.Expires = expires.UTC()
	if r.Tier != "nonprod" && r.Tier != "prod" {
		return r, fmt.Errorf("desired.tier must be nonprod or prod")
	}
	if !policyName.MatchString(r.Policy) {
		return r, fmt.Errorf("desired.policy must be the exact name of one policy")
	}
	if len(validation.IsDNS1123Label(r.Namespace)) > 0 {
		return r, fmt.Errorf("desired.namespace must be the exact name of one namespace")
	}
	if slices.Contains(ExceptionProtectedNamespaces, r.Namespace) || strings.HasPrefix(r.Namespace, "cozy-") {
		return r, fmt.Errorf("desired.namespace %s is a platform namespace; exceptions there are not allowed", r.Namespace)
	}
	if r.Rules, e = stringList(d, "rules"); e != nil {
		return r, e
	}
	if len(r.Rules) == 0 || len(r.Rules) > 5 {
		return r, fmt.Errorf("desired.rules must name 1 to 5 rules of the policy")
	}
	for _, rule := range r.Rules {
		if !ruleName.MatchString(rule) {
			return r, fmt.Errorf("desired.rules must contain exact rule names")
		}
	}
	if r.Kinds, e = stringList(d, "kinds"); e != nil {
		return r, e
	}
	if len(r.Kinds) == 0 {
		r.Kinds = []string{"Pod"}
	}
	for _, k := range r.Kinds {
		if !slices.Contains(ExceptionKinds, k) {
			return r, fmt.Errorf("desired.kinds may contain only %s", strings.Join(ExceptionKinds, ", "))
		}
	}
	if r.Names, e = stringList(d, "names"); e != nil {
		return r, e
	}
	if len(r.Names) == 0 || len(r.Names) > 10 {
		return r, fmt.Errorf("desired.names must list 1 to 10 workloads")
	}
	for _, n := range r.Names {
		if !workloadName.MatchString(n) || len(n) > 253 || (strings.HasSuffix(n, "-*") && len(n) < 5) {
			return r, fmt.Errorf("desired.names must be exact names, optionally a prefix of three or more characters ending in -*")
		}
	}
	return r, nil
}

func requirePolicyException(s api.ChangeRequestSpec, d map[string]any, now time.Time) error {
	if s.Model == api.ModelStandard {
		return fmt.Errorf("policy-exception requires human approval: use the normal or emergency model")
	}
	_, e := ParsePolicyException(d, now)
	return e
}

// PolicyExceptionName is the name of the exception a change creates.
func PolicyExceptionName(cr *api.ChangeRequest) string {
	h := sha256.Sum256([]byte(cr.Namespace + "/" + cr.Name))
	return "aep-chg-" + hex.EncodeToString(h[:])[:20]
}

// PolicyExceptionReference is the aep.aenix.io/change-request annotation value.
func PolicyExceptionReference(cr *api.ChangeRequest) string {
	return cr.Spec.Organization + "/" + cr.Name
}

// PermanentError fails a change without retries.
type PermanentError struct{ Message string }

func (e *PermanentError) Error() string { return e.Message }

func permanentError(format string, args ...any) error {
	return &PermanentError{Message: fmt.Sprintf(format, args...)}
}

func permanent(e error) bool {
	var p *PermanentError
	return ocapi.Permanent(e) || errors.As(e, &p)
}

// policyExceptionHandler waits for the operator's receipt. The operator,
// which holds the tier credentials, creates the exception only for changes
// in phase Applying with recorded validation and approval.
type policyExceptionHandler struct{}

func (policyExceptionHandler) Before(context.Context, *ocapi.Client, *api.ChangeRequest, time.Time) ([]api.BindingSnapshot, error) {
	return nil, nil
}

func (policyExceptionHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "none", Description: "the exception expires on its own; the operator deletes it at desired.expires"}
}

func (policyExceptionHandler) Apply(_ context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	d, e := DesiredMap(cr.Spec)
	if e != nil {
		return Result{}, permanentError("%v", e)
	}
	// Validate against the creation time: the deadline was checked then and
	// may legitimately be near now.
	r, e := ParsePolicyException(d, cr.CreationTimestamp.Time)
	if e != nil {
		return Result{}, permanentError("%v", e)
	}
	name := PolicyExceptionName(cr)
	if cr.Annotations[PolicyExceptionReceipt] == name {
		return Result{Executed: true, Message: fmt.Sprintf("PolicyException aep-system/%s created in tier %s for %s/%s; it expires at %s", name, r.Tier, r.Namespace, strings.Join(r.Names, ","), r.Expires.Format(time.RFC3339))}, nil
	}
	if !r.Expires.After(time.Now()) {
		return Result{}, permanentError("the exception expired before the operator created it")
	}
	return Result{Pending: true, Message: "waiting for the operator to create PolicyException aep-system/" + name + " in tier " + r.Tier}, nil
}

package change

import (
	"context"
	"fmt"
	"math"
	"strings"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AIPromotionFailures returns evidence for human security review, never a
// rejection. Missing/stale evidence has an explicit numeric availability test.
func AIPromotionFailures(ctx context.Context, c client.Client, cr *api.ChangeRequest, p policy.AIPromotionPolicy) []string {
	var failures []string
	if initialEndpoint(cr.Spec) {
		failures = append(failures, "initial production baseline revisions=0, required=1; distinct security approval required")
	}
	add := func(format string, args ...any) { failures = append(failures, fmt.Sprintf(format, args...)) }
	if err := p.Validate(); err != nil {
		return []string{"policy valid=0, required=1: " + err.Error()}
	}
	metric := p.Metric
	if metric == "" {
		metric = "score"
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return []string{"desired valid=0, required=1"}
	}
	read := func(kind, tier, name string) *unstructured.Unstructured {
		u := aiObject(cr, kind, name)
		u.SetNamespace("tenant-" + cr.Spec.Organization + "-" + tier)
		if name == "" || c.Get(ctx, client.ObjectKeyFromObject(u), u) != nil {
			add("%s %s evidence available=0, required=1", kind, name)
			return nil
		}
		return u
	}
	fresh := func(u *unstructured.Unstructured) bool {
		observed, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
		if observed < u.GetGeneration() {
			add("%s %s observedGeneration=%d, required=%d", u.GetKind(), u.GetName(), observed, u.GetGeneration())
			return false
		}
		return true
	}
	str := func(u *unstructured.Unstructured, path ...string) string {
		if u == nil {
			return ""
		}
		v, _, _ := unstructured.NestedString(u.Object, path...)
		return v
	}
	name, _ := d["model"].(string)
	for _, tier := range []string{"nonprod", "prod"} {
		m := read("Model", tier, name)
		if m == nil {
			continue
		}
		fresh(m)
		if str(m, "status", "digest") != d["digest"] {
			add("model %s digest matches=0, required=1", tier)
		}
		if str(m, "status", "signedBy") == "" {
			add("model %s signatures=0, required=1", tier)
		}
		if str(m, "status", "aibomURI") == "" {
			add("model %s AI-BOM documents=0, required=1", tier)
		}
	}
	evaluation := func(field, tier string) *unstructured.Unstructured {
		name, _ := d[field].(string)
		u := read("Evaluation", tier, name)
		if u == nil {
			return nil
		}
		fresh(u)
		if str(u, "status", "phase") != "Complete" {
			add("%s completed=0, required=1", field)
		}
		if str(u, "spec", "endpoint") != cr.Spec.Target.Name {
			add("%s endpoint matches=0, required=1", field)
		}
		return u
	}
	score := func(u *unstructured.Unstructured, metric string) (float64, bool) {
		if u == nil {
			return 0, false
		}
		value, found, _ := unstructured.NestedFieldNoCopy(u.Object, "status", "scores", metric)
		var n float64
		switch v := value.(type) {
		case float64:
			n = v
		case int64:
			n = float64(v)
		default:
			found = false
		}
		if !found || math.IsNaN(n) || math.IsInf(n, 0) {
			add("%s metric %s finite=0, required=1", u.GetName(), metric)
			return 0, false
		}
		return n, true
	}
	safety := evaluation("safetyEvaluation", "nonprod")
	if safety != nil {
		if str(safety, "spec", "suite", "kind") != "safety" || str(safety, "spec", "digest") != d["digest"] || str(safety, "spec", "revision") != d["revision"] {
			add("safety evaluation inputs match=0, required=1")
		}
		if n, ok := score(safety, "failure_rate"); ok && (n < 0 || n > p.MaxFailureRate) {
			add("garak failure_rate=%g, allowed maximum=%g", n, p.MaxFailureRate)
		}
	}
	candidate, baseline := evaluation("evaluation", "nonprod"), evaluation("baselineEvaluation", "prod")
	if candidate != nil && (str(candidate, "spec", "digest") != d["digest"] || str(candidate, "spec", "revision") != d["revision"]) {
		add("nonprod evaluated digest/revision matches=0, required=1")
	}
	if candidate != nil && baseline != nil {
		for _, field := range []string{"kind", "bucket", "key", "versionID", "sha256", "judge", "judgeDigest"} {
			if str(candidate, "spec", "suite", field) != str(baseline, "spec", "suite", field) {
				add("evaluation suite %s matches=0, required=1", field)
			}
		}
	}
	endpoint := read("InferenceEndpoint", "prod", cr.Spec.Target.Name)
	if endpoint != nil && baseline != nil {
		fresh(endpoint)
		revisions, _, _ := unstructured.NestedSlice(endpoint.Object, "spec", "revisions")
		matches := false
		for _, v := range revisions {
			rev, ok := v.(map[string]any)
			if !ok {
				continue
			}
			weight, _ := rev["weight"].(int64)
			if rev["name"] == str(baseline, "spec", "revision") && rev["digest"] == str(baseline, "spec", "digest") && weight > 0 && rev["mirror"] != true {
				matches = true
			}
		}
		if !matches {
			add("baseline matches serving production revision=0, required=1")
		}
	}
	next, nextOK := score(candidate, metric)
	current, currentOK := score(baseline, metric)
	if nextOK && currentOK {
		regression := float64(0)
		if current == 0 {
			if next < current {
				regression = 100
			}
		} else {
			regression = (current - next) / math.Abs(current) * 100
		}
		if regression > p.MaxRegressionPercent {
			add("%s candidate=%g baseline=%g regression=%g%%, allowed maximum=%g%%", metric, next, current, regression, p.MaxRegressionPercent)
		}
	}
	return failures
}

func EvaluateAIPromotionApprovals(s api.ChangeRequestSpec, approvals []api.ChangeApproval, securityRequired bool) (api.ChangePhase, string, string) {
	approvers, securities := map[string]bool{}, map[string]bool{}
	for _, a := range approvals {
		if a.User == s.Requester || IsServiceAccount(a.User) || a.Source == "system" || (a.Source == ApprovalSourceVCS && !IsVCSSourced(s)) {
			continue
		}
		p, q := HasGroup(a.Groups, GroupApprover(s.Organization)), HasGroup(a.Groups, GroupSecurity)
		if !p && !q {
			continue
		}
		if a.Decision == DecisionReject {
			return api.PhaseRejected, "Rejected", "AI promotion rejected by " + a.User
		}
		if a.Decision != DecisionApprove {
			continue
		}
		if p {
			approvers[a.User] = true
		}
		if q {
			securities[a.User] = true
		}
	}
	for p := range approvers {
		if !securityRequired {
			return api.PhaseApproved, "Approved", "organization approver approved"
		}
		for q := range securities {
			if p != q {
				return api.PhaseApproved, "Approved", "distinct organization approver and security approved"
			}
		}
	}
	return api.PhasePending, "PendingApproval", "waiting for organization approver and, when automatic conditions fail, a distinct security approver"
}

func (r *Reconciler) evaluateAIOrOrdinaryApprovals(ctx context.Context, cr *api.ChangeRequest) (api.ChangePhase, string, string) {
	if cr.Spec.Operation != api.OperationModelPromote {
		return EvaluateApprovals(cr.Spec, cr.Status.Approvals)
	}
	failures := AIPromotionFailures(ctx, r.Client, cr, r.Policy.AIPromotion[cr.Spec.Organization])
	if len(failures) > 0 {
		r.setCondition(cr, "AIAutomaticConditions", metav1.ConditionFalse, "SecurityApprovalRequired", strings.Join(failures, "; "))
	} else {
		r.setCondition(cr, "AIAutomaticConditions", metav1.ConditionTrue, "Passed", "All promotion conditions passed")
	}
	return EvaluateAIPromotionApprovals(cr.Spec, cr.Status.Approvals, len(failures) > 0)
}

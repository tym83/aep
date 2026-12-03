package operator

import (
	"context"
	"fmt"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PolicyExceptionManager is the tier ServiceAccount that alone may write
// PolicyExceptions (baseline bundle guard). The operator requests its
// short-lived tokens only to execute approved policy-exception changes.
const PolicyExceptionManager = "policy-exception-manager"

const exceptionAPI = "kyverno.io/v2"

// PolicyException renders the Kyverno exception of an approved change. Rule
// names include Kyverno's autogen variants, so the exception covers the
// controllers named in kinds as well as their Pods.
func PolicyException(o *api.Organization, cr *api.ChangeRequest, r change.ExceptionRequest) *unstructured.Unstructured {
	rules := []any{}
	for _, rule := range r.Rules {
		rules = append(rules, rule, "autogen-"+rule, "autogen-cronjob-"+rule)
	}
	u := obj(exceptionAPI, "PolicyException", "aep-system", change.PolicyExceptionName(cr), M{
		"exceptions": []any{M{"policyName": r.Policy, "ruleNames": rules}},
		"match":      M{"any": []any{M{"resources": M{"kinds": stringsAny(r.Kinds), "namespaces": []any{r.Namespace}, "names": stringsAny(r.Names)}}}},
	})
	u.SetLabels(map[string]string{OwnerLabel: string(o.UID), "aep.aenix.io/change-request-name": cr.Name})
	u.SetAnnotations(map[string]string{
		"aep.aenix.io/change-request": change.PolicyExceptionReference(cr),
		"aep.aenix.io/expires":        r.Expires.Format(time.RFC3339),
		"aep.aenix.io/owner":          r.Owner,
	})
	return u
}

// exceptionCandidate reports whether cr is an approved policy-exception for
// tier that the change controller is applying, and parses it.
func exceptionCandidate(cr *api.ChangeRequest, org, tier string, now time.Time) (change.ExceptionRequest, bool) {
	var r change.ExceptionRequest
	if cr.Spec.Operation != api.OperationPolicyException || cr.Spec.Organization != org || cr.Status.Phase != api.PhaseApplying {
		return r, false
	}
	if !meta.IsStatusConditionTrue(cr.Status.Conditions, "Validated") || !meta.IsStatusConditionTrue(cr.Status.Conditions, "Approved") {
		return r, false
	}
	if cr.Spec.Model == api.ModelStandard {
		return r, false
	}
	d, err := change.DesiredMap(cr.Spec)
	if err != nil {
		return r, false
	}
	r, err = change.ParsePolicyException(d, cr.CreationTimestamp.Time)
	if err != nil || r.Tier != tier || !r.Expires.After(now) {
		return r, false
	}
	return r, cr.Annotations[change.PolicyExceptionReceipt] != change.PolicyExceptionName(cr)
}

// executeExceptions creates the PolicyExceptions of approved changes in the
// tier with the policy-exception-manager identity and records a receipt on
// each ChangeRequest. Every creation is recorded as an event on the change.
func (s *session) executeExceptions(ctx context.Context, c *Cluster, tier string, now time.Time) error {
	list := &api.ChangeRequestList{}
	if err := s.r.List(ctx, list, client.InNamespace(TenantNamespace(s.o.Name, ""))); err != nil {
		return err
	}
	var manager *Cluster
	for i := range list.Items {
		cr := &list.Items[i]
		r, ok := exceptionCandidate(cr, s.o.Name, tier, now)
		if !ok {
			continue
		}
		if manager == nil {
			token, _, err := requestTokenIn(ctx, c, "aep-system", PolicyExceptionManager)
			if err != nil {
				return fmt.Errorf("policy exception executor token: %w", err)
			}
			cfg := rest.AnonymousClientConfig(c.Config)
			cfg.BearerToken = token
			if manager, err = NewCluster(cfg); err != nil {
				return err
			}
		}
		exception := PolicyException(s.o, cr, r)
		if err := manager.apply(ctx, s.o, "policyexceptions", exception); err != nil {
			if apierrors.IsNotFound(err) {
				return pending("waiting for the Kyverno PolicyException API in tier %s", tier)
			}
			return fmt.Errorf("create PolicyException for %s: %w", cr.Name, err)
		}
		base := cr.DeepCopy()
		if cr.Annotations == nil {
			cr.Annotations = map[string]string{}
		}
		cr.Annotations[change.PolicyExceptionReceipt] = exception.GetName()
		if err := s.r.Patch(ctx, cr, client.MergeFrom(base)); err != nil {
			return err
		}
		ctrl.LoggerFrom(ctx).Info("policy exception created", "organization", s.o.Name, "tier", tier, "changeRequest", cr.Name, "exception", exception.GetName(),
			"policy", r.Policy, "rules", strings.Join(r.Rules, ","), "namespace", r.Namespace, "names", strings.Join(r.Names, ","), "expires", r.Expires.Format(time.RFC3339))
		if s.r.Recorder != nil {
			s.r.Recorder.Eventf(cr, "Normal", "PolicyExceptionCreated", "PolicyException aep-system/%s created in tier %s for %s %s in %s, expires %s",
				exception.GetName(), tier, r.Policy, strings.Join(r.Rules, ","), r.Namespace, r.Expires.Format(time.RFC3339))
		}
	}
	return nil
}

// recordExpiry records the removal of an expired exception on its change.
func (s *session) recordExpiry(ctx context.Context, tier string, u unstructured.Unstructured) {
	ref := u.GetAnnotations()["aep.aenix.io/change-request"]
	ctrl.LoggerFrom(ctx).Info("policy exception expired and deleted", "organization", s.o.Name, "tier", tier, "exception", u.GetName(), "changeRequest", ref)
	org, name, ok := strings.Cut(ref, "/")
	if !ok || org != s.o.Name || s.r.Recorder == nil {
		return
	}
	cr := &api.ChangeRequest{}
	if err := s.r.Get(ctx, client.ObjectKey{Namespace: TenantNamespace(s.o.Name, ""), Name: name}, cr); err != nil {
		return
	}
	s.r.Recorder.Eventf(cr, "Normal", "PolicyExceptionExpired", "PolicyException aep-system/%s expired and was deleted from tier %s", u.GetName(), tier)
}

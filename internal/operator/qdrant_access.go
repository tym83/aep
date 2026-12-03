package operator

import (
	"context"
	"slices"
	"strings"

	"github.com/tym83/aep/internal/kinds"
	"github.com/tym83/aep/internal/policy"
)

// qdrantKeyRule grants only the generated key Secrets of verified bridge
// Qdrant bindings. It never grants list/watch or access to kubeconfigs/AI keys.
func (s *session) qdrantKeyRule(ctx context.Context, tier string) (M, error) {
	if !slices.Contains(s.o.Spec.Tiers[tier].Services.AllowedKinds, "Qdrant") {
		return nil, nil
	}
	apps, err := s.r.Management.list(ctx, appsAPI, "qdrants", TenantNamespace(s.o.Name, tier))
	if err != nil {
		return nil, err
	}
	var names []string
	cluster := string(s.o.UID) + "-" + tier
	for _, app := range apps {
		a, l := app.GetAnnotations(), app.GetLabels()
		ns, claim, ok := strings.Cut(a["aep.aenix.io/claim-ref"], "/")
		if !ok || !strings.HasPrefix(ns, "dp-") || claim == "" || a["aep.aenix.io/claim-uid"] == "" || a["aep.aenix.io/cluster-id"] != cluster || l["aep.aenix.io/managed-by"] != "bridge" || l["aep.aenix.io/organization"] != s.o.Name || l["aep.aenix.io/tier"] != tier {
			continue
		}
		if app.GetName() != policy.Name(cluster, ns, claim, l["aep.aenix.io/resource"]) {
			continue
		}
		names = append(names, kinds.Table["Qdrant"].Secret(app.GetName()))
	}
	if len(names) == 0 {
		return nil, nil
	}
	slices.Sort(names)
	return M{"apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"get"}, "resourceNames": stringsAny(names)}, nil
}

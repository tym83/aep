package operator

import (
	"context"
	"fmt"
	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/registrymirror"
	inventory "github.com/tym83/aep/release"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"strings"
)

func (o Options) chartSource(source *unstructured.Unstructured) error {
	spec := source.Object["spec"].(map[string]any)
	url := spec["url"].(string)
	version := ""
	if ref, ok := spec["ref"].(map[string]any); ok {
		version, _ = ref["tag"].(string)
	}
	canonical := url
	if o.ChartRegistryMirror != "" {
		canonical = strings.Replace(canonical, "oci://"+o.ChartRegistryMirror+"/", "oci://", 1)
	}
	a, err := inventory.Lookup("chart", canonical, version)
	if err != nil {
		return err
	}
	spec["ref"] = M{"digest": a.Digest}
	for _, c := range DeliveryCharts() {
		if c.URL == canonical && c.LayerSelector != nil {
			spec["layerSelector"] = M{"mediaType": c.LayerSelector.MediaType, "operation": c.LayerSelector.Operation}
		}
	}
	spec["url"] = registrymirror.Rewrite(spec["url"].(string), o.ChartRegistryMirror)
	if o.RegistryInsecure && o.ChartRegistryMirror != "" {
		spec["insecure"] = true
	}
	if o.RegistrySecret != "" {
		spec["secretRef"] = M{"name": o.RegistrySecret}
	}
	if o.RegistryCASecret != "" {
		spec["certSecretRef"] = M{"name": o.RegistryCASecret}
	}
	return nil
}

// MirrorValues uses each pinned upstream chart's own value contract. In particular,
// Kyverno has a different registry for hooks, and kgateway creates proxy pods later.
func MirrorValues(chart, mirror string, values M) M {
	values = PinValues(chart, values)
	if mirror == "" {
		return values
	}
	switch chart {
	case "klusterlet":
		for _, key := range []string{"operatorImage", "registrationImage", "workImage"} {
			overrides := values["images"].(map[string]any)["overrides"].(map[string]any)
			overrides[key] = registrymirror.Rewrite(overrides[key].(string), mirror)
		}
	case "argo-cd":
		setMap(values, []string{"global", "image", "repository"}, mirror+"/quay.io/argoproj/argocd")
		setMap(values, []string{"redis", "image", "repository"}, mirror+"/ecr-public.aws.com/docker/library/redis")
	case "openchoreo-data-plane":
		values["global"] = M{"imageRegistry": mirror + "/cr.openchoreo.dev"}
	case ControlPlaneChart:
		values = mirrorControlPlane(mirror, values)
	case ExternalSecretsChart:
		setMap(values, []string{"global", "repository"}, registrymirror.Rewrite(externalSecretsImage, mirror))
	case "kgateway":
		setMap(values, []string{"image", "registry"}, mirror+"/cr.kgateway.dev/kgateway-dev")
	case StrimziChart:
		// Operand images (brokers, entity operator) derive from the same registry.
		values["defaultImageRegistry"] = mirror + "/quay.io"
	case TrivyOperatorChart:
		// Scanner images and the configuration checks bundle come from the
		// image mirror; databases too unless spec.compliance names a source.
		for _, path := range [][]string{{"image", "registry"}, {"trivy", "image", "registry"}, {"policiesBundle", "registry"}} {
			setMap(values, path, mirror+"/"+trivyUpstreamRegistry)
		}
		setMap(values, []string{"nodeCollector", "registry"}, mirror+"/ghcr.io")
		trivy, _ := values["trivy"].(map[string]any)
		for _, key := range []struct{ registry, repository, upstream string }{{"dbRegistry", "dbRepository", trivyDBRepository}, {"javaDbRegistry", "javaDbRepository", trivyJavaDBRepository}} {
			if trivy == nil || trivy[key.registry] == nil {
				setMap(values, []string{"trivy", key.registry}, mirror)
				setMap(values, []string{"trivy", key.repository}, trivyUpstreamRegistry+"/"+key.upstream)
			}
		}
	case "kyverno":
		// Do not use global.image.registry: hooks use ghcr.io instead of reg.kyverno.io.
		for _, path := range [][]string{{"admissionController", "initContainer", "image"}, {"admissionController", "container", "image"}, {"backgroundController", "image"}, {"cleanupController", "image"}, {"reportsController", "image"}, {"crds", "migration", "image"}} {
			setMap(values, append(path, "registry"), mirror+"/reg.kyverno.io")
		}
		for _, key := range []string{"test", "webhooksCleanup"} {
			setMap(values, []string{key, "image", "registry"}, mirror+"/ghcr.io")
		}
	}
	return values
}
func setMap(m M, path []string, value any) {
	for _, key := range path[:len(path)-1] {
		next, ok := m[key].(map[string]any)
		if !ok {
			next = M{}
			m[key] = next
		}
		m = next
	}
	m[path[len(path)-1]] = value
}

// DeliveryCharts exposes the exact operator chart pins to release inventory
// generation: the generic delivery table and the charts with their own paths.
func DeliveryCharts() []DeliveryChart {
	return append(append([]DeliveryChart{}, charts...),
		DeliveryChart{Name: "klusterlet", Version: KlusterletVersion, URL: KlusterletChartOCI, Namespace: "open-cluster-management-agent", Target: TargetFleet},
		DeliveryChart{Name: "kyverno", Version: KyvernoChartVersion, URL: "oci://ghcr.io/kyverno/charts/kyverno", Namespace: "kyverno", Target: TargetTier},
		DeliveryChart{Name: "argo-cd", Version: ArgoCDChartVersion, URL: ArgoCDChartOCI, Namespace: "argocd", Target: TargetTier},
		externalSecretsChart, trivyDeliveryChart)
}

// ReleaseValues is the same chart configuration used by reconciliation, with
// representative identity values (which do not affect image selection).
func ReleaseValues(chart string) M {
	if chart == "argo-cd" {
		return PinValues(chart, argoValues(&api.Organization{}, "argo.inventory.invalid", "https://id.invalid", nil))
	}
	if chart == "kyverno" {
		return PinValues(chart, policyValues(&api.Organization{}, "prod", "")["kyverno"])
	}
	if chart == "openchoreo-data-plane" {
		return PinValues(chart, DataPlaneValues("inventory", "wss://gateway.invalid"))
	}
	if chart == StrimziChart {
		return PinValues(chart, StrimziValues())
	}
	if chart == TrivyOperatorChart {
		return PinValues(chart, TrivyValues(&api.TrivyScanSpec{Enabled: true}, Options{}))
	}
	if chart == ControlPlaneChart {
		return PinValues(chart, ControlPlaneValues(inventoryControlPlane))
	}
	return PinValues(chart, M{})
}

// StrimziValues makes the operator and its operands satisfy restricted Pod
// Security; the operator watches only its own namespace.
func StrimziValues() M {
	return M{"watchNamespaces": []any{},
		"podSecurityContext": M{"runAsNonRoot": true, "seccompProfile": M{"type": "RuntimeDefault"}},
		"securityContext":    M{"allowPrivilegeEscalation": false, "capabilities": M{"drop": []any{"ALL"}}},
		"extraEnvs":          []any{M{"name": "STRIMZI_POD_SECURITY_PROVIDER_CLASS", "value": "restricted"}}}
}
func DataPlaneValues(plane, gateway string) M {
	return M{"gateway": M{"tls": M{"enabled": false}}, "clusterAgent": M{"planeID": plane, "serverUrl": gateway, "tls": M{"generateCerts": false, "caSecretName": "aep-agent-ca"}}}
}

// Normalize is called once before starting reconciliation.
func (o *Options) Normalize() {
	o.ImageRegistryMirror = strings.TrimRight(strings.TrimPrefix(o.ImageRegistryMirror, "oci://"), "/")
	o.ChartRegistryMirror = strings.TrimRight(strings.TrimPrefix(o.ChartRegistryMirror, "oci://"), "/")
}

// Source credentials are namespace-local in Flux. Copy only explicitly configured
// secrets, using organization ownership checks to avoid adopting tenant data.
func (s *session) mirrorSecrets(ctx context.Context, ns string) error {
	return copyRegistrySecrets(ctx, s.r.Options, s.r.Management, organizationOwner(s.o), "aep-system", ns)
}

// copyRegistrySecrets copies the configured Flux source Secrets from
// namespace from into the source namespace ns for owner.
func copyRegistrySecrets(ctx context.Context, o Options, mgmt *Cluster, owner ownerKey, from, ns string) error {
	for _, name := range []string{o.RegistrySecret, o.RegistryCASecret} {
		if name == "" {
			continue
		}
		source, err := mgmt.Kube.CoreV1().Secrets(from).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		target := secretObject(ns, name, source.Data)
		target.Object["type"] = string(source.Type)
		if err := mgmt.applyAs(ctx, owner, "secrets", target); err != nil {
			return err
		}
	}
	return nil
}

// Each upstream chart accepts a tag string; tag@digest preserves the release
// label while making runtime pulls independent of mutable registry tags.
func PinValues(chart string, values M) M {
	pin := func(ref string, path ...string) {
		a, err := inventory.Lookup("image", ref, "")
		if err != nil {
			panic(err)
		} // Embedded inventory is validated by release checks.
		setMap(values, path, a.Version+"@"+a.Digest)
	}
	switch chart {
	case "klusterlet":
		for key, image := range map[string]string{"operatorImage": "registration-operator", "registrationImage": "registration", "workImage": "work"} {
			a, err := inventory.Lookup("image", "quay.io/open-cluster-management/"+image, "v"+KlusterletVersion)
			if err != nil {
				panic(err)
			}
			setMap(values, []string{"images", "overrides", key}, a.Ref+":"+a.Version+"@"+a.Digest)
		}
	case "argo-cd":
		pin("quay.io/argoproj/argocd", "global", "image", "tag")
		pin("ecr-public.aws.com/docker/library/redis", "redis", "image", "tag")
	case "kgateway":
		pin("cr.kgateway.dev/kgateway-dev/kgateway", "controller", "image", "tag")
		pin("cr.kgateway.dev/kgateway-dev/envoy-wrapper", "image", "tag")
	case "openchoreo-data-plane":
		pin("cr.openchoreo.dev/openchoreo/cluster-agent", "clusterAgent", "image", "tag")
	case ControlPlaneChart:
		values = pinControlPlane(values)
	case ExternalSecretsChart:
		values = pinExternalSecrets(values)
	case StrimziChart:
		// A tag replaces the chart's per-version suffix, so every Kafka version
		// maps to the one pinned broker image; the bridge only accepts that version.
		for _, key := range []string{"image", "topicOperator", "userOperator", "kafkaInit"} {
			path := []string{"image", "tag"}
			if key != "image" {
				path = []string{key, "image", "tag"}
			}
			pin("quay.io/strimzi/operator", path...)
		}
		for _, key := range []string{"kafka", "kafkaConnect", "kafkaMirrorMaker2", "kafkaExporter", "cruiseControl"} {
			pin("quay.io/strimzi/kafka", key, "image", "tag")
		}
	case TrivyOperatorChart:
		pin("mirror.gcr.io/aquasec/trivy-operator", "image", "tag")
		pin("mirror.gcr.io/aquasec/trivy", "trivy", "image", "tag")
	case "kyverno":
		for _, p := range []struct {
			repo string
			path []string
		}{
			{"kyvernopre", []string{"admissionController", "initContainer", "image", "tag"}},
			{"kyverno", []string{"admissionController", "container", "image", "tag"}},
			{"background-controller", []string{"backgroundController", "image", "tag"}},
			{"cleanup-controller", []string{"cleanupController", "image", "tag"}},
			{"reports-controller", []string{"reportsController", "image", "tag"}},
			{"kyverno-cli", []string{"crds", "migration", "image", "tag"}},
		} {
			pin("reg.kyverno.io/kyverno/"+p.repo, p.path...)
		}
		for _, p := range []string{"test", "webhooksCleanup"} {
			pin("ghcr.io/kyverno/readiness-checker", p, "image", "tag")
		}
	}
	return values
}

// Helm may already have rewritten an operator image argument. Validate the
// original repository and digest before returning it through the mirror again.
func (o Options) pinnedImage(ref string) (string, error) {
	if o.ImageRegistryMirror != "" {
		ref = strings.TrimPrefix(ref, o.ImageRegistryMirror+"/")
	}
	pinned, err := inventory.Image(ref)
	if err != nil {
		return "", err
	}
	return registrymirror.Rewrite(pinned, o.ImageRegistryMirror), nil
}

const KlusterletVersion = "1.4.0"
const KlusterletChartOCI = "oci://ghcr.io/tym83/aep/charts/klusterlet"

// MirrorPullSecret is the tier copy of the registry mirror credential that
// pods of operator-delivered charts use to pull mirrored images.
const MirrorPullSecret = "aep-mirror-pull"

// mirrorPull reports whether delivered images come from an authenticated mirror.
func (o Options) mirrorPull() bool { return o.ImageRegistryMirror != "" && o.RegistrySecret != "" }

// PullSecretValues adds the mirror pull secret to the pods of a chart released
// in namespace, which also holds the kgateway GatewayParameters.
func PullSecretValues(chart, namespace string, values M) M {
	refs := []any{M{"name": MirrorPullSecret}}
	switch chart {
	case "kyverno", "argo-cd", "openchoreo-data-plane", ControlPlaneChart, ExternalSecretsChart:
		setMap(values, []string{"global", "imagePullSecrets"}, refs)
	case TrivyOperatorChart:
		setMap(values, []string{"image", "pullSecrets"}, refs)
		setMap(values, []string{"trivy", "image", "imagePullSecret"}, MirrorPullSecret)
	case StrimziChart:
		// The operator also passes these to every operand pod (STRIMZI_IMAGE_PULL_SECRETS).
		setMap(values, []string{"image", "imagePullSecrets"}, refs)
	case "kgateway":
		values["imagePullSecrets"] = refs
		// Proxy pods of a fresh tier start before Kyverno and the baseline
		// policy that adds the pull secret, so kgateway sets it itself.
		values["gatewayClassParametersRefs"] = M{"kgateway": M{"name": MirrorGatewayParameters, "namespace": namespace}}
	}
	return values
}

// MirrorGatewayParameters gives kgateway proxy pods the mirror pull secret.
const MirrorGatewayParameters = "aep-mirror-pull"

// deliverGatewayParameters waits for the kgateway CRDs that the delivered
// charts install, so a fresh cluster reports pending rather than failing.
// namespace is where kgateway is released.
func (s *session) deliverGatewayParameters(ctx context.Context, c *Cluster, namespace string) error {
	return applyGatewayParameters(ctx, s.r.Options, c, organizationOwner(s.o), namespace)
}

func applyGatewayParameters(ctx context.Context, o Options, c *Cluster, owner ownerKey, namespace string) error {
	if !o.mirrorPull() {
		return nil
	}
	gp := obj("gateway.kgateway.dev/v1alpha1", "GatewayParameters", namespace, MirrorGatewayParameters,
		M{"kube": M{"podTemplate": M{"imagePullSecrets": []any{M{"name": MirrorPullSecret}}}}})
	if e := c.applyAs(ctx, owner, "gatewayparameters", gp); e != nil {
		if errors.IsNotFound(e) {
			return pending("waiting for kgateway CRDs")
		}
		return e
	}
	return nil
}

// chartValues is the delivered configuration of a chart released in namespace.
func (s *session) chartValues(chart, namespace string, values M) M {
	return s.r.Options.chartValues(chart, namespace, values)
}

func (o Options) chartValues(chart, namespace string, values M) M {
	values = MirrorValues(chart, o.ImageRegistryMirror, values)
	if o.mirrorPull() {
		values = PullSecretValues(chart, namespace, values)
	}
	return values
}

// deliverMirrorPull copies the mirror credential into the tier namespaces of
// delivered charts before their pods start pulling.
func (s *session) deliverMirrorPull(ctx context.Context, c *Cluster) error {
	return copyMirrorPull(ctx, s.r.Options, s.r.Management, c, organizationOwner(s.o), append([]string{"openchoreo-data-plane"}, mirrorPullNamespaces...))
}

// copyMirrorPull copies the mirror credential into namespaces of cluster c
// for owner; it does nothing without an authenticated mirror.
func copyMirrorPull(ctx context.Context, o Options, mgmt, c *Cluster, owner ownerKey, namespaces []string) error {
	if !o.mirrorPull() {
		return nil
	}
	src, err := mgmt.Kube.CoreV1().Secrets(o.Namespace).Get(ctx, o.RegistrySecret, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if src.Type != "kubernetes.io/dockerconfigjson" || len(src.Data[".dockerconfigjson"]) == 0 {
		return fmt.Errorf("registry Secret %s must be kubernetes.io/dockerconfigjson to authenticate image pulls", src.Name)
	}
	for _, ns := range namespaces {
		u := secretObject(ns, MirrorPullSecret, map[string][]byte{".dockerconfigjson": src.Data[".dockerconfigjson"]})
		u.Object["type"] = "kubernetes.io/dockerconfigjson"
		if err = c.applyAs(ctx, owner, "secrets", u); err != nil {
			return err
		}
	}
	return nil
}

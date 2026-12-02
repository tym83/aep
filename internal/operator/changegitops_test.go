package operator

import (
	"context"
	"encoding/base64"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/changegitops"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func TestChangeGitOpsCredentials(t *testing.T) {
	ctx := context.Background()
	o := gitopsOrg()
	o.Spec.GitOps = &api.GitOpsSpec{Repository: "openchoreo"}
	cluster, mgmt, _ := fakeCluster()
	cluster.Kube = kubefake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "acme-vcs-read", Namespace: "aep-system", Labels: map[string]string{OwnerLabel: "acme"}}, Data: map[string][]byte{"token": []byte("read-token")}})
	s := &session{o: o, r: &Reconciler{Management: cluster, Options: Options{Namespace: "aep-system", ChangeGitOps: true}}}
	secret := func(name string) (map[string]string, error) {
		u, err := mgmt.Resource(gvr("v1", "secrets")).Namespace("tenant-acme").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		if u.GetLabels()[OwnerLabel] != "org-uid" {
			t.Fatalf("%s not owned", name)
		}
		data, _, _ := unstructured.NestedStringMap(u.Object, "data")
		out := map[string]string{}
		for k, v := range data {
			raw, _ := base64.StdEncoding.DecodeString(v)
			out[k] = string(raw)
		}
		return out, nil
	}
	var first string
	for i := 0; i < 2; i++ {
		if err := s.changeGitOps(ctx); err != nil {
			t.Fatal(err)
		}
		read, err := secret(changegitops.ReadSecretName)
		if err != nil || read["token"] != "read-token" {
			t.Fatalf("read credential %v: %v", read, err)
		}
		hook, err := secret(changegitops.WebhookSecretName)
		if err != nil || len(hook["secret"]) != 64 {
			t.Fatalf("webhook secret: %v", err)
		}
		if first == "" {
			first = hook["secret"]
		} else if hook["secret"] != first {
			t.Fatal("webhook secret rotated on reconcile")
		}
	}
	s.r.Options.ChangeGitOps = false
	if err := s.changeGitOps(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{changegitops.ReadSecretName, changegitops.WebhookSecretName} {
		if _, err := secret(name); !apierrors.IsNotFound(err) {
			t.Fatalf("%s kept: %v", name, err)
		}
	}
}

func TestComponentAccessGitOpsSource(t *testing.T) {
	opt := componentOptions()
	_, bindings := ComponentAccess(opt, "acme", nil)
	for _, b := range bindings["tenant-acme"] {
		if b.GetName() == "aep:aep-system-aep-change-org-gitops" {
			t.Fatal("GitOps source bound while disabled")
		}
	}
	opt.ChangeGitOps = true
	_, bindings = ComponentAccess(opt, "acme", nil)
	found := false
	for _, b := range bindings["tenant-acme"] {
		if b.GetName() == "aep:aep-system-aep-change-org-gitops" {
			subjects, _, _ := unstructured.NestedSlice(b.Object, "subjects")
			found = len(subjects) == 1 && subjects[0].(map[string]any)["name"] == "aep-change-gitops"
		}
	}
	if !found {
		t.Fatal("GitOps source not bound")
	}
}

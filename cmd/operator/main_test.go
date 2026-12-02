package main

import (
	"flag"
	"io"
	"strings"
	"testing"
)

func TestParseFlagsControlPlaneSources(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		err  string
	}{
		{"legacy secret", []string{"--aepcp-kubeconfig-secret=tenant-aep-cp/admin"}, ""},
		{"legacy file", []string{"--aepcp-kubeconfig=/tmp/cp"}, ""},
		{"no source", nil, "--default-control-plane"},
		{"both sources", []string{"--aepcp-kubeconfig-secret=a/b", "--aepcp-kubeconfig=/tmp/cp"}, "at most one"},
		{"default only", []string{"--default-control-plane=default"}, ""},
		{"default with legacy", []string{"--default-control-plane=default", "--aepcp-kubeconfig-secret=a/b"}, ""},
		{"default with both", []string{"--default-control-plane=default", "--aepcp-kubeconfig-secret=a/b", "--aepcp-kubeconfig=/tmp/cp"}, "at most one"},
		{"invalid default", []string{"--default-control-plane=Not_Valid"}, "ControlPlane name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("operator", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			r, _, err := parseFlags(fs, tc.args)
			if tc.err == "" {
				if err != nil {
					t.Fatal(err)
				}
				for _, a := range tc.args {
					if v, ok := strings.CutPrefix(a, "--default-control-plane="); ok && r.Options.DefaultControlPlane != v {
						t.Fatalf("default control plane %q", r.Options.DefaultControlPlane)
					}
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err=%v, want %q", err, tc.err)
			}
		})
	}
}

func TestParseFlagsDefaults(t *testing.T) {
	fs := flag.NewFlagSet("operator", flag.ContinueOnError)
	r, _, err := parseFlags(fs, []string{"--aepcp-kubeconfig-secret=a/b"})
	if err != nil {
		t.Fatal(err)
	}
	o := r.Options
	if o.DefaultControlPlane != "" || o.CPNamespace != "tenant-aep-cp" || o.CPCluster != "aepcp" || o.Namespace != "aep-system" || !o.TenantEgressWorkaround {
		t.Fatalf("legacy defaults changed: %+v", o)
	}
}

func TestParseFlagsComponentAccess(t *testing.T) {
	fs := flag.NewFlagSet("operator", flag.ContinueOnError)
	r, _, err := parseFlags(fs, []string{"--aepcp-kubeconfig-secret=a/b"})
	if err != nil {
		t.Fatal(err)
	}
	o := r.Options
	if o.ChangeRelease != "aep-change" || o.ChangeNamespace != "aep-system" || o.ChangeSecretNameTemplate != "aep-change-{org}" || o.MCPRelease != "cozystack-mcp" || o.MCPNamespace != "aep-system" {
		t.Fatalf("component access defaults: %+v", o)
	}
	for _, args := range [][]string{
		{"--change-secret-name-template=fixed"},
		{"--change-service-account-namespace="},
		{"--mcp-service-account-namespace="},
	} {
		fs := flag.NewFlagSet("operator", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if _, _, err := parseFlags(fs, append([]string{"--aepcp-kubeconfig-secret=a/b"}, args...)); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	fs = flag.NewFlagSet("operator", flag.ContinueOnError)
	if _, _, err := parseFlags(fs, []string{"--aepcp-kubeconfig-secret=a/b", "--change-release=", "--change-secret-name-template=", "--mcp-release="}); err != nil {
		t.Fatal(err)
	}
}

func TestParseFlagsKeycloakManageClients(t *testing.T) {
	fs := flag.NewFlagSet("operator", flag.ContinueOnError)
	r, _, err := parseFlags(fs, []string{"--aepcp-kubeconfig-secret=a/b"})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Options.KeycloakManageClients {
		t.Fatal("client management must default to on")
	}
}

func TestParseFlagsFleetGitOpsIdentities(t *testing.T) {
	parse := func(v string) ([]string, error) {
		fs := flag.NewFlagSet("operator", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		_, cli, err := parseFlags(fs, []string{"--default-control-plane=default", "--fleet-gitops-identities=" + v})
		if err != nil {
			return nil, err
		}
		return cli.fleetGitOps, nil
	}
	if ids, err := parse(""); err != nil || len(ids) != 0 {
		t.Fatalf("empty flag: %v %v", ids, err)
	}
	ids, err := parse("system:serviceaccount:aep-gitops:aep-fleet-gitops, system:serviceaccount:b:c")
	if err != nil || strings.Join(ids, ",") != "system:serviceaccount:aep-gitops:aep-fleet-gitops,system:serviceaccount:b:c" {
		t.Fatalf("%v %v", ids, err)
	}
	for _, bad := range []string{"kubernetes-admin", "system:serviceaccount:only-namespace", "system:serviceaccount:a:b:c"} {
		if _, err := parse(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

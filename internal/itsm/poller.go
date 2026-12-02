package itsm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type ApplicationService struct {
	UID         string `json:"uid"`
	Name        string `json:"name"`
	Environment string `json:"environment"`
	Tier        string `json:"tier"`
	// Database references use namespace/kind/name, never connection secrets.
	Databases           []string `json:"databases"`
	BusinessApplication string   `json:"businessApplication,omitempty"`
}
type Poller struct {
	Client                                   client.Client
	Apps                                     dynamic.Interface
	Engine                                   *Engine
	Organization, Namespace, ConfirmationURL string
	Services                                 []ApplicationService
	SyncCMDB                                 bool
	CompanyID                                string
	// Changes created before MirrorSince are not mirrored, so enabling the
	// bridge does not flood the ITSM with an organization's history. Zero
	// mirrors every change.
	MirrorSince time.Time
	// Approvals and Notes, when set, forward CAB decisions on pending changes
	// to AEP as evidence notes.
	Approvals ApprovalReader
	Notes     *Engine
}

func (p *Poller) Once(ctx context.Context) error {
	var errs []error
	// Read state once rather than issuing a GET for every historical change.
	states := &corev1.ConfigMapList{}
	if err := p.Engine.Store.Client.List(ctx, states, client.InNamespace(p.Engine.Store.Namespace), client.MatchingLabels{"aep.aenix.io/itsm-state": "true", "aep.aenix.io/itsm-scope": Digest([]byte(p.Engine.Store.Scope))[:32]}); err != nil {
		return err
	}
	known := map[string]string{}
	for _, cm := range states.Items {
		var r Record
		if json.Unmarshal([]byte(cm.Data["state"]), &r) == nil {
			known[r.Event.Subject] = r.Event.ID
		}
	}
	list := &api.ChangeRequestList{}
	if err := p.Client.List(ctx, list, client.InNamespace(p.Namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		cr := list.Items[i]
		if cr.Spec.Organization != p.Organization || cr.CreationTimestamp.Time.Before(p.MirrorSince) {
			continue
		}
		// API resourceVersion is carried for review but only changes in spec/status
		// trigger delivery; managedFields churn must not generate ITSM work.
		cr.ManagedFields = nil
		id := p.Organization + "/" + cr.Name
		event := NewEvent("change.updated", "change/"+id, Change{ID: id, Request: &cr, ConfirmationURL: strings.TrimRight(p.ConfirmationURL, "/") + "/" + id})
		if known[event.Subject] != event.ID {
			errs = append(errs, p.Engine.Enqueue(ctx, event))
		}
		errs = append(errs, p.pollApprovals(ctx, &cr, id))
	}
	if p.SyncCMDB {
		g, err := p.Inventory(ctx)
		if err == nil {
			err = p.Engine.Enqueue(ctx, NewEvent("cmdb.sync", "cmdb/"+p.Organization, g))
		}
		errs = append(errs, err)
	}
	errs = append(errs, p.Engine.Retry(ctx))
	return errors.Join(errs...)
}
func (p *Poller) Inventory(ctx context.Context) (Graph, error) {
	org := &api.Organization{}
	if err := p.Client.Get(ctx, client.ObjectKey{Name: p.Organization}, org); err != nil {
		return Graph{}, err
	}
	g := Graph{Organization: org.Name, Epoch: org.ResourceVersion}
	root := string(org.UID)
	if root == "" {
		return g, errors.New("organization UID required")
	}
	g.Items = append(g.Items, CI{UID: root, Kind: "organization", Name: org.Name, ExternalID: p.CompanyID})
	clusters := map[string]string{}
	databases := map[string]string{}
	tiers := []string{}
	for tier := range org.Spec.Tiers {
		tiers = append(tiers, tier)
	}
	sort.Strings(tiers)
	for _, tier := range tiers {
		ns := "tenant-" + org.Name + "-" + tier
		for _, resource := range []struct{ Name, Kind string }{{"kuberneteses", "cluster"}, {"postgreses", "database"}, {"redises", "database"}} {
			selector := "aep.aenix.io/managed-by=bridge"
			if resource.Kind == "cluster" {
				selector = "aep.aenix.io/organization=" + root
			}
			list, err := p.Apps.Resource(schema.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: resource.Name}).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
			if err != nil {
				return g, err
			}
			sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].GetName() < list.Items[j].GetName() })
			for _, app := range list.Items {
				uid := string(app.GetUID())
				if uid == "" {
					return g, errors.New("application UID required")
				}
				if resource.Kind == "cluster" && app.GetName() != "apps" {
					continue
				}
				g.Items = append(g.Items, CI{UID: uid, Kind: resource.Kind, Name: ns + "/" + app.GetName(), HostSysID: app.GetAnnotations()["aep.aenix.io/itsm-host-sys-id"], K8sUID: app.GetAnnotations()["aep.aenix.io/itsm-k8s-uid"], InstanceName: app.GetName(), FQDN: app.GetAnnotations()["aep.aenix.io/itsm-fqdn"], Port: app.GetAnnotations()["aep.aenix.io/itsm-port"]})
				g.Relationships = append(g.Relationships, Relationship{Parent: root, Child: uid, Type: "Contains::Contained by"})
				if resource.Kind == "cluster" {
					clusters[tier] = uid
				} else {
					kind := "Postgres"
					if resource.Name == "redises" {
						kind = "Redis"
					}
					databases[ns+"/"+kind+"/"+app.GetName()] = uid
				}
			}
		}
	}
	business := map[string]bool{}
	for _, svc := range p.Services {
		cluster := clusters[svc.Tier]
		if cluster == "" {
			return g, fmt.Errorf("cluster missing for application service %s", svc.Name)
		}
		g.Items = append(g.Items, CI{UID: svc.UID, Kind: "application-service", Name: svc.Name + "/" + svc.Environment})
		g.Relationships = append(g.Relationships, Relationship{Parent: root, Child: svc.UID, Type: "Contains::Contained by"}, Relationship{Parent: svc.UID, Child: cluster, Type: "Depends on::Used by"})
		for _, db := range svc.Databases {
			uid := databases[db]
			if uid == "" {
				return g, fmt.Errorf("database missing: %s", db)
			}
			g.Relationships = append(g.Relationships, Relationship{Parent: svc.UID, Child: uid, Type: "Depends on::Used by"})
		}
		if svc.BusinessApplication != "" {
			uid := "business-application/" + svc.BusinessApplication
			if !business[uid] {
				g.Items = append(g.Items, CI{UID: uid, Kind: "business-application", Name: svc.Name, ExternalID: svc.BusinessApplication})
				business[uid] = true
			}
			g.Relationships = append(g.Relationships, Relationship{Parent: uid, Child: svc.UID, Type: "Consumes::Consumed by"})
		}
	}
	// Include retired CIs from the previous successful snapshot. Never infer
	// retirement after a failed or partial list.
	_, previous, err := p.Engine.Store.get(ctx, "cmdb/"+p.Organization)
	if err != nil {
		return g, err
	}
	snapshot := previous.Snapshot
	if len(snapshot) == 0 && previous.Done && previous.Failure == 0 && previous.Event.Type == "cmdb.sync" {
		snapshot = previous.Event.Data
	}
	if len(snapshot) > 0 {
		old, err := decodeGraph(snapshot)
		if err != nil {
			return g, err
		}
		present := map[string]bool{}
		for _, ci := range g.Items {
			present[ci.UID] = true
		}
		for _, ci := range old.Items {
			if !present[ci.UID] && !ci.Retired && ci.Kind != "business-application" {
				ci.Retired = true
				g.Items = append(g.Items, ci)
			}
		}
	}
	err = ValidateGraph(g)
	return g, err
}

func decodeGraph(raw []byte) (Graph, error) {
	var g Graph
	err := json.Unmarshal(raw, &g)
	return g, err
}

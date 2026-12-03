package itsm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	api "github.com/tym83/aep/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Approval is one CAB/ECAB decision recorded in the ITSM.
type Approval struct {
	ID, Approver, Decision string
}

// ApprovalReader reads the decisions recorded against a mirrored change.
type ApprovalReader interface {
	ApprovalDecisions(ctx context.Context, ref string) ([]Approval, error)
}

// ApprovalDecisions maps ServiceNow approval records to decisions; requested
// or not-yet-decided records are ignored.
func (s *ServiceNow) ApprovalDecisions(ctx context.Context, ref string) ([]Approval, error) {
	raw, err := s.Approvals(ctx, ref)
	if err != nil {
		return nil, err
	}
	var out struct {
		Result []struct {
			ID       snValue `json:"sys_id"`
			Approver snValue `json:"approver"`
			State    snValue `json:"state"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	var decisions []Approval
	for _, a := range out.Result {
		decision := map[string]string{"approved": "approve", "rejected": "reject"}[strings.ToLower(string(a.State))]
		if decision == "" || !validID(string(a.ID)) {
			continue
		}
		decisions = append(decisions, Approval{ID: string(a.ID), Approver: string(a.Approver), Decision: decision})
	}
	return decisions, nil
}

// ApprovalsOnce runs independently of snapshot discovery and vendor retries.
// A large pending approval backlog must not delay creation of new mirrors.
func (p *Poller) ApprovalsOnce(ctx context.Context) error {
	if p.Approvals == nil || p.Notes == nil {
		return nil
	}
	list := &api.ChangeRequestList{}
	if err := p.Client.List(ctx, list, client.InNamespace(p.Namespace)); err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cr := &list.Items[i]
		if cr.Spec.Organization != p.Organization || cr.CreationTimestamp.Time.Before(p.MirrorSince) {
			continue
		}
		errs = append(errs, p.pollApprovals(ctx, cr, p.Organization+"/"+cr.Name))
	}
	return errors.Join(errs...)
}

// pollApprovals forwards ITSM decisions on pending changes to AEP as evidence
// notes. They never decide: an eligible person still confirms in AEP. Note
// subjects and payloads are stable, so a decision is noted once.
func (p *Poller) pollApprovals(ctx context.Context, cr *api.ChangeRequest, id string) error {
	if p.Approvals == nil || p.Notes == nil || cr.Status.Phase != api.PhasePending {
		return nil
	}
	_, record, err := p.Engine.Store.get(ctx, "change/"+id)
	if err != nil || !validID(record.Ref) {
		return err
	}
	decisions, err := p.Approvals.ApprovalDecisions(ctx, record.Ref)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range decisions {
		note := Note{Organization: p.Organization, Change: cr.Name, ExternalID: d.ID, ApproverID: d.Approver, Decision: d.Decision,
			Text: "ITSM approval record " + d.Decision + "d for " + record.Ref + "; confirm the decision in AEP."}
		event := NewEvent("change.note", "note/"+p.Organization+"/itsm-"+d.ID+"-"+d.Decision, note)
		errs = append(errs, p.Notes.Submit(ctx, event))
	}
	return errors.Join(errs...)
}

package itsm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTransitionWaitBackoffAndTerminalBound(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprint(terminal), func(t *testing.T) {
			ctx := context.Background()
			now := time.Now()
			calls := 0
			engine := &Engine{Store: testStore(t), Now: func() time.Time { return now }, Adapter: deliveryFunc(func(context.Context, Event, string) (string, error) {
				calls++
				return "ref", &TransitionWait{Terminal: terminal}
			})}
			event := changeEvent(api.PhaseApproved)
			for i := 1; i <= 10; i++ {
				err := engine.Submit(ctx, event)
				_, r, _ := engine.Store.get(ctx, event.Subject)
				if terminal && i >= 8 {
					if permanent(err) != 409 || !r.Done || r.Failure != 409 || r.Waiting || calls != 8 {
						t.Fatalf("terminal wait not bounded: %+v, %v calls=%d", r, err, calls)
					}
					continue
				}
				if err != nil || r.Done || !r.Waiting || r.Attempts != 0 || r.Failure != 0 || r.Ref != "ref" || !r.Next.After(now) {
					t.Fatalf("wait counted as failure: %+v, %v", r, err)
				}
				if delay := r.Next.Sub(now); delay > 5*time.Minute || delay < 30*time.Second {
					t.Fatal(delay)
				}
				if err := engine.Submit(ctx, event); err != nil || calls != i {
					t.Fatal("backoff ignored", err, calls)
				}
				now = r.Next
			}
		})
	}
}

func TestServiceNowBlockedTerminalStates(t *testing.T) {
	for _, phase := range []api.ChangePhase{api.PhaseApproved, api.PhaseApplied, api.PhaseFailed, api.PhaseRejected, api.PhaseExpired, api.PhaseSuperseded} {
		for _, state := range []string{"-4", "-3", "3", "4"} {
			t.Run(string(phase)+"/"+state, func(t *testing.T) {
				f := &fakeSN{blocked: true, records: map[string]map[string]any{"sn1": {"state": state, "model": "normal"}}}
				sn := &ServiceNow{HTTP: HTTP{BaseURL: newSNServer(t, f)}}
				_, err := sn.Deliver(context.Background(), changeEvent(phase), "sn1")
				reached := state == "3" && (phase == api.PhaseApplied || phase == api.PhaseFailed) || state == "4" && (phase == api.PhaseRejected || phase == api.PhaseExpired || phase == api.PhaseSuperseded)
				if reached {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				var wait *TransitionWait
				if !errors.As(err, &wait) || wait.Terminal != phase.Terminal() {
					t.Fatalf("missing typed wait: %v", err)
				}
				if f.records["sn1"]["state"] != state {
					t.Fatal("approval bypassed")
				}
			})
		}
	}
}

func TestRetryDoesNotSerializeUnrelatedSubjects(t *testing.T) {
	ctx := context.Background()
	entered := make(chan struct{})
	release := make(chan struct{})
	fast := make(chan struct{}, 1)
	engine := &Engine{Store: testStore(t), Adapter: deliveryFunc(func(_ context.Context, e Event, ref string) (string, error) {
		if e.Subject == "slow" {
			close(entered)
			<-release
			return ref, &TransitionWait{}
		}
		fast <- struct{}{}
		return "ref", nil
	})}
	for _, subject := range []string{"slow", "fast"} {
		if err := engine.Enqueue(ctx, NewEvent("change.note", subject, Note{})); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	go func() { done <- engine.Retry(ctx) }()
	<-entered
	select {
	case <-fast:
	case <-time.After(time.Second):
		t.Fatal("slow vendor delivery starved unrelated subject")
	}
}

func TestRetryDeletedOrRecreatedChange(t *testing.T) {
	for _, recreated := range []bool{false, true} {
		t.Run(fmt.Sprint(recreated), func(t *testing.T) {
			ctx := context.Background()
			store := testStore(t)
			_ = api.AddToScheme(store.Client.Scheme())
			if recreated {
				if err := store.Client.Create(ctx, &api.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: "tenant-acme", UID: "new"}}); err != nil {
					t.Fatal(err)
				}
			}
			engine := &Engine{Store: store, ChangeNamespace: "tenant-acme", Adapter: deliveryFunc(func(context.Context, Event, string) (string, error) { t.Error("orphan sent to vendor"); return "", nil })}
			event := changeEvent(api.PhaseApproved)
			var c Change
			_ = json.Unmarshal(event.Data, &c)
			c.Request.Name = "gone"
			c.Request.UID = "old"
			event.Data, _ = json.Marshal(c)
			if err := engine.Enqueue(ctx, event); err != nil {
				t.Fatal(err)
			}
			if permanent(engine.Retry(ctx)) != 410 {
				t.Fatal("missing terminal gone outcome")
			}
			_, r, _ := store.get(ctx, event.Subject)
			if !r.Done || r.Failure != 410 {
				t.Fatalf("orphan still pending: %+v", r)
			}
		})
	}
}

func TestRetryBoundedAndEventuallyDrains(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	engine := &Engine{Store: testStore(t), Adapter: deliveryFunc(func(context.Context, Event, string) (string, error) { calls.Add(1); return "ref", nil })}
	for i := range 40 {
		if err := engine.Enqueue(ctx, NewEvent("change.note", fmt.Sprint(i), Note{})); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.Retry(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 32 {
		t.Fatal(calls.Load())
	}
	if err := engine.Retry(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 40 {
		t.Fatal("backlog starved", calls.Load())
	}
}

func TestPollerDiscoversFreshChangeBeforeWaitingBacklog(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	store := testStore(t)
	_ = api.AddToScheme(store.Client.Scheme())
	cr := &api.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "fresh", Namespace: "tenant-acme", CreationTimestamp: metav1.NewTime(now)}, Spec: api.ChangeRequestSpec{Organization: "acme", Model: api.ModelNormal}}
	if err := store.Client.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	fresh := atomic.Bool{}
	engine := &Engine{Store: store, Now: func() time.Time { return now }, Adapter: deliveryFunc(func(_ context.Context, e Event, _ string) (string, error) {
		if e.Subject == "change/acme/fresh" {
			fresh.Store(true)
			return "new-ref", nil
		}
		return "old-ref", &TransitionWait{}
	})}
	for i := range 40 {
		event := NewEvent("change.updated", fmt.Sprintf("change/acme/old-%d", i), Change{})
		cm, r, err := store.get(ctx, event.Subject)
		if err != nil {
			t.Fatal(err)
		}
		r.Event = event
		r.Next = now.Add(-time.Minute)
		r.Waiting = true
		r.Ref = "old-ref"
		if err := store.save(ctx, cm, r); err != nil {
			t.Fatal(err)
		}
	}
	poller := &Poller{Client: store.Client, Engine: engine, Organization: "acme", Namespace: "tenant-acme"}
	if err := poller.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if !fresh.Load() {
		t.Fatal("backlog starved discovery")
	}
	_, r, _ := store.get(ctx, "change/acme/fresh")
	if !r.Done || r.Ref != "new-ref" {
		t.Fatal("fresh change not mirrored")
	}
}

func TestWaitingSnapshotSupersededAndApprovalResumes(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	blocked := true
	engine := &Engine{Store: testStore(t), Now: func() time.Time { return now }, Adapter: deliveryFunc(func(_ context.Context, _ Event, ref string) (string, error) {
		if blocked {
			return "ref", &TransitionWait{}
		}
		if ref != "ref" {
			t.Error("reference lost")
		}
		return ref, nil
	})}
	first := changeEvent(api.PhaseApproved)
	if err := engine.Submit(ctx, first); err != nil {
		t.Fatal(err)
	}
	blocked = false
	second := changeEvent(api.PhaseRejected)
	second.Time = first.Time.Add(time.Second)
	if err := engine.Submit(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := engine.Submit(ctx, first); err != nil {
		t.Fatal(err)
	}
	_, r, _ := engine.Store.get(ctx, first.Subject)
	if !r.Done || r.Waiting || r.Waits != 0 || r.Event.ID != second.ID {
		t.Fatal("new snapshot did not supersede waiting event")
	}
	// Unchanged snapshots also resume after the persisted deadline (including restart).
	blocked = true
	third := changeEvent(api.PhaseApplying)
	third.Time = second.Time.Add(time.Second)
	if err := engine.Submit(ctx, third); err != nil {
		t.Fatal(err)
	}
	_, r, _ = engine.Store.get(ctx, third.Subject)
	now = r.Next
	blocked = false
	engine = &Engine{Store: engine.Store, Adapter: engine.Adapter, Now: func() time.Time { return now }}
	if err := engine.Retry(ctx); err != nil {
		t.Fatal(err)
	}
	_, r, _ = engine.Store.get(ctx, third.Subject)
	if !r.Done || r.Waiting || r.Waits != 0 {
		t.Fatal("approval did not resume persisted delivery")
	}
}

type approvalReaderFunc func(context.Context, string) ([]Approval, error)

func (f approvalReaderFunc) ApprovalDecisions(ctx context.Context, ref string) ([]Approval, error) {
	return f(ctx, ref)
}

func TestApprovalPollingDoesNotBlockMirrorDiscovery(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	_ = api.AddToScheme(store.Client.Scheme())
	old := &api.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "tenant-acme"}, Spec: api.ChangeRequestSpec{Organization: "acme"}, Status: api.ChangeRequestStatus{Phase: api.PhasePending}}
	if err := store.Client.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: store, Adapter: deliveryFunc(func(context.Context, Event, string) (string, error) { return "ref", nil })}
	entered, release := make(chan struct{}), make(chan struct{})
	p := &Poller{Client: store.Client, Engine: engine, Organization: "acme", Namespace: "tenant-acme", Notes: &Engine{}, Approvals: approvalReaderFunc(func(context.Context, string) ([]Approval, error) { close(entered); <-release; return nil, nil })}
	if err := engine.Submit(ctx, NewEvent("change.updated", "change/acme/old", Change{ID: "acme/old", Request: old})); err != nil {
		t.Fatal(err)
	}
	approvalsDone := make(chan error, 1)
	go func() { approvalsDone <- p.ApprovalsOnce(ctx) }()
	defer func() {
		close(release)
		if err := <-approvalsDone; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("approval read not started")
	}
	fresh := old.DeepCopy()
	fresh.Name = "fresh"
	fresh.ResourceVersion = ""
	fresh.UID = ""
	if err := store.Client.Create(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	discoveryDone := make(chan error, 1)
	go func() { discoveryDone <- p.Once(ctx) }()
	select {
	case err := <-discoveryDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("approval backlog blocked discovery")
	}
	_, r, _ := store.get(ctx, "change/acme/fresh")
	if !r.Done || r.Ref != "ref" {
		t.Fatal("fresh mirror missing")
	}
}

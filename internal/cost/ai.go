package cost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AI consumes the cozyai meter's cost.Row wire contract. GPU allocations
// replace existing capacity charges; only token rows add a charge.
type AI struct {
	URL, Token string
	Client     *http.Client
	Warn       func(string)
}

func (a *AI) warning(message string) {
	if a.Warn != nil {
		a.Warn(message)
	} else {
		log.Printf("AI cost: %s", message)
	}
}

func (a *AI) fetch(ctx context.Context, path string, query url.Values) ([]Row, error) {
	u, err := url.Parse(a.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || a.Token == "" {
		return nil, fmt.Errorf("AI meter URL and service token are required")
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	cl := http.Client{Timeout: 20 * time.Second}
	if a.Client != nil {
		cl = *a.Client
	}
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := cl.Do(req)
	if err != nil {
		return nil, fmt.Errorf("AI meter unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("AI meter returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if err != nil || len(b) > 16<<20 {
		return nil, fmt.Errorf("AI meter response unavailable or too large")
	}
	var rows []Row
	if json.Unmarshal(b, &rows) != nil || len(rows) > 100000 {
		return nil, fmt.Errorf("invalid AI meter rows")
	}
	return rows, nil
}

func aiWindow(at time.Time) url.Values {
	return url.Values{"from": {at.UTC().Format(time.RFC3339Nano)}, "to": {at.Add(time.Hour).UTC().Format(time.RFC3339Nano)}}
}

// Tokens ignores interval charges already accounted for by AEP. A foreign
// currency is visible as a warning and is never added to the selected rate card.
func (a *AI) Tokens(ctx context.Context, org, tier, currency string, at time.Time) ([]Row, error) {
	q := aiWindow(at)
	q.Set("tenant", "tenant-"+org+"-"+tier)
	q.Set("format", "aep")
	rows, err := a.fetch(ctx, "/v1/usage/report", q)
	if err != nil {
		return nil, err
	}
	out := []Row{}
	seen := map[string]bool{}
	for _, r := range rows {
		if r.Tags["ai.aenix.io/product"] != "tokens" {
			continue
		}
		if r.Organization != org || r.Tier != tier || r.ResourceID == "" || r.Category != "AI" || r.Cost < 0 || math.IsNaN(r.Cost) || math.IsInf(r.Cost, 0) || seen[r.ResourceID] {
			return nil, fmt.Errorf("invalid AI token attribution or cost")
		}
		seen[r.ResourceID] = true
		if r.Currency != currency {
			a.warning(fmt.Sprintf("currency mismatch for %s/%s: meter=%s AEP=%s; token row excluded", org, tier, r.Currency, currency))
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// GPUAllocation identifies the aggregate GPU component of tier app-cluster VMs.
// One request per class avoids attributing the same workload to every VM.
type GPUAllocation struct {
	Row            Row
	Class, Cluster string
	Count          int64
}

func (a *AI) Allocate(ctx context.Context, g GPUAllocation, at time.Time) ([]Row, error) {
	fallback := g.Row
	fallback.Unallocated = true
	fallback.Project = ""
	fallback.Service = ""
	if g.Count <= 0 || g.Class == "" {
		return []Row{fallback}, nil
	}
	q := aiWindow(at)
	for k, v := range map[string]string{"organization": g.Row.Organization, "tier": g.Row.Tier, "cluster": g.Cluster, "gpuClass": g.Class, "resourceId": g.Row.ResourceID, "currency": g.Row.Currency, "rateCard": g.Row.RateCard, "amount": strconv.FormatFloat(g.Row.Cost, 'f', 9, 64), "capacityGPUSeconds": strconv.FormatInt(g.Count*3600, 10)} {
		q.Set(k, v)
	}
	rows, err := a.fetch(ctx, "/v1/usage/allocation", q)
	if err != nil {
		return nil, err
	}
	sum := 0.0
	for i := range rows {
		r := &rows[i]
		if r.Currency != g.Row.Currency {
			a.warning(fmt.Sprintf("currency mismatch for GPU %s: meter=%s AEP=%s; keeping capacity unallocated", g.Row.ResourceID, r.Currency, g.Row.Currency))
			return []Row{fallback}, nil
		}
		if r.Organization != g.Row.Organization || r.Tier != g.Row.Tier || r.ResourceID != g.Row.ResourceID || r.RateCard != g.Row.RateCard || r.Category != "GPU" || r.Tags["ai.aenix.io/allocation"] != "true" || r.Cost < 0 || math.IsNaN(r.Cost) || math.IsInf(r.Cost, 0) {
			return nil, fmt.Errorf("invalid AI GPU allocation attribution")
		}
		sum += r.Cost
		r.Category = "Compute"
	}
	if len(rows) == 0 || math.Abs(sum-g.Row.Cost) > math.Max(1e-8, math.Abs(g.Row.Cost)*1e-9) {
		return nil, fmt.Errorf("AI GPU allocation does not conserve capacity cost")
	}
	// Match the existing float64 ledger total exactly after decimal wire rounding.
	rows[len(rows)-1].Cost += g.Row.Cost - sum
	if rows[len(rows)-1].Cost < 0 {
		return nil, fmt.Errorf("negative AI GPU allocation remainder")
	}
	return rows, nil
}

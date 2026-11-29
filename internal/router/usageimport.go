package router

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/ssaavedra/cpa-fefo-router/internal/pricing"
)

// UsageImport is a batch of past requests from another recorder, such as
// CPA-Manager-Plus. Token fields are CPA's raw usage detail, normalised and
// priced here exactly as live traffic is. Every hour in a batch must be
// complete: an hour already imported is skipped as a whole.
type UsageImport struct {
	Source string        `json:"source"`
	DryRun bool          `json:"dry_run"`
	Events []ImportEvent `json:"events"`
}

// ImportEvent is one successful request. Key is the client's API key as a CPA
// caller scope; an empty key is an anonymous request.
type ImportEvent struct {
	At            int64  `json:"t"`
	Provider      string `json:"p"`
	Model         string `json:"m"`
	Account       string `json:"a"`
	Key           string `json:"k,omitempty"`
	Input         int64  `json:"in,omitempty"`
	Output        int64  `json:"out,omitempty"`
	Reasoning     int64  `json:"rs,omitempty"`
	Cached        int64  `json:"ch,omitempty"`
	CacheRead     int64  `json:"cr,omitempty"`
	CacheCreation int64  `json:"cw,omitempty"`
}

type UsageImportResult struct {
	DryRun bool `json:"dry_run"`
	// Hours newly filled, hours skipped because an import already filled
	// them, and hours skipped because the router recorded them live.
	ImportedHours  int         `json:"imported_hours"`
	DuplicateHours int         `json:"duplicate_hours"`
	LiveHours      int         `json:"live_hours"`
	From           time.Time   `json:"from,omitzero"`
	To             time.Time   `json:"to,omitzero"`
	Totals         UsageTotals `json:"totals"`
	UnknownClients []string    `json:"unknown_clients"`
	UnpricedModels []string    `json:"unpriced_models"`
}

const maxImportEvents = 200_000

// ImportUsage adds past requests to the ledger. Only events before the
// router's first live request count, so imported and live traffic never
// overlap. A dry run prices the whole batch, ignoring that cut-off, and
// changes nothing: compare it with the live report for the same window.
func (r *Router) ImportUsage(raw []byte) (UsageImportResult, error) {
	var in UsageImport
	if err := json.Unmarshal(raw, &in); err != nil {
		return UsageImportResult{}, err
	}
	if len(in.Events) == 0 {
		return UsageImportResult{}, errors.New("no events")
	}
	if len(in.Events) > maxImportEvents {
		return UsageImportResult{}, errors.New("too many events in one batch")
	}
	byHour := map[int64][]ImportEvent{}
	for _, e := range in.Events {
		if e.At <= 0 || strings.TrimSpace(e.Account) == "" {
			return UsageImportResult{}, errors.New("every event needs t (unix ms) and a (account)")
		}
		h := e.At / 3_600_000
		byHour[h] = append(byHour[h], e)
	}
	hours := make([]int64, 0, len(byHour))
	for h := range byHour {
		hours = append(hours, h)
	}
	sort.Slice(hours, func(i, j int) bool { return hours[i] < hours[j] })

	r.mu.Lock()
	defer r.mu.Unlock()
	res := UsageImportResult{DryRun: in.DryRun, UnknownClients: []string{}, UnpricedModels: []string{}}
	unknown, unpriced := map[string]bool{}, map[string]bool{}
	var sum ledgerEntry
	live := r.ledger.liveSince
	for _, h := range hours {
		if !in.DryRun {
			if r.ledger.imported[h] {
				res.DuplicateHours++
				continue
			}
			if !live.IsZero() && h*3600 >= live.Unix() {
				res.LiveHours++
				continue
			}
		}
		added := false
		for _, e := range byHour[h] {
			at := time.UnixMilli(e.At).UTC()
			if !in.DryRun && !live.IsZero() && !at.Before(live) {
				continue
			}
			u := pricing.NormalizeUsage(e.Provider, pluginapi.UsageDetail{
				InputTokens: e.Input, OutputTokens: e.Output, ReasoningTokens: e.Reasoning,
				CachedTokens: e.Cached, CacheReadTokens: e.CacheRead, CacheCreationTokens: e.CacheCreation,
			})
			if u == (pricing.Usage{}) {
				continue
			}
			client := r.importClientLocked(e.Key)
			if strings.HasPrefix(client, "key:") {
				unknown[client] = true
			}
			q := r.prices.Cost(e.Model, u)
			if q.Match == pricing.Unknown {
				unpriced[strings.ToLower(e.Model)] = true
			}
			sum.add(entryOf(u, q))
			if !in.DryRun {
				r.ledger.add(at, e.Provider, e.Model, e.Account, client, u, q)
			}
			added = true
			if res.From.IsZero() || at.Before(res.From) {
				res.From = at
			}
			if at.After(res.To) {
				res.To = at
			}
		}
		if !in.DryRun {
			r.ledger.imported[h] = true
		}
		if added {
			res.ImportedHours++
		}
	}
	res.Totals = totalsOf(sum)
	for k := range unknown {
		res.UnknownClients = append(res.UnknownClients, k)
	}
	for k := range unpriced {
		res.UnpricedModels = append(res.UnpricedModels, k)
	}
	sort.Strings(res.UnknownClients)
	sort.Strings(res.UnpricedModels)
	if !in.DryRun && res.ImportedHours > 0 {
		r.ledger.prune(r.now())
		r.dirty = true
		r.kickSaveLocked()
	}
	return res, nil
}

func (r *Router) importClientLocked(scope string) string {
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope == "" {
		return anonymousClient
	}
	if alias, ok := r.lookupScopeLocked(scope); ok {
		return alias
	}
	return unknownAlias(scope)
}

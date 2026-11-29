package router

import (
	"cmp"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/ssaavedra/cpa-fefo-router/internal/pricing"
)

const (
	ledgerHourly    = 72 * time.Hour
	ledgerRetention = 100 * 24 * time.Hour
	maxUsageDays    = 90
)

type ledgerKey struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Account  string `json:"account"`
	Client   string `json:"client"`
}

// Costs are the high end of the quote, so a model missing from the price table
// is an estimate at its family's high end, never free.
type ledgerEntry struct {
	Requests   int64 `json:"requests"`
	Uncached   int64 `json:"uncached"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`

	CostInput      float64 `json:"cost_input,omitempty"`
	CostCacheRead  float64 `json:"cost_cache_read,omitempty"`
	CostCacheWrite float64 `json:"cost_cache_write,omitempty"`
	CostOutput     float64 `json:"cost_output,omitempty"`
	Savings        float64 `json:"savings,omitempty"`
	WritePremium   float64 `json:"write_premium,omitempty"`

	UnpricedRequests int64 `json:"unpriced_requests,omitempty"`
	UnpricedTokens   int64 `json:"unpriced_tokens,omitempty"`
}

func (e *ledgerEntry) add(o ledgerEntry) {
	e.Requests += o.Requests
	e.Uncached += o.Uncached
	e.CacheRead += o.CacheRead
	e.CacheWrite += o.CacheWrite
	e.Output += o.Output
	e.CostInput += o.CostInput
	e.CostCacheRead += o.CostCacheRead
	e.CostCacheWrite += o.CostCacheWrite
	e.CostOutput += o.CostOutput
	e.Savings += o.Savings
	e.WritePremium += o.WritePremium
	e.UnpricedRequests += o.UnpricedRequests
	e.UnpricedTokens += o.UnpricedTokens
}

func (e ledgerEntry) tokens() int64 { return e.Uncached + e.CacheRead + e.CacheWrite + e.Output }
func (e ledgerEntry) cost() float64 {
	return e.CostInput + e.CostCacheRead + e.CostCacheWrite + e.CostOutput
}

// ledgerCell is one key in one period: an hour (unix hours) or a UTC day
// (unix days).
type ledgerCell struct {
	Period int64 `json:"period"`
	ledgerKey
	ledgerEntry
}

type ledgerCellKey struct {
	period int64
	key    ledgerKey
}

// since is the oldest data, imported or live. liveSince is the first request
// the router saw itself: imports only fill hours before it, so nothing counts
// twice. imported holds the unix hours an import already filled.
type ledger struct {
	hourly    map[ledgerCellKey]*ledgerEntry
	daily     map[ledgerCellKey]*ledgerEntry
	since     time.Time
	liveSince time.Time
	imported  map[int64]bool
}

func newLedger() ledger {
	return ledger{hourly: map[ledgerCellKey]*ledgerEntry{}, daily: map[ledgerCellKey]*ledgerEntry{}, imported: map[int64]bool{}}
}

func accum[K comparable](m map[K]*ledgerEntry, k K, e *ledgerEntry) {
	cur := m[k]
	if cur == nil {
		cur = &ledgerEntry{}
		m[k] = cur
	}
	cur.add(*e)
}

func dayOf(t time.Time) int64 { return t.Unix() / 86400 }

func (l *ledger) record(at time.Time, provider, model, account, client string, u pricing.Usage, q pricing.Quote) {
	if l.add(at, provider, model, account, client, u, q) && l.liveSince.IsZero() {
		l.liveSince = at
	}
}

func entryOf(u pricing.Usage, q pricing.Quote) ledgerEntry {
	e := ledgerEntry{
		Requests: 1, Uncached: u.Uncached, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output,
		CostInput: q.Parts.Input, CostCacheRead: q.Parts.CacheRead, CostCacheWrite: q.Parts.CacheWrite, CostOutput: q.Parts.Output,
		Savings: q.Savings, WritePremium: q.WritePremium,
	}
	if q.Match == pricing.Unknown {
		e.UnpricedRequests, e.UnpricedTokens = 1, e.tokens()
	}
	return e
}

func (l *ledger) add(at time.Time, provider, model, account, client string, u pricing.Usage, q pricing.Quote) bool {
	if u == (pricing.Usage{}) {
		return false
	}
	k := ledgerKey{
		Provider: strings.ToLower(strings.TrimSpace(provider)),
		Model:    strings.ToLower(strings.TrimSpace(model)),
		Account:  account, Client: client,
	}
	if k.Model == "" {
		k.Model = "(unknown)"
	}
	e := entryOf(u, q)
	accum(l.hourly, ledgerCellKey{period: hourOf(at), key: k}, &e)
	if l.since.IsZero() || at.Before(l.since) {
		l.since = at
	}
	return true
}

// Hours past ledgerHourly fold into UTC days: totals survive while the hourly
// detail, the bulk of the state file, goes.
func (l *ledger) prune(now time.Time) {
	cutHour := hourOf(now.Add(-ledgerHourly))
	for ck, e := range l.hourly {
		if ck.period >= cutHour {
			continue
		}
		dk := ledgerCellKey{period: ck.period / 24, key: ck.key}
		accum(l.daily, dk, e)
		delete(l.hourly, ck)
	}
	cutDay := dayOf(now.Add(-ledgerRetention))
	for ck := range l.daily {
		if ck.period < cutDay {
			delete(l.daily, ck)
		}
	}
	for h := range l.imported {
		if h/24 < cutDay {
			delete(l.imported, h)
		}
	}
}

type ledgerState struct {
	Since         time.Time    `json:"since,omitzero"`
	LiveSince     time.Time    `json:"live_since,omitzero"`
	ImportedHours []int64      `json:"imported_hours,omitempty"`
	Hourly        []ledgerCell `json:"hourly,omitempty"`
	Daily         []ledgerCell `json:"daily,omitempty"`
}

func (l *ledger) state() *ledgerState {
	if len(l.hourly)+len(l.daily) == 0 {
		return nil
	}
	cells := func(m map[ledgerCellKey]*ledgerEntry) []ledgerCell {
		out := make([]ledgerCell, 0, len(m))
		for ck, e := range m {
			out = append(out, ledgerCell{Period: ck.period, ledgerKey: ck.key, ledgerEntry: *e})
		}
		return out
	}
	hours := make([]int64, 0, len(l.imported))
	for h := range l.imported {
		hours = append(hours, h)
	}
	return &ledgerState{Since: l.since, LiveSince: l.liveSince, ImportedHours: hours, Hourly: cells(l.hourly), Daily: cells(l.daily)}
}

func (l *ledger) load(s *ledgerState) {
	if s == nil {
		return
	}
	put := func(dst map[ledgerCellKey]*ledgerEntry, cells []ledgerCell) {
		for _, c := range cells {
			accum(dst, ledgerCellKey{period: c.Period, key: c.ledgerKey}, &c.ledgerEntry)
		}
	}
	put(l.hourly, s.Hourly)
	put(l.daily, s.Daily)
	earliest := func(cur *time.Time, t time.Time) {
		if !t.IsZero() && (cur.IsZero() || t.Before(*cur)) {
			*cur = t
		}
	}
	earliest(&l.since, s.Since)
	// State saved before imports existed recorded only live traffic.
	earliest(&l.liveSince, cmp.Or(s.LiveSince, s.Since))
	for _, h := range s.ImportedHours {
		l.imported[h] = true
	}
}

type UsageTotals struct {
	Requests          int64   `json:"requests"`
	UncachedTokens    int64   `json:"uncached_tokens"`
	CacheReadTokens   int64   `json:"cache_read_tokens"`
	CacheWriteTokens  int64   `json:"cache_write_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	TotalTokens       int64   `json:"total_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	CostInputUSD      float64 `json:"cost_input_usd"`
	CostCacheReadUSD  float64 `json:"cost_cache_read_usd"`
	CostCacheWriteUSD float64 `json:"cost_cache_write_usd"`
	CostOutputUSD     float64 `json:"cost_output_usd"`
	// CacheSavingsUSD is what cache reads saved against uncached input;
	// CacheWritePremiumUSD what cache writes cost beyond it.
	CacheSavingsUSD      float64 `json:"cache_savings_usd"`
	CacheWritePremiumUSD float64 `json:"cache_write_premium_usd"`
	UnpricedRequests     int64   `json:"unpriced_requests"`
	UnpricedTokens       int64   `json:"unpriced_tokens"`
}

func totalsOf(e ledgerEntry) UsageTotals {
	return UsageTotals{
		Requests: e.Requests, UncachedTokens: e.Uncached, CacheReadTokens: e.CacheRead,
		CacheWriteTokens: e.CacheWrite, OutputTokens: e.Output, TotalTokens: e.tokens(),
		CostUSD: e.cost(), CostInputUSD: e.CostInput, CostCacheReadUSD: e.CostCacheRead,
		CostCacheWriteUSD: e.CostCacheWrite, CostOutputUSD: e.CostOutput,
		CacheSavingsUSD: e.Savings, CacheWritePremiumUSD: e.WritePremium,
		UnpricedRequests: e.UnpricedRequests, UnpricedTokens: e.UnpricedTokens,
	}
}

type UsageSlice struct {
	CostUSD float64 `json:"cost_usd"`
	Tokens  int64   `json:"tokens"`
}

type UsagePoint struct {
	Start time.Time `json:"start"`
	UsageTotals
	ByModel map[string]UsageSlice `json:"by_model,omitempty"`
}

type UsageRow struct {
	// Key is what a filter takes: the model id, account ID, client alias or provider.
	Key      string `json:"key"`
	Name     string `json:"name"`
	Provider string `json:"provider,omitempty"`
	UsageTotals
	CostShare  float64 `json:"cost_share"`
	TokenShare float64 `json:"token_share"`
}

// UsageOptions are the filter choices: everything seen in the window, whatever the filters say.
type UsageOptions struct {
	Providers []string      `json:"providers"`
	Models    []UsageChoice `json:"models"`
	Accounts  []UsageChoice `json:"accounts"`
	Clients   []UsageChoice `json:"clients"`
}

type UsageChoice struct {
	Key      string  `json:"key"`
	Name     string  `json:"name"`
	Provider string  `json:"provider,omitempty"`
	CostUSD  float64 `json:"cost_usd,omitempty"`
	Tokens   int64   `json:"tokens,omitempty"`
}

type UsageReport struct {
	Now time.Time `json:"now"`
	// Days is the window; 1 is the last 24 hours by hour, the rest are UTC days.
	Days       int       `json:"days"`
	Resolution string    `json:"resolution"`
	Since      time.Time `json:"since"`
	Until      time.Time `json:"until"`
	TimeZone   string    `json:"time_zone"`
	// RecordingSince is when the ledger saw its first request: nothing earlier is known.
	RecordingSince time.Time `json:"recording_since,omitzero"`
	// LiveSince is the router's first live request; anything earlier was imported.
	LiveSince time.Time    `json:"live_since,omitzero"`
	Totals    UsageTotals  `json:"totals"`
	Series    []UsagePoint `json:"series"`
	Models    []UsageRow   `json:"models"`
	Providers []UsageRow   `json:"providers"`
	Accounts  []UsageRow   `json:"accounts"`
	Clients   []UsageRow   `json:"clients"`
	Options   UsageOptions `json:"options"`
	// PriceSource tells where the rates came from ("models.dev", "embedded").
	PriceSource string `json:"price_source,omitempty"`
}

type UsageQuery struct {
	Days                                 int
	Providers, Models, Accounts, Clients map[string]bool
}

func ParseUsageQuery(v url.Values) UsageQuery {
	q := UsageQuery{Days: 30}
	switch v.Get("days") {
	case "1":
		q.Days = 1
	case "7":
		q.Days = 7
	case "30":
		q.Days = 30
	case "90":
		q.Days = maxUsageDays
	}
	set := func(name string) map[string]bool {
		var out map[string]bool
		for _, raw := range v[name] {
			for _, s := range strings.Split(raw, ",") {
				if s = strings.TrimSpace(s); s != "" {
					if out == nil {
						out = map[string]bool{}
					}
					out[s] = true
				}
			}
		}
		return out
	}
	q.Providers, q.Models, q.Accounts, q.Clients = set("provider"), set("model"), set("account"), set("client")
	return q
}

func admits(set map[string]bool, v string) bool { return len(set) == 0 || set[v] }

func (r *Router) Usage(q UsageQuery) UsageReport {
	now := r.now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	if q.Days <= 0 {
		q.Days = 30
	}
	// Every list is non-nil so the page gets [] and never null.
	rep := UsageReport{
		Now: now, Days: q.Days, TimeZone: "UTC", RecordingSince: r.ledger.since, LiveSince: r.ledger.liveSince, PriceSource: r.prices.Source,
		Series: []UsagePoint{}, Models: []UsageRow{}, Providers: []UsageRow{}, Accounts: []UsageRow{}, Clients: []UsageRow{},
		Options: UsageOptions{Providers: []string{}, Models: []UsageChoice{}, Accounts: []UsageChoice{}, Clients: []UsageChoice{}},
	}

	hourly := q.Days == 1
	var first, last int64
	var step time.Duration
	if hourly {
		rep.Resolution, step = "hour", time.Hour
		last = hourOf(now)
		first = last - 23
		rep.Since, rep.Until = time.Unix(first*3600, 0).UTC(), time.Unix((last+1)*3600, 0).UTC()
	} else {
		rep.Resolution, step = "day", 24*time.Hour
		last = dayOf(now)
		first = last - int64(q.Days) + 1
		rep.Since, rep.Until = time.Unix(first*86400, 0).UTC(), time.Unix((last+1)*86400, 0).UTC()
	}
	period := func(h int64) int64 {
		if hourly {
			return h
		}
		return h / 24
	}

	type bucket struct {
		total   ledgerEntry
		byModel map[string]*ledgerEntry
	}
	points := map[int64]*bucket{}
	byModel := map[[2]string]*ledgerEntry{}
	byProvider := map[string]*ledgerEntry{}
	byAccount := map[[2]string]*ledgerEntry{}
	byClient := map[string]*ledgerEntry{}
	var all ledgerEntry
	opts := struct {
		providers map[string]bool
		models    map[[2]string]*ledgerEntry
		accounts  map[[2]string]bool
		clients   map[string]bool
	}{map[string]bool{}, map[[2]string]*ledgerEntry{}, map[[2]string]bool{}, map[string]bool{}}
	visit := func(p int64, k ledgerKey, e *ledgerEntry) {
		if p < first || p > last {
			return
		}
		opts.providers[k.Provider] = true
		accum(opts.models, [2]string{k.Provider, k.Model}, e)
		opts.accounts[[2]string{k.Account, k.Provider}] = true
		opts.clients[k.Client] = true
		if !admits(q.Providers, k.Provider) || !admits(q.Models, k.Model) ||
			!admits(q.Accounts, k.Account) || !admits(q.Clients, k.Client) {
			return
		}
		b := points[p]
		if b == nil {
			b = &bucket{byModel: map[string]*ledgerEntry{}}
			points[p] = b
		}
		b.total.add(*e)
		accum(b.byModel, k.Model, e)
		all.add(*e)
		accum(byModel, [2]string{k.Provider, k.Model}, e)
		accum(byProvider, k.Provider, e)
		accum(byAccount, [2]string{k.Account, k.Provider}, e)
		accum(byClient, k.Client, e)
	}
	// Hours fold into days once they are older than ledgerHourly, so the
	// daily cells lie outside a 24-hour window.
	if !hourly {
		for ck, e := range r.ledger.daily {
			visit(ck.period, ck.key, e)
		}
	}
	for ck, e := range r.ledger.hourly {
		visit(period(ck.period), ck.key, e)
	}

	rep.Totals = totalsOf(all)
	for p := first; p <= last; p++ {
		pt := UsagePoint{Start: time.Unix(p*int64(step/time.Second), 0).UTC()}
		if b := points[p]; b != nil {
			pt.UsageTotals = totalsOf(b.total)
			pt.ByModel = map[string]UsageSlice{}
			for m, e := range b.byModel {
				pt.ByModel[m] = UsageSlice{CostUSD: e.cost(), Tokens: e.tokens()}
			}
		}
		rep.Series = append(rep.Series, pt)
	}

	share := func(row *UsageRow) {
		if rep.Totals.CostUSD > 0 {
			row.CostShare = row.CostUSD / rep.Totals.CostUSD
		}
		if rep.Totals.TotalTokens > 0 {
			row.TokenShare = float64(row.TotalTokens) / float64(rep.Totals.TotalTokens)
		}
	}
	accountName := func(id string) string {
		if st := r.accounts[id]; st != nil {
			return st.Info.display()
		}
		return id
	}
	for k, e := range byModel {
		row := UsageRow{Key: k[1], Name: k[1], Provider: k[0], UsageTotals: totalsOf(*e)}
		share(&row)
		rep.Models = append(rep.Models, row)
	}
	for k, e := range byProvider {
		row := UsageRow{Key: k, Name: k, Provider: k, UsageTotals: totalsOf(*e)}
		share(&row)
		rep.Providers = append(rep.Providers, row)
	}
	for k, e := range byAccount {
		row := UsageRow{Key: k[0], Name: accountName(k[0]), Provider: k[1], UsageTotals: totalsOf(*e)}
		share(&row)
		rep.Accounts = append(rep.Accounts, row)
	}
	for k, e := range byClient {
		row := UsageRow{Key: k, Name: k, UsageTotals: totalsOf(*e)}
		share(&row)
		rep.Clients = append(rep.Clients, row)
	}
	for _, rows := range [][]UsageRow{rep.Models, rep.Providers, rep.Accounts, rep.Clients} {
		sort.Slice(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if a.CostUSD != b.CostUSD {
				return a.CostUSD > b.CostUSD
			}
			if a.TotalTokens != b.TotalTokens {
				return a.TotalTokens > b.TotalTokens
			}
			return a.Key < b.Key
		})
	}

	rep.Options.Providers = sortedKeys(opts.providers)
	for k, e := range opts.models {
		rep.Options.Models = append(rep.Options.Models, UsageChoice{Key: k[1], Name: k[1], Provider: k[0], CostUSD: e.cost(), Tokens: e.tokens()})
	}
	for k := range opts.accounts {
		rep.Options.Accounts = append(rep.Options.Accounts, UsageChoice{Key: k[0], Name: accountName(k[0]), Provider: k[1]})
	}
	for k := range opts.clients {
		rep.Options.Clients = append(rep.Options.Clients, UsageChoice{Key: k, Name: k})
	}
	for _, cs := range [][]UsageChoice{rep.Options.Accounts, rep.Options.Clients} {
		sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
	}
	// Models come biggest first, and ignore the filters: the page colours a
	// model by its place here, so a filter never repaints the others.
	ms := rep.Options.Models
	sort.Slice(ms, func(i, j int) bool {
		if ms[i].CostUSD != ms[j].CostUSD {
			return ms[i].CostUSD > ms[j].CostUSD
		}
		if ms[i].Tokens != ms[j].Tokens {
			return ms[i].Tokens > ms[j].Tokens
		}
		return ms[i].Key < ms[j].Key
	})
	return rep
}

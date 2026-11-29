package router

import (
	"bytes"
	"encoding/json"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const opus = "claude-opus-4-5" // $5 in, $25 out, $0.50 cache read, $6.25 cache write per 1M

func (h *harness) usage(query string) UsageReport {
	h.t.Helper()
	v, err := url.ParseQuery(query)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.r.Usage(ParseUsageQuery(v))
}

func (h *harness) serve(client, account, model string, d pluginapi.UsageDetail) {
	h.r.ObserveUsage(pluginapi.UsageRecord{Provider: "claude", AuthID: account, APIKey: keys[client], Model: model, Detail: d})
}

func TestLedgerSeparatesTokenTypesAndPricesThem(t *testing.T) {
	h := newHarness(t, "")
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1000, OutputTokens: 500, CacheReadTokens: 10000, CacheCreationTokens: 2000})
	rep := h.usage("days=7")
	tt := rep.Totals
	if tt.Requests != 1 || tt.UncachedTokens != 1000 || tt.CacheReadTokens != 10000 || tt.CacheWriteTokens != 2000 || tt.OutputTokens != 500 || tt.TotalTokens != 13500 {
		t.Fatalf("tokens: %+v", tt)
	}
	want := (1000*5 + 500*25 + 10000*0.5 + 2000*6.25) / 1e6
	if !closeTo(tt.CostUSD, want, 1e-9) {
		t.Fatalf("cost %v, want %v", tt.CostUSD, want)
	}
	if !closeTo(tt.CostCacheReadUSD, 10000*0.5/1e6, 1e-9) || !closeTo(tt.CostCacheWriteUSD, 2000*6.25/1e6, 1e-9) {
		t.Fatalf("cost by type: %+v", tt)
	}
	if !closeTo(tt.CacheSavingsUSD, 10000*4.5/1e6, 1e-9) || !closeTo(tt.CacheWritePremiumUSD, 2000*1.25/1e6, 1e-9) {
		t.Fatalf("cache effect: savings %v premium %v", tt.CacheSavingsUSD, tt.CacheWritePremiumUSD)
	}
	if tt.UnpricedRequests != 0 {
		t.Fatalf("known model counted unpriced: %+v", tt)
	}
	if len(rep.Series) != 7 || rep.Series[6].Requests != 1 || rep.Resolution != "day" {
		t.Fatalf("series: %d points, last %+v", len(rep.Series), rep.Series[6])
	}
	if len(rep.Models) != 1 || rep.Models[0].Key != opus || rep.Models[0].CostShare != 1 {
		t.Fatalf("models: %+v", rep.Models)
	}
	if rep.RecordingSince.IsZero() {
		t.Fatal("no recording start")
	}
}

func TestLedgerFiltersAndKeepsOptionsUnfiltered(t *testing.T) {
	h := newHarness(t, "")
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1_000_000})
	h.serve("connect", acctP, "claude-haiku-4-5", pluginapi.UsageDetail{InputTokens: 1_000_000})
	// A model missing from the price table is an estimate, never free.
	h.serve("pni", acctI, "claude-nova-9", pluginapi.UsageDetail{InputTokens: 1_000_000})

	all := h.usage("days=30")
	if all.Totals.Requests != 3 || all.Totals.UnpricedRequests != 1 || all.Totals.CostUSD <= 6 {
		t.Fatalf("all: %+v", all.Totals)
	}
	rep := h.usage("days=30&model=" + opus)
	if rep.Totals.Requests != 1 || !closeTo(rep.Totals.CostUSD, 5, 1e-9) {
		t.Fatalf("model filter: %+v", rep.Totals)
	}
	if len(rep.Options.Models) != 3 || rep.Options.Models[0].Key != "claude-nova-9" && rep.Options.Models[0].Key != opus {
		t.Fatalf("options must ignore filters and rank by cost: %+v", rep.Options.Models)
	}
	if n := h.usage("client=connect").Totals.Requests; n != 1 {
		t.Fatalf("client filter: %d", n)
	}
	if n := h.usage("account=" + acctD + "," + acctP).Totals.Requests; n != 2 {
		t.Fatalf("comma-separated account filter: %d", n)
	}
	if n := h.usage("provider=codex").Totals.Requests; n != 0 {
		t.Fatalf("provider filter: %d", n)
	}
	if len(h.usage("provider=codex").Series) != 30 {
		t.Fatal("an empty window still has its series")
	}
}

func TestLedgerIgnoresFailuresAndEmptyUsage(t *testing.T) {
	h := newHarness(t, "")
	h.r.ObserveUsage(pluginapi.UsageRecord{Provider: "claude", AuthID: acctD, APIKey: keys["pni"], Model: opus, Failed: true, Detail: pluginapi.UsageDetail{InputTokens: 100}})
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{})
	if n := h.usage("").Totals.Requests; n != 0 {
		t.Fatalf("recorded %d requests", n)
	}
}

func TestLedgerHourlyWindowAndRollup(t *testing.T) {
	h := newHarness(t, "")
	start := h.now
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1_000_000})
	h.advance(5 * time.Hour)
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1_000_000})

	rep := h.usage("days=1")
	if rep.Resolution != "hour" || len(rep.Series) != 24 || rep.Totals.Requests != 2 {
		t.Fatalf("hourly: %s %d points %+v", rep.Resolution, len(rep.Series), rep.Totals)
	}
	if got := rep.Series[23].Start; got != h.now.Truncate(time.Hour) {
		t.Fatalf("last hour starts %v, now %v", got, h.now)
	}

	// Past the hourly horizon the hours fold into UTC days without losing anything.
	h.advance(5 * 24 * time.Hour)
	h.r.mu.Lock()
	h.r.ledger.prune(h.now)
	hourly, daily := len(h.r.ledger.hourly), len(h.r.ledger.daily)
	h.r.mu.Unlock()
	if hourly != 0 || daily == 0 {
		t.Fatalf("after rollup: %d hourly, %d daily cells", hourly, daily)
	}
	rep = h.usage("days=30")
	if rep.Totals.Requests != 2 || !closeTo(rep.Totals.CostUSD, 10, 1e-9) {
		t.Fatalf("totals after rollup: %+v", rep.Totals)
	}
	if day := rep.Series[len(rep.Series)-1-5]; day.Start.Before(start.Truncate(24*time.Hour)) || day.Requests != 2 {
		t.Fatalf("day of the traffic: %+v", day)
	}

	h.advance(ledgerRetention + 24*time.Hour)
	h.r.mu.Lock()
	h.r.ledger.prune(h.now)
	left := len(h.r.ledger.daily)
	h.r.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d daily cells kept past retention", left)
	}
}

func TestLedgerSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, "state_file: "+path)
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1000, CacheReadTokens: 5000})
	h.advance(80 * time.Hour)
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1000})
	h.r.mu.Lock()
	h.r.ledger.prune(h.now)
	h.r.mu.Unlock()
	h.r.saveState()

	h2 := newHarness(t, "state_file: "+path)
	h2.now = h.now
	rep := h2.usage("days=30")
	if rep.Totals.Requests != 2 || rep.Totals.CacheReadTokens != 5000 || rep.Totals.UncachedTokens != 2000 {
		t.Fatalf("after restart: %+v", rep.Totals)
	}
	if !rep.RecordingSince.Equal(h.usage("").RecordingSince) {
		t.Fatalf("recording start %v changed", rep.RecordingSince)
	}
}

func TestUsageReportHasNoNulls(t *testing.T) {
	h := newHarness(t, "")
	raw, err := json.Marshal(h.usage("days=7"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("null")) {
		t.Fatalf("an empty report has null lists: %s", raw)
	}
}

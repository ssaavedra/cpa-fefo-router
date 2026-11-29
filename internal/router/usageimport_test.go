package router

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func (h *harness) importUsage(dry bool, events ...ImportEvent) UsageImportResult {
	h.t.Helper()
	raw, _ := json.Marshal(UsageImport{Source: "test", DryRun: dry, Events: events})
	res, err := h.r.ImportUsage(raw)
	if err != nil {
		h.t.Fatal(err)
	}
	return res
}

func TestImportFillsOnlyHoursBeforeLiveTraffic(t *testing.T) {
	h := newHarness(t, "")
	detail := pluginapi.UsageDetail{InputTokens: 1000, OutputTokens: 400, ReasoningTokens: 100, CacheReadTokens: 10000, CacheCreationTokens: 2000}
	h.serve("pni", acctD, opus, detail)
	live := h.usage("days=7").Totals

	past := h.now.Add(-30 * time.Hour).UnixMilli()
	ev := ImportEvent{At: past, Provider: "claude", Model: opus, Account: acctD, Key: callerScope(keys["pni"]),
		Input: 1000, Output: 400, Reasoning: 100, CacheRead: 10000, CacheCreation: 2000}
	stranger := ev
	stranger.Key = callerScope("sk-stranger")
	after := ev
	after.At = h.now.Add(time.Minute).UnixMilli()

	res := h.importUsage(false, ev, stranger, after)
	if res.ImportedHours != 1 || res.LiveHours != 1 || res.Totals.Requests != 2 {
		t.Fatalf("result: %+v", res)
	}
	if len(res.UnknownClients) != 1 || res.UnknownClients[0] != unknownAlias(stranger.Key) {
		t.Fatalf("unknown clients: %v", res.UnknownClients)
	}
	if !closeTo(res.Totals.CostUSD, 2*live.CostUSD, 1e-9) || res.Totals.OutputTokens != 2*live.OutputTokens {
		t.Fatalf("an imported request must price as the same live one: %+v vs %+v", res.Totals, live)
	}

	rep := h.usage("days=7")
	if rep.Totals.Requests != 3 || !rep.LiveSince.Equal(h.now) || !rep.RecordingSince.Equal(time.UnixMilli(past)) {
		t.Fatalf("after import: %d requests, live %v, since %v", rep.Totals.Requests, rep.LiveSince, rep.RecordingSince)
	}
	if n := h.usage("days=7&client=pni").Totals.Requests; n != 2 {
		t.Fatalf("imported key did not map to its client: %d", n)
	}

	again := h.importUsage(false, ev)
	if again.DuplicateHours != 1 || again.ImportedHours != 0 || h.usage("days=7").Totals.Requests != 3 {
		t.Fatalf("second import of the same hour: %+v", again)
	}
}

func TestImportDryRunChangesNothing(t *testing.T) {
	h := newHarness(t, "")
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1000})
	ev := ImportEvent{At: h.now.Add(time.Minute).UnixMilli(), Provider: "claude", Model: opus, Account: acctD, Input: 1000}
	res := h.importUsage(true, ev)
	if !res.DryRun || res.Totals.Requests != 1 || !closeTo(res.Totals.CostUSD, 0.005, 1e-12) {
		t.Fatalf("dry run prices live hours too: %+v", res)
	}
	if n := h.usage("days=7").Totals.Requests; n != 1 {
		t.Fatalf("dry run recorded %d requests", n)
	}
	if real := h.importUsage(false, ev); real.LiveHours != 1 || real.Totals.Requests != 0 {
		t.Fatalf("a dry run must not mark hours imported: %+v", real)
	}
}

func TestImportedHoursSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, "state_file: "+path)
	h.serve("pni", acctD, opus, pluginapi.UsageDetail{InputTokens: 1000})
	ev := ImportEvent{At: h.now.Add(-5 * time.Hour).UnixMilli(), Provider: "claude", Model: opus, Account: acctD, Input: 1000}
	h.importUsage(false, ev)
	h.r.saveState()

	h2 := newHarness(t, "state_file: "+path)
	h2.now = h.now
	if res := h2.importUsage(false, ev); res.DuplicateHours != 1 {
		t.Fatalf("re-import after restart: %+v", res)
	}
	if rep := h2.usage("days=7"); rep.Totals.Requests != 2 || !rep.LiveSince.Equal(h.now) {
		t.Fatalf("after restart: %+v live %v", rep.Totals, rep.LiveSince)
	}
}

func TestStateBeforeImportsKeepsItsLiveStart(t *testing.T) {
	start := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
	l := newLedger()
	l.load(&ledgerState{Since: start, Hourly: []ledgerCell{{Period: hourOf(start), ledgerEntry: ledgerEntry{Requests: 1}}}})
	if !l.liveSince.Equal(start) {
		t.Fatalf("live start %v", l.liveSince)
	}
}

func TestImportRejectsBadBatches(t *testing.T) {
	h := newHarness(t, "")
	for _, body := range []string{`{`, `{"events":[]}`, `{"events":[{"t":0,"a":"x"}]}`, `{"events":[{"t":1}]}`} {
		if _, err := h.r.ImportUsage([]byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestUsageKicksAnEarlySave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	h := newHarness(t, "state_file: "+path)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { defer close(done); h.r.saveLoop(stop) }()
	defer func() { close(stop); <-done }()

	for range saveSoonRequests - 1 {
		h.serve("pni", acctD, "claude-haiku-4-5", pluginapi.UsageDetail{InputTokens: 10})
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("saved before the threshold")
	}
	h.serve("pni", acctD, "claude-haiku-4-5", pluginapi.UsageDetail{InputTokens: 10})
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			h.r.mu.Lock()
			n := h.r.unsavedRequests
			h.r.mu.Unlock()
			if n != 0 {
				t.Fatalf("%d requests still counted unsaved", n)
			}
			return
		}
	}
	t.Fatal("no save after the threshold")
}

package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// limitedHarness serves account d from *answer and polls every 5m.
func limitedHarness(t *testing.T) (h *harness, host *fakeHost, answer *pluginapi.HTTPResponse, polls func() int) {
	h, host, _ = pollingHarness(t, "pricing: {sync: false}\nusage_poll_interval: 5m", map[string]string{})
	answer = &pluginapi.HTTPResponse{StatusCode: 429}
	host.routes[claudeUsageURL] = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if req.Headers.Get("Authorization") == "Bearer "+token("d") {
			return *answer, nil
		}
		return pluginapi.HTTPResponse{StatusCode: 404}, nil
	}
	polls = func() int {
		n := 0
		for _, r := range host.sent(claudeUsageURL) {
			if r.Headers.Get("Authorization") == "Bearer "+token("d") {
				n++
			}
		}
		return n
	}
	return
}

// expectNextPoll requires no poll one minute before gap has passed and one at gap.
func expectNextPoll(t *testing.T, h *harness, polls func() int, gap time.Duration) {
	t.Helper()
	before := polls()
	h.advance(gap - time.Minute)
	h.refresh()
	if n := polls(); n != before {
		t.Fatalf("polled again %s after the last poll, want the next poll at %s", gap-time.Minute, gap)
	}
	h.advance(time.Minute)
	h.refresh()
	if n := polls(); n != before+1 {
		t.Fatalf("not polled %s after the last poll (%d polls, want %d)", gap, n, before+1)
	}
}

func TestRetryAfterSecondsDelaysTheNextUsagePoll(t *testing.T) {
	h, _, answer, polls := limitedHarness(t)
	answer.Headers = http.Header{"Retry-After": {"600"}}
	h.refresh()
	h.advance(5 * time.Minute)
	h.refresh()
	if n := polls(); n != 1 {
		t.Fatalf("polled at +5m despite Retry-After: 600 (%d polls)", n)
	}
	h.advance(5 * time.Minute)
	h.refresh()
	if n := polls(); n != 2 {
		t.Fatalf("not polled at +10m (%d polls)", n)
	}
}

func TestRetryAfterHTTPDateDelaysTheNextUsagePoll(t *testing.T) {
	h, _, answer, polls := limitedHarness(t)
	answer.Headers = http.Header{"Retry-After": {h.now.Add(20 * time.Minute).UTC().Format(http.TimeFormat)}}
	h.refresh()
	expectNextPoll(t, h, polls, 20*time.Minute)
}

func TestRateLimitWithoutRetryAfterBacksOffUntilTheCapAndResetsOnSuccess(t *testing.T) {
	h, _, answer, polls := limitedHarness(t)
	h.refresh()
	for _, gap := range []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
		expectNextPoll(t, h, polls, gap)
	}
	*answer = pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(fixture(t, "claude_usage_ultra_extra.json"))}
	expectNextPoll(t, h, polls, time.Hour)
	expectNextPoll(t, h, polls, 5*time.Minute)
	*answer = pluginapi.HTTPResponse{StatusCode: 429}
	expectNextPoll(t, h, polls, 5*time.Minute)
	expectNextPoll(t, h, polls, 10*time.Minute)
}

func TestRetryAfterIsCappedAtSixHours(t *testing.T) {
	h, _, answer, polls := limitedHarness(t)
	answer.Headers = http.Header{"Retry-After": {"108000"}}
	h.refresh()
	expectNextPoll(t, h, polls, 6*time.Hour)
}

func TestRateLimitLogCarriesOnlyTheDiagnosticHeaders(t *testing.T) {
	h, _, answer, _ := limitedHarness(t)
	answer.Headers = http.Header{
		"Retry-After":                           {"60"},
		"Request-Id":                            {"req_123"},
		"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
		"X-Ratelimit-Limit":                     {"5"},
		"Ratelimit-Remaining":                   {"0"},
		"Content-Type":                          {"application/json"},
		"Set-Cookie":                            {"session=hunter2"},
		"Authorization":                         {"Bearer " + token("d")},
		"Anthropic-Organization-Id":             {"org-1"},
		"Cf-Ray":                                {"abc"},
	}
	var got []map[string]any
	var raw, msgs []string
	h.r.log = func(level, msg string, fields map[string]any) {
		b, _ := json.Marshal(fields)
		raw = append(raw, level+" "+msg+" "+string(b))
		if _, ok := fields["status"]; ok {
			msgs = append(msgs, msg)
			if level != "warn" {
				t.Errorf("rate limit logged at %s", level)
			}
			got = append(got, fields)
		}
	}
	h.refresh()
	h.advance(10 * time.Minute)
	h.refresh()
	if len(got) != 2 {
		t.Fatalf("%d rate-limit diagnostics, want one per response:\n%s", len(got), strings.Join(raw, "\n"))
	}
	f := got[0]
	want := map[string]string{
		"Retry-After":                           "60",
		"Request-Id":                            "req_123",
		"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
		"X-Ratelimit-Limit":                     "5",
		"Ratelimit-Remaining":                   "0",
	}
	if !reflect.DeepEqual(f["headers"], want) {
		t.Fatalf("headers = %v, want %v", f["headers"], want)
	}
	if fmt.Sprint(f["status"]) != "429" || f["retry_after"] != "1m0s" || f["account"] != "d@example.com" {
		t.Fatalf("fields %v", f)
	}
	// The host prints only the message, so it must carry the diagnostics.
	for _, part := range []string{`account=d@example.com`, `status=429`, `retry_after="1m0s"`,
		`Retry-After="60"`, `Request-Id="req_123"`, `Anthropic-Ratelimit-Unified-5h-Status="rejected"`} {
		if !strings.Contains(msgs[0], part) {
			t.Errorf("message %q lacks %s", msgs[0], part)
		}
	}
	all := strings.Join(raw, "\n")
	for _, secret := range []string{token("d"), "hunter2", "org-1"} {
		if strings.Contains(all, secret) {
			t.Fatalf("log leaks %q:\n%s", secret, all)
		}
	}
}

func TestStatusShowsWhenTheRateLimitedPollRetries(t *testing.T) {
	h, _, answer, _ := limitedHarness(t)
	answer.Headers = http.Header{"Retry-After": {"600"}}
	h.refresh()
	usageJSON := func() map[string]any {
		raw, _ := json.Marshal(h.account("d@example.com").Usage)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return m
	}
	if got, want := usageJSON()["retry_at"], h.now.Add(10*time.Minute).Format(time.RFC3339Nano); got != want {
		t.Fatalf("retry_at = %v, want %s", got, want)
	}

	*answer = pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(fixture(t, "claude_usage_ultra_extra.json"))}
	h.advance(10 * time.Minute)
	h.refresh()
	if got, ok := usageJSON()["retry_at"]; ok {
		t.Fatalf("retry_at %v left after a successful poll", got)
	}
}

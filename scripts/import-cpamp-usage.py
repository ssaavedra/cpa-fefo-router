#!/usr/bin/env python3
"""Import CPA-Manager-Plus request history into the fefo-router usage ledger.

Runs on the CPA host. Reads CPAMP's usage.sqlite read-only, maps each request's
client key hash (CPAMP stores plain sha256 of the key) to the CPA caller scope
the router's config uses, and POSTs whole UTC hours to
/v0/management/fefo/usage. The router prices the requests itself and keeps
only hours before its first live request, so running this twice adds nothing.

--verify prices the complete hours the router recorded live, as a dry run, and
compares them hour by hour with the router's own numbers.

Never prints keys: the management key is read from a file and sent as a header.
"""

import argparse
import hashlib
import json
import re
import sqlite3
import sys
import urllib.request
from datetime import datetime, timezone

HOUR_MS = 3_600_000


def caller_scopes(config_path):
    text = open(config_path, encoding="utf-8").read()
    m = re.search(r"^\s*api-keys:\s*\[(.*?)\]", text, re.M | re.S)
    if m:
        keys = [k.strip().strip("\"'") for k in m.group(1).split(",")]
    else:
        m = re.search(r"^api-keys:\s*\n((?:\s+-\s*.*\n)+)", text, re.M)
        keys = re.findall(r"-\s*[\"']?([^\"'\s]+)", m.group(1)) if m else []
    out = {}
    for k in filter(None, keys):
        plain = hashlib.sha256(k.encode()).hexdigest()
        out[plain] = hashlib.sha256(b"cli-proxy-api:caller-scope:v1\x00" + k.encode()).hexdigest()
    return out


def events(db_path, scopes, start_ms, end_ms):
    con = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    rows = con.execute(
        """select timestamp_ms, coalesce(provider, ''),
                  coalesce(nullif(response_model, ''), model), coalesce(auth_file_snapshot, ''),
                  coalesce(api_key_hash, ''), input_tokens, output_tokens, reasoning_tokens,
                  cached_tokens, cache_read_tokens, cache_creation_tokens
           from usage_events
           where failed = 0 and timestamp_ms >= ? and timestamp_ms < ?
           order by timestamp_ms""",
        (start_ms, end_ms),
    )
    skipped = 0
    for t, p, m, a, k, i, o, rs, ch, cr, cw in rows:
        if not a:
            skipped += 1
            continue
        yield {"t": t, "p": p, "m": m, "a": a, "k": scopes.get(k.lower(), k),
               "in": i, "out": o, "rs": rs, "ch": ch, "cr": cr, "cw": cw}
    con.close()
    if skipped:
        print(f"skipped {skipped} requests with no auth file", file=sys.stderr)


def batches(evs, size):
    """Yields lists of whole hours, about size events each."""
    batch, hour = [], None
    for e in evs:
        h = e["t"] // HOUR_MS
        if h != hour and len(batch) >= size:
            yield batch
            batch = []
        hour = h
        batch.append(e)
    if batch:
        yield batch


class API:
    def __init__(self, url, key_file):
        self.url = url.rstrip("/") + "/v0/management/fefo/usage"
        self.key = open(key_file, encoding="utf-8").read().strip()

    def call(self, query="", body=None):
        req = urllib.request.Request(self.url + query, data=body, method="POST" if body else "GET")
        req.add_header("Authorization", "Bearer " + self.key)
        if body:
            req.add_header("Content-Type", "application/json")
        with urllib.request.urlopen(req, timeout=300) as resp:
            return json.load(resp)

    def post(self, evs, dry):
        return self.call(body=json.dumps({"source": "cpamp", "dry_run": dry, "events": evs}).encode())


def iso(ms):
    return datetime.fromtimestamp(ms / 1000, timezone.utc).strftime("%Y-%m-%d %H:%MZ")


def run_import(api, args, scopes):
    live = api.call("?days=1").get("live_since")
    end = parse_ms(live) if live else 1 << 62
    total = {"imported_hours": 0, "duplicate_hours": 0, "live_hours": 0, "requests": 0, "cost_usd": 0.0}
    unknown, unpriced = set(), set()
    for batch in batches(events(args.db, scopes, 0, end + HOUR_MS), args.batch):
        r = api.post(batch, args.dry_run)
        for k in ("imported_hours", "duplicate_hours", "live_hours"):
            total[k] += r[k]
        total["requests"] += r["totals"]["requests"]
        total["cost_usd"] += r["totals"]["cost_usd"]
        unknown.update(r["unknown_clients"])
        unpriced.update(r["unpriced_models"])
        print(f"{iso(batch[0]['t'])} .. {iso(batch[-1]['t'])}: {len(batch)} sent, "
              f"{r['totals']['requests']} added, {r['imported_hours']} hours new, "
              f"{r['duplicate_hours']} already imported, {r['live_hours']} live")
    print(json.dumps({**total, "cost_usd": round(total["cost_usd"], 2), "dry_run": args.dry_run,
                      "unknown_clients": sorted(unknown), "unpriced_models": sorted(unpriced)}, indent=2))


def parse_ms(s):
    s = re.sub(r"(\.\d{6})\d+", r"\1", s.replace("Z", "+00:00"))
    return int(datetime.fromisoformat(s).timestamp() * 1000)


def run_verify(api, args, scopes):
    rep = api.call("?days=1")
    live = parse_ms(rep["live_since"])
    now = parse_ms(rep["now"])
    start = (live // HOUR_MS + 1) * HOUR_MS
    end = (now // HOUR_MS) * HOUR_MS
    if end <= start:
        sys.exit("no complete live hour yet")
    by_hour = {}
    for e in events(args.db, scopes, start, end):
        by_hour.setdefault(e["t"] // HOUR_MS, []).append(e)
    print(f"{'hour':17} {'req cpamp':>9} {'router':>7} {'tokens cpamp':>13} {'router':>12} {'$ cpamp':>9} {'router':>9}")
    sums = [0, 0, 0, 0, 0.0, 0.0]
    for p in rep["series"]:
        h = parse_ms(p["start"]) // HOUR_MS
        if not start <= h * HOUR_MS < end:
            continue
        evs = by_hour.get(h, [])
        d = api.post(evs, True)["totals"] if evs else {"requests": 0, "total_tokens": 0, "cost_usd": 0.0}
        row = [d["requests"], p["requests"], d["total_tokens"], p["total_tokens"], d["cost_usd"], p["cost_usd"]]
        sums = [a + b for a, b in zip(sums, row)]
        print(f"{iso(h * HOUR_MS):17} {row[0]:9} {row[1]:7} {row[2]:13} {row[3]:12} {row[4]:9.4f} {row[5]:9.4f}")
    print(f"{'total':17} {sums[0]:9} {sums[1]:7} {sums[2]:13} {sums[3]:12} {sums[4]:9.4f} {sums[5]:9.4f}")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--db", default="/root/cpamp/data/usage.sqlite")
    ap.add_argument("--config", default="/root/cliproxyapi/config/config.yaml")
    ap.add_argument("--key-file", default="/root/cliproxyapi/secrets/management-key")
    ap.add_argument("--url", default="http://127.0.0.1:8317")
    ap.add_argument("--batch", type=int, default=20000, help="events per request, rounded up to whole hours")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--verify", action="store_true")
    args = ap.parse_args()
    scopes = caller_scopes(args.config)
    print(f"{len(scopes)} client keys mapped", file=sys.stderr)
    api = API(args.url, args.key_file)
    (run_verify if args.verify else run_import)(api, args, scopes)


if __name__ == "__main__":
    main()

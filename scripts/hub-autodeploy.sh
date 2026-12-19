#!/bin/sh
# Deploys the latest GitHub release of fefo-router to a CPA host (busybox sh,
# Docker, no jq/gh). Meant for cron, e.g. a copy at
# /etc/periodic/15min/fefo-router-autodeploy (run-parts skips names with dots).
#
# Each run:
#   1. Reads the latest release tag (from the /releases/latest redirect, no API)
#      and the CPA version the running CPA reports (X-Cpa-Version), so the
#      CPA image can track :latest.
#   2. Does nothing if that tag + CPA pair is the one it last deployed or last
#      failed on. On the very first run it only records the pair (no deploy),
#      so a host running a newer hand-built .so is not downgraded. After a CPA
#      upgrade the pair changes and the same release's build for the new CPA
#      is deployed once it exists.
#   3. Picks the asset built for that CPA version. No matching asset: logs
#      once and waits (cpa-watch or a manual release run can add it).
#   4. Downloads it, checks the sha256, backs up the current .so and
#      state.json, swaps the .so in, restarts CPA, and waits until
#      /v0/management/fefo/status reports the new version. If it does not,
#      it puts the old .so back, restarts again and records the pair as failed.
#
# CPA=v8.1.27 overrides the CPA version (testing).
# Pause: touch $DIR/disabled. Dry run: hub-autodeploy.sh --dry-run.
# Retry a failed deploy: rm $DIR/failed. A hand-deployed .so stays until the
# next release is published.
set -eu

REPO=${REPO:-ssaavedra/cpa-fefo-router}
ROOT=${ROOT:-/root/cliproxyapi}
CONTAINER=${CONTAINER:-cliproxyapi}
PLUGIN=${PLUGIN:-$ROOT/plugins/fefo-router.so}
STATE=${STATE:-$ROOT/config/fefo-router/state.json}
KEY=${KEY:-$ROOT/secrets/management-key}
STATUS_URL=${STATUS_URL:-http://127.0.0.1:8317/v0/management/fefo/status}
DIR=${DIR:-$ROOT/autodeploy}
WAIT=${WAIT:-90}

dry=
[ "${1:-}" = --dry-run ] && dry=1

mkdir -p "$DIR"
log() {
	echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) $*" >>"$DIR/log"
	logger -t fefo-autodeploy "$*" 2>/dev/null || true
	[ -z "$dry" ] || echo "$*"
}

[ -e "$DIR/disabled" ] && { [ -z "$dry" ] || echo "paused ($DIR/disabled)"; exit 0; }

exec 9>"$DIR/lock"
flock -n 9 || exit 0

status() {
	printf 'header = "Authorization: Bearer %s"\n' "$(cat "$KEY")" |
		curl -fsS -m 5 -K - "$@" "$STATUS_URL" 2>/dev/null
}
# Plugin version reported by the running CPA, or empty.
running_version() {
	status | sed -n 's/^  "version": "\(.*\)",$/\1/p' | head -n 1
}
# CPA version of the running CPA, or empty.
cpa_version() {
	status -D - -o /dev/null | tr -d '\r' |
		sed -n 's/^[Xx]-[Cc][Pp][Aa]-[Vv]ersion: *//p' | head -n 1
}

tag=$(curl -fsSI -m 20 "https://github.com/$REPO/releases/latest" |
	tr -d '\r' | sed -n 's|^[Ll]ocation: .*/releases/tag/\(.*\)$|\1|p')
[ -n "$tag" ] || { log "cannot read latest release tag"; exit 1; }

cpa=${CPA:-$(cpa_version)}
case $cpa in
v[0-9]*.[0-9]*.[0-9]*) ;;
*) log "cannot read the running CPA version (got '$cpa'); is CPA up?"; exit 1 ;;
esac
pair="$tag $cpa"

deployed=$(cat "$DIR/deployed" 2>/dev/null || true)
if [ -z "$deployed" ]; then
	if [ -n "$dry" ]; then
		echo "first run would record '$pair' as deployed without deploying (running $(running_version))"
		exit 0
	fi
	echo "$pair" >"$DIR/deployed"
	log "first run: recorded '$pair' as deployed, no deploy (running $(running_version))"
	exit 0
fi
[ "$pair" = "$deployed" ] && { [ -z "$dry" ] || echo "up to date: $pair"; exit 0; }
# Same release, new CPA: redeploy only over a release build of that tag, never
# over a hand build (it may be newer than the release).
if [ "$tag" = "${deployed%% *}" ]; then
	case $(running_version) in
	"$tag+cpa."*) ;;
	*) [ -z "$dry" ] || echo "CPA changed to $cpa but a hand build runs; leaving it until the next release"; exit 0 ;;
	esac
fi
[ "$pair" = "$(cat "$DIR/failed" 2>/dev/null || true)" ] && { [ -z "$dry" ] || echo "'$pair' failed before; rm $DIR/failed to retry"; exit 0; }

name="fefo-router-$tag-cpa-$cpa-linux-amd64.so"
want="$tag+cpa.${cpa#v}"
url="https://github.com/$REPO/releases/download/$tag/$name"

tmp=$(mktemp -d "$DIR/tmp.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
if ! curl -fsL -m 120 -o "$tmp/$name.sha256" "$url.sha256"; then
	# Expected while the release builds run or before a build for this CPA
	# exists; logged once per tag.
	if [ -n "$dry" ]; then
		echo "$tag has no build for CPA $cpa yet ($name)"
	elif [ "$(cat "$DIR/missing" 2>/dev/null || true)" != "$name" ]; then
		echo "$name" >"$DIR/missing"
		log "$tag has no build for CPA $cpa yet ($name); will retry"
	fi
	exit 0
fi
# Both can fail for a moment while a release job re-uploads (--clobber) the
# same file; the next run retries.
curl -fsSL -m 300 -o "$tmp/$name" "$url" || { log "$name: download failed; will retry"; exit 1; }
(cd "$tmp" && sha256sum -c -s "$name.sha256") || { log "$name: sha256 mismatch; will retry"; exit 1; }

if [ -n "$dry" ]; then
	echo "would deploy $tag ($name, version $want) over running $(running_version); sha256 ok"
	exit 0
fi

backup="$ROOT/backups/$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$backup"
cp -p "$PLUGIN" "$backup/"
[ -f "$STATE" ] && cp -p "$STATE" "$backup/"
was=$(running_version)
log "deploying $tag ($name) over $was; backup $backup"

install -m 644 "$tmp/$name" "$PLUGIN.new"
mv -f "$PLUGIN.new" "$PLUGIN"
docker restart "$CONTAINER" >/dev/null

i=0
got=
while [ $i -lt "$WAIT" ]; do
	sleep 3
	i=$((i + 3))
	got=$(running_version)
	[ "$got" = "$want" ] && break
done

if [ "$got" = "$want" ]; then
	echo "$pair" >"$DIR/deployed"
	rm -f "$DIR/missing"
	log "deployed $tag: status reports $got"
	exit 0
fi

log "deploy of $tag failed: status reports '${got:-nothing}', want $want; rolling back"
install -m 644 "$backup/$(basename "$PLUGIN")" "$PLUGIN.new"
mv -f "$PLUGIN.new" "$PLUGIN"
docker restart "$CONTAINER" >/dev/null
echo "$pair" >"$DIR/failed"
sleep 15
log "rolled back to $was: status reports '$(running_version)'"
exit 1

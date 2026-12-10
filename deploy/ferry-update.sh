#!/usr/bin/env bash
# ferry-update: upgrade a systemd install of ferry to a GitHub release.
#
#   ferry-update            # the latest release
#   ferry-update 0.2.0      # a specific version (with or without the "v")
#   ferry-update --force    # reinstall the same version, or allow a downgrade
#
# Install once, as root:
#   curl -fsSLo /usr/local/sbin/ferry-update \
#     https://raw.githubusercontent.com/Xara-AI/ferry/main/deploy/ferry-update.sh
#   chmod 0755 /usr/local/sbin/ferry-update
#
# What it does: downloads the release for this machine, checks it against
# the release's checksums.txt, stops ferry, backs up ferry.db, installs the
# binary and the release's systemd unit, starts ferry and waits for
# /healthz. If ferry does not come back healthy, it restores the previous
# binary, unit and database and starts that again.
#
# Backups hold private keys: they go to $BACKUP_DIR (root only, mode 0700),
# and only the newest $KEEP_BACKUPS are kept.
#
# Settings (environment): FERRY_BIN, FERRY_UNIT, FERRY_DATA_DIR,
# FERRY_HEALTH_URL, BACKUP_DIR, KEEP_BACKUPS.

set -euo pipefail

REPO="Xara-AI/ferry"
FERRY_BIN="${FERRY_BIN:-/usr/local/bin/ferry}"
FERRY_UNIT="${FERRY_UNIT:-/etc/systemd/system/ferry.service}"
FERRY_DATA_DIR="${FERRY_DATA_DIR:-/var/lib/ferry}"
FERRY_HEALTH_URL="${FERRY_HEALTH_URL:-http://127.0.0.1:8090/healthz}"
BACKUP_DIR="${BACKUP_DIR:-/var/backups/ferry}"
KEEP_BACKUPS="${KEEP_BACKUPS:-5}"

log() { printf '==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

force=0
want=""
for arg in "$@"; do
	case "$arg" in
	--force) force=1 ;;
	-h | --help) sed -n '2,25p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	-*) die "unknown option $arg" ;;
	*) want="${arg#v}" ;;
	esac
done

[ "$(id -u)" -eq 0 ] || die "run as root"
for tool in curl tar sha256sum systemctl; do
	command -v "$tool" >/dev/null || die "$tool is required"
done

case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m)" ;;
esac

if [ -z "$want" ]; then
	# The releases/latest page redirects to the newest release's tag.
	latest="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest")"
	want="${latest##*/v}"
	[ -n "$want" ] && [ "$want" != "$latest" ] || die "could not find the latest release"
fi

current=""
if [ -x "$FERRY_BIN" ]; then
	current="$("$FERRY_BIN" version 2>/dev/null | awk '{print $2}')"
	current="${current#v}"
fi
if [ "$current" = "$want" ] && [ "$force" -eq 0 ]; then
	log "ferry $want is already installed (use --force to reinstall)"
	exit 0
fi
if [ -n "$current" ] && [ "$force" -eq 0 ] &&
	[ "$(printf '%s\n%s\n' "$current" "$want" | sort -V | head -n1)" = "$want" ]; then
	die "$want is older than the installed $current. A newer ferry may have migrated ferry.db past what
$want understands; downgrading means restoring a backup taken on that version (see $BACKUP_DIR).
Use --force to try anyway: if it does not come back healthy, it is rolled back."
fi
log "upgrading ferry ${current:-(none)} -> $want"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
base="https://github.com/$REPO/releases/download/v$want"
archive="ferry_${want}_linux_${arch}.tar.gz"
log "downloading $archive"
curl -fsSL -o "$work/$archive" "$base/$archive" || die "no release v$want for linux/$arch"
curl -fsSL -o "$work/checksums.txt" "$base/checksums.txt"
(cd "$work" && sha256sum --ignore-missing --quiet -c checksums.txt) || die "checksum mismatch, nothing installed"
grep -q " $archive\$" "$work/checksums.txt" || die "$archive is not listed in checksums.txt"
tar -xzf "$work/$archive" -C "$work" ferry
curl -fsSL -o "$work/ferry.service" "https://raw.githubusercontent.com/$REPO/v$want/deploy/ferry.service"
"$work/ferry" version >/dev/null || die "the downloaded binary does not run here"

# Keep what is installed now, to roll back to.
mkdir -p "$work/old"
[ -f "$FERRY_BIN" ] && cp -p "$FERRY_BIN" "$work/old/ferry"
[ -f "$FERRY_UNIT" ] && cp -p "$FERRY_UNIT" "$work/old/ferry.service"

log "stopping ferry"
systemctl stop ferry

stamp="$(date -u +%Y%m%dT%H%M%SZ)"
backup=""
if [ -f "$FERRY_DATA_DIR/ferry.db" ]; then
	install -d -m 0700 "$BACKUP_DIR"
	backup="$BACKUP_DIR/ferry-${current:-unknown}-$stamp.db"
	# Stopped cleanly, so the WAL is checkpointed; copy any leftovers anyway.
	cp -p "$FERRY_DATA_DIR/ferry.db" "$backup"
	for ext in -wal -shm; do
		[ -f "$FERRY_DATA_DIR/ferry.db$ext" ] && cp -p "$FERRY_DATA_DIR/ferry.db$ext" "$backup$ext"
	done
	chmod 0600 "$backup"*
	log "database backed up to $backup"
fi

rollback() {
	log "ferry $want did not come back healthy: rolling back to ${current:-the previous install}"
	systemctl stop ferry || true
	[ -f "$work/old/ferry" ] && install -m 0755 "$work/old/ferry" "$FERRY_BIN"
	[ -f "$work/old/ferry.service" ] && install -m 0644 "$work/old/ferry.service" "$FERRY_UNIT"
	if [ -n "$backup" ]; then
		rm -f "$FERRY_DATA_DIR/ferry.db-wal" "$FERRY_DATA_DIR/ferry.db-shm"
		owner="$(stat -c %u:%g "$FERRY_DATA_DIR/ferry.db")"
		cp "$backup" "$FERRY_DATA_DIR/ferry.db"
		for ext in -wal -shm; do
			[ -f "$backup$ext" ] && cp "$backup$ext" "$FERRY_DATA_DIR/ferry.db$ext"
		done
		chown "$owner" "$FERRY_DATA_DIR"/ferry.db*
		chmod 0600 "$FERRY_DATA_DIR"/ferry.db*
	fi
	systemctl daemon-reload
	systemctl start ferry
	die "upgrade to $want failed and was rolled back; see: journalctl -u ferry -n 50"
}

log "installing"
install -m 0755 "$work/ferry" "$FERRY_BIN"
install -m 0644 "$work/ferry.service" "$FERRY_UNIT"
systemctl daemon-reload
systemctl enable ferry >/dev/null 2>&1 || true
systemctl start ferry || rollback

log "waiting for $FERRY_HEALTH_URL"
healthy=0
for _ in $(seq 1 30); do
	if curl -fsS -m 2 "$FERRY_HEALTH_URL" >/dev/null 2>&1; then
		healthy=1
		break
	fi
	sleep 1
done
[ "$healthy" -eq 1 ] && systemctl is-active --quiet ferry || rollback

# Prune old backups, newest first.
if [ -d "$BACKUP_DIR" ]; then
	ls -1t "$BACKUP_DIR"/ferry-*.db 2>/dev/null | tail -n "+$((KEEP_BACKUPS + 1))" | while read -r old; do
		rm -f "$old" "$old-wal" "$old-shm"
	done
fi

log "done: $("$FERRY_BIN" version)"

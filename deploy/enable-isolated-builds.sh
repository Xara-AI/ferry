#!/usr/bin/env bash
# enable-isolated-builds: switch a systemd install of ferry (Debian or
# Ubuntu, bare or in an LXC) to builds.isolation: container with rootless
# podman, following README "Isolated builds". Run as root on the ferry host:
#
#   curl -fsSL https://raw.githubusercontent.com/Xara-AI/ferry/main/deploy/enable-isolated-builds.sh | bash
#
# Settings (environment): IMAGE (default image, docker.io/library/php:8.3-cli),
# CPUS (2), MEMORY (2g), SUBIDS (10000-65535: fits an unprivileged LXC).
#
# It stops at the first problem and says why. It tests podman as the ferry
# user, with network, before touching ferry; then it adds the systemd
# drop-in and the builds: section, restarts ferry and waits for ferry's own
# check. If that fails it puts the config back, so ferry stays on
# isolation: none.
set -euo pipefail

CFG="${CFG:-/etc/ferry/ferry.yaml}"
HOME_DIR="${HOME_DIR:-/var/lib/ferry}"
IMAGE="${IMAGE:-docker.io/library/php:8.3-cli}"
CPUS="${CPUS:-2}"
MEMORY="${MEMORY:-2g}"
SUBIDS="${SUBIDS:-10000-65535}"
FERRY_BIN="${FERRY_BIN:-/usr/local/bin/ferry}"

step() { printf '\n==> %s\n' "$*"; }
stop() { printf '\nSTOPPED: %s\n' "$*" >&2; exit 1; }

step "preflight"
[ "$(id -u)" -eq 0 ] || stop "run as root"
grep -q '^builds:' "$CFG" && stop "$CFG already has a builds: section; edit it by hand or remove it first"
echo "uid map: $(tr -s ' ' </proc/self/uid_map)"
[ -c /dev/net/tun ] || stop "/dev/net/tun is missing: podman's rootless network (pasta) needs it.
In a Proxmox LXC, add to /etc/pve/lxc/<ctid>.conf on the host:
  lxc.cgroup2.devices.allow: c 10:200 rwm
  lxc.mount.entry: /dev/net/tun dev/net/tun none bind,create=file
then: pct reboot <ctid>, and run this again."
[ -c /dev/fuse ] || echo "note: /dev/fuse missing; podman will use native overlay or vfs (fine)"
ferry_uid="$(id -u ferry)" || stop "there is no ferry user"
[ "$ferry_uid" -lt "${SUBIDS%%-*}" ] || stop "ferry's uid $ferry_uid overlaps the subuid range $SUBIDS"
version="$("$FERRY_BIN" version | awk '{print $2}')"
version="v${version#v}"
echo "ferry $version"

step "installing podman"
apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq podman uidmap passt fuse-overlayfs >/dev/null
podman --version

step "subordinate ids ($SUBIDS)"
if ! grep -q '^ferry:' /etc/subuid; then
	usermod --add-subuids "$SUBIDS" --add-subgids "$SUBIDS" ferry
fi
grep '^ferry:' /etc/subuid /etc/subgid

step "containers.conf for ferry"
install -d -o ferry -g ferry -m 0700 "$HOME_DIR/.config" "$HOME_DIR/.config/containers"
cat >"$HOME_DIR/.config/containers/containers.conf" <<'CONF'
[engine]
cgroup_manager = "cgroupfs"
events_logger = "file"
CONF
chown ferry:ferry "$HOME_DIR/.config/containers/containers.conf"

step "test: podman as ferry, with network (pulls $IMAGE)"
install -d -o ferry -g ferry -m 0700 /run/ferry
# From ferry's home: runuser keeps the current directory, which ferry may
# not be allowed to enter (podman then fails with "cannot chdir").
asferry() { (cd "$HOME_DIR" && runuser -u ferry -- env HOME="$HOME_DIR" XDG_RUNTIME_DIR=/run/ferry "$@"); }
asferry podman info >/tmp/podman-info.txt 2>&1 || { cat /tmp/podman-info.txt; stop "podman info failed as ferry (output above)"; }
grep -E 'rootless|graphDriverName|networkBackend|cgroupVersion' /tmp/podman-info.txt || true
if ! out="$(asferry podman run --rm --entrypoint sh "$IMAGE" -c 'echo container ok; getent hosts github.com || nslookup github.com' 2>&1)"; then
	echo "$out"
	stop "podman cannot run a container with network as ferry (output above)"
fi
echo "$out"

step "systemd drop-in"
mkdir -p /etc/systemd/system/ferry.service.d
curl -fsSLo /etc/systemd/system/ferry.service.d/builds.conf \
	"https://raw.githubusercontent.com/Xara-AI/ferry/$version/deploy/ferry-builds.conf"

step "ferry.yaml"
cp -p "$CFG" "$CFG.before-builds"
cat >>"$CFG" <<YAML

builds:
  isolation: container
  runtime: podman
  default_image: "$IMAGE"
  cpus: $CPUS
  memory: $MEMORY
YAML

revert() {
	echo "reverting to isolation: none"
	cp -p "$CFG.before-builds" "$CFG"
	rm -f /etc/systemd/system/ferry.service.d/builds.conf
	systemctl daemon-reload
	systemctl restart ferry
}

step "restarting ferry; its own check (with cpu/memory limits) may take a minute"
since="$(date '+%Y-%m-%d %H:%M:%S')"
systemctl daemon-reload
systemctl restart ferry
for _ in $(seq 1 300); do
	logs="$(journalctl -u ferry --since "$since" -o cat)"
	if grep -q '"msg":"build isolation ready"' <<<"$logs"; then
		step "OK: build isolation ready"
		curl -fsS localhost:8090/healthz && echo || true
		exit 0
	fi
	if grep -q 'build isolation unavailable' <<<"$logs"; then
		grep 'build isolation unavailable' <<<"$logs"
		revert
		stop "ferry's check failed (error above); reverted to isolation: none"
	fi
	sleep 1
done
revert
stop "ferry did not report on build isolation within 5 minutes; reverted. See: journalctl -u ferry -n 50"

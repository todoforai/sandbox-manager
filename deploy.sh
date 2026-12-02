#!/bin/bash
# sandbox-manager (Go) deployment script.
#
# DEPLOY: Push main to prod — GitHub Actions runs this script automatically:
#   git push origin main:prod
#
# Manual commands (run locally):
#   ./deploy.sh                Deploy to production
#   ./deploy.sh rollback [rel] Roll back to previous (or named) release
#   ./deploy.sh status         pm2 status + releases
#   ./deploy.sh logs           Tail pm2 logs
#   ./deploy.sh releases       List releases
#   ./deploy.sh setup          First-time server scaffolding (dirs, PM2, .env)
#   ./deploy.sh preflight      Check host prereqs (containerd/kata/devmapper)
#
# This service is a SINGLE pm2 instance launched as root via sudo (see
# ecosystem.config.js) — no blue/green port pair, no setcap (root has the
# caps), no nginx upstream flip. nginx already proxies vm.todofor.ai →
# 127.0.0.1:8200 directly. The heavy host stack (containerd + Kata-FC +
# devmapper + CNI + firecracker) is provisioned by scripts/spike-kata-fc.sh,
# NOT by this script; we only gate on it being present so we never half-deploy
# onto an unprepared host.

set -e

source "$(dirname "$0")/scripts/deploy-lib.sh"

SERVER="${SERVER:-root@sandbox.todofor.ai}"
DEPLOY_PATH="/var/www/todoforai/apps/sandbox-manager"
REPO="git@github.com:todoforai/sandbox-manager.git"
BRANCH="prod"
KEEP_RELEASES=5
# Host-owned compatibility floor (backend/scripts/host/todoforai-compat-gate,
# installed per the Step 4 cutover runbook). Missing gate = refuse.
GATE=/usr/local/sbin/todoforai-compat-gate
# This deploy procedure's level, declared on every ssh call: the host gate
# refuses procedures below the floor (e.g. a re-run of an old workflow run).
PROC="COMPAT_PROCEDURE=$(cat "$(dirname "$0")/COMPAT" 2>/dev/null)"
PORT=8200
GO_VERSION="1.25.6"   # keep >= go.mod's toolchain
RESTART_CMD='pm2 delete sandbox-manager 2>/dev/null || true; NODE_ENV=production pm2 start ecosystem.config.js --env production && pm2 save --force'

# Host prerequisites the running service needs. The deploy aborts if any are
# missing — they come from scripts/spike-kata-fc.sh (run once per host), and a
# clone+build is pointless if the manager would crash on first VM create.
preflight() {
    log "Checking host prerequisites on $SERVER..."
    ssh "$SERVER" "$PROC bash -s" <<'EOF'
        set -e
        miss=0
        chk() { if eval "$2"; then echo "✅ $1"; else echo "❌ $1 — ${3:-run scripts/spike-kata-fc.sh}"; miss=1; fi; }
        chk "containerd socket"  '[ -S /run/containerd/containerd.sock ]'
        chk "ctr CLI"            'command -v ctr >/dev/null'
        chk "kata-runtime"       '[ -x /opt/kata/bin/kata-runtime ]'
        chk "Kata FC config"     '[ -f /opt/kata/share/defaults/kata-containers/configuration-fc.toml ]'
        chk "firecracker"        'command -v firecracker >/dev/null'
        chk "CNI bridge plugin"  '[ -x /opt/cni/bin/bridge ]'
        chk "/dev/kvm"           '[ -e /dev/kvm ]'
        chk "devmapper plugin"   'ctr plugin ls 2>/dev/null | grep -qi devmapper'
        # backup-homes.sh publishes by rename only (mv --no-copy, coreutils >= 9.2)
        chk "mv --no-copy"       't=$(mktemp -d) && touch "$t/a" "$t/c" && mkdir "$t/d" && mv --no-copy -T -- "$t/a" "$t/b" && mv --no-copy -n -- "$t/c" "$t/d/" && [ -e "$t/b" ] && [ -e "$t/d/c" ] && [ ! -e "$t/a" ] && [ ! -e "$t/c" ]; r=$?; rm -rf "$t"; [ "$r" = 0 ]' "needs GNU coreutils >= 9.2"
        [ "$miss" = 0 ] || { echo "Host not ready — aborting before any change."; exit 1; }
        echo "✅ host ready"
EOF
}

deploy() {
    check_prod_status
    preflight
    log "Starting sandbox-manager deployment to $SERVER..."
    RELEASE=$(date +%Y%m%d%H%M%S)

    ssh "$SERVER" "$PROC" GO_VERSION="$GO_VERSION" RELEASE="$RELEASE" BRANCH="$BRANCH" \
        REPO="$REPO" DEPLOY_PATH="$DEPLOY_PATH" PORT="$PORT" KEEP="$KEEP_RELEASES" GATE="$GATE" \
        'bash -s' <<'EOF'
        set -e
        # One deploy or rollback at a time on this host, held from before the
        # release switch until the timer decision (released at exit).
        exec 7>>/run/sandbox-manager-release.lock || { echo "❌ cannot open /run/sandbox-manager-release.lock"; exit 1; }
        flock -w 600 7 || { echo "❌ another deploy/rollback holds /run/sandbox-manager-release.lock"; exit 1; }
        pm2() { command pm2 "$@" 7>&-; }   # the pm2 daemon must not inherit the lock
        REL_DIR="$DEPLOY_PATH/releases/$RELEASE"

        mkdir -p "$DEPLOY_PATH/releases" "$DEPLOY_PATH/shared"

        # Bootstrap a pinned Go toolchain — PM2's daemon PATH usually has no Go,
        # and ecosystem.config.js resolves /root/sdk/go<ver>/bin/go in prod.
        GO_BIN="/root/sdk/go${GO_VERSION}/bin/go"
        if [ ! -x "$GO_BIN" ]; then
            echo "Installing Go ${GO_VERSION}..."
            curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" \
                | tar -C "/root/sdk" -xz 2>/dev/null || {
                    mkdir -p /root/sdk
                    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" | tar -C /root/sdk -xz; }
            mv /root/sdk/go "/root/sdk/go${GO_VERSION}" 2>/dev/null || true
            [ -x "$GO_BIN" ] || { echo "❌ Go install failed at $GO_BIN"; exit 1; }
        fi
        echo "Go: $("$GO_BIN" version)"

        echo "Creating release $RELEASE..."
        git clone --depth 1 --branch "$BRANCH" "$REPO" "$REL_DIR"
        "$GATE" check sandbox-manager "$REL_DIR" || { rm -rf -- "$REL_DIR"; exit 1; }

        echo "Building sandbox-manager (go build)..."
        cd "$REL_DIR"
        "$GO_BIN" build -o ./sandbox-manager ./cmd/sandbox-manager

        # Share the persistent .env so config + secrets survive releases.
        ln -sfn "$DEPLOY_PATH/shared/.env" "$REL_DIR/.env"

        echo "Updating current symlink..."
        ln -sfn "$REL_DIR" "$DEPLOY_PATH/current"

        # Allow the manager's per-tier memory/vCPU OCI annotations. The stock
        # Kata Firecracker config permits only a small annotation allowlist;
        # without this every VM silently falls back to its 2 GiB default.
        echo "Enabling Kata Firecracker resource annotations..."
        chmod +x "$REL_DIR/scripts/configure-kata-fc.sh"
        "$REL_DIR/scripts/configure-kata-fc.sh"

        # Boot-time devmapper thin-pool restore: loop attachments + the dm
        # target don't survive reboot, so containerd's devmapper plugin fails
        # to load and the first createSandbox 500s. Install/refresh the oneshot
        # unit on every deploy so a host is never left without it (mirrors
        # scripts/setup-host.sh for the dev box). The script is COPIED to a
        # stable path — pointing ExecStart into a release dir (even via the
        # 'current' symlink) would brick containerd at boot after a rollback
        # to a release that predates the script (203/EXEC + RequiredBy).
        echo "Installing sandbox-pool.service (boot-time thin-pool restore)..."
        install -m 0755 "$REL_DIR/scripts/sandbox-pool-up.sh" /usr/local/sbin/sandbox-pool-up.sh
        cat > /etc/systemd/system/sandbox-pool.service <<UNIT
# Managed by sandbox-manager/deploy.sh — do not edit by hand.
[Unit]
Description=Restore devmapper sandbox-pool (loopback thin-pool) before containerd
DefaultDependencies=no
After=local-fs.target systemd-udev-settle.service
Before=containerd.service
RequiresMountsFor=/data/devmapper
ConditionPathExists=/data/devmapper/data.img
ConditionPathExists=/data/devmapper/meta.img

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/sandbox-pool-up.sh

[Install]
# RequiredBy (not WantedBy): a failed restore blocks containerd instead of
# letting it start with a broken devmapper snapshotter.
RequiredBy=containerd.service
UNIT
        systemctl daemon-reload
        # Fatal: a deploy that leaves the unit unenabled regresses to the
        # "snapshotter not loaded after reboot" bug this exists to fix.
        systemctl enable sandbox-pool.service \
            && echo "✅ sandbox-pool.service enabled" \
            || { echo "❌ could not enable sandbox-pool.service"; exit 1; }

        # VM network isolation: keep sandbox VMs off the vSwitch (Dragonfly,
        # GPU box) and off host-local services. Copied to a stable path for the
        # same rollback reason as sandbox-pool-up.sh. Applied now and at boot.
        echo "Installing sandbox-egress.service (VM -> internal network block)..."
        install -m 0755 "$REL_DIR/scripts/sandbox-egress.sh" /usr/local/sbin/sandbox-egress.sh
        cat > /etc/systemd/system/sandbox-egress.service <<UNIT
# Managed by sandbox-manager/deploy.sh — do not edit by hand.
[Unit]
Description=Block sandbox VMs from internal networks (nftables)
After=network-pre.target
Before=containerd.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/sandbox-egress.sh

[Install]
# RequiredBy: if the policy can't load, VMs must not start unprotected.
RequiredBy=containerd.service
UNIT
        systemctl daemon-reload
        systemctl enable sandbox-egress.service
        # Apply by running the script, never `systemctl restart`: with
        # RequiredBy=containerd a restart would bounce containerd too.
        /usr/local/sbin/sandbox-egress.sh && systemctl start sandbox-egress.service \
            && echo "✅ sandbox-egress policy applied" \
            || { echo "❌ sandbox-egress policy failed"; exit 1; }

        # Nightly off-host backup of the per-user home.img files (VM /root and
        # /home). No-op until /etc/default/home-backup exists (see the script).
        # The new script relies on the new manager's slot lock: drain any run,
        # keep the timer off across the switch, enable it only once the new
        # manager is healthy (any earlier exit leaves it off, and says so).
        if systemctl cat home-backup.timer >/dev/null 2>&1; then
            systemctl disable --now home-backup.timer || { echo "❌ could not stop home-backup.timer"; exit 1; }
        fi
        trap '[ "${HB_TIMER:-}" = on ] || echo "⚠️  home-backup.timer is OFF: enable it (systemctl enable --now home-backup.timer) only once a lock-aware manager is healthy"' EXIT
        # Drained = no queued/running job AND inactive|failed: the timer may
        # already have queued a start (e.g. behind a pending containerd start).
        # A start job still waiting (no process yet) is cancelled; a running one
        # is waited for.
        while :; do
            HB_JOBS=$(systemctl list-jobs --no-legend --plain home-backup.service) || { echo "❌ cannot list home-backup.service jobs"; exit 1; }
            HB_STATE=$(systemctl show -p ActiveState --value home-backup.service) || { echo "❌ cannot read home-backup.service state"; exit 1; }
            case $HB_JOBS:$HB_STATE in :inactive|:failed) break;; esac
            HB_QUEUED=$(awk '$2 == "home-backup.service" && $3 == "start" && $4 == "waiting" {print $1}' <<<"$HB_JOBS")
            case $HB_QUEUED:$HB_STATE in ?*:inactive|?*:failed)
                echo "Cancelling queued home-backup.service start job $HB_QUEUED"
                systemctl cancel $HB_QUEUED || { echo "❌ could not cancel home-backup.service job $HB_QUEUED"; exit 1; }
                continue;; esac
            echo "Waiting for home-backup.service ($HB_STATE${HB_JOBS:+; job: $HB_JOBS}) to finish..."; sleep 30
        done
        # A run that could not confirm its thaw leaves this record: thaw first.
        if [ -e /run/home-backup.frozen ]; then
            /usr/local/sbin/backup-homes.sh --recover || { echo "❌ a VM may still be frozen ($(cat /run/home-backup.frozen)): thaw it, then rerun"; exit 1; }
        fi
        echo "Installing home-backup.timer (nightly home.img backup)..."
        install -m 0755 "$REL_DIR/scripts/backup-homes.sh" /usr/local/sbin/backup-homes.sh
        cat > /etc/systemd/system/home-backup.service <<UNIT
# Managed by sandbox-manager/deploy.sh — do not edit by hand.
[Unit]
Description=Back up per-user home.img files (restic)
After=containerd.service network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/backup-homes.sh
# Runs even when the script was killed (timeout, OOM, stop): thaws the VM it
# recorded as frozen; fails the unit if that cannot be confirmed.
ExecStopPost=/usr/local/sbin/backup-homes.sh --recover
# A hung step must not keep a VM frozen forever: SIGTERM, then ExecStopPost.
TimeoutStartSec=6h
# Bound for --recover after a kill (lock wait 300 s + 5 tries x 4 RPCs x 25 s).
TimeoutStopSec=20min
# restic keeps its index/tree cache in \$HOME/.cache/restic; without HOME every
# run re-reads repo metadata over sftp.
Environment=HOME=/root
Nice=10
IOSchedulingClass=idle
# Cap page cache from copying ~140G of images so it cannot push VMs to swap.
MemoryHigh=8G
UNIT
        cat > /etc/systemd/system/home-backup.timer <<UNIT
# Managed by sandbox-manager/deploy.sh — do not edit by hand.
[Unit]
Description=Nightly home.img backup

[Timer]
OnCalendar=*-*-* 03:30
RandomizedDelaySec=15min
Persistent=true

[Install]
WantedBy=timers.target
UNIT
        systemctl daemon-reload
        echo "home-backup.timer stays off until the new manager is healthy"

        echo "Reloading sandbox-manager under pm2..."
        cd "$DEPLOY_PATH/current"
        # One-shot migration off the Rust blue/green instances. The Go
        # ecosystem.config.js is a single pm2 app named "sandbox-manager"; the
        # old Rust deploy ran "sandbox-manager-8200"/"-8202". Those would keep
        # holding :8200 and orphan themselves, so retire them first. Idempotent
        # — does nothing once gone.
        for legacy in sandbox-manager-8200 sandbox-manager-8202; do
            if pm2 list 2>/dev/null | grep -q "$legacy"; then
                echo "Retiring legacy pm2 process: $legacy"
                pm2 delete "$legacy" 2>/dev/null || true
            fi
        done
        # ecosystem.config.js runs the prebuilt ./sandbox-manager via sudo as a
        # single fork instance. `pm2 startOrReload` can leave sudo-launched
        # processes in a stale "online / pid N/A" state after the binary path
        # changes between releases, so replace the single instance explicitly.
        pm2 delete sandbox-manager 2>/dev/null || true
        NODE_ENV=production pm2 start ecosystem.config.js --env production
        pm2 save --force

        echo "Waiting for health on :$PORT..."
        for i in $(seq 1 90); do
            curl -sf "http://127.0.0.1:$PORT/health" >/dev/null 2>&1 \
                && { echo "✅ healthy on :$PORT (after ${i}s)"; break; }
            [ "$i" -eq 90 ] && { echo "❌ failed to become healthy"; pm2 logs sandbox-manager --lines 40 --nostream; exit 1; }
            sleep 1
        done

        # Must run as root — it talks to containerd.sock, losetup, kata-runtime,
        # ip netns, firecracker. A non-root process fails every VM create.
        PID=$(pm2 pid sandbox-manager 2>/dev/null | tr -d '[:space:]')
        UID_=$([ -n "$PID" ] && awk '/^Uid:/{print $2}' /proc/$PID/status 2>/dev/null || echo "?")
        [ "$UID_" = "0" ] || { echo "❌ sandbox-manager not running as root (uid=$UID_) — check sudoers + ecosystem.config.js"; exit 1; }
        echo "✅ running as root (pid=$PID)"
        # /health may come from an old manager still holding :$PORT: the timer
        # needs proof that the listener is the new release's process (pm2 runs
        # it through sudo, so it is the pm2 pid or that pid's child), else off.
        REL_REAL=$(readlink -f "$REL_DIR")
        for i in $(seq 1 30); do
            PID=$(pm2 pid sandbox-manager 2>/dev/null | tr -d '[:space:]')   # fresh: pm2 may have restarted it
            ROWS=$(ss -Hltnp "sport = :$PORT"); LPID=$(grep -o 'pid=[0-9]*' <<<"$ROWS" | cut -d= -f2 | xargs)
            [ "$(grep -c . <<<"$ROWS")" -eq 1 ] && [ -n "$LPID" ] && [ "$LPID" = "${LPID%% *}" ] && [ -n "$PID" ] &&
                [ "$(awk '/^Uid:/{print $2}' "/proc/$LPID/status" 2>/dev/null)" = 0 ] && { [ "$LPID" = "$PID" ] || [ "$(awk '/^PPid:/{print $2}' "/proc/$LPID/status" 2>/dev/null)" = "$PID" ]; } &&
                [ "$(readlink "/proc/$LPID/exe")" = "$REL_REAL/sandbox-manager" ] && [ "$(readlink "/proc/$LPID/cwd")" = "$REL_REAL" ] && break
            [ "$i" -eq 30 ] && { echo "❌ :$PORT listener (pid ${LPID:-none}) is not the new release's process (pm2 pid $PID, $REL_REAL)"; exit 1; }
            sleep 1
        done
        echo "✅ :$PORT served by pid $LPID of $REL_REAL"
        systemctl enable --now home-backup.timer && HB_TIMER=on && echo "✅ home-backup.timer enabled" || { systemctl disable --now home-backup.timer; echo "❌ could not enable home-backup.timer (left disabled)"; exit 1; }

        # Absorb (internal/userhome/compat.go) needs this floor, so no absorbed
        # home exists before older managers are refused and their releases quarantined.
        "$GATE" set-floor sandbox-manager "$(cat COMPAT)"

        # Non-failing template gate: healthy but empty registry → every create 400s.
        TPL=$(curl -sf "http://127.0.0.1:$PORT/templates" || echo '[]')
        [ "$TPL" = "[]" ] && echo "⚠️  templates registry empty" || echo "✅ templates: $TPL"

        # Rebuild the guest rootfs from the pinned bridge.tag + current catalog
        # and import it into containerd. Without this, bumping assets/bridge.tag
        # (or adding preinstallCloud tools) never reaches VMs — they keep the
        # image that was last manually imported. New/recreated VMs then pick up
        # the fresh bridge + @todoforai/cli (etc.) automatically.
        # SKIP_ROOTFS=1 to skip (binary-only rollouts). Needs docker + ctr.
        if [ "${SKIP_ROOTFS:-0}" != "1" ]; then
            # Match the manager's image ref + namespace from shared/.env so the
            # import lands where GetImage looks (not a silent wrong-NS miss).
            set -a
            # shellcheck disable=SC1091
            [ -f "$DEPLOY_PATH/shared/.env" ] && . "$DEPLOY_PATH/shared/.env"
            set +a
            ROOTFS_IMAGE="${SANDBOX_ROOTFS_IMAGE:-docker.io/library/sandbox-rootfs:dev}"
            # build-oci tags bare names; docker then stores them as docker.io/library/<name>.
            case "$ROOTFS_IMAGE" in
                docker.io/library/*) ROOTFS_TAG="${ROOTFS_IMAGE#docker.io/library/}" ;;
                *)                   ROOTFS_TAG="$ROOTFS_IMAGE" ;;
            esac
            NS="${CONTAINERD_NAMESPACE:-sandbox}"
            echo "Building sandbox rootfs (bridge $(cat assets/bridge.tag 2>/dev/null || echo '?'), image=$ROOTFS_TAG, ns=$NS)..."
            if command -v docker >/dev/null 2>&1 && command -v ctr >/dev/null 2>&1; then
                IMAGE="$ROOTFS_TAG" IMPORT=1 CONTAINERD_NAMESPACE="$NS" \
                    ./scripts/build-oci.sh \
                    && echo "✅ rootfs imported: $ROOTFS_TAG (ns=$NS)" \
                    && echo "Unpacking rootfs into devmapper (so no user create waits on it)..." \
                    && mkdir -p /tmp/rootfs-prewarm \
                    && ctr -n "$NS" images mount --snapshotter "${SANDBOX_SNAPSHOTTER:-devmapper}" "$ROOTFS_IMAGE" /tmp/rootfs-prewarm >/dev/null \
                    && ctr -n "$NS" images unmount --snapshotter "${SANDBOX_SNAPSHOTTER:-devmapper}" --rm /tmp/rootfs-prewarm >/dev/null \
                    && echo "✅ rootfs unpacked" \
                    || { echo "❌ rootfs build/import failed"; exit 1; }
            else
                echo "⚠️  docker/ctr missing — skipping rootfs rebuild (VMs keep current image)"
            fi
        else
            echo "… SKIP_ROOTFS=1 — leaving containerd rootfs untouched"
        fi

        echo "Cleaning old releases (keep $KEEP)..."
        cd "$DEPLOY_PATH/releases" && ls -t | tail -n +$((KEEP + 1)) | xargs -r rm -rf
        echo "Done! Deployed: $RELEASE"
EOF
    log "Deployment complete!"
}

rollback() {
    log "Rolling back..."
    [[ ${2:-} =~ ^([0-9]{14})?$ ]] || error "bad release id: ${2:-}"
    ssh "$SERVER" "$PROC DEPLOY_PATH='$DEPLOY_PATH' TARGET='${2:-}' bash -s" <<EOF
        $(declare -f rollback_release)
        # One deploy or rollback at a time on this host, held from before the
        # release switch until the timer decision (released at exit).
        exec 7>>/run/sandbox-manager-release.lock || { echo "❌ cannot open /run/sandbox-manager-release.lock"; exit 1; }
        flock -w 600 7 || { echo "❌ another deploy/rollback holds /run/sandbox-manager-release.lock"; exit 1; }
        pm2() { command pm2 "\$@" 7>&-; }   # the pm2 daemon must not inherit the lock
        # Runs only once the target passed the compat gate (a refused rollback
        # leaves backups on).
        drain_backups() {
            # The backup script needs the lock-aware manager; after a rollback the
            # timer stays off until an operator re-enables it.
            # Also drain a running backup before the manager switch.
            if systemctl cat home-backup.timer >/dev/null 2>&1; then
                systemctl disable --now home-backup.timer || { echo "❌ could not stop home-backup.timer"; exit 1; }
            fi
            # Drained = no queued/running job AND inactive|failed: the timer may
            # already have queued a start (e.g. behind a pending containerd start).
            # A start job still waiting (no process yet) is cancelled; a running one
            # is waited for.
            while :; do
                HB_JOBS=\$(systemctl list-jobs --no-legend --plain home-backup.service) || { echo "❌ cannot list home-backup.service jobs"; exit 1; }
                HB_STATE=\$(systemctl show -p ActiveState --value home-backup.service) || { echo "❌ cannot read home-backup.service state"; exit 1; }
                case \$HB_JOBS:\$HB_STATE in :inactive|:failed) break;; esac
                HB_QUEUED=\$(awk '\$2 == "home-backup.service" && \$3 == "start" && \$4 == "waiting" {print \$1}' <<<"\$HB_JOBS")
                case \$HB_QUEUED:\$HB_STATE in ?*:inactive|?*:failed)
                    echo "Cancelling queued home-backup.service start job \$HB_QUEUED"
                    systemctl cancel \$HB_QUEUED || { echo "❌ could not cancel home-backup.service job \$HB_QUEUED"; exit 1; }
                    continue;; esac
                echo "Waiting for home-backup.service (\$HB_STATE\${HB_JOBS:+; job: \$HB_JOBS}) to finish..."; sleep 30
            done
            if [ -e /run/home-backup.frozen ]; then
                /usr/local/sbin/backup-homes.sh --recover || { echo "❌ a VM may still be frozen (\$(cat /run/home-backup.frozen)): thaw it, then rerun"; exit 1; }
            fi
            echo "⚠️  home-backup.timer is OFF after rollback (re-enable by hand once a lock-aware manager runs)"
        }
        rollback_release "$DEPLOY_PATH" "$RESTART_CMD" "\${TARGET}" "$GATE check sandbox-manager" drain_backups
        for i in \$(seq 1 30); do
            curl -sf http://127.0.0.1:$PORT/health >/dev/null 2>&1 && { echo "✅ healthy"; exit 0; }
            sleep 1
        done
        echo "❌ rollback health check failed"; pm2 logs sandbox-manager --lines 40 --nostream; exit 1
EOF
    log "Rollback complete!"
}

setup() {
    log "Scaffolding $SERVER..."
    ssh "$SERVER" "$PROC DEPLOY_PATH='$DEPLOY_PATH' bash -s" <<'EOF'
        set -e
        mkdir -p "$DEPLOY_PATH/releases" "$DEPLOY_PATH/shared" /var/log/todoforai
        if ! command -v pm2 >/dev/null 2>&1; then
            echo "Installing Node.js + PM2..."
            curl -fsSL https://deb.nodesource.com/setup_20.x | bash -
            apt-get install -y nodejs
            npm install -g pm2
            pm2 startup systemd -u root --hp /root
        fi
        if [ ! -f "$DEPLOY_PATH/shared/.env" ]; then
            cat > "$DEPLOY_PATH/shared/.env" <<'ENVEOF'
BIND_ADDR=0.0.0.0:8200
DATA_DIR=/data
USER_HOMES_DIR=/data/user-homes
CONTAINERD_NAMESPACE=sandbox
SANDBOX_SNAPSHOTTER=devmapper
SANDBOX_ROOTFS_IMAGE=docker.io/library/sandbox-rootfs:dev
DRAGONFLY_URL=redis://CHANGE_ME
BACKEND_URL=https://api.todofor.ai
BACKEND_ADMIN_API_KEY=CHANGE_ME
NOISE_BACKEND_HOST=CHANGE_ME
NOISE_BACKEND_PORT=CHANGE_ME
BRIDGE_PORT=CHANGE_ME
X_CLIENT_ID=
X_CLIENT_SECRET=
ENVEOF
            echo "Created default shared/.env — edit it before deploying."
        fi
        echo "Done. Provision the host stack with scripts/spike-kata-fc.sh, then ./deploy.sh"
EOF
    log "Server setup complete!"
}

status()   { pm2_status 'sandbox-manager' "$DEPLOY_PATH"; }
logs()     { pm2_app_logs 'sandbox-manager'; }
releases() { list_releases "$DEPLOY_PATH"; }

case "${1:-deploy}" in
    deploy)    deploy ;;
    rollback)  rollback "$@" ;;
    status)    status ;;
    logs)      logs ;;
    releases)  releases ;;
    setup)     setup ;;
    preflight) preflight ;;
    *)         echo "Usage: $0 {deploy|rollback|status|logs|releases|setup|preflight}" ;;
esac

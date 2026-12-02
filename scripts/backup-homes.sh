#!/usr/bin/env bash
# Nightly off-host backup of every per-user home.img (the cloud VMs' /root and
# /home, the only persistent data in a VM).
#
# 1. Mirror: changed images are copied (sparse) into $MIRROR/homes/, the same
#    tree as $HOMES (no name flattening: no two images share a mirror file).
#    A copy enters the mirror only if it is provably consistent, else the
#    previous mirror copy stays and the run fails (no retention):
#    - attached (running VM): exactly one loop, owned by one running task;
#      its /root is fsfrozen and the loop flushed on the host (Firecracker
#      drops guest flushes and the loop is buffered: without the flush
#      home.img is stale and changes mid-copy). Same loop, same task and
#      unchanged inode/size/mtime/ctime after the copy.
#    - not attached: the slot directory's flock (the manager holds it from
#      creating/resizing an image through its loop attach; user delete takes
#      it too and renames the slot away first) is held for the
#      whole check and copy, so the image stays detached and untouched.
#    - an image whose create/resize died (.home-maint left) is refused.
#    - a detached copy is kept only if `e2fsck -fn` passes on it (a base
#      create interrupted before mkfs leaves an unformatted file, no marker).
#    Every image: the slot directory is the one locked, before and after.
#    Unchanged = same dev/inode/size/mtime/ctime as at the last accepted copy
#    (state in $STATE/sigs; attached loops are flushed before comparing).
#    The owner (the one running task instance on that loop) is re-checked
#    after the freeze and after the copy.
#    Flat <name>.img files of the pre-tree layout (copied unverified) move
#    to $MIRROR.legacy, uploaded once as a separate `homes-legacy` snapshot
#    (never forgotten), and are never in a `homes` snapshot.
#    Nothing is pruned from the mirror: entries of deleted images (and flat
#    files of the old layout) stay until removed by hand.
# 2. restic backs up the whole mirror (unchanged files are skipped by
#    metadata; the images are sparse, their zero runs dedupe to one chunk),
#    one snapshot per night, tagged `homes` only after a clean run (else
#    `homes-partial`), then applies retention (only after a clean run).
# Mirror paths: homes/<userId>/home.img (private VM),
# homes/<userId>/orgs/<orgId>/home.img (team VM),
# homes/<userId>/orgs/<orgId>/home.img.archived-<ts> (archived team disk).
# Absorb metadata is under $MIRROR/meta: restore the verified post-absorb
# fence and floor with the image, then follow docs/vm-fence-repair.md. Old
# image paths remain in the mirror; do not restore a moved Private path.
# The mirror keeps every old image (a deleted user's too), so a path being in
# a snapshot proves nothing. Restore a private path only when that snapshot's
# manifest.tsv lists it as `private` (live and captured in that run), and the
# snapshot has neither meta/<userId>/absorbed-into nor
# meta/<userId>/absorb-transitional. Then:
#   restic restore <snapshot> --include <MIRROR>/homes/<userId>/home.img --target /tmp/r
#
# A VM is recorded in $REC (atomically, before freezing) and thawed on every
# exit path; after SIGKILL the unit's ExecStopPost runs `--recover`. The record
# is only removed once the thaw is confirmed or the task instance is gone.
#
# Config: /etc/default/home-backup (RESTIC_REPOSITORY, RESTIC_PASSWORD_FILE,
# optional RESTIC_* env). Without it this is a no-op, so deploy can always
# install the timer. Installed by deploy.sh as home-backup.{service,timer}.
set -euo pipefail
export LC_ALL=C                              # error texts below are matched

# --- freeze record / recovery (no config needed) ---
readonly REC=/run/home-backup.frozen   # fixed, readonly (no override: every --recover must find it)
# While a VM may be frozen: "<containerd address> <ns> <task> <pid> <exec-id> <home fs id>".
# Recovery talks to exactly that containerd and thaws only that filesystem.
# One run (or --recover) per host, whatever the env. Children inherit the lock
# fd: after a SIGKILL outside systemd (which kills the whole cgroup) wait for them.
exec 9>>/run/home-backup.lock
flock -w 300 9 || { echo "home-backup: /run/home-backup.lock still held after 300 s" >&2; exit 1; }
ctrx() { timeout -k 5 20 ctr --address "$CA" "$@" </dev/null; }   # every containerd RPC is bounded (KILL 5 s after TERM)
# Task provably gone: the lookup of that container, or of its task, says not
# found. A missing row in `ctr t ls` is not proof (containerd omits tasks whose
# state is Unavailable), nor is "not found" from anything else.
task_gone() { local o; o=$(ctrx -n "$1" t ps "$2" 2>&1) && return 1
    [[ $o == "ctr: container \"$2\" in namespace \"$1\": not found" || $o == "ctr: no running task found: "* ]]; }
# Guest side. gid = identity of the filesystem /root names: "<maj:min>:<bytes>"
# of the one ext4 virtio disk mounted there (exactly one mount at /root, so no
# overmount; its size is checked against the host image). Exit 77 if not.
# The identity is that of fd 3 (/root opened once), and fsfreeze acts on the
# same fd, so a mount change between the check and the ioctl can't redirect it.
GID='gid() { vb=$(awk "\$2==\"virtblk\"{print \$1}" /proc/devices); set -- $(awk "\$5==\"/root\"{for(i=7;\$i!=\"-\";i++);print \$3, \$4, \$(i+1), \$(i+2)}" /proc/self/mountinfo); [ $# -eq 4 ] && [ "$2" = / ] && [ "$3" = ext4 ] && [ -n "$vb" ] && [ "${1%%:*}" = "$vb" ] || return 77; case $4 in /dev/vd*) ;; *) return 77;; esac; [ "$(stat -L -c %d /proc/self/fd/3)" = $(( ${1%%:*} * 256 + ${1#*:} )) ] || return 77; s=$(cat "/sys/dev/block/$1/size") && [ -n "$s" ] || return 77; echo "$1:$((s * 512))"; }; '
# Under one guest lock /run/bkl: freeze of exec $1 does nothing once cancelled
# (/run/bkc-$1, 75), nor if /root is not filesystem $2 (77) or already frozen
# by someone else (EBUSY, 76); 78 = /root changed under the freeze. Thaw of
# $1 cancels it and thaws /root only if it is still filesystem $2; `fsfreeze
# -u` exiting 0, or EINVAL (not frozen), counts as thawed. Guest files are
# never taken as evidence of the filesystem state. (flock, fsfreeze: util-linux.)
GFREEZE=$GID'exec 8>/run/bkl && flock 8 || exit 1; [ -d /root ] && [ -r /root ] || exit 77; exec 3</root; [ -e "/run/bkc-$1" ] && exit 75; [ "$(gid)" = "$2" ] || exit 77; e=$(fsfreeze -f /proc/self/fd/3 2>&1) || case $e in *"resource busy"*) exit 76;; *) echo "$e" >&2; exit 1;; esac; [ "$(gid)" = "$2" ] || exit 78'
# $3 = lock: cancel first (a failed cancel keeps the record: a late freeze
# stays possible); nolock = fallback when the guest lock can't be had.
GTHAW=$GID'c=1; if [ "$3" = lock ]; then exec 8>/run/bkl && flock -w 10 8 || exit 1; touch "/run/bkc-$1"; c=$?; fi; exec 3</root || exit 1; [ "$(gid)" = "$2" ] || { echo "/root is not the frozen filesystem $2" >&2; exit 1; }; o=$(fsfreeze -u /proc/self/fd/3 2>&1) || case $o in *"Invalid argument"*) ;; *) echo "$o" >&2; exit 1;; esac; exit $c'
recover() {
    [ -e "$REC" ] || return 0
    local CA ns c pid x id i
    read -r CA ns c pid x id < "$REC" && [ -n "$id" ] && [[ $CA == /* ]] || { echo "home-backup: unreadable freeze record $REC" >&2; return 1; }
    for i in 1 2 3 4 5; do
        if task_gone "$ns" "$c"; then rm -- "$REC" && return 0; break; fi
        # The freeze exec may still be starting or running: kill it, then
        # cancel + thaw in the guest (see THAW).
        ctrx -n "$ns" t kill --exec-id "$x" -s KILL "$c" >/dev/null 2>&1 || true
        # Locked: cancel + thaw. Failing that (guest lock busy, /run full):
        # thaw anyway, but keep the record and retry (a late freeze is not
        # ruled out).
        if ! ctrx -n "$ns" t exec --exec-id "bku$RANDOM$RANDOM" "$c" sh -c "$GTHAW" _ "$x" "$id" lock >/dev/null 2>&1; then
            ctrx -n "$ns" t exec --exec-id "bku$RANDOM$RANDOM" "$c" sh -c "$GTHAW" _ "$x" "$id" nolock >/dev/null 2>&1 || true
            sleep 2; continue
        fi
        rm -- "$REC" && return 0; break
    done
    echo "home-backup: THAW NOT CONFIRMED, $c may still be frozen (record kept: $REC)" >&2; return 1
}
if [ "${1:-}" = --recover ]; then recover; exit; fi

CONF=/etc/default/home-backup
[ -r "$CONF" ] || { echo "home-backup: $CONF missing, not configured"; exit 0; }
set -a; . "$CONF"; set +a

HOMES=${USER_HOMES_DIR:-/data/user-homes}
MIRROR=${MIRROR_DIR:-/data/home-backup-mirror}
MIRROR=${MIRROR%/}
STAGE=$MIRROR.staging                       # outside the backup root, same filesystem (checked)
STATE=${HOME_BACKUP_STATE:-/var/lib/home-backup}
NS=${CONTAINERD_NAMESPACE:-sandbox}
CA=${CONTAINERD_ADDRESS:-/run/containerd/containerd.sock}   # pinned for every RPC and in the freeze record
[[ $CA == /* && $CA != *[[:space:]]* ]] || { echo "home-backup: CONTAINERD_ADDRESS must be an absolute socket path" >&2; exit 1; }
H=$MIRROR/homes
[ -d "$HOMES" ] || { echo "home-backup: $HOMES missing" >&2; exit 1; }
recover || exit 1                            # a VM left frozen by an earlier run
mkdir -p "$H" "$STATE"
# Only ever delete a staging dir this script made (marker inside).
if [ -e "$STAGE" ] || [ -L "$STAGE" ]; then
    [ -d "$STAGE" ] && [ ! -L "$STAGE" ] && [ -f "$STAGE/.home-backup-staging" ] || { echo "home-backup: $STAGE exists and is not ours, refusing" >&2; exit 1; }
    rm -rf -- "$STAGE"
fi
mkdir "$STAGE" && : > "$STAGE/.home-backup-staging"
TMP=$STAGE/copy
[ "$(stat -c %d "$STAGE")" = "$(stat -c %d "$H")" ] || { echo "home-backup: $STAGE and $H on different filesystems" >&2; exit 1; }
rm -f -- "$MIRROR"/*.img.tmp                 # partial copies of a killed pre-tree run

on_exit() { local rc=$?; rm -f "$TMP" || true; recover || rc=1; exit "$rc"; }
trap on_exit EXIT
trap 'exit 130' INT TERM HUP

# Images under $HOMES (relative paths). Top-level ~del-<userId>-<ts> are
# tombstones of a (possibly crashed) user delete ('~' is never in a user id):
# never backed up. A traversal error fails the run.
images() {
    local r
    find -H "$HOMES" -mindepth 2 -maxdepth 4 -type f -name 'home.img*' -printf '%P\n' | while IFS= read -r r; do
        [[ $r == '~'* ]] && continue
        if [[ $r =~ ^[^/]+/home\.img$ || $r =~ ^[^/]+/orgs/[^/]+/home\.img(\.archived-[^/]+)?$ ]]; then printf '%s\n' "$r"; fi
    done
}
absent() { local o; o=$(stat -c %n -- "$1" 2>&1) && return 1; [[ $o == *"No such file or directory" ]]; }   # provably
sig() { stat -c '%d %i %s %y %z' -- "$1"; }
# State entry = source signature + the identity of the mirror file it was
# accepted into: a mirror restored/replaced behind the state is recopied.
dsig() { stat -c '%d %i %s %y %z' -- "$dst" 2>/dev/null || echo none; }
# Loops whose backing file is this file, by device:inode (path aliases such as
# bind mounts match too). Fails on any probe error and if any bound loop's
# backing identity is unreadable or malformed (it could be this file). Fields are
# compared as numbers: some util-linux versions pad BACK-MAJ:MIN.
attached() {
    local id j
    id=$(stat -c '%Hd:%Ld %i' -- "$1") && j=$(losetup -l -J -O NAME,BACK-MAJ:MIN,BACK-INO) || return 1
    [ -n "$j" ] || return 0                       # no loops bound
    # n(max): a decimal (padding, leading zeros ok) not above max (uint32 for
    # maj/min, uint64 for the inode, as the kernel and the Go side), as a string.
    jq -r --arg id "$id" 'def n($max): tostring | gsub("^\\s+|\\s+$"; "") | sub("^0+(?=[0-9])"; "")
            | if test("^[0-9]+$") and (length < ($max | length) or (length == ($max | length) and . <= $max)) then . else error("malformed loop identity") end;
        def mm: if type == "string" then split(":") else error("malformed loop identity") end
            | if length == 2 then "\(.[0] | n("4294967295")):\(.[1] | n("4294967295"))" else error("malformed loop identity") end;
        .loopdevices | if type == "array" then . else error("malformed losetup output") end
        | map({name, k: "\(.["back-maj:min"] | mm) \(.["back-ino"] | n("18446744073709551615"))"})
        | .[] | select(.k == $id) | .name' <<<"$j"
}
# The loop a VM's home volume is on: recorded by the manager in $VOLS/<id>/loop,
# for older VMs only in Kata's direct-volume metadata.
VOLS=/run/sandbox-manager/home-volumes
task_loop() {
    local l
    l=$(cat "$VOLS/$1/loop" 2>/dev/null || true)
    [[ $l == /dev/loop[0-9]* ]] || l=$(jq -r .device "/run/kata-containers/shared/direct-volumes/$(printf %s "$VOLS/$1" | base64 -w0)/mountInfo.json" 2>/dev/null || true)
    [[ $l == /dev/loop[0-9]* ]] && printf '%s\n' "$l"
}
# The one running task instance whose home volume is loop $1: "<task> <pid>".
owner_of() {
    local tl t pid st l found=
    tl=$(ctrx -n "$NS" t ls) || return 1
    while read -r t pid st; do
        [ "$st" = RUNNING ] || continue
        l=$(task_loop "$t") || continue
        [ "$l" = "$1" ] || continue
        [ -z "$found" ] || return 1               # two tasks claim the loop
        found="$t $pid"
    done < <(tail -n +2 <<<"$tl")
    [ -n "$found" ] && printf '%s\n' "$found"
}
# freeze <task> <pid> <image>: the guest's /root must be this image's
# filesystem (77 otherwise, nothing frozen). Record first (atomically), or do
# not freeze.
freeze() {
    local x=bkf$RANDOM$RANDOM id sz
    id=$(ctrx -n "$NS" t exec --exec-id "bki$RANDOM$RANDOM" "$1" sh -c "${GID}exec 3</root; gid") && sz=$(stat -c %s -- "$3") &&
        [[ $id =~ ^[0-9]+:[0-9]+:[0-9]+$ ]] && [ "${id##*:}" = "$sz" ] || return 77
    { printf '%s %s %s %s %s %s\n' "$CA" "$NS" "$1" "$2" "$x" "$id" > "$REC.tmp" && mv -- "$REC.tmp" "$REC"; } || return 1
    ctrx -n "$NS" t exec --exec-id "$x" "$1" sh -c "$GFREEZE" _ "$x" "$id"
    local rc=$?; case $rc in 75|76|77) rm -- "$REC" || rc=1;; esac      # we froze nothing
    return "$rc"
}
ms() { echo $(( $(date +%s%N) / 1000000 )); }

# Restore of an absorbed disk needs its private fence and shrink floor from
# the same snapshot. Stage metadata on both sides of the image pass; never
# promote if the marker set or content changed, or a copied inode disagrees.
capture_meta() {
    local dest=$1 r before after
    mkdir -p -- "$dest" || return 1
    find -H "$HOMES" -mindepth 2 -maxdepth 4         \( -name absorbed-into -o -name absorbed-private-mib \) -printf '%P\0' > "$dest.paths" || return 1
    : > "$dest.sigs" || return 1
    while IFS= read -r -d '' r; do
        [[ $r == '~'* ]] && continue
        [[ $r =~ ^[A-Za-z0-9_.-]{1,128}/absorbed-into$ || $r =~ ^[A-Za-z0-9_.-]{1,128}/orgs/[A-Za-z0-9_.-]{1,128}/absorbed-private-mib$ ]] || continue
        [[ -f $HOMES/$r && ! -L $HOMES/$r ]] || return 1
        before=$(sig "$HOMES/$r") && mkdir -p -- "$dest/${r%/*}" &&
            cp --preserve=timestamps -- "$HOMES/$r" "$dest/$r" && after=$(sig "$HOMES/$r") &&
            [[ $before == "$after" ]] && printf '%s\t%s\n' "$r" "$before" >> "$dest.sigs" || return 1
    done < "$dest.paths"
    LC_ALL=C sort -o "$dest.sigs" -- "$dest.sigs"
}
meta_unchanged() {
    cmp -s -- "$1.sigs" "$2.sigs" && diff -qr -- "$1" "$2" >/dev/null
}
mark_transitional() {
    local fence=$1 uid=$2 org=$3 phase=$4 stamp epoch age
    stamp=$(stat -c %Y -- "$fence") && epoch=$(date +%s) || return 1
    age=$((epoch - stamp)); if (( age < 0 )); then age=0; fi
    printf 'org=%s state=%s\n' "$org" "$phase" > "${fence%/*}/absorb-transitional" || return 1
    printf 'home-backup: WARN absorb transitional uid=%s org=%s state=%s age_seconds=%s\n' "$uid" "$org" "$phase" "$age" >&2
}
validate_meta_fence() {
    local meta=$1 fence=$2 u org id team private ino bytes floor value phase=
    u=${fence%/*}; u=${u##*/}
    value=$(cat -- "$fence") || return 1
    [[ $value =~ ^([A-Za-z0-9_.-]{1,128})[[:blank:]](0|[1-9][0-9]{0,19}|deleting|deleted)$ ]] || return 1
    org=${BASH_REMATCH[1]} id=${BASH_REMATCH[2]}
    [[ $org != . && $org != .. ]] || return 1
    team=$u/orgs/$org private=$u/home.img
    floor=
    if [[ -f $meta/$team/absorbed-private-mib ]]; then
        floor=$(cat -- "$meta/$team/absorbed-private-mib") || return 1
        [[ $floor =~ ^[1-9][0-9]{0,12}$ ]] || return 1
    fi
    if [[ $id == 0 || $id == deleted ]]; then
        [[ -z ${live[$private]:-} && ! -e $HOMES/$private && ! -L $HOMES/$private && -z $floor ]] || return 1
        return 0
    elif [[ $id == deleting ]]; then
        [[ -z ${live[$private]:-} && ! -e $HOMES/$private && ! -L $HOMES/$private ]] || return 1
        phase=deleting
    elif [[ -n ${live[$private]:-} ]]; then
        # A pending fence pins the still-unmoved Personal inode. The
        # target may still be in place or already archived; floor is optional.
        read -r _ ino bytes _ <<<"${now[$private]:-}"
        [[ $ino == "$id" && $bytes =~ ^[1-9][0-9]{0,17}$ ]] || return 1
        if [[ -n ${live[$team/home.img]:-} ]]; then
            read -r _ ino _ <<<"${now[$team/home.img]:-}"
            [[ -n $ino && $ino != "$id" ]] || return 1
        fi
        phase=pending
    else
        [[ ! -e $HOMES/$private && ! -L $HOMES/$private && -n ${live[$team/home.img]:-} ]] || return 1
        read -r _ ino bytes _ <<<"${now[$team/home.img]:-}"
        [[ $ino == "$id" && $bytes =~ ^[1-9][0-9]{0,17}$ && -n $floor ]] &&
            (( floor <= (bytes - 1) / 1048576 + 1 )) || return 1
    fi
    if [[ -n $phase ]]; then mark_transitional "$fence" "$u" "$org" "$phase" || return 1; fi
    matched[$team]=1
}
# Run with dotglob in a subshell: valid user and org IDs may start with a dot.
meta_matches_images() (
    shopt -s dotglob
    local meta=$1 fence team floor bad=0
    local -A matched=()
    for fence in "$meta"/*/absorbed-into; do
        [ -f "$fence" ] || continue
        validate_meta_fence "$meta" "$fence" || bad=1
    done
    for floor in "$meta"/*/orgs/*/absorbed-private-mib; do
        [ -f "$floor" ] || continue
        team=${floor#"$meta"/}; team=${team%/*}
        [[ -n ${matched[$team]:-} ]] || return 1
    done
    return "$bad"
)
publish_meta() {
    local previous=
    # Keep the old generation outside the auto-cleared staging tree. If
    # publication or rollback fails, never unlink the previous good tree.
    if [[ -e $MIRROR/meta || -L $MIRROR/meta ]]; then
        previous=$(mktemp -d -- "$MIRROR.meta-prev.XXXXXXXX") || return 1
        mv --no-copy -T -- "$MIRROR/meta" "$previous/meta" || return 1
    fi
    if ! { { [[ -z $previous ]] || sync -- "$previous" "$MIRROR"; } && sync -- "$STAGE/meta" && mv --no-copy -T -- "$STAGE/meta" "$MIRROR/meta" && sync -- "$MIRROR"; }; then
        if [[ -n $previous ]]; then
            if [[ ! -e $MIRROR/meta && ! -L $MIRROR/meta ]]; then
                mv --no-copy -T -- "$previous/meta" "$MIRROR/meta" || true
                sync -- "$MIRROR" || true
            fi
            echo "home-backup: previous absorb metadata retained in $MIRROR/meta or $previous/meta" >&2
        fi
        return 1
    fi
    if [[ -n $previous ]] && ! rm -rf -- "$previous"; then
        echo "home-backup: WARN could not clean up previous absorb metadata at $previous" >&2
    fi
}
reconcile_meta() {
    if [[ -z $meta_before ]] || ! capture_meta "$STAGE/meta" ||
        ! meta_unchanged "$STAGE/meta-before" "$STAGE/meta" || ! meta_matches_images "$STAGE/meta"; then
        echo "home-backup: absorb metadata changed or does not match copied images; kept previous metadata" >&2
        return 1
    fi
    publish_meta || { echo "home-backup: publishing absorb metadata failed" >&2; return 1; }
}
meta_before=ok
capture_meta "$STAGE/meta-before" || meta_before=

declare -A prev=() now=() seen=()
[ -r "$STATE/sigs" ] && while IFS=$'\t' read -r s r; do [ -n "$r" ] && prev[$r]=$s; done < "$STATE/sigs"

copied=0 failed=0 unfrozen=0
declare -A captured=()   # copied or verified unchanged in this run: "<dev> <ino> <birth>"
ident() { local i; i=$(stat -c '%d %i %w' -- "$1") && [[ $i != *' -' ]] && printf '%s\n' "$i"; }   # birth ns: an inode reused after unlink differs
reject() { unfrozen=$((unfrozen+1)); rm -f "$TMP"; [ -n "${prev[$r]:-}" ] && [ -e "$dst" ] && now[$r]=${prev[$r]}
    echo "home-backup: not consistent ($1), $([ -e "$dst" ] && echo kept previous mirror || echo NO mirror copy): $r" >&2; }
# One image, with fd 8 open on its slot directory. The manager holds flock on
# that directory while it creates, resizes or attaches the image (and leaves
# .home-maint there if it died mid-way): holding it here, a detached image stays
# detached and untouched for the whole copy.
slot_same() { [ "$(stat -L -c '%d %i' /proc/self/fd/8 2>&1)" = "$(stat -c '%d %i' "${img%/*}" 2>&1)" ]; }
one() {
    flock -w 120 8 || { reject "slot busy (manager create/resize/attach)"; return; }
    slot_same || { reject "slot directory replaced"; return; }
    a=$(attached "$img") || { reject "loop probe failed"; return; }
    absent "${img%/*}/.home-maint" || { reject "interrupted manager create/resize (.home-maint), or its lookup failed"; return; }
    o= c= l=
    if [ -n "$a" ]; then
        [ "$(wc -l <<<"$a")" -eq 1 ] || { reject "attached to several loops"; return; }
        l=$a
        o=$(owner_of "$l") || { reject "attached, no unique running owner"; return; }
        c=${o% *}
        blockdev --flushbufs "$l" || { reject "loop flush failed"; return; }
    fi
    s=$(sig "$img") || { reject "stat failed"; return; }
    if [ -e "$dst" ] && [ "${prev[$r]:-}" = "$s|$(dsig)" ]; then now[$r]=${prev[$r]}; captured[$r]=$(ident "$img"); return; fi   # unchanged since accepted copy
    mkdir -p "${dst%/*}"
    if [ -n "$c" ]; then
        t0=$(ms)
        freeze "$c" "${o#* }" "$img" 2>/dev/null; fr=$?
        [ "$fr" -ne 76 ] || { reject "guest /root already frozen by another tool (left as is)"; return; }
        [ "$fr" -ne 77 ] || { reject "guest /root is not this image's filesystem, or its identity is unreadable"; return; }
        [ "$fr" -eq 0 ] || { recover || exit 1; reject "freeze failed"; return; }
        blockdev --flushbufs "$l" || { recover || exit 1; reject "loop flush failed"; return; }
        [ "$(attached "$img" || echo X)" = "$a" ] && [ "$(owner_of "$l" || echo X)" = "$o" ] ||
            { recover || exit 1; reject "owner changed"; return; }
    fi
    pre=$(sig "$img") || pre=
    if cp --sparse=always --preserve=timestamps "$img" "$TMP"; then
        post=$(sig "$img"); a2=$(attached "$img" || echo PROBE-FAILED)
        ok=1
        [ -n "$pre" ] && [ "$pre" = "$post" ] || ok=
        [ "$a2" = "$a" ] || ok=
        [ -z "$o" ] || [ "$(owner_of "$l" || echo X)" = "$o" ] || ok=
    else ok=; rm -f "$TMP"; failed=$((failed+1)); echo "home-backup: copy failed: $r" >&2; fi
    if [ -n "$c" ]; then recover || exit 1; echo "home-backup: froze $c for $(( $(ms) - t0 )) ms: $r"; fi
    slot_same || ok=
    # A detached image must hold a clean ext4: a create interrupted between
    # truncate and mkfs (e.g. by the manager switch) leaves an unformatted or
    # half-formatted file that would otherwise look stable and get accepted.
    if [ -n "$ok" ] && [ -z "$a" ] && ! e2fsck -fn "$TMP" >/dev/null 2>&1; then reject "detached image fails e2fsck -fn (unformatted, half-formatted or not cleanly unmounted)"; return; fi
    if [ -z "$ok" ]; then [ ! -e "$TMP" ] || reject "changed, (de)attached or slot replaced during copy"
    # durable before its signature is recorded; rename only (never a copy over
    # the previous mirror file)
    elif sync -- "$TMP" && mv --no-copy -T -- "$TMP" "$dst" && sync -- "${dst%/*}"; then now[$r]="$pre|$(dsig)"; captured[$r]=$(ident "$img"); copied=$((copied+1))
    else failed=$((failed+1)); rm -f "$TMP"; echo "home-backup: publishing failed: $r" >&2; fi
    :
}
list=$(images) || { echo "home-backup: enumerating $HOMES failed" >&2; exit 1; }
# fd 3: commands in the body (ctr exec) must not eat the list from stdin
while IFS= read -r r <&3; do
    [ -n "$r" ] || continue
    img=$HOMES/$r dst=$H/$r
    [ -e "$img" ] || continue                # deleted since enumeration
    seen[$r]=1
    # errexit is off inside one (|| context): every step there is checked.
    one 8<"${img%/*}" || { [ ! -e "$img" ] || reject "cannot open slot directory"; }
done 3<<<"$list"

# An image that appeared during the run (e.g. a VM created or a disk moved to
# a path not yet enumerated) is missing from this mirror:
# fail, and keep every old mirror file so the snapshot still holds the disk.
list2=$(images) || { echo "home-backup: enumerating $HOMES failed" >&2; exit 1; }
declare -A live=()
while IFS= read -r r; do
    [ -n "$r" ] && live[$r]=1
    [ -n "$r" ] && [ -z "${seen[$r]:-}" ] && { failed=$((failed+1)); echo "home-backup: appeared during run, not mirrored: $r" >&2; }
done <<<"$list2"
[ "${#seen[@]}" -gt 0 ] || { failed=$((failed+1)); echo "home-backup: no images under $HOMES" >&2; }
reconcile_meta || failed=$((failed+1))
# Positive restore authority for this snapshot: live paths captured this run,
# with their role, whose live image is still the captured file (dev, inode and
# birth time: a slot deleted and recreated after its copy is left out and the
# run is partial). Written in full every run (atomic, synced before restic).
publish_manifest() {
    local r role id m=$STAGE/manifest.tsv bad=0
    { printf '# path\trole (live and captured by run %s)\n' "$(date -u +%FT%TZ)"
      for r in "${!captured[@]}"; do
          [ -n "${live[$r]:-}" ] || continue
          id=$(ident "$HOMES/$r" 2>/dev/null) && [ -n "${captured[$r]}" ] && [ "$id" = "${captured[$r]}" ] ||
              { echo "home-backup: $r replaced after its copy, not in manifest" >&2; bad=1; continue; }
          case $r in */orgs/*/home.img.archived-*) role=archived;; */orgs/*/home.img) role=team;; */home.img) role=private;; *) continue;; esac
          printf '%s\t%s\n' "$r" "$role"
      done > "$m.unsorted"; } > "$m" && LC_ALL=C sort "$m.unsorted" >> "$m" && rm -f -- "$m.unsorted" &&
        sync -- "$m" && mv --no-copy -T -- "$m" "$MIRROR/manifest.tsv" && sync -- "$MIRROR" && return "$bad"
}
publish_manifest || { failed=$((failed+1)); echo "home-backup: publishing manifest.tsv failed" >&2; }
clean=; [ "$failed" -eq 0 ] && [ "$unfrozen" -eq 0 ] && clean=1
# Nothing is ever pruned: the mirror entry of a deleted or unseen image stays
# (removing it is a manual step), so a partial view of $HOMES can't lose data.
for r in "${!prev[@]}"; do [ -n "${now[$r]:-}" ] || now[$r]=${prev[$r]}; done
st=; for r in "${!now[@]}"; do st+="${now[$r]}"$'\t'"$r"$'\n'; done
printf '%s' "$st" > "$STATE/sigs.tmp" && mv -- "$STATE/sigs.tmp" "$STATE/sigs" ||
    { failed=$((failed+1)) clean=; echo "home-backup: writing $STATE failed" >&2; }
echo "home-backup: mirrored $copied changed image(s), $failed failed, $unfrozen unfrozen"

restic cat config >/dev/null 2>&1 || restic init
# Pre-tree flat images: out of the verified tree (same filesystem: a rename),
# kept off-host under their own tag until removed by hand.
L=$MIRROR.legacy
# Each migration goes into a new generation dir (never over an existing file).
if compgen -G "$MIRROR/*.img" >/dev/null; then G=$L/$(date +%Y%m%dT%H%M%S)-$$
    { mkdir -p "$L" && rm -f "$L/.uploaded" && mkdir "$G" && mv --no-copy -n -- "$MIRROR"/*.img "$G/" && ! compgen -G "$MIRROR/*.img" >/dev/null; } ||
    { failed=$((failed+1)) clean=; echo "home-backup: moving flat legacy images to $G failed" >&2; }; fi
# Receipt = id of the repository it was uploaded to (a new repo gets it again).
if [ -d "$L" ]; then
    repo=$(restic cat config --json 2>/dev/null | jq -er .id) || repo=
    if [ -z "$repo" ]; then failed=$((failed+1)) clean=; echo "home-backup: reading the restic repository id failed" >&2
    elif [ "$(cat "$L/.uploaded" 2>/dev/null)" != "$repo" ]; then
        restic backup --host sandbox --tag homes-legacy --exclude "$L/.uploaded" "$L" >/dev/null && printf '%s\n' "$repo" > "$L/.uploaded" ||
            { failed=$((failed+1)) clean=; echo "home-backup: backup of $L (homes-legacy) failed" >&2; }
    fi
fi
# Snapshots start as homes-partial; only a clean run whose restic backup
# exited 0 (3 = some files unreadable) is promoted to `homes`, the tag restore
# and the absorb gate use.
out=$(nice -n 10 ionice -c3 restic backup --json --host sandbox --tag homes-partial --read-concurrency 8 "$MIRROR") && rc=0 || rc=$?
id=$(jq -r 'select(.message_type=="summary") | .snapshot_id' <<<"$out" 2>/dev/null || true)
echo "home-backup: restic backup exit $rc, snapshot ${id:-none}"
# A bad night must not age good snapshots out: retention only after a clean run.
[ -n "$clean" ] && [ "$rc" -eq 0 ] && [ -n "$id" ] ||
    { echo "home-backup: FAILED ($failed failed, $unfrozen unfrozen, restic $rc); snapshot left as homes-partial, retention skipped" >&2; exit 1; }
restic tag --set homes "$id"
# Retagging rewrites the snapshot under a new id (original = $id): log the id
# restores must use.
nid=$(restic snapshots --json --tag homes | jq -r --arg o "$id" '.[] | select(.original == $o) | .id' | tail -1) || nid=
echo "home-backup: snapshot $id promoted to homes as ${nid:-<lookup failed: restic snapshots --tag homes, original=$id>}"
restic forget --host sandbox --tag homes --keep-daily 7 --keep-weekly 4 --keep-monthly 3 --prune
restic forget --host sandbox --tag homes-partial --keep-within 14d --prune

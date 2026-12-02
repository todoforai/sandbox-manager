#!/usr/bin/env bash
set -euo pipefail
# Load the actual metadata helpers without starting backups, freezes or restic.
script_dir=$(cd "$(dirname "$0")" && pwd)
source <(sed -n '/^sig()/p' "$script_dir/backup-homes.sh")
source <(sed -n '/^capture_meta()/,/^meta_before=/{ /^meta_before=/d; p; }' "$script_dir/backup-homes.sh")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
HOMES=$work/homes
meta=$work/meta
mkdir -p "$HOMES/u/orgs/o"
declare -A live=() now=()
rejects() { if "$@"; then echo "unexpected success: $*" >&2; exit 1; fi; }

capture_meta "$meta"
meta_matches_images "$meta"
printf 'o 42\n' > "$HOMES/u/absorbed-into"
printf '2\n' > "$HOMES/u/orgs/o/absorbed-private-mib"
capture_meta "$work/next"
rejects meta_unchanged "$meta" "$work/next"
meta=$work/next
team=u/orgs/o/home.img
live[$team]=1
now[$team]='10 42 2097152 timestamp|mirror'
meta_matches_images "$meta"
now[$team]='10 43 2097152 timestamp|mirror'
rejects meta_matches_images "$meta"
now[$team]='10 42 1048576 timestamp|mirror'
rejects meta_matches_images "$meta"
now[$team]='10 42 2097152 timestamp|mirror'
live[u/home.img]=1
rejects meta_matches_images "$meta"
unset 'live[u/home.img]'
unset 'now[$team]'
rejects meta_matches_images "$meta"
now[$team]='10 42 2097152 timestamp|mirror'
printf 'o deleted\n' > "$meta/u/absorbed-into"
rejects meta_matches_images "$meta" # orphaned floor
rm -- "$meta/u/orgs/o/absorbed-private-mib"
meta_matches_images "$meta"
printf 'o 0\n' > "$meta/u/absorbed-into"
meta_matches_images "$meta"
mkdir -p "$meta/.hidden/orgs/.team"
printf '.team 42\n' > "$meta/.hidden/absorbed-into"
rejects meta_matches_images "$meta"
printf '2\n' > "$meta/.hidden/orgs/.team/absorbed-private-mib"
live[.hidden/orgs/.team/home.img]=1
now[.hidden/orgs/.team/home.img]='10 42 2097152 timestamp|mirror'
meta_matches_images "$meta"
rm -- "$HOMES/u/absorbed-into"
ln -s nowhere "$HOMES/u/absorbed-into"
rejects capture_meta "$work/symlink"
# Exercise the exact gating step called before choosing homes vs homes-partial.
MIRROR=$work/mirror STAGE=$work/stage meta_before=ok
mkdir -p "$MIRROR/meta" "$MIRROR/homes/unrelated" "$STAGE" "$HOMES/v/orgs/p"
printf 'good\n' > "$MIRROR/meta/marker"
printf 'verified disk\n' > "$MIRROR/homes/unrelated/home.img"
rm -- "$HOMES/u/absorbed-into" "$HOMES/u/orgs/o/absorbed-private-mib"
printf 'o 42\n' > "$HOMES/u/absorbed-into"
printf 'p deleting\n' > "$HOMES/v/absorbed-into"
printf '2\n' > "$HOMES/v/orgs/p/absorbed-private-mib"
touch -d '2 days ago' "$HOMES/u/absorbed-into" "$HOMES/v/absorbed-into"
live[u/home.img]=1
now[u/home.img]='10 42 2097152 timestamp|mirror'
now[$team]='10 43 2097152 timestamp|mirror'
reset_capture() {
    rm -rf -- "$STAGE/meta" "$STAGE/meta-before"
    capture_meta "$STAGE/meta-before"
}
# Warn every invocation for both journals; keep the exact payloads and age.
for night in 1 2; do
    reset_capture
    reconcile_meta 2> "$work/warn"
    for entry in 'u o pending' 'v p deleting'; do
        read -r uid org phase <<<"$entry"
        age=$(sed -n "s/^home-backup: WARN absorb transitional uid=$uid org=$org state=$phase age_seconds=//p" "$work/warn")
        [[ $age =~ ^[0-9]+$ ]] && (( age >= 172800 ))
        cmp -- "$HOMES/$uid/absorbed-into" "$MIRROR/meta/$uid/absorbed-into"
        [[ $(cat "$MIRROR/meta/$uid/absorb-transitional") == "org=$org state=$phase" ]]
    done
done
# Run the actual restore guard against the path listing of the staged snapshot.
restore_guard=$(sed -n '/^   \[\[ "\$fencePath"/,/^   fi/p' "$script_dir/../docs/vm-fence-repair.md")
[[ -n $restore_guard ]]
snapshot_paths=$(find "$MIRROR/meta" -type f -printf '/mirror/meta/%P\n')
for uid in u v; do
    fencePath=/mirror/meta/$uid/absorbed-into uid=$uid snapshot_paths=$snapshot_paths rejects bash -c "$restore_guard"
done
fencePath=/wrong/meta/u/absorbed-into uid=u snapshot_paths=$snapshot_paths rejects bash -c "$restore_guard"

# Invalid provenance and between-capture drift fail the gate without publishing
# new metadata or touching unrelated mirrored images. Same-content metadata
# rewrites are drift too. Reject a rewrite during the individual read.
reset_capture
now[u/home.img]='10 99 2097152 timestamp|mirror'
rejects reconcile_meta 2> "$work/warn"
grep -qF 'WARN absorb transitional uid=v org=p state=deleting' "$work/warn"
now[u/home.img]='10 42 2097152 timestamp|mirror'
now[$team]='10 42 2097152 timestamp|mirror'
rejects meta_matches_images "$STAGE/meta"
now[$team]='10 43 2097152 timestamp|mirror'
# Accept an already archived target, but never a deleting fence with a private disk.
unset 'live[$team]'
meta_matches_images "$STAGE/meta" 2> "$work/warn"
grep -qF 'WARN absorb transitional uid=u org=o state=pending' "$work/warn"
live[$team]=1
printf 'o deleting\n' > "$STAGE/meta/u/absorbed-into"
rejects meta_matches_images "$STAGE/meta"
reset_capture
printf 'o deleting\n' > "$HOMES/u/absorbed-into"
rejects reconcile_meta
reset_capture
touch -d @123 "$HOMES/u/absorbed-into"
rejects reconcile_meta
cp() { command cp "$@" && touch -d @124 "$HOMES/u/absorbed-into"; }
rejects capture_meta "$work/changing"
unset -f cp
[[ $(cat "$MIRROR/meta/u/absorbed-into") == 'o 42' ]]
[[ $(cat "$MIRROR/homes/unrelated/home.img") == 'verified disk' ]]
# Completing the move removes the backup-only transitional marker on next run.
printf 'o 42\n' > "$HOMES/u/absorbed-into"
printf '2\n' > "$HOMES/u/orgs/o/absorbed-private-mib"
unset 'live[u/home.img]'
now[$team]='10 42 2097152 timestamp|mirror'
reset_capture
reconcile_meta 2> "$work/warn"
[[ ! -e $MIRROR/meta/u/absorb-transitional ]]
snapshot_paths=$(find "$MIRROR/meta" -type f -printf '/mirror/meta/%P\n')
fencePath=/mirror/meta/u/absorbed-into uid=u snapshot_paths=$snapshot_paths bash -c "$restore_guard"
[[ -e $MIRROR/meta/v/absorb-transitional ]]

mkdir -p "$STAGE/meta"
printf 'good\n' > "$MIRROR/meta/marker"
printf 'new\n' > "$STAGE/meta/marker"
mv() {
    for arg; do if [[ $arg == "$STAGE/meta" ]]; then return 1; fi; done
    command mv "$@"
}
rejects publish_meta
[[ $(cat "$MIRROR/meta/marker") == good ]]
unset -f mv
sync() {
    for arg; do if [[ $arg == "$MIRROR.meta-prev."* ]]; then return 1; fi; done
    command sync "$@"
}
rejects publish_meta
[[ $(cat "$MIRROR/meta/marker") == good ]]
unset -f sync
publish_meta
[[ $(cat "$MIRROR/meta/marker") == new ]]
mkdir -p "$STAGE/meta"
printf 'latest\n' > "$STAGE/meta/marker"
sync() { if [[ $# == 2 && $2 == "$MIRROR" ]]; then return 1; fi; command sync "$@"; }
rejects publish_meta
[[ $(cat "$MIRROR/meta/marker") == latest ]]
grep -Fqx 'new' "$MIRROR".meta-prev.*/meta/marker
unset -f sync

# manifest.tsv: a deleted user's retained mirror image is never authorized.
source <(sed -n '/^publish_manifest()/,/^}/p' "$script_dir/backup-homes.sh")
STAGE=$work/stage MIRROR=$work/mirror
mkdir -p "$STAGE" "$MIRROR/homes/gone" && : > "$MIRROR/homes/gone/home.img"
mkdir -p "$HOMES/v/orgs/o" "$HOMES/w"
for r in v/home.img v/orgs/o/home.img w/home.img; do : > "$HOMES/$r"; done
source <(sed -n '/^ident()/p' "$script_dir/backup-homes.sh")
declare -A captured=([gone/home.img]='1 2 x') live=([v/home.img]=1 [v/orgs/o/home.img]=1 [w/home.img]=1)
for r in "${!live[@]}"; do captured[$r]=$(ident "$HOMES/$r"); done
publish_manifest
grep -qx $'v/home.img\tprivate' "$MIRROR/manifest.tsv"
grep -qx $'v/orgs/o/home.img\tteam' "$MIRROR/manifest.tsv"
rejects grep -q '^gone/' "$MIRROR/manifest.tsv"
# w deleted and recreated at the same path after its copy: not authorized
rm "$HOMES/w/home.img" && : > "$HOMES/w/home.img.new" && : > "$HOMES/w/home.img" && rm "$HOMES/w/home.img.new"
rejects publish_manifest 2>/dev/null
rejects grep -q '^w/' "$MIRROR/manifest.tsv"
echo "absorb backup metadata tests passed"

# Repair the fence after restoring a completed Personal → own-team move

This procedure repairs **only an inode mismatch**. It does not choose which disk to restore or reverse Redis migrations. Renames preserve the inode, but restic/copy restores allocate a new one. The manager should reject that restored layout until the operator verifies the disk and rebinds the fence to its inode. Do not run on production without the incident/release coordinator's approval.

## 1. Drain and verify provenance

1. Record the user ID (`uid`), absorbing own-team org ID (`org`), backup snapshot ID, and effective manager homes root and containerd namespace (process environment overrides shared `.env`). Use the canonical homes root (`realpath -e`). Confirm the Redis device absorb record and the survivor/host binding match the same transition, or document the expected pending Redis reconciliation. Do not change Redis just to make a restore pass.
2. Pause automatic and manual provisioning for these slots. Stop the two sandbox VMs using `DELETE /admin/api/sandbox/{id}` with verified sandbox IDs (**not** either `/data` endpoint). Check containerd tasks and loop mappings independently of Redis, including orphan VMs. Stop the manager and pause the backup timer/job during filesystem changes. Hold the host `sandbox-manager.lock` with `flock` during repair; it serializes maintenance with deploy/floor changes but does **not** stop already-running VM tasks. Keep writers drained until verification is complete.
3. Select a **specific known-good post-absorb snapshot tagged `homes`** (not `homes-partial`). Check the tag and capture a successful listing with `snapshot_paths=$(restic ls "$snapshot") || exit 1`. Set `imgPath`, `fencePath`, and `floorPath` to the exact absolute paths for the selected uid/org in that listing. Run this guard before restoring (do not continue on a nonzero exit):

   ```bash
   [[ "$fencePath" = /*/"$uid"/absorbed-into ]] && grep -Fxq -- "$fencePath" <<<"$snapshot_paths" || exit 1
   transitionPath=${fencePath%/absorbed-into}/absorb-transitional
   if grep -Fxq -- "$transitionPath" <<<"$snapshot_paths"; then
       echo 'Refusing restore: snapshot contains a transitional absorb journal' >&2
       exit 1
   fi
   ```

   Restore into a new private scratch directory: `restic restore "$snapshot" --target "$scratch" --include "$imgPath" --include "$fencePath" --include "$floorPath" --include "$transitionPath"`. Stop if restore fails or if `$scratch$transitionPath` exists (including a symlink); do not rely on the `homes` tag alone.

   Preserve the archived team disk separately; **never substitute a `home.img.archived-*` file** for the absorbed disk. A mixed/pre-absorb snapshot, a second live private image, a zero/deleting/deleted fence, a missing floor, or an unverified image is not repairable by this procedure. A pending fence pins the still-unmoved Personal inode, not the team image. The transitional marker is backup-only; never install it into live homes.
4. Verify the matched snapshot and disk independently of its name/size: record the image SHA-256, check the ext4 UUID (`blkid -p -s UUID -o value -- "$scratchImage"`) and check the guest machine ID (`debugfs -R 'cat /var/lib/dbus/machine-id' "$scratchImage"` or the known machine-id file under this image's root) against trusted pre-absorb Personal evidence. These disks contain the guest's **home**, not its root filesystem; if the ID isn't stored there, use a previously recorded Personal filesystem UUID or known user-owned file/digest and matching move/backup records. A freshly computed checksum alone is not provenance. Run `e2fsck -fn -- "$scratchImage"`; stop on nonzero and investigate a copy, not the live image. Do not paste machine IDs or home contents into public logs.
5. Before installing anything, check two things under the host lock, and stop if either fails:
   - **Same transition:** the live fence must be byte-identical to the verified snapshot fence: `cmp -- "$HOMES/$uid/absorbed-into" "$scratch$fencePath"`. A live numeric fence for a different transition into the same org (or any other content) is not repairable by this procedure.
   - **Host compatibility floor:** the gate must be installed and the floor durable and at least this data's level, so no fence-unaware manager can start or be rolled back to: `s=$(/usr/local/sbin/todoforai-compat-gate status sandbox-manager) && f=$(sed -n '1s/^sandbox-manager floor: //p' <<<"$s") && [[ $f =~ ^[0-9]+$ ]] && (( f >= 1 ))` (the gate's own parser, which the manager and deploy share; don't `cat` the file). In the same output the release you will start must show `COMPAT` ≥ the floor and not `(quarantined)`. On a replacement host, install the gate and set the floor first (deploy does `todoforai-compat-gate set-floor sandbox-manager "$(cat COMPAT)"`). The API answer in section 3 is **not** evidence of this.
6. Preserve the current image and markers in a named incident recovery location. Install the verified restored image and original floor into their live paths (stage with sparse copies and same-filesystem atomic renames, fsync files and directories). Keep the original fence in place: do not temporarily delete it. The live `home.img` must be byte-identical to the verified scratch image, the live floor must match the verified floor, and the legacy private `home.img` must be absent. If either live file is already the verified restored copy, do not replace it again.

## 2. Atomically replace only the inode in the fence

As root under the maintenance lock, substitute the approved IDs/paths below. `VERIFIED_IMAGE`, `VERIFIED_FLOOR` and `VERIFIED_FENCE` (`$scratch$fencePath`) point to the scratch files verified above. If any check fails, leave the fence unchanged and escalate. Paths below are the resolved live layout.

```bash
set -euo pipefail
# Set HOMES, uid, org, VERIFIED_IMAGE, VERIFIED_FLOOR, VERIFIED_FENCE, INCIDENT_DIR first.
for id in "$uid" "$org"; do
    [[ "$id" =~ ^[A-Za-z0-9_.-]{1,128}$ && "$id" != . && "$id" != .. ]]
done
HOMES=$(realpath -e -- "$HOMES")
userdir="$HOMES/$uid"
team="$userdir/orgs/$org"
disk="$team/home.img"
floor="$team/absorbed-private-mib"
fence="$userdir/absorbed-into"
[[ "$(realpath -e -- "$team")" == "$team" ]]
[[ ! -e "$userdir/home.img" && ! -L "$userdir/home.img" ]]
for f in "$disk" "$floor" "$fence"; do [[ -f "$f" && ! -L "$f" ]]; done
loops=$(losetup --list --noheadings --output NAME --associated "$disk")
[[ -z "$loops" ]]
# Verified separately in step 2 above: no mounts at or under this tree, both VMs stopped.
cmp -- "$disk" "$VERIFIED_IMAGE"
cmp -- "$floor" "$VERIFIED_FLOOR"
cmp -- "$fence" "$VERIFIED_FENCE"   # same transition as the snapshot, not just the same org
umask 077
cp --preserve=all -- "$fence" "$INCIDENT_DIR/absorbed-into.before-inode-repair"
python3 - "$fence" "$floor" "$disk" "$org" <<'PY'
import os, re, stat, sys, tempfile
def fail(msg): sys.exit(f'refusing: {msg}')  # explicit: asserts vanish under python -O
fence, floor, disk, org = sys.argv[1:]
record = open(fence, encoding='ascii').read().split()
if not (len(record) == 2 and record[0] == org): fail('fence is for another org')
if not re.fullmatch(r'[1-9][0-9]*', record[1]): fail('not a completed move fence (phase or zero inode)')
value = open(floor, encoding='ascii').read().strip()
if not re.fullmatch(r'[1-9][0-9]*', value): fail('missing/invalid floor')
st = os.lstat(disk)
if not stat.S_ISREG(st.st_mode): fail('image is not a regular file')
if (st.st_size + (1 << 20) - 1) // (1 << 20) < int(value): fail('image smaller than floor')
parent = os.path.dirname(fence)
fd, tmp = tempfile.mkstemp(prefix='absorbed-into.repair-', dir=parent)
try:
    with os.fdopen(fd, 'w', encoding='ascii') as out:
        out.write(f'{org} {st.st_ino}\n')
        out.flush()
        os.fsync(out.fileno())
    os.replace(tmp, fence)
    fd = os.open(parent, os.O_DIRECTORY | os.O_RDONLY)
    try: os.fsync(fd)
    finally: os.close(fd)
finally:
    if os.path.exists(tmp): os.unlink(tmp)
print(f'Fence inode: {record[1]} -> {st.st_ino}; floor retained: {value} MiB')
PY
[[ "$(cat -- "$fence")" == "$org $(stat -c '%i' -- "$disk")" ]]
```

## 3. Verify before reopening traffic

1. Re-run the compatibility-floor check from step 1.5; the manager also refuses `previously_moved` without a valid floor, but don't treat its answer as proof of the floor. Release the host lock before restarting the compatible manager. Keep external provisioning and backup paused. With the local admin credential, POST `/admin/api/users/$uid/orgs/$org/absorb-private` for just this user. Require HTTP 200 and `jq -e '.outcome == "previously_moved" and .moved == false and .disk_mib > 0'`. Recheck that neither the image inode nor floor changed, the live private path is still absent, and no new archive was created. A conflict, `moved`, or `no_private_image` is a stop condition.
2. With the coordinator, run the normal backend **own-team wake** for this user only, not a raw manager create. Verify the bridge re-enrolls on the expected survivor (or an explicitly authorized fresh enrollment), host/machine identity and read-only sample contents match Personal evidence, and previously unauthorized grants did not gain access. Record snapshot ID, image digest, old/new inode, floor, and verification results. Resume provisioning and backup only after success. If any check fails, re-quiesce and preserve all artifacts; do not zero or remove the fence or bypass the host compatibility floor.

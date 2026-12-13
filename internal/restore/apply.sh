#!/usr/bin/env bash
# Puts a bunhost-backup snapshot back on this host. `bunhost-backup restore` sends it
# inside payload.tar.gz and runs it as root from the payload's directory:
#
#   sudo bash apply.sh
#
# It reads plan.txt and the tree/ of restored files from the payload. It never deletes
# data: anything already at a destination is moved aside to
# <path>.pre-restore-<timestamp>, and cleaning those up is left to a human. It starts
# nothing; it prints the command that does.
set -euo pipefail

die() {
    echo "apply: error: $*" >&2
    exit 1
}

[ "$(id -u)" -eq 0 ] || die "must run as root: sudo bash apply.sh"
cd "$(dirname "$0")"

# ---- 1. dependencies ---------------------------------------------------------

missing=()
for cmd in docker sqlite3 git rsync tar; do
    command -v "$cmd" >/dev/null 2>&1 || missing+=("$cmd")
done
if command -v docker >/dev/null 2>&1 && ! docker compose version >/dev/null 2>&1; then
    missing+=("docker compose")
fi
[ "${#missing[@]}" -eq 0 ] || die "missing dependencies: ${missing[*]}"

# ---- 2. plan -----------------------------------------------------------------

tar -xzf payload.tar.gz plan.txt compose.override.yml

project=
workdir=
binds=()
volumes=()
while IFS=$'\t' read -r kind value; do
    case "$kind" in
        project) project=$value ;;
        workdir) workdir=$value ;;
        bind) binds+=("$value") ;;
        volume) volumes+=("$value") ;;
        *) die "plan.txt: unknown line kind: $kind" ;;
    esac
done <plan.txt
[ -n "$project" ] || die "plan.txt names no compose project"
[ -n "$workdir" ] || die "plan.txt names no working dir"

unpinned=()
while IFS= read -r line; do
    case "$line" in
        "# "*": no recorded digest, not pinned")
            service=${line#"# "}
            unpinned+=("${service%%:*}")
            ;;
    esac
done <compose.override.yml

# ---- 3. refuse while the stack runs -------------------------------------------

running=$(docker ps -q --filter "label=com.docker.compose.project=$project")
if [ -n "$running" ]; then
    die "containers of compose project $project are running; run docker compose down in $workdir first"
fi

# ---- 4. unpack ---------------------------------------------------------------

# tree/ is this script's own scratch copy of the payload, left over if an earlier
# apply of the same snapshot stopped partway.
rm -rf tree
tar --numeric-owner -xpzf payload.tar.gz tree

# refuse_symlinks checks tree/<rel> and every dir on the way to it, so copying it
# never follows a link out of the payload into this host's own files. Links inside
# a bind's contents are copied as links and never followed, so they are fine.
refuse_symlinks() {
    local prefix=tree part parts
    IFS=/ read -ra parts <<<"$1"
    [ ! -L "$prefix" ] || die "payload has a symlink at $prefix; refusing"
    for part in "${parts[@]}"; do
        [ -n "$part" ] || continue
        prefix="$prefix/$part"
        [ ! -L "$prefix" ] || die "payload has a symlink at $prefix; refusing"
    done
}

for path in "${binds[@]}"; do
    refuse_symlinks "binds$path"
    [ -e "tree/binds$path" ] || die "payload lacks $path"
done
for name in "${volumes[@]}"; do
    refuse_symlinks "volumes/$name"
    [ -d "tree/volumes/$name" ] || die "payload lacks volume $name"
done
# The working dir may sit inside a bind, where a link would otherwise be allowed.
refuse_symlinks "binds$workdir"

# ---- 5. put the data back ----------------------------------------------------

stamp=$(date -u +%Y%m%dT%H%M%SZ)
moved=()

# From here on a failure leaves the host half restored; say what was moved where.
report_incomplete() {
    local status=$?
    [ "$status" -ne 0 ] || return 0
    echo "apply: restore incomplete; moved aside so far:" >&2
    if [ "${#moved[@]}" -gt 0 ]; then
        printf '  %s\n' "${moved[@]}" >&2
    else
        echo "  nothing" >&2
    fi
}
trap report_incomplete EXIT

exists() {
    [ -e "$1" ] || [ -L "$1" ]
}

# aside_path names where path's current contents go, refusing to reuse a name.
aside_path() {
    local aside="$1.pre-restore-$stamp"
    ! exists "$aside" || die "$aside already exists"
    printf '%s' "$aside"
}

move_aside() {
    local aside
    aside=$(aside_path "$1")
    mv -- "$1" "$aside"
    moved+=("$aside")
}

for path in "${binds[@]}"; do
    if exists "$path"; then
        move_aside "$path"
    fi
    mkdir -p -- "$(dirname -- "$path")"
    cp -a -- "tree/binds$path" "$path"
done

for name in "${volumes[@]}"; do
    docker volume create "$name" >/dev/null
    mountpoint=$(docker volume inspect -f '{{.Mountpoint}}' "$name")
    shopt -s dotglob nullglob
    entries=("$mountpoint"/*)
    shopt -u dotglob nullglob
    if [ "${#entries[@]}" -gt 0 ]; then
        aside=$(aside_path "$mountpoint")
        mkdir -- "$aside"
        mv -- "${entries[@]}" "$aside"/
        moved+=("$aside")
    fi
    cp -a -- "tree/volumes/$name/." "$mountpoint"/
done

[ ! -L "$workdir" ] || die "$workdir is a symlink; refusing to write compose.override.yml through it"
override="$workdir/compose.override.yml"
if exists "$override"; then
    move_aside "$override"
fi
cp -- compose.override.yml "$override"
chown --reference="$workdir" -- "$override"

rm -rf tree

# ---- 6. report ---------------------------------------------------------------

echo "Restored compose project $project to $workdir."
if [ "${#moved[@]}" -gt 0 ]; then
    echo "Moved aside (delete by hand once the restore is verified):"
    printf '  %s\n' "${moved[@]}"
else
    echo "Nothing was in the way, so nothing was moved aside."
fi
if [ "${#unpinned[@]}" -gt 0 ]; then
    echo "Not pinned, no recorded digest (compose builds or pulls these fresh): ${unpinned[*]}"
fi
echo "compose.override.yml pins each image to its digest at backup time; delete it once upgrades are intentional again."
echo "$(pwd) holds the payload; delete it once the restore is verified."
echo "Start the stack with:"
printf '  cd %q && docker compose up -d\n' "$workdir"

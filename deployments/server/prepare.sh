#!/usr/bin/env bash
# Rebuilds the staging dir that the Pi pulls (installed as
# /usr/local/sbin/back-things-up-prepare by setup.sh; the Pi runs it nightly through the
# ssh gate and sudo, as root).
#
# It finds the one compose project running on this host and stages:
#   binds/<abs path>     the compose checkout and every bind mount source, hardlinked
#   volumes/<name>/      a copy of every named volume
#   meta/                raw docker inspect output, git state, and the SQLite list
# SQLite databases are replaced in staging by consistent `.backup` copies, so the
# hardlinks never let a backup see (or write) a half-written live database.
#
# Exits non-zero with a message on stderr on any failure; the Pi then discards the run.
set -euo pipefail

STAGING_DIR="/var/lib/back-things-up/staging"
PROJECT_LABEL="com.docker.compose.project"
WORKING_DIR_LABEL="com.docker.compose.project.working_dir"

die() {
    echo "prepare: error: $*" >&2
    exit 1
}

warn() {
    echo "prepare: warning: $*" >&2
}

# Paths end up in newline-separated lists such as sqlite.txt. Tabs and double quotes
# are refused along with newlines so every recorded path stays unambiguous.
check_path() {
    case "$1" in
        *'"'* | *$'\t'* | *$'\n'*)
            die "unsupported character (double quote, tab or newline) in path: $1"
            ;;
    esac
}

if [ "$(id -u)" -ne 0 ]; then
    die "must be run as root"
fi
if [ ! -d "$STAGING_DIR" ]; then
    die "staging dir $STAGING_DIR is missing; run setup.sh"
fi

# Command output is saved here before it is parsed: a command failing inside a
# process substitution would go unnoticed by set -e and leave the staging incomplete.
WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

# ---- 1. empty staging -------------------------------------------------------

find "$STAGING_DIR" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
mkdir "$STAGING_DIR/binds" "$STAGING_DIR/volumes" "$STAGING_DIR/meta"

# ---- 2. discover the compose project ----------------------------------------

docker ps -aq --no-trunc > "$WORK_DIR/ids"
mapfile -t container_ids < "$WORK_DIR/ids"
if [ "${#container_ids[@]}" -eq 0 ]; then
    die "no containers found"
fi

# Fields are NUL-separated so no container name, label or path can break the parsing.
# docker ends each container's output with a newline, which lands at the start of the
# next container's first field.
strip_leading_newlines() {
    local value="$1"
    while [[ "$value" == $'\n'* ]]; do
        value="${value#$'\n'}"
    done
    printf '%s' "$value"
}

docker inspect --format \
    "{{.Name}}{{\"\x00\"}}{{index .Config.Labels \"$PROJECT_LABEL\"}}{{\"\x00\"}}{{index .Config.Labels \"$WORKING_DIR_LABEL\"}}{{\"\x00\"}}" \
    "${container_ids[@]}" > "$WORK_DIR/projects"
declare -A project_containers=()
unlabeled=()
working_dir=""
while IFS= read -r -d '' name && IFS= read -r -d '' project && IFS= read -r -d '' dir; do
    name=$(strip_leading_newlines "$name")
    name="${name#/}"
    if [ -z "$project" ]; then
        unlabeled+=("$name")
        continue
    fi
    project_containers[$project]+=" $name"
    working_dir="$dir"
done < "$WORK_DIR/projects"

if [ "${#unlabeled[@]}" -gt 0 ]; then
    die "containers without a compose project label: ${unlabeled[*]} (only one compose project is supported)"
fi
if [ "${#project_containers[@]}" -ne 1 ]; then
    projects=""
    for project in "${!project_containers[@]}"; do
        projects+=" $project (${project_containers[$project]# })"
    done
    die "found ${#project_containers[@]} compose projects, only one is supported:$projects"
fi
if [ -z "$working_dir" ] || [ "${working_dir:0:1}" != / ]; then
    die "compose project has no absolute working dir label: '$working_dir'"
fi
check_path "$working_dir"

docker inspect --format \
    '{{range .Mounts}}{{.Type}}{{"\x00"}}{{.Name}}{{"\x00"}}{{.Source}}{{"\x00"}}{{end}}' \
    "${container_ids[@]}" > "$WORK_DIR/mounts"
bind_sources=("$working_dir")
declare -A volume_mountpoints=()
while IFS= read -r -d '' type && IFS= read -r -d '' name && IFS= read -r -d '' source; do
    case "$(strip_leading_newlines "$type")" in
        bind)
            check_path "$source"
            bind_sources+=("$source")
            ;;
        volume)
            # Docker restricts volume names to this, which also keeps them safe as paths.
            if ! [[ "$name" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]*$ ]]; then
                die "unexpected volume name: $name"
            fi
            volume_mountpoints[$name]=""
            ;;
    esac
done < "$WORK_DIR/mounts"

for name in "${!volume_mountpoints[@]}"; do
    mountpoint=$(docker volume inspect --format '{{.Mountpoint}}' "$name")
    check_path "$mountpoint"
    volume_mountpoints[$name]="$mountpoint"
done

# ---- 3. hardlink the checkout and bind mounts -------------------------------

# Sources nested inside another source are staged once, as part of the outer one.
printf '%s\n' "${bind_sources[@]}" | LC_ALL=C sort -u > "$WORK_DIR/sources"
mapfile -t sorted_sources < "$WORK_DIR/sources"
staged_sources=()
for source in "${sorted_sources[@]}"; do
    nested=false
    for parent in "${staged_sources[@]}"; do
        if [ "$parent" = / ] || [[ "$source" == "$parent"/* ]]; then
            nested=true
            break
        fi
    done
    if [ "$nested" = false ]; then
        staged_sources+=("$source")
    fi
done

staging_device=$(stat -c %d "$STAGING_DIR")
for source in "${staged_sources[@]}"; do
    if [ ! -e "$source" ]; then
        die "bind mount source does not exist: $source"
    fi
    # Hardlinks cost no disk space but can't cross filesystems; a silent full copy
    # could fill the disk.
    if [ "$(stat -c %d "$source")" != "$staging_device" ]; then
        die "$source is not on the same filesystem as $STAGING_DIR; hardlinking is impossible"
    fi
    dest="$STAGING_DIR/binds$source"
    mkdir -p "$(dirname "$dest")"
    cp -al "$source" "$dest"
done

# ---- 4. copy named volumes --------------------------------------------------

for name in "${!volume_mountpoints[@]}"; do
    cp -a "${volume_mountpoints[$name]}" "$STAGING_DIR/volumes/$name"
done

# Sockets, fifos and device nodes are runtime artifacts, not data, and rsync would
# recreate device nodes on the Pi.
find "$STAGING_DIR/binds" "$STAGING_DIR/volumes" \
    \( -type s -o -type p -o -type b -o -type c \) -print0 > "$WORK_DIR/special"
while IFS= read -r -d '' special; do
    warn "skipping special file: ${special#"$STAGING_DIR/"}"
    rm -f "$special"
done < "$WORK_DIR/special"

# ---- 5. replace SQLite databases with consistent copies ---------------------

# sqlite3's shell decodes backslash escapes inside a dot-command's argument, so no
# path from the staged tree may reach it: .backup writes to a fixed name in a dir
# prepare made itself, and the copy is moved into place with mv.
backup_dir=$(mktemp -d "$STAGING_DIR/.sqlite-backup.XXXXXX")
find "$STAGING_DIR/binds" "$STAGING_DIR/volumes" -type f -print0 > "$WORK_DIR/files"

sqlite_list=""
sqlite_count=0
while IFS= read -r -d '' staged; do
    # tr drops NUL bytes, which bash can't hold; a 15-byte read with any NUL in it
    # comes out shorter than the header, so this still compares all 15 bytes exactly.
    if [ "$(head -c 15 "$staged" | tr -d '\0')" != "SQLite format 3" ]; then
        continue
    fi
    check_path "$staged"
    relative="${staged#"$STAGING_DIR/"}"
    case "$relative" in
        binds/*)
            live="/${relative#binds/}"
            ;;
        volumes/*)
            in_volume="${relative#volumes/}"
            live="${volume_mountpoints[${in_volume%%/*}]}/${in_volume#*/}"
            ;;
    esac
    # The staged file is a hardlink to the live database: unlink it first, or
    # .backup would write through the shared inode into the live database.
    rm -f "$staged" "$staged-journal" "$staged-wal" "$staged-shm"
    # -readonly keeps sqlite3 from creating an empty database at the live path if the
    # app removed it after staging.
    sqlite3 -readonly -cmd ".timeout 10000" "$live" ".backup \"$backup_dir/db\""
    mv -T "$backup_dir/db" "$staged"
    chown --reference="$live" "$staged"
    chmod --reference="$live" "$staged"
    sqlite_list+="$relative"$'\n'
    sqlite_count=$((sqlite_count + 1))
done < "$WORK_DIR/files"
rm -rf "$backup_dir"

# ---- 6. metadata ------------------------------------------------------------

# Each file is written under a temporary name and renamed, so a failed run never
# leaves a truncated file that looks valid.
write_meta() {
    local name="$1"
    shift
    "$@" > "$STAGING_DIR/meta/$name.tmp"
    mv "$STAGING_DIR/meta/$name.tmp" "$STAGING_DIR/meta/$name"
}

# docker's inspect commands fail when given no names, so empty lists are written as [].
inspect_or_empty() {
    local kind="$1"
    shift
    if [ "$#" -eq 0 ]; then
        echo "[]"
    else
        docker "$kind" inspect "$@"
    fi
}

docker inspect --format '{{.Image}}' "${container_ids[@]}" > "$WORK_DIR/images"
sort -u "$WORK_DIR/images" > "$WORK_DIR/image_ids"
mapfile -t image_ids < "$WORK_DIR/image_ids"

git_info() {
    local owner
    owner=$(stat -c %U "$working_dir")
    # git refuses repositories owned by someone else, so it runs as the checkout's owner.
    as_owner_git() {
        sudo -H -u "$owner" git --no-optional-locks -C "$working_dir" "$@"
    }
    local commit status dirty=false remotes remote="" taken_at host
    commit=$(as_owner_git rev-parse HEAD)
    status=$(as_owner_git status --porcelain)
    if [ -n "$status" ]; then
        dirty=true
    fi
    remotes=$(as_owner_git remote)
    if [[ $'\n'"$remotes"$'\n' == *$'\n'origin$'\n'* ]]; then
        remote=$(as_owner_git remote get-url origin)
    fi
    taken_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    host=$(uname -n)
    printf 'taken_at=%s\n' "$taken_at"
    printf 'host=%s\n' "$host"
    printf 'git_commit=%s\n' "$commit"
    printf 'git_dirty=%s\n' "$dirty"
    printf 'git_remote=%s\n' "$remote"
}

write_meta containers.json docker inspect "${container_ids[@]}"
write_meta images.json inspect_or_empty image "${image_ids[@]}"
write_meta volumes.json inspect_or_empty volume "${!volume_mountpoints[@]}"
write_meta info.env git_info
write_meta sqlite.txt printf '%s' "$sqlite_list"

# ---- 7. summary -------------------------------------------------------------

echo "prepare: staged ${#staged_sources[@]} paths, ${#volume_mountpoints[@]} volumes, $sqlite_count sqlite dbs"

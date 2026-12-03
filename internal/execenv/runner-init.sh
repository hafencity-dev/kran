#!/bin/sh
# kran-init: entrypoint of kran's job containers (SPEC §6.8). It runs as
# root for a moment to make the container look like the job's machine (a
# passwd entry for the job's uid, the origin's toolchains and time zone,
# its locale), then drops to the job's uid and gid for good. The inputs
# come from kran and are checked anyway: nothing here evaluates them.
# Its own variables are prefixed kr_ so they never shadow the job's.
set -u
set -f # toolchain lists are split on spaces, never globbed

kr_warn() { printf 'kran: %s\n' "$*" >&2; }

# kran-init runs as root: it calls only the image's own programs, never one
# found on the job's PATH, whose first directories other jobs can write (the
# shared home's ~/.local/bin and ~/go/bin, the shared cache's cargo/bin): a
# planted awk or flock there would run as root at every later job's start.
# The job's PATH is given back for the job alone, at the exec below.
kr_job_path=${PATH:-}
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH

kr_lib=/usr/local/lib/kran
kr_uid=${KRAN_INIT_UID:-}
kr_gid=${KRAN_INIT_GID:-}
case $kr_uid in '' | *[!0-9]* | 0) kr_warn "the job has no valid uid ($kr_uid)"; exit 125 ;; esac
case $kr_gid in '' | *[!0-9]*) kr_warn "the job has no valid gid ($kr_gid)"; exit 125 ;; esac
kr_setpriv=$(command -v setpriv) || {
	kr_warn "the runner image has no setpriv; remove it so kran builds it again"
	exit 125
}

# A user or group name kran can write into /etc/passwd and /etc/group.
kr_valid_name() {
	case $1 in '' | -* | root | *[!A-Za-z0-9._-]*) return 1 ;; esac
	[ ${#1} -le 64 ]
}

# --- user and groups: os/user, id, whoami and ssh need an entry for the uid.
kr_user=${KRAN_INIT_USER:-}
kr_valid_name "$kr_user" || kr_user=kran
kr_group=${KRAN_INIT_GROUP:-}
kr_valid_name "$kr_group" || kr_group=$kr_user
kr_home=${HOME:-/}
case $kr_home in /*) ;; *) kr_home=/ ;; esac
case $kr_home in *:*) kr_home=/ ;; esac
kr_shell=/bin/bash
[ -x "$kr_shell" ] || kr_shell=/bin/sh
kr_extra=
for kr_g in $(printf '%s' "${KRAN_INIT_GROUPS:-}" | tr ',' ' '); do
	case $kr_g in '' | *[!0-9]*) ;; *) [ "$kr_g" = "$kr_gid" ] || kr_extra="$kr_extra,$kr_g" ;; esac
done

# Entries with the job's uid or name are replaced (root's never is).
awk -F: -v u="$kr_uid" -v n="$kr_user" '$1 == "root" || ($3 != u && $1 != n)' /etc/passwd >/etc/passwd.kran &&
	printf '%s:x:%s:%s:kran job:%s:%s\n' "$kr_user" "$kr_uid" "$kr_gid" "$kr_home" "$kr_shell" >>/etc/passwd.kran &&
	chmod 644 /etc/passwd.kran && mv /etc/passwd.kran /etc/passwd ||
	kr_warn "could not add the job's user to /etc/passwd"

# The primary group gets the target's name for it; extra groups (the
# Docker socket's) list the user as a member.
awk -F: -v OFS=: -v gid="$kr_gid" -v name="$kr_group" -v user="$kr_user" -v extra="$kr_extra," '
	$1 == "root" || $3 == 0 { print; names[$1] = 1; next }
	$3 == gid || $1 == name { next }
	index(extra, "," $3 ",") { $4 = ($4 == "" ? user : $4 "," user); seen[$3] = 1 }
	{ print; names[$1] = 1 }
	END {
		if (gid != 0) print name, "x", gid, ""
		n = split(extra, a, ",")
		for (i = 1; i <= n; i++) {
			if (a[i] == "" || (a[i] in seen)) continue
			nm = ("docker" in names) ? "docker" a[i] : "docker"
			names[nm] = 1
			print nm, "x", a[i], user
		}
	}' /etc/group >/etc/group.kran &&
	chmod 644 /etc/group.kran && mv /etc/group.kran /etc/group ||
	kr_warn "could not add the job's group to /etc/group"

# --- toolchains: mise resolves the origin's versions (a repo's own mise
# config wins over this global one); a shim per tool binary installs that
# tool on first use and nothing else.
mkdir -p "$kr_lib/shims"
{
	echo '[tools]'
	for kr_t in ${KRAN_INIT_TOOLS:-}; do
		kr_k=${kr_t%%=*}
		kr_v=${kr_t#*=}
		case $kr_k in '' | *[!a-z0-9_-]*) continue ;; esac
		case $kr_v in '' | *[!A-Za-z0-9._+-]*) continue ;; esac
		printf '%s = "%s"\n' "$kr_k" "$kr_v"
	done
} >"$kr_lib/mise.toml"
kr_mise=$(command -v mise || echo /usr/local/bin/mise)
for kr_b in ${KRAN_INIT_SHIMS:-}; do
	case $kr_b in '' | .* | *[!A-Za-z0-9._+-]*) continue ;; esac
	ln -sf "$kr_mise" "$kr_lib/shims/$kr_b"
done

# --- time zone: the origin's, like a local run ($TZ itself stays as is).
kr_tz=${KRAN_INIT_TZ:-}
case $kr_tz in
'' | /* | *..* | *[!A-Za-z0-9._+/-]*) ;;
*)
	if [ -f "/usr/share/zoneinfo/$kr_tz" ]; then
		ln -sf "/usr/share/zoneinfo/$kr_tz" /etc/localtime
		printf '%s\n' "$kr_tz" >/etc/timezone
	fi
	;;
esac

# --- locale: build a UTF-8 locale the image lacks (about a second); one
# that cannot exist here (macOS's bare LC_CTYPE=UTF-8) becomes C.UTF-8.
kr_have_locale() {
	locale -a 2>/dev/null | grep -qix -e "$1" -e "${1%.*}.utf8"
}
kr_ensure_locale() {
	case $1 in C | POSIX | C.* | POSIX.*) return 0 ;; esac
	case $1 in *.[Uu][Tt][Ff]8 | *.[Uu][Tt][Ff]-8) ;; *) kr_have_locale "$1"; return ;; esac
	kr_have_locale "$1" && return 0
	kr_base=${1%%.*}
	case $kr_base in '' | *[!A-Za-z_]*) return 1 ;; esac
	[ -f "/usr/share/i18n/locales/$kr_base" ] || return 1
	localedef -i "$kr_base" -f UTF-8 "$kr_base.UTF-8" 2>/dev/null
	kr_have_locale "$1"
}
if command -v localedef >/dev/null 2>&1; then
	for kr_var in LANG LC_ALL LC_CTYPE LC_COLLATE LC_MESSAGES LC_NUMERIC LC_TIME LC_MONETARY; do
		eval "kr_val=\${$kr_var:-}"
		[ -n "$kr_val" ] || continue
		kr_ensure_locale "$kr_val" && continue
		case $kr_val in *[Uu][Tt][Ff]-8 | *[Uu][Tt][Ff]8) export "$kr_var=C.UTF-8" ;; esac
	done
fi

# --- paths from the origin that do not exist here would break TLS or
# tool lookups instead of falling back to the defaults.
for kr_var in SSL_CERT_FILE SSL_CERT_DIR NODE_EXTRA_CA_CERTS REQUESTS_CA_BUNDLE CURL_CA_BUNDLE GIT_SSL_CAINFO JAVA_HOME VIRTUAL_ENV CONDA_PREFIX; do
	eval "kr_val=\${$kr_var:-}"
	if [ -n "$kr_val" ] && [ ! -e "$kr_val" ]; then unset "$kr_var"; fi
done

# --- /tmp is a fresh volume (the job's own, on the Docker host's disk).
chmod 1777 /tmp 2>/dev/null || kr_warn "could not open /tmp to the job"

kr_groups=$kr_gid$kr_extra
kr_drop() { setpriv --reuid="$kr_uid" --regid="$kr_gid" --groups="$kr_groups" -- "$@"; }

# --- Docker: the job's /var/run/docker.sock is kran's proxy in front of
# Docker's socket, so bind mounts of the workspace (`docker run -v
# "$PWD":/src`, compose) reach the job's own files on the Docker host. It
# runs as the job's user, outside the job's process tree (its parent is the
# container's init), and ends with the container. Without it, the job gets
# Docker's socket as is.
kr_dhost=/run/kran/docker-host.sock
if [ -S "$kr_dhost" ]; then
	kr_dsock=/run/kran/docker/docker.sock
	if [ -x "$kr_lib/kran" ] && [ -n "${KRAN_INIT_DOCKER_MAP:-}" ] &&
		mkdir -p /run/kran/docker && chmod 1777 /run/kran/docker; then
		(kr_drop "$kr_lib/kran" internal docker-proxy --listen "$kr_dsock" --upstream "$kr_dhost" --record /run/kran/docker/attached </dev/null >/dev/null 2>&1 9<&- &)
		kr_i=0
		while [ ! -S "$kr_dsock" ] && [ $kr_i -lt 200 ]; do
			sleep 0.01
			kr_i=$((kr_i + 1))
		done
		[ -S "$kr_dsock" ] || kr_warn "the Docker proxy did not start; bind mounts of the workspace will be empty, and containers the job starts keep Docker's default kill-order score"
	fi
	[ -S "$kr_dsock" ] || kr_dsock=$kr_dhost
	ln -sfn "$kr_dsock" /run/docker.sock 2>/dev/null || kr_warn "could not link the Docker socket"
fi

# --- shared caches: the job holds kran's cache lock (shared) for the life
# of its container, so the cache trim never deletes what it uses. A
# process outside the job's tree holds it: the job may close any fd.
kr_lock=/kran/cache/.kran-lock
if [ -f "$kr_lock" ] && [ -r "$kr_lock" ] && command -v flock >/dev/null 2>&1 && exec 9<"$kr_lock"; then
	if flock -s -w 900 9; then
		(kr_drop sleep infinity </dev/null >/dev/null 2>&1 &)
	else
		kr_warn "the shared caches stayed locked for 15 minutes; running anyway"
	fi
fi

# --- stdio: Docker's pipes (or the pty) belong to root with mode 0600, so
# after the drop the job could read and write fd 0-2 but not reopen them
# by path: `bash /dev/stdin`, `echo x > /dev/stderr` failed with EACCES.
# They are this container's own; root owns them, so chmod needs no
# capability (chown would need CAP_CHOWN, which the container lacks).
# stderr goes through a copy on fd 8: the shell applies the 2>/dev/null
# to itself while chmod runs, so /proc/$$/fd/2 would be /dev/null.
exec 8>&2
chmod 0666 /proc/$$/fd/0 /proc/$$/fd/1 /proc/$$/fd/8 2>/dev/null || true
exec 8>&-

# --- a fresh home of its own (runtime.container.fresh_home_for): Docker made
# the empty volume, and the folders between it and a workspace inside it
# (mount points: ~/.cache/<tool>/run for a tree under ~/.cache), root's
# with 0755. They become the job's user's, as a home is (CAP_CHOWN is given
# to such a job's container for this alone; the job never has it).
if [ -n "${KRAN_INIT_HOME_FRESH:-}" ] && [ "$kr_home" != / ] && [ -d "$kr_home" ]; then
	kr_d=${KRAN_ORIGIN_ROOT:-}
	case $kr_d in "$kr_home"/*) ;; *) kr_d=$kr_home ;; esac
	while [ "$kr_d" != "$kr_home" ]; do
		kr_d=${kr_d%/*}
		if [ -d "$kr_d" ] && [ ! -L "$kr_d" ]; then
			chown "$kr_uid:$kr_gid" "$kr_d" || kr_warn "could not give $kr_d to the job's user"
		fi
	done
	[ "$kr_home" = "${KRAN_ORIGIN_ROOT:-}" ] || chown "$kr_uid:$kr_gid" "$kr_home" || kr_warn "could not give the job's home to its user"
fi

# --- the job's tools where a machine keeps its own: a program that looks a
# tool up only in fixed system directories (never on PATH, as a hardened
# tool runner does) finds the job's toolchain in /usr/local/bin, as on the
# origin. Each is a small wrapper that gives mise kran's settings when the
# caller cleared its environment (they live only in the environment), then
# runs the tool's shim. A binary of the image is never shadowed. This runs
# after every other step as root, so no command run as root here can be
# one of these wrappers.
kr_menv=
for kr_n in MISE_DATA_DIR MISE_CACHE_DIR MISE_STATE_DIR MISE_GLOBAL_CONFIG_FILE MISE_TRUSTED_CONFIG_PATHS MISE_YES; do
	eval "kr_v=\${$kr_n:-}"
	case $kr_v in '' | *[!A-Za-z0-9._/:+-]*) continue ;; esac
	kr_menv="$kr_menv: \"\${$kr_n:=$kr_v}\"; export $kr_n
"
done
# A HOME that is not a directory (a job that points it at a path it has not
# made) made mise drop its global config without a word, so the shim found no
# version of the tool and ran the next one it could find, which was this
# wrapper: wrapper, shim, mise, wrapper, for ever (measured 2026-11-24: go
# version -m under HOME=/nonexistent hung until the job's timeout, 8 ms with an
# empty existing HOME). The tool keeps the job's HOME (GOPATH, GOENV and the
# caches derive from it); only mise is told where its global config root is
# when HOME is no directory. A HOME that exists changes nothing.
kr_homefix='[ -d "${HOME:-}" ] || { MISE_GLOBAL_CONFIG_ROOT=/; export MISE_GLOBAL_CONFIG_ROOT; }'
for kr_b in ${KRAN_INIT_SHIMS:-}; do
	case $kr_b in '' | .* | *[!A-Za-z0-9._+-]*) continue ;; esac
	[ -L "$kr_lib/shims/$kr_b" ] || continue
	kr_have=
	for kr_d in /usr/local/sbin /usr/local/bin /usr/sbin /usr/bin /sbin /bin; do
		if [ -e "$kr_d/$kr_b" ] || [ -L "$kr_d/$kr_b" ]; then
			kr_have=1
			break
		fi
	done
	[ -z "$kr_have" ] || continue
	{
		printf '#!/bin/sh\n# kran: the job toolchain'"'"'s %s (runner-init)\n%s' "$kr_b" "$kr_menv"
		printf '%s\n' "$kr_homefix"
		# The same tool run again by the same process (shim, mise, this
		# wrapper: mise found no version of it, whatever the reason) is a
		# loop, never a nested call, which runs under a process of its own.
		printf '[ "${KRAN_WRAP_PID:-}" = "$$:%s" ] && { echo "kran: mise has no %s for this job" >&2; exit 127; }\n' "$kr_b" "$kr_b"
		printf 'KRAN_WRAP_PID="$$:%s"; export KRAN_WRAP_PID\n' "$kr_b"
		printf 'exec %s "$@"\n' "$kr_lib/shims/$kr_b"
	} >"/usr/local/bin/$kr_b" && chmod 0755 "/usr/local/bin/$kr_b" ||
		kr_warn "could not place $kr_b in /usr/local/bin"
done

# --- fsync off (runtime.container.fsync, SPEC §6.8): the job's tree runs under
# a seccomp filter its own user installs in `kran internal nofsync`, which
# stays as the job's supervisor. Docker's no-new-privileges holds, so no
# privilege is needed and the job cannot lift the filter. Where it cannot be
# done (no kran binary, an old kernel) the job runs with fsync on and says so.
kr_nofsync=${KRAN_INIT_NOFSYNC:-}
kr_nofsync_quiet=
[ -z "${KRAN_INIT_NOFSYNC_QUIET:-}" ] || kr_nofsync_quiet=--quiet
kr_nofsync_trace=${KRAN_INIT_NOFSYNC_TRACE:-}
if [ -n "$kr_nofsync" ] && [ ! -x "$kr_lib/kran" ]; then
	kr_warn "fsync stays on in this job: the runner image has no kran binary"
	kr_nofsync=
elif [ -n "$kr_nofsync" ] && ! "$kr_lib/kran" internal nofsync --probe >/dev/null 2>&1; then
	# an image kept under the same version string, with an older kran
	kr_warn "fsync stays on in this job: the runner image's kran does not know 'internal nofsync'"
	kr_nofsync=
fi
if [ -n "${KRAN_INIT_NOFSYNC_OFF_REASON:-}" ] && [ -z "${KRAN_INIT_NOFSYNC_QUIET:-}" ]; then
	kr_warn "fsync stays on in this job: $KRAN_INIT_NOFSYNC_OFF_REASON"
fi

unset KRAN_INIT_NOFSYNC_OFF_REASON KRAN_INIT_NOFSYNC KRAN_INIT_NOFSYNC_QUIET KRAN_INIT_NOFSYNC_TRACE KRAN_INIT_UID KRAN_INIT_GID KRAN_INIT_GROUPS KRAN_INIT_USER KRAN_INIT_GROUP KRAN_INIT_TOOLS KRAN_INIT_SHIMS KRAN_INIT_TZ KRAN_INIT_DOCKER_MAP KRAN_INIT_CONTAINER KRAN_INIT_OOM_SCORE KRAN_INIT_CPUSET KRAN_INIT_CGROUP_PARENT KRAN_INIT_HOME_FRESH
PATH=$kr_job_path
export PATH
if [ -n "$kr_nofsync" ]; then
	exec "$kr_setpriv" --reuid="$kr_uid" --regid="$kr_gid" --groups="$kr_groups" -- \
		"$kr_lib/kran" internal nofsync --rules "$kr_nofsync" ${kr_nofsync_quiet:+"$kr_nofsync_quiet"} ${kr_nofsync_trace:+--trace "$kr_nofsync_trace"} -- "$@" 9<&-
fi
exec "$kr_setpriv" --reuid="$kr_uid" --regid="$kr_gid" --groups="$kr_groups" -- "$@" 9<&-

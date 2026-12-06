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

# --- the job's environment is the job's, never root's (SPEC §6.8, §6.15).
# Docker starts kran-init as root with the job's environment, which its
# origin chose: glibc and the programs below would read variables of it
# (locale and loader paths, tunables) as root. Before any program runs, and
# with shell builtins only, the environment is kept in a root-only file and
# every exported variable is removed from this shell; kran's own
# KRAN_INIT_* stay. The few values the steps below read come back as shell
# variables that are not exported, so no program run as root sees them. The
# job's processes get the environment back as the job's user only:
# kr_wrap below reads the file from an inherited descriptor, after the drop.
# The working directory (the synced workspace) is left too, for /.
# Marked for the test that runs this part on its own
# (TestRunnerInitRootPhaseHasACleanEnvironment).
# kran-init env scrub: begin
umask 077
export -p >/run/kran-job.env || {
	kr_warn "could not keep the job's environment"
	exit 125
}
kr_names=
while IFS= read -r kr_l || [ -n "$kr_l" ]; do
	case $kr_l in "export "*) ;; *) continue ;; esac
	kr_n=${kr_l#export }
	kr_n=${kr_n%%=*}
	case $kr_n in '' | [0-9]* | *[!A-Za-z0-9_]* | KRAN_INIT_* | IFS | PPID | OPTIND | PS1 | PS2 | PS4) continue ;; esac
	kr_names="$kr_names $kr_n"
done </run/kran-job.env
for kr_n in $kr_names; do
	kr_s=
	case $kr_n in
	HOME | LANG | LC_ALL | LC_CTYPE | LC_COLLATE | LC_MESSAGES | LC_NUMERIC | LC_TIME | LC_MONETARY | \
		SSL_CERT_FILE | SSL_CERT_DIR | NODE_EXTRA_CA_CERTS | REQUESTS_CA_BUNDLE | CURL_CA_BUNDLE | GIT_SSL_CAINFO | \
		JAVA_HOME | VIRTUAL_ENV | CONDA_PREFIX | KRAN_ORIGIN_ROOT | \
		MISE_DATA_DIR | MISE_CACHE_DIR | MISE_STATE_DIR | MISE_GLOBAL_CONFIG_FILE | MISE_TRUSTED_CONFIG_PATHS | MISE_YES)
		eval "kr_v=\${$kr_n-}; kr_s=\${$kr_n+1}"
		;;
	esac
	unset "$kr_n" 2>/dev/null
	[ -z "$kr_s" ] || eval "$kr_n=\$kr_v"
done
unset kr_names kr_l kr_n kr_s kr_v 2>/dev/null
kr_cwd=$(pwd)
cd / || exit 125
unset OLDPWD
umask 022
LANG=C
export LANG
# kr_wrap runs as the job's user, with the file on fd 7: in the job's
# working directory ($1), the job's environment (nothing of root's PATH,
# LANG or OLDPWD stays), then what kran-init changed of it ($2, kran-init's
# own words), then the command.
kr_wrap='kr_e=$(cat <&7) || exit 125; exec 7<&-; cd -- "$1" || exit 125; unset PATH LANG OLDPWD; eval "$kr_e"; eval "$2"; shift 2; exec "$@"'
kr_fix=
# kr_handover opens the file on fd 7 for the job's last exec and removes
# it: once the job runs, the environment it was kept in is gone (the open
# descriptor reads it once, then kr_wrap closes it).
kr_handover() {
	exec 7</run/kran-job.env || exit 125
	rm -f /run/kran-job.env || kr_warn "could not remove the kept environment"
}
# kran-init env scrub: end

# kran-init runs as root: it calls only the image's own programs, never one
# found on the job's PATH, whose first directories other jobs can write (the
# shared home's ~/.local/bin and ~/go/bin, the shared cache's cargo/bin): a
# planted awk or flock there would run as root at every later job's start.
# The job's PATH is given back for the job alone, by kr_wrap.
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH
kr_rootpath=$PATH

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
# config wins over this global one). mise runs a tool by the name it is
# started as: a link per tool binary in mise-links/ (not on any PATH) is
# that tool's mise shim. The job's shims (on its PATH) are wrappers of
# these links, written below; the tools are installed before the job's
# command runs (below), and a link installs its tool on use when a later
# step removed it.
mkdir -p "$kr_lib/shims" "$kr_lib/mise-links"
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
	ln -sf "$kr_mise" "$kr_lib/mise-links/$kr_b"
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
		case $kr_val in *[Uu][Tt][Ff]-8 | *[Uu][Tt][Ff]8)
			eval "$kr_var=C.UTF-8"
			kr_fix="$kr_fix export $kr_var=C.UTF-8;"
			;;
		esac
	done
fi

# --- paths from the origin that do not exist here would break TLS or
# tool lookups instead of falling back to the defaults.
for kr_var in SSL_CERT_FILE SSL_CERT_DIR NODE_EXTRA_CA_CERTS REQUESTS_CA_BUNDLE CURL_CA_BUNDLE GIT_SSL_CAINFO JAVA_HOME VIRTUAL_ENV CONDA_PREFIX; do
	eval "kr_val=\${$kr_var:-}"
	if [ -n "$kr_val" ] && [ ! -e "$kr_val" ]; then
		unset "$kr_var"
		kr_fix="$kr_fix unset $kr_var;"
	fi
done

# --- /tmp is a fresh volume (the job's own, on the Docker host's disk).
chmod 1777 /tmp 2>/dev/null || kr_warn "could not open /tmp to the job"

# --- the --needs rootless-engine class (SPEC §6.15; kran sets
# KRAN_INIT_ROOTLESS to the first subordinate id for it alone): the job's
# user gets 65536 subordinate uids and gids, which newuidmap and newgidmap
# map into the user namespaces it makes, and the engine (podman) keeps its
# storage on the job's /tmp, which goes with the container. Its containers
# get no cgroup of their own: they stay in the job's, under its limits,
# and end with it. No keyring (keyctl stays barred).
kr_sub=${KRAN_INIT_ROOTLESS:-}
case $kr_sub in
'') ;;
*[!0-9]*) kr_warn "the rootless-engine class has no valid subordinate id ($kr_sub)" ;;
*)
	{ printf '%s:%s:65536\n' "$kr_user" "$kr_sub" >/etc/subuid &&
		printf '%s:%s:65536\n' "$kr_user" "$kr_sub" >/etc/subgid &&
		chmod 644 /etc/subuid /etc/subgid; } ||
		kr_warn "could not write the job's subordinate ids; a rootless engine will not start"
	{ mkdir -p /etc/containers/containers.conf.d &&
		printf '[storage]\ndriver = "overlay"\nrootless_storage_path = "/tmp/kran-engine/storage"\n' >/etc/containers/storage.conf &&
		printf '[containers]\ncgroups = "disabled"\nkeyring = false\n\n[engine]\ncgroup_manager = "cgroupfs"\nevents_logger = "file"\n' >/etc/containers/containers.conf.d/50-kran.conf; } ||
		kr_warn "could not write the rootless engine's configuration"
	;;
esac

kr_groups=$kr_gid$kr_extra
# kr_drop runs a program as the job's user with the job's environment
# (kr_wrap; root's PATH, as before), from /. It replaces the subshell it is
# called in (every caller runs it in one), so no root shell stays behind
# waiting for it: in the rootless-engine class no process of the container
# may be root after the drop (SPEC §6.15).
kr_drop() {
	exec setpriv --reuid="$kr_uid" --regid="$kr_gid" --groups="$kr_groups" -- \
		/bin/sh -c "$kr_wrap" kran-init / "$kr_fix PATH=$kr_rootpath; export PATH;" "$@" 7</run/kran-job.env
}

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
# kr_cap NAME MAX: a bound in seconds, MAX, or shorter where NAME asks for
# a shorter one (tests); never longer.
kr_cap() {
	eval "kr_c=\${$1:-}"
	case $kr_c in '' | *[!0-9]*) kr_c=$2 ;; esac
	kr_c=${kr_c#"${kr_c%%[!0]*}"} # base 10: a leading zero is no octal
	[ -n "$kr_c" ] || kr_c=$2
	[ "$kr_c" -le "$2" ] || kr_c=$2
	echo "$kr_c"
}
# The wait says itself every minute: the land gate cancels a placed job
# silent for 10 minutes (review of f5cd6a5, F-2).
kr_lock=/kran/cache/.kran-lock
kr_nolock= # set: the lock exists and was not taken (the trim may run beside)
if [ -f "$kr_lock" ] && [ -r "$kr_lock" ] && command -v flock >/dev/null 2>&1 && exec 9<"$kr_lock"; then
	if flock -s -n 9; then
		(kr_drop sleep infinity </dev/null >/dev/null 2>&1 &)
	else
		kr_lockmax=$(kr_cap KRAN_INIT_LOCK_MAX 900)
		kr_beat=$(kr_cap KRAN_INIT_BEAT 60)
		kr_warn "waiting for the shared caches (the cache trim holds them; at most $kr_lockmax s)"
		kr_w=0
		kr_nolock=1
		while [ "$kr_w" -lt "$kr_lockmax" ]; do
			kr_s=$((kr_lockmax - kr_w))
			[ "$kr_s" -le "$kr_beat" ] || kr_s=$kr_beat
			if flock -s -w "$kr_s" 9; then
				kr_nolock=
				break
			fi
			kr_w=$((kr_w + kr_s))
			[ "$kr_w" -ge "$kr_lockmax" ] || kr_warn "still waiting for the shared caches (${kr_w} s)"
		done
		if [ -z "$kr_nolock" ]; then
			(kr_drop sleep infinity </dev/null >/dev/null 2>&1 &)
		else
			kr_warn "the shared caches stayed locked for $kr_lockmax s; running anyway, and installing nothing before the job (a tool installs on its first use)"
		fi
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

# --- the job's shims, and its tools where a machine keeps its own. Each
# binary of the job's tools gets a small wrapper in the shims directory (the
# first on the job's PATH), and in /usr/local/bin when the image has no
# binary of that name: a program that looks a tool up only in fixed system
# directories (never on PATH, as a hardened tool runner does) finds the
# job's toolchain there, as on the origin; a binary of the image is never
# shadowed. A wrapper gives mise kran's settings when the caller cleared its
# environment (they live only in the environment, and in this file), then
# runs the tool's mise link. Why the shims directory too (2026-12-02): a Go
# test that ran the job's python3 shim with an environment of its own
# (`cmd.Env = []string{"X=1"}`) got "No version is set for shim: python3"
# from mise and went red on that node only. This runs after every other
# step as root, so no command run as root here can be one of these
# wrappers.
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
# kr_wrapper NAME PASS OWN: the wrapper of binary NAME. The same process
# back in the wrapper (KRAN_WRAP_PID) is one of two things: mise had no
# version of the tool for the job (none set, or a repo's config says
# "system") and ran the next NAME on PATH that is not mise itself, which is
# this wrapper; or the real tool, which mise started in this same process,
# ran its own name again by PATH with the shims ahead of its install (review
# of f5cd6a5, F-1: a python that execs "python3" got the image's 3.13
# instead of the job's 3.12). So the wrapper first asks mise which NAME
# the job has and runs that when it is a real program (not one of kran's
# wrappers in OWN, not mise). When mise names none (`mise which` never
# installs: a tree the tool changed into pins a version not on the node,
# review of 41e93ec, R2-1), it runs mise once more (state :m), which
# installs that version and runs it, or falls back to "system" and so to
# this wrapper again; back in state :m it asks `mise which` once more and
# otherwise goes on along PATH as mise
# would, past the directories in PASS and any file that is one of OWN
# under another spelling (kran//shims, F-5); the same process back once
# more after that is a loop, which ends 127 with "mise has no NAME for this
# job". A nested call runs under a process of its own and is no loop.
kr_wrapper() {
	printf '#!/bin/sh\n# kran: the job toolchain'"'"'s %s (runner-init)\n%s' "$1" "$kr_menv"
	printf '%s\n' "$kr_homefix"
	printf 'case ${KRAN_WRAP_PID:-} in\n'
	printf '"$$:%s:on") echo "kran: mise has no %s for this job" >&2; exit 127 ;;\n' "$1" "$1"
	printf '"$$:%s" | "$$:%s:m")\n' "$1" "$1"
	printf '\tkr_st=$KRAN_WRAP_PID\n'
	printf '\tKRAN_WRAP_PID="$$:%s:on"; export KRAN_WRAP_PID\n' "$1"
	printf '\tkr_own() { for kr_o in %s; do [ "$1" -ef "$kr_o" ] && return 0; done; [ "$1" -ef %s ]; }\n' "$3" "$kr_mise"
	printf '\tkr_w=$(%s which %s 2>/dev/null </dev/null) || kr_w=\n' "$kr_mise" "$1"
	printf '\tcase $kr_w in /*) if [ -f "$kr_w" ] && [ -x "$kr_w" ] && ! kr_own "$kr_w"; then unset KRAN_WRAP_PID; exec "$kr_w" "$@"; fi ;; esac\n'
	printf '\tif [ "$kr_st" = "$$:%s" ]; then KRAN_WRAP_PID="$$:%s:m"; export KRAN_WRAP_PID; exec %s "$@"; fi\n' "$1" "$1" "$kr_lib/mise-links/$1"
	printf '\tset -f; kr_ifs=$IFS; IFS=:\n'
	printf '\tfor kr_d in ${PATH:-}; do\n'
	printf "\t\tcase \$kr_d in ''%s) continue ;; esac\n" "$2"
	printf '\t\tif [ -f "$kr_d/%s" ] && [ -x "$kr_d/%s" ] && ! kr_own "$kr_d/%s"; then IFS=$kr_ifs; exec "$kr_d/%s" "$@"; fi\n' "$1" "$1" "$1" "$1"
	printf '\tdone\n'
	printf '\techo "kran: mise has no %s for this job" >&2; exit 127 ;;\n' "$1"
	printf 'esac\n'
	printf 'KRAN_WRAP_PID="$$:%s"; export KRAN_WRAP_PID\n' "$1"
	printf 'exec %s "$@"\n' "$kr_lib/mise-links/$1"
}
for kr_b in ${KRAN_INIT_SHIMS:-}; do
	case $kr_b in '' | .* | *[!A-Za-z0-9._+-]*) continue ;; esac
	[ -L "$kr_lib/mise-links/$kr_b" ] || continue
	kr_have=
	for kr_d in /usr/local/sbin /usr/local/bin /usr/sbin /usr/bin /sbin /bin; do
		if [ -e "$kr_d/$kr_b" ] || [ -L "$kr_d/$kr_b" ]; then
			kr_have=1
			break
		fi
	done
	kr_pass=" | $kr_lib/shims | $kr_lib/shims/"
	kr_ownf="$kr_lib/shims/$kr_b"
	[ -n "$kr_have" ] || kr_pass="$kr_pass | /usr/local/bin | /usr/local/bin/"
	[ -n "$kr_have" ] || kr_ownf="$kr_ownf /usr/local/bin/$kr_b"
	kr_wrapper "$kr_b" "$kr_pass" "$kr_ownf" >"$kr_lib/shims/$kr_b" && chmod 0755 "$kr_lib/shims/$kr_b" ||
		kr_warn "could not place the shim of $kr_b"
	[ -z "$kr_have" ] || continue
	kr_wrapper "$kr_b" "$kr_pass" "$kr_ownf" >"/usr/local/bin/$kr_b" && chmod 0755 "/usr/local/bin/$kr_b" ||
		kr_warn "could not place $kr_b in /usr/local/bin"
done

# --- the job's tools the cache trim removed are installed again before its
# command runs: a shim installs only its own tool, and mise gives a tool's
# children (a `go test` started through the go shim) only the installed
# tools on PATH, so python the trim had removed was found by them as its
# bare shim (2026-12-02). Only a tool this node installed before (its
# installs/<tool> directory exists: the trim removes versions, never that
# directory) is installed here, so a job pays nothing for the tools no job
# here uses; a tool never installed on the node installs on its first use,
# through its shim (review of f5cd6a5, item 1). One look per tool, no mise
# call when all are there; what is missing is installed in one mise call as
# the job's user, under the cache lock (never without it: F-3), its output
# passed on line by line and a line each minute it is silent (the land gate
# cancels a placed job silent for 10 minutes: F-2), within 15 minutes, a
# KILL 30 s after (F-4). A tool that cannot be installed is said on one
# line and the job runs: one that never uses it must not fail, one that
# does tries again on use.
kr_toolok() { # tool version: installed whole? (a version alias is a link)
	[ -n "${MISE_DATA_DIR:-}" ] && [ -d "$MISE_DATA_DIR/installs/$1/$2" ] || return 1
	kr_r=$2
	if [ -L "$MISE_DATA_DIR/installs/$1/$2" ]; then
		kr_r=$(readlink -f "$MISE_DATA_DIR/installs/$1/$2") || return 1
	fi
	[ ! -e "${MISE_CACHE_DIR:-/nonexistent}/$1/${kr_r##*/}/incomplete" ] && [ ! -e "${MISE_CACHE_DIR:-/nonexistent}/$1/$2/incomplete" ]
}
kr_missing=
for kr_t in ${KRAN_INIT_TOOLS:-}; do
	kr_k=${kr_t%%=*}
	kr_v=${kr_t#*=}
	case $kr_k in '' | *[!a-z0-9_-]*) continue ;; esac
	case $kr_v in '' | *[!A-Za-z0-9._+-]*) continue ;; esac
	[ -n "${MISE_DATA_DIR:-}" ] && [ -d "$MISE_DATA_DIR/installs/$kr_k" ] || continue
	kr_toolok "$kr_k" "$kr_v" || kr_missing="$kr_missing $kr_k@$kr_v"
done
if [ -n "$kr_missing" ] && [ -n "$kr_nolock" ]; then
	kr_warn "not installing${kr_missing} now (removed by the cache trim; the shared caches are not held): a command that uses one installs it"
elif [ -n "$kr_missing" ]; then
	kr_imax=$(kr_cap KRAN_INIT_INSTALL_MAX 900)
	kr_beat=$(kr_cap KRAN_INIT_BEAT 60)
	kr_warn "installing${kr_missing} for this job (removed by the cache trim on this node; mise's output follows)"
	kr_log=$(mktemp) || kr_log=/tmp/kran-install.$$
	(
		trap 'kill "$kr_hs" 2>/dev/null; exit 0' TERM
		kr_m=0
		while :; do
			sleep "$kr_beat" &
			kr_hs=$!
			wait "$kr_hs"
			kr_m=$((kr_m + kr_beat))
			kr_warn "still installing${kr_missing} (${kr_m} s)"
		done
	) </dev/null 9<&- &
	kr_hb=$!
	{
		(cd / && eval "$kr_homefix" && kr_drop timeout -k 30 "$kr_imax" "$kr_mise" install $kr_missing </dev/null 9<&- 2>&1)
		echo $? >"$kr_log.rc"
	} | while IFS= read -r kr_l; do
		printf 'kran: mise: %s\n' "$kr_l" >&2
		printf '%s\n' "$kr_l" >>"$kr_log"
	done
	kill "$kr_hb" 2>/dev/null
	wait "$kr_hb" 2>/dev/null
	kr_rc=$(cat "$kr_log.rc" 2>/dev/null) || kr_rc=1
	kr_out=$(cat "$kr_log" 2>/dev/null)
	rm -f "$kr_log" "$kr_log.rc"
	for kr_t in $kr_missing; do
		kr_k=${kr_t%%@*}
		kr_v=${kr_t#*@}
		kr_toolok "$kr_k" "$kr_v" && continue
		if [ "$kr_rc" = 124 ] || [ "$kr_rc" = 137 ]; then
			kr_why="mise did not finish in $kr_imax s"
		else
			kr_why=$(printf '%s\n' "$kr_out" | grep -F "$kr_t" | tail -n 1 | cut -c1-240)
			[ -n "$kr_why" ] || kr_why=$(printf '%s\n' "$kr_out" | tail -n 1 | cut -c1-240)
		fi
		kr_warn "could not install $kr_k $kr_v for this job; a command that uses it tries again (${kr_why:-mise ended $kr_rc})"
	done
fi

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

# --- the drop. The job gets its environment back (kr_wrap) without
# kran-init's own variables. A job of the rootless-engine class has no
# Docker init (no root process may stay in its container, SPEC §6.15):
# kran-init is its pid 1, and tini, run as the job's user, takes that place
# to reap and to pass signals on.
kr_inits='KRAN_INIT_ROOTLESS KRAN_INIT_NOFSYNC_OFF_REASON KRAN_INIT_NOFSYNC KRAN_INIT_NOFSYNC_QUIET KRAN_INIT_NOFSYNC_TRACE KRAN_INIT_UID KRAN_INIT_GID KRAN_INIT_GROUPS KRAN_INIT_USER KRAN_INIT_GROUP KRAN_INIT_TOOLS KRAN_INIT_SHIMS KRAN_INIT_TZ KRAN_INIT_DOCKER_MAP KRAN_INIT_CONTAINER KRAN_INIT_OOM_SCORE KRAN_INIT_CPUSET KRAN_INIT_CGROUP_PARENT KRAN_INIT_HOME_FRESH'
kr_tini=
if [ -n "$kr_sub" ]; then
	kr_tini=/usr/bin/tini
	[ -x "$kr_tini" ] || {
		kr_warn "the rootless-engine image has no tini; remove it so kran builds it again"
		exit 125
	}
fi
# (the same names as kr_inits, which the job's side unsets too: they are in
# the kept environment)
unset KRAN_INIT_ROOTLESS KRAN_INIT_NOFSYNC_OFF_REASON KRAN_INIT_NOFSYNC KRAN_INIT_NOFSYNC_QUIET KRAN_INIT_NOFSYNC_TRACE KRAN_INIT_UID KRAN_INIT_GID KRAN_INIT_GROUPS KRAN_INIT_USER KRAN_INIT_GROUP KRAN_INIT_TOOLS KRAN_INIT_SHIMS KRAN_INIT_TZ KRAN_INIT_DOCKER_MAP KRAN_INIT_CONTAINER KRAN_INIT_OOM_SCORE KRAN_INIT_CPUSET KRAN_INIT_CGROUP_PARENT KRAN_INIT_HOME_FRESH LANG
kr_fix="$kr_fix unset $kr_inits;"
kr_handover
if [ -n "$kr_nofsync" ]; then
	exec "$kr_setpriv" --reuid="$kr_uid" --regid="$kr_gid" --groups="$kr_groups" -- ${kr_tini:+"$kr_tini" -s --} \
		/bin/sh -c "$kr_wrap" kran-job "$kr_cwd" "$kr_fix" \
		"$kr_lib/kran" internal nofsync --rules "$kr_nofsync" ${kr_nofsync_quiet:+"$kr_nofsync_quiet"} ${kr_nofsync_trace:+--trace "$kr_nofsync_trace"} -- "$@" 9<&-
fi
exec "$kr_setpriv" --reuid="$kr_uid" --regid="$kr_gid" --groups="$kr_groups" -- ${kr_tini:+"$kr_tini" -s --} \
	/bin/sh -c "$kr_wrap" kran-job "$kr_cwd" "$kr_fix" "$@" 9<&-

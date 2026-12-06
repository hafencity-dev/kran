# kran-runner for the --needs rootless-engine class (SPEC §6.15): this kran
# version's runner image (BASE) plus a rootless container engine. Built only
# on a node whose owner opted in (the file accept-rootless-engine beside config.toml), so every other
# node's image, and every other job's container, stays as it was.
#
# podman with crun, conmon and netavark, pasta (passt) for the network,
# newuidmap/newgidmap (uidmap) for the job user's subordinate ids, and tini,
# which kran-init starts as the job's user in the place of Docker's init (no
# root process stays in the class's container). No other network stack
# (containernetworking-plugins, iptables): pasta needs neither. The packages
# are pinned to Debian 13's versions (the same on amd64 and arm64; read
# from the archive on 2026-12-06): bump them together. A version the mirror
# no longer has fails the build, and the node reads "unknown" with why until
# they are bumped.
#
# The class's container runs without no-new-privileges, so that
# newuidmap/newgidmap can map the job's subordinate ids. Nothing else may
# gain anything by that: every setuid and setgid bit and every file
# capability on the image's file system is removed, the two helpers get the
# one capability each needs as a file capability (cap_setuid / cap_setgid)
# instead of setuid root, and the build fails if anything else is left (the
# probe checks the same in every container it starts). A setuid-root
# newuidmap would not work here anyway: root without CAP_DAC_OVERRIDE (the
# container's bounding set is SETUID, SETGID, KILL) cannot open the job's
# /proc/<pid>/uid_map, which the job's user owns.
ARG BASE
FROM ${BASE}
RUN set -eu; apt-get update \
 && apt-get install -y --no-install-recommends \
      podman=5.4.2+ds1-2+b2 crun=1.21-1 conmon=2.1.12-4 netavark=1.14.0-2 \
      golang-github-containers-common=0.62.2+ds1-2 golang-github-containers-image=5.34.2-1 \
      passt=0.0~git20250503.587980c-2+deb13u1 uidmap=1:4.17.4-2+deb13u1 tini=0.19.0-3+b8 \
      containernetworking-plugins- iptables- \
 && rm -rf /var/lib/apt/lists/* \
 && find / -xdev -type f -perm /6000 -exec chmod ug-s {} + \
 && find / -xdev -type f -exec getcap {} + 2>/dev/null | sed -E 's/ (cap_|=).*$//' | while IFS= read -r f; do setcap -r "$f"; done \
 && setcap cap_setuid=ep /usr/bin/newuidmap \
 && setcap cap_setgid=ep /usr/bin/newgidmap \
 && test -z "$(find / -xdev -type f -perm /6000)" \
 && test "$(find / -xdev -type f -exec getcap {} + 2>/dev/null | sed -E 's/ (cap_|=).*$//' | sort | tr '\n' ' ')" = "/usr/bin/newgidmap /usr/bin/newuidmap " \
 && podman --version && tini --version
LABEL kran.rootless="1"

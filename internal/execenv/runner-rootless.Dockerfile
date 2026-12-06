# kran-runner for the --needs rootless-engine class (SPEC §6.15): this kran
# version's runner image (BASE) plus a rootless container engine. Built only
# on a node whose owner opted in (accept.rootless_engine), so every other
# node's image, and every other job's container, stays as it was.
#
# podman with crun, conmon and netavark, pasta (passt) for the network, and
# newuidmap/newgidmap for the job user's subordinate ids. No other network
# stack (containernetworking-plugins, iptables): pasta needs neither.
#
# The class's container runs without no-new-privileges, so that
# newuidmap/newgidmap can map the job's subordinate ids. Nothing else may
# gain anything by that: every setuid and setgid bit and every file
# capability is removed, and the two helpers get the one capability each
# needs as a file capability (cap_setuid / cap_setgid) instead of setuid
# root. A setuid-root newuidmap would not work here anyway: root without
# CAP_DAC_OVERRIDE (the container's bounding set is SETUID, SETGID, KILL)
# cannot open the job's /proc/<pid>/uid_map, which the job's user owns.
ARG BASE
FROM ${BASE}
RUN set -eu; apt-get update \
 && apt-get install -y --no-install-recommends podman uidmap passt containernetworking-plugins- iptables- \
 && rm -rf /var/lib/apt/lists/* \
 && find / -xdev \( -perm -4000 -o -perm -2000 \) -type f -exec chmod ug-s {} + \
 && getcap -r /usr 2>/dev/null | awk '{print $1}' | xargs -r setcap -r \
 && setcap cap_setuid=ep /usr/bin/newuidmap \
 && setcap cap_setgid=ep /usr/bin/newgidmap \
 && podman --version
LABEL kran.rootless="1"

#!/bin/bash
# qits-5760, step 1: measures image builders on one node. For the desk (qits:desk-admin). It needs bash, curl, jq, git and the qits CLI.
#
#   builder-trial.sh check            looks only: node, room, releases that build, what is left of an earlier trial, and whether the registry
#                                     still has all that the chosen commits name     (seconds)
#   builder-trial.sh commits          chooses the commits anew; all parts build them from then on     (seconds, nothing on the node)
#   builder-trial.sh setuid           setuid programs and file capabilities of the tools image, in a container like B; then asks the mirror
#                                     of the node, from a container, for all that the commits name, and reads the base images once     (2-6 min)
#   builder-trial.sh round 1 [B C D]  round 1; fills the store of each builder first with earlier commits (the slow part)
#   builder-trial.sh round 2 [D C B]  round 2, in the other order. A second result of a builder stands beside the first in the table
#   builder-trial.sh cislot [C D]     ci-slot alone, from an empty cache of its own steps, on C and D
#   builder-trial.sh a 1 | a 2        builder A, only with TRIAL_A=yes (see below). Last and alone; then "round 2 C" once more
#   builder-trial.sh table            the table for the ticket
#   builder-trial.sh cleanup          removes every container and volume of the trial
#   builder-trial.sh all              chooses the commits, then all of these in turn, at the end A with TRIAL_A=yes; cleans up, also after a break
#
# THE COMMITS: a clean-up of the registry removes versions that nothing current names, within hours. So "commits" walks back from the head of each
# main and takes three commits that change the image, and of which all can still be fetched. Each part asks the registry again before it begins.
#
# B: a builder as each release request has its own. C: B with processSandbox. D: C with less memory. Each has a store of its own.
#
# WHAT IT DOES TO THE NODE. It requests containers of the consumer "qits-5760-trial" from nodes-control, two at a time (a builder and its client), with ids
# of its own. Each ends by itself after a time limit, also when this script is killed. The stores are own volumes of the builders and are removed with them.
# One small volume, qits-5760-trial-socket, stays: nothing in nodes-control deletes shared volumes. The command for it is printed at the end.
# It pushes nothing, and gives no token to any container: git, packages and images come from the mirror of the node, which asks for none.
#
# IT STOPS when a release lease with memory is on the node: releases would falsify the numbers and be slowed down. It never touches the maintenance of
# the node: "check" prints the two commands for the desk.
#
# BUILDER A is the runner's own, with which releases build now. The builds of part "a" use it the way a release does: they write layers and build cache into
# ITS store, the shared one of the node. It is made for that, and the runner deletes them by its own rules after the next builds. Nothing else of it is changed, and
# its memory is read with `qits targets docker exec` (each call is in the audit of the target). Because it writes there, it runs only with TRIAL_A=yes.
#
# Results are files in $TRIAL_DIR (default: qits-5760-results beside this script). The token comes from QITS_TOKEN or QITS_TOKEN_FILE, as for the CLI.
set -uo pipefail

NODE=${TRIAL_NODE:-workstation}
DIR=${TRIAL_DIR:-$(cd "$(dirname "$0")" && pwd)/qits-5760-results}
DOMAIN=${QITS_DOMAIN:-wohlben.eu}
API=${QITS_NODES_URL:-https://nodes.$DOMAIN}
API=${API%/}/nodes/api
CONSUMER=qits-5760-trial
SOCKETS=qits-5760-trial-socket
REGISTRY=registry.qits.$DOMAIN
GIT=${TRIAL_GIT:-8273c743-e0bb-4d93-90d4-391aa10d9151}   # the project qits on the git host
MEMORY_B=${TRIAL_MEMORY_B:-8192} MEMORY_C=${TRIAL_MEMORY_C:-8192} MEMORY_D=${TRIAL_MEMORY_D:-4096}
CLIENT_MB=${TRIAL_CLIENT_MB:-2048}
FREE_DISK_GB=${TRIAL_FREE_DISK_GB:-120}
LIMIT_FILL=${TRIAL_LIMIT_FILL:-900} LIMIT_ROUND=${TRIAL_LIMIT_ROUND:-600} LIMIT_CISLOT=${TRIAL_LIMIT_CISLOT:-1500} LIMIT_LIST=240 LIMIT_WARM=600

GITHOST=${TRIAL_GITHOST:-https://githost.qits.$DOMAIN/git}

# Only the fallback, for TRIAL_COMMITS=script: "commits" chooses newer ones, as the registry keeps what these name for some hours only.
# name|repository|Dockerfile|target|rewrite timestamps|commit that fills the store|commit of round 1|commit of round 2
IMAGES='editor|qits-workspace-editor-oci|Dockerfile||yes|e7906425eaba7db524410c0e4bf760528806bc7c|6a87e5b521367c050805776a46ac0b90b0f93d8c|9239667d7a0bb0a3d85a70921dcb7258274261ee
githost|qits-githost-goservice|docker/Dockerfile||yes|653b7bd9b16929085c8b1885e0f62fc4277b748b|f048168a04df6f784e15b63c018884f90254b459|63d0515b5cca4b43030a9fd432d781beba6bca11
dns|qits-dns-service|docker/Dockerfile||yes|d9ed30347a6da9ad938782a42fa25513bead01c0|ddd25a2597a7ec205b6f3def29b3b21e5bb7813d|04b01c86083f5d1244e3934bacd9edd0b4f441ff
workspaces|qits-workspaces-goservice|docker/Dockerfile||yes|a0ed484150aa74e8ce4c81f4b51e0a22d199ff65|3dbd71c51d14ff4fa356faf0da623eee4a6d2679|d4d90cfdb5559b59d3977cb6d7d34b69a9f7d5e7
events|qits-events-goservice|docker/Dockerfile||yes|f0d7939b379126384164bfb462ca0c3023dc0766|ed2932c161fc216ac75c812208285b73d52177a8|e9bc268d02b5d6d9ff426aa124b94369f6027d37'
CISLOT='ci-slot|qits-build-images-oci|ci-slot/Dockerfile|ci-slot|no|28866f07e4a8eb21e926c2d22c22400cfe41b468'
# Go services that take the place of one without three commits that can be built
SPARE='qits-projects-goservice qits-orchestrator-goservice qits-system-goservice qits-maintenance-goservice qits-observability-goservice'
[ -z "${TRIAL_IMAGES:-}" ] || IMAGES=$(cat "$TRIAL_IMAGES")
[ -z "${TRIAL_CISLOT:-}" ] || CISLOT=$(cat "$TRIAL_CISLOT")

# ---------------------------------------------------------------- what runs in the containers

# shellcheck disable=SC2016
LIST='set -u
export PATH=$PATH:/usr/sbin:/sbin
echo "@user $(id)"
echo "@bounding $(grep CapBnd /proc/self/status | tr -d "\t")"
find / -xdev -type f \( -perm -4000 -o -perm -2000 \) -printf "@bit %m %u %g %p\n" 2>/dev/null
for d in /*; do case $d in /proc|/sys|/dev) ;; *) [ -L "$d" ] || getcap -r "$d" 2>/dev/null ;; esac; done | sed "s/^/@cap /"
command -v getcap > /dev/null || echo "@problem no getcap in the image"
echo "@hidden $(find / -xdev -type d ! -executable 2>/dev/null | tr "\n" " ")"
echo "@writable $(find /etc /usr /opt /root /var/lib /var/spool -xdev ! -type l -writable 2>/dev/null | head -20 | tr "\n" " ")"
echo "@fstab $(grep -E "^[^#].*user" /etc/fstab 2>/dev/null | tr "\n" ";")"
echo "@pam $(grep -hE "^[^#].*(trust|nopasswd|pam_permit|nullok)" /etc/pam.d/su /etc/pam.d/common-auth 2>/dev/null | tr "\n" ";")"
echo "@subuid $(cat /etc/subuid /etc/subgid 2>/dev/null | tr "\n" " ")"
[ -r /etc/shadow ] && echo "@problem user 1001 can read /etc/shadow"
got=$(echo "" | timeout 10 su root -c "id -u" 2>&1 | tail -1); echo "@try su-root-without-password: $got"
for p in sudo doas pkexec; do command -v $p > /dev/null && echo "@try $p: $(timeout 10 $p -n id -u 2>&1 < /dev/null | tail -1)"; done
unshare -U sleep 20 & at=$!; sleep 1
got=$(newuidmap $at 0 0 1 2>&1 && echo MAPPED); echo "@try newuidmap-to-uid-0-of-the-machine: $got"
kill $at 2>/dev/null
echo "@end"'

# The builder. It serves until its client says that it is done.
# shellcheck disable=SC2016
BUILDER='set -u
export HOME=/tmp/home XDG_RUNTIME_DIR=/tmp/run DOCKER_CONFIG=/tmp/home
mkdir -p $HOME $XDG_RUNTIME_DIR /workspace/store; echo "{}" > $HOME/config.json
at=/cache/git/$RUN; rm -rf "$at"; mkdir -p "$at" || { echo "@problem the shared volume cannot be written"; exit 3; }
trap "rm -rf $at" EXIT
dns=$(sed -n "s/^nameserver \([0-9.]*\)$/\"\1\"/p" /etc/resolv.conf | paste -sd,)
{ printf "[worker.oci]\n  networkMode = \"host\"\n  gc = false\n  max-parallelism = %s\n[dns]\n  nameservers = [%s]\n" "$(nproc)" "$dns"; printf "%s" "$TABLES"; } > /tmp/buildkitd.toml
sandbox=--oci-worker-no-process-sandbox; [ "$SANDBOX" = no ] || sandbox=
rootlesskit --state-dir=/tmp/rk --net=host --copy-up=/etc --copy-up=/run buildkitd $DEBUG --config /tmp/buildkitd.toml --root /workspace/store --addr "unix://$at/buildkitd.sock" $sandbox > /tmp/buildkitd.log 2>&1 &
bk=$!
export BUILDKIT_HOST=unix://$at/buildkitd.sock
for _ in $(seq 120); do buildctl debug workers > /dev/null 2>&1 && up=1 && break; kill -0 $bk 2>/dev/null || break; sleep 1; done
[ -n "${up:-}" ] || { echo "@problem buildkitd does not start"; tail -n 30 /tmp/buildkitd.log; exit 4; }
echo "@snapshotter $(buildctl debug workers -v | sed -n "s/.*worker.snapshotter:[[:space:]]*//p" | head -1)"
echo "@sandbox $SANDBOX, $(buildkitd --version | cut -d" " -f3), kernel $(uname -r), $(nproc) processors"
cg=/sys/fs/cgroup
written() { local d f sum=0; while read -r d f; do case $f in *wbytes=*) f=${f#*wbytes=}; sum=$((sum + ${f%% *})) ;; esac; done < $cg/io.stat; while read -r d f; do case $d in file_dirty|file_writeback) sum=$((sum + f)) ;; esac; done < $cg/memory.stat; echo $sum; }
( pa=0 ph=0; while :; do
    a=0 s=0 k=0 r=0
    while read -r n v; do case $n in anon) a=$v ;; shmem) s=$v ;; kernel) k=$v ;; slab_reclaimable) r=$v ;; esac; done < $cg/memory.stat
    h=$((a + s + k - r)); [ $a -le $pa ] || pa=$a; [ $h -le $ph ] || ph=$h; echo "$pa $ph" > /tmp/peaks.new && mv /tmp/peaks.new /tmp/peaks; sleep 1; done ) &
before=$(written)
touch "$at/ready"
until [ -e "$at/done" ]; do kill -0 $bk 2>/dev/null || { echo "@problem buildkitd ended"; tail -n 30 /tmp/buildkitd.log; break; }; sleep 1; done
echo "@written $(($(written) - before))"
read -r a h < /tmp/peaks; echo "@processes $a"; echo "@held $h"
echo "@container $(cat $cg/memory.peak 2>/dev/null || echo 0)"
echo "@kills $(sed -n "s/^oom_kill //p" $cg/memory.events)"
echo "@store $(buildctl du 2>/dev/null | sed -n "s/^Total:[[:space:]]*//p")"
[ -z "$DEBUG" ] || grep -oE "https?://[^/\" ]+/v2" /tmp/buildkitd.log | sort | uniq -c | sed "s/^ */@pulled /"
grep -iE "level=(warning|error|fatal)" /tmp/buildkitd.log | cut -c1-300 | sort -u -k3 | head -15
kill $bk; wait $bk 2>/dev/null
echo "@end"'

# The client. IMAGES has a line for each: name|repository|Dockerfile|target|rewrite|commit. All are built at once.
# shellcheck disable=SC2016
CLIENT='set -u
export HOME=/tmp/home DOCKER_CONFIG=/tmp/home; mkdir -p $HOME /tmp/src /tmp/out; echo "{}" > $HOME/config.json
at=/cache/git/$RUN remote=${ADDRESS:-}
over() { [ -n "$remote" ] || touch "$at/done" 2>/dev/null; }
trap over EXIT
while IFS="|" read -r name repo file target rewrite commit; do
  git init -q /tmp/src/$name && for try in 1 2 3; do git -C /tmp/src/$name -c credential.helper= fetch -q --depth 1 "$GITS/$repo" "$commit" && break; sleep 3; done
  git -C /tmp/src/$name checkout -q FETCH_HEAD || { echo "@problem $name: the commit $commit is not in the mirror"; exit 5; }
done <<< "$IMAGES"
if [ -z "$remote" ]; then
  for _ in $(seq 150); do [ -e "$at/ready" ] && break; sleep 1; done
  ADDRESS=unix://$at/buildkitd.sock
fi
buildctl --addr "$ADDRESS" debug workers > /dev/null || { echo "@problem the builder does not answer at $ADDRESS"; exit 6; }
build() {
  local out=type=oci,dest=/tmp/out/$1,tar=false args since rc=0
  [ "$5" != yes ] || out=$out,rewrite-timestamp=true
  args=(--opt "filename=$3" --opt "build-arg:QITS_DOMAIN=$DOMAIN" --opt "build-arg:GONOSUMDB=qits.$DOMAIN" --opt "build-arg:GOPROXY=$GOPROXY" --opt build-arg:SOURCE_DATE_EPOCH=0)
  [ -z "$4" ] || args+=(--opt "target=$4")
  since=$(date +%s%N)
  buildctl --addr "$ADDRESS" build --progress plain --frontend dockerfile.v0 --local context=/tmp/src/$1 --local dockerfile=/tmp/src/$1 "${args[@]}" --output "$out" > /tmp/$1.log 2>&1 || rc=$?
  echo "@image $1 $rc $((($(date +%s%N) - since) / 100000000)) $(grep -c " CACHED" /tmp/$1.log) $(du -sm /tmp/out/$1 2>/dev/null | cut -f1)"
}
since=$(date +%s%N)
while IFS="|" read -r name repo file target rewrite commit; do build "$name" "$repo" "$file" "$target" "$rewrite" "$commit" & done <<< "$IMAGES"
wait
echo "@all $((($(date +%s%N) - since) / 100000000))"
over
w=0; while read -r d f; do case $f in *wbytes=*) f=${f#*wbytes=}; w=$((w + ${f%% *})) ;; esac; done < /sys/fs/cgroup/io.stat
while read -r d f; do case $d in file_dirty|file_writeback) w=$((w + f)) ;; esac; done < /sys/fs/cgroup/memory.stat
echo "@clientwritten $w"
for l in /tmp/*.log; do
  n=$(basename $l .log)
  awk -v n="$n" "/^#[0-9]+ \\[/ && !/^#[0-9]+ \\[internal\\]/ && !(\$1 in s) {k=\$1; \$1=\"\"; sub(/ [0-9]+\/[0-9]+\]/, \"]\"); s[k]=substr(\$0,2,90)} /^#[0-9]+ (CACHED|DONE)/ && (\$1 in s) && !d[\$1]++ {print \"@step \" n \" \" (\$2 == \"CACHED\" ? \"cached\" : \"built\") \" \" s[\$1]}" $l
  grep -q "^error" $l && grep -ohE "[^ ]+@[^ ]+: module lookup disabled by GOPROXY=off|reading [^ ]+: 404 Not Found|failed to resolve source metadata for [^ ]+: .*not found|ERR_PNPM_FETCH_404.*|npm (ERR!|error) 404 .*" $l | sort -u | head -5 | cut -c1-250 | sed "s/^/@missing $n /"
done
grep -hoE "trial-says.*" /tmp/*.log | grep -v "[\"\$]"
for l in /tmp/*.log; do
  n=$(basename $l .log); echo "== $n: steps of 2 s and more"
  awk "/^#[0-9]+ \[/ && !(\$1 in s) {k=\$1; \$1=\"\"; s[k]=substr(\$0,1,110)} /^#[0-9]+ (DONE|ERROR)/ {t=\$3; sub(/s\$/,\"\",t); if (t+0 >= 2) print \"  \" t \" s \" s[\$1]}" $l
  grep -q "^error" $l && { echo "== $n failed"; tail -n 40 $l | cut -c1-400; }
done
echo "@end"'

# What the chosen commits name, asked at the mirror of the node, from where the builds ask. WANT has a line for each: git <repository> <commit>, or url <address>.
# shellcheck disable=SC2016
PROBE='set -u; export HOME=/tmp GITS
one() {
  case $1 in
    git) git init -q /tmp/$3 && git -C /tmp/$3 -c credential.helper= fetch -q --depth 1 "$GITS/$2" "$3" 2> /dev/null || echo "@gone $2 $3" ;;
    url) c=$(curl -s -m 60 -o /dev/null -w "%{http_code}" -H "Accept: $ACCEPT" "$2"); [ "$c" = 200 ] || echo "@gone $c $2" ;;
  esac
}
export -f one; export ACCEPT
printf "%s\n" "$WANT" | xargs -P 8 -L 1 bash -c "one \"\$@\"" one
echo "@asked $(printf "%s\n" "$WANT" | wc -l)"
# The layers of the base images once through the mirror, so that not the first builder alone waits for them to come from the registry.
layers() { # <address of a manifest>
  local m d
  m=$(curl -fsS -m 60 -H "Accept: $ACCEPT" "$1") || return 0
  d=$(jq -r "[.manifests[]? | select(.platform.architecture == \"amd64\" and .platform.os == \"linux\")][0].digest // empty" <<< "$m")
  [ -z "$d" ] || m=$(curl -fsS -m 60 -H "Accept: $ACCEPT" "${1%/*}/$d") || return 0
  jq -r ".config, .layers[]? | .digest" <<< "$m" | sed "s#^#${1%/manifests/*}/blobs/#"
}
printf "%s\n" "$WANT" | sed -n "s#^url \(.*/manifests/.*\)#\1#p" | while read -r u; do layers "$u"; done | awk -F/ "!s[\$NF]++" > /tmp/layers
timeout 400 xargs -r -P 4 -n 1 curl -fsS -m 390 -o /dev/null -w "%{size_download}\n" < /tmp/layers > /tmp/read 2> /tmp/read.err
awk "\$1 > 0 {s += \$1; n++} END {printf \"@warmed %d layers, %d MB\\n\", n, s / 1e6}" /tmp/read
[ "$(awk "\$1 > 0" /tmp/read | wc -l)" -ge "$(wc -l < /tmp/layers)" ] || echo "@cold $(wc -l < /tmp/layers) layers wanted $(sort -u /tmp/read.err | head -3 | tr "\n" " ")"
echo "@end"'

# ---------------------------------------------------------------- the platform

say() { printf '%s  %s\n' "$(date -u +%T)" "$*"; }
die() { say "STOPPED: $*"; exit 1; }
token() { if [ -n "${QITS_TOKEN:-}" ]; then printf %s "$QITS_TOKEN"; else cat "${QITS_TOKEN_FILE:?neither QITS_TOKEN nor QITS_TOKEN_FILE is set}"; fi; }

# api <method> <path> [<file with the body>]: the answer is in $ANSWER, its status in $CODE. The token is in no argument of a process and in no file.
api() {
  local body=()
  case $API in https://*|http://127.0.0.1:*) ;; *) die "no token goes to $API" ;; esac
  [ $# -lt 3 ] || body=(-H 'Content-Type: application/json' --data-binary "@$3")
  CODE=$(curl -sS -m 40 -o "$DIR/answer" -w '%{http_code}' -X "$1" -K <(printf 'header = "Authorization: Bearer %s"\n' "$(token)") "${body[@]}" "$API$2" 2> "$DIR/curl.err") || CODE=000
  ANSWER=$(cat "$DIR/answer" 2>/dev/null)
  [ "$CODE" != 000 ] || ANSWER=$(cat "$DIR/curl.err")
}
problem() { jq -r '"\(.code // ""): \(.message // "")"' <<< "$ANSWER" 2>/dev/null || printf %s "$ANSWER" | head -c 300; }
field() { jq -r "$1" <<< "$ANSWER" 2>/dev/null; }

# building: the release leases with memory on the node, "" when none, and a sentence when nobody can tell.
building() {
  local all
  all=$(qits targets leases --target "$NODE" -o json 2>&1) || { echo "the leases cannot be read: $(head -c 200 <<< "$all")"; return; }
  jq -r '[.[] | select((.slotType == "RELEASE" and .role != "PREPARER" or .slotType == "IMAGE_BUILD") and (.state | IN("GRANTED", "RUNNING")) and ((.releaseMemory // 0) > 0))
    | "\(.repository // .ownerRef) (\(.releaseMemory) MB)"] | join(", ")' <<< "$all" 2>/dev/null || echo "the leases cannot be understood"
}
quiet() { local b; b=$(building); [ -z "$b" ] || die "releases build on $NODE: $b. Start this part again later, or see \"check\" for the maintenance."; }

room() { # <MiB>
  api GET /resources
  [ "$CODE" = 200 ] || die "the resources cannot be read: $CODE $(problem)"
  local r free disk
  r=$(jq --arg n "$NODE" '.[] | select(.target == $n)' <<< "$ANSWER")
  [ "$(jq -r .state <<< "$r")" = current ] || die "nothing new is known of the resources of $NODE"
  free=$(jq '.containerMemory.freeBytes / 1048576 | floor' <<< "$r")
  disk=$(jq '[.fileSystems[].availableBytes] | max / 1073741824 | floor' <<< "$r")
  CPU=$(jq '.cpu.busyPercent // -1 | floor' <<< "$r")
  say "$NODE: $free MiB free for containers, $disk GiB free on disk, processors $CPU % busy"
  [ "$CPU" -le 25 ] || say "WARNING: the processors are busy already, for example with agents on this machine. The times of this run are worth less; the table shows it"
  [ "$free" -ge $(($1 + 2048)) ] || die "$1 MiB and 2048 to spare are needed"
  [ "$disk" -ge "$FREE_DISK_GB" ] || die "$FREE_DISK_GB GiB of free disk are needed"
}

tables() { # what the runner gives a builder: the cache of the node first, then the same hosts as today
  local c=${CACHE#http://} h
  for h in "docker.io hub" "quay.io quay" "registry.access.redhat.com redhat"; do
    printf '[registry."%s"]\n  mirrors = ["%s/r/%s", "%s/%s"]\n' "${h% *}" "$c" "${h#* }" "$REGISTRY" "${h#* }"
  done
  printf '[registry."%s"]\n  mirrors = ["%s/r"]\n[registry."%s"]\n  http = true\n' "$REGISTRY" "$c" "$c"
}

prepare() { # <yes: look for the tools image anew>
  [ -n "$(token)" ] || die "no token"
  api GET "/nodes/$NODE/mirror"
  [ "$CODE" = 200 ] || die "the mirror of $NODE: $CODE $(problem)"
  [ "$(field .serves)" = true ] || die "the mirror of $NODE does not serve now"
  CACHE=$(field .reported.addresses.images) GITS=$(field .reported.addresses.git)$GIT
  PACKAGES=$(field .reported.addresses.packages); GOPROXY=${PACKAGES}artifacts/go
  GOPROXY=$GOPROXY/go,$GOPROXY/golang,off
  if [ -n "${TRIAL_TOOLS_IMAGE:-}" ]; then TOOLS=$TRIAL_TOOLS_IMAGE
  elif [ -s "$DIR/tools-image" ] && [ "$1" = no ]; then TOOLS=$(cat "$DIR/tools-image")
  else # the one of the releases there, which is on the node already: so no login for the registry is needed
    TOOLS=$(qits targets leases --target "$NODE" -o json | jq -r '[.[] | select(.state == "RUNNING") | select((.spec.image // "") | contains("/release-tools@sha256:"))] | sort_by(.startedAt) | last | .spec.image // ""')
    # A quiet node has no running lease, for example during maintenance: then the image that "check" found
    [ -n "$TOOLS" ] || [ ! -s "$DIR/tools-image" ] || TOOLS=$(cat "$DIR/tools-image")
    [ -n "$TOOLS" ] || die "no running lease on $NODE names the tools image, and \"check\" has not noted one before. Set TRIAL_TOOLS_IMAGE to one that is on the node"
  fi
  printf '%s\n' "$TOOLS" > "$DIR/tools-image"
}

# ---------------------------------------------------------------- the commits, and whether what they name can still be fetched

REGISTRY_URL=${TRIAL_REGISTRY:-https://$REGISTRY} # another one only for a test of this script
ACCEPT='application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json'
declare -A CODES=()

# ask: takes paths of the registry on stdin and notes the status of each in CODES. Only HEAD, and each path once in a run of this script.
ask() {
  local path code url want=() try
  case $REGISTRY_URL in https://*|http://127.0.0.1:*) ;; *) die "no token goes to $REGISTRY_URL" ;; esac
  while read -r path; do [ -z "$path" ] || [ -n "${CODES[$path]:-}" ] || want+=("$path"); done < <(sort -u)
  for try in 1 2 3; do
    [ ${#want[@]} -gt 0 ] || return 0
    while read -r code url; do CODES[${url#"$REGISTRY_URL"/}]=$code; done < <(
      { printf 'header = "Authorization: Bearer %s"\nheader = "Accept: %s"\n' "$(token)" "$ACCEPT"; printf "url = \"$REGISTRY_URL/%s\"\noutput = \"/dev/null\"\n" "${want[@]}"; } |
        curl -s -g -I -Z --parallel-max 16 -m 120 -K - -w '%{http_code} %{url}\n' 2> /dev/null) # curl 7.88 prints its progress even with -s
    local again=()
    for path in "${want[@]}"; do case ${CODES[$path]:-000} in 200|404|410) ;; 401|403) die "the registry refuses this credential: ${CODES[$path]} for $path" ;; *) again+=("$path") ;; esac; done
    want=("${again[@]}"); [ ${#want[@]} = 0 ] || sleep 3
  done
  die "the registry gives no clear answer (${CODES[${want[0]}]:-000}) for ${want[0]}"
}
there() { local p; for p in "$@"; do [ "${CODES[$p]:-}" = 200 ] || return 1; done; } # <path ...>
spoken() { sed -E 's#^artifacts/go/[a-z]+/(.*)/@v/(.*)\.(mod|zip)$#\1@\2#; s#^v2/(.*)/manifests/(.*)$#image \1:\2#; s#^artifacts/npm/[a-z]+/##' | sort -u; }

# needs_of <git directory> <commit> <Dockerfile>: what a build of that commit fetches from the registry, as paths:
# the .mod of each module in go.sum, the .zip of the platform's own modules, the platform's own npm packages, and the images that the Dockerfile names.
needs_of() {
  local g=$1 c=$2 f
  while read -r f; do
    case $f in
      *go.sum) git -C "$g" show "$c:$f" | awk -v own="qits.$DOMAIN/" '
          function esc(s,  i, o, ch) { o = ""; for (i = 1; i <= length(s); i++) { ch = substr(s, i, 1); o = o (ch ~ /[A-Z]/ ? "!" tolower(ch) : ch) } return o }
          NF == 3 { mine = index($1, own) == 1; mod = sub(/\/go\.mod$/, "", $2); if (mod || mine) print "artifacts/go/" (mine ? "go" : "golang") "/" esc($1) "/@v/" esc($2) (mod ? ".mod" : ".zip") }' ;;
      *package-lock.json) git -C "$g" show "$c:$f" | jq -r '.packages[]?.resolved // empty | select(contains("/artifacts/npm/npm/")) | sub("^https?://[^/]*/"; "")' ;;
      *pnpm-lock.yaml) git -C "$g" show "$c:$f" | sed -nE "s#^  '?@qits/([^@'(]+)@([^'(:]+)'?:\$#artifacts/npm/npm/@qits/\1/-/\1-\2.tgz#p" ;;
    esac
  done < <(git -C "$g" ls-tree -r --name-only "$c" | grep -E '(^|/)(go\.sum|package-lock\.json|pnpm-lock\.yaml)$' | grep -vE '(^|/)testdata/')
  git -C "$g" show "$c:$3" | awk -v domain="$DOMAIN" '
    function full(s,  n) { gsub(/"/, "", s); while (match(s, /\$\{?[A-Za-z_][A-Za-z_0-9]*\}?/)) { n = substr(s, RSTART, RLENGTH); gsub(/[${}]/, "", n); s = substr(s, 1, RSTART - 1) arg[n] substr(s, RSTART + RLENGTH) } return s }
    function image(s,  host, rest, tag, first) {
      s = full(s); if (s == "scratch" || s == "" || s ~ /^[0-9]+$/ || s in stage) return
      first = s; sub(/\/.*/, "", first)
      if (index(s, "/") && first ~ /[.:]/) { host = first; rest = substr(s, length(first) + 2) } else { host = "docker.io"; rest = s }
      if (match(rest, /@/)) { tag = substr(rest, RSTART + 1); rest = substr(rest, 1, RSTART - 1); sub(/:[^\/]*$/, "", rest) }
      else if (match(rest, /:[^\/]*$/)) { tag = substr(rest, RSTART + 1); rest = substr(rest, 1, RSTART - 1) } else tag = "latest"
      if (host == "docker.io") rest = "hub/" (index(rest, "/") ? "" : "library/") rest
      else if (host == "quay.io") rest = "quay/" rest
      else if (host == "registry.access.redhat.com") rest = "redhat/" rest
      else if (host != "registry.qits." domain) return
      print "v2/" rest "/manifests/" tag }
    /^# *syntax *=/ { s = $0; sub(/^# *syntax *= */, "", s); image(s); next }
    /^[ \t]*#/ { next }
    toupper($1) == "ARG" && (i = index($2, "=")) { n = substr($2, 1, i - 1); arg[n] = n == "QITS_DOMAIN" ? domain : full(substr($2, i + 1)); next }
    toupper($1) == "FROM" { i = 2; while ($i ~ /^--/) i++; image($i); if (toupper($(i + 1)) == "AS") stage[$(i + 2)] = 1; next }
    { while (match($0, /(--from=|--mount=[^ ]*,from=)[^ ,]+/)) { s = substr($0, RSTART, RLENGTH); $0 = substr($0, RSTART + RLENGTH); sub(/.*from=/, "", s); image(s) } }'
}

history() { # <repository>: its main in $WORK/<repository>, with 80 commits
  [ ! -d "$WORK/$1" ] || return 0
  git init -q --bare "$WORK/$1" || return 1
  # shellcheck disable=SC2016
  TRIAL_T=$(token) GIT_TERMINAL_PROMPT=0 timeout 180 git -C "$WORK/$1" -c credential.helper= -c 'credential.helper=!f() { [ "$1" != get ] || printf "username=oauth2\npassword=%s\n" "$TRIAL_T"; }; f' \
    fetch -q --depth 80 "$GITHOST/$GIT/$1" +refs/heads/main:refs/heads/main 2> "$WORK/git.err" || { say "$1 cannot be read from the git host: $(tail -n 1 "$WORK/git.err" | cut -c1-200)"; rm -rf "${WORK:?}/$1"; return 1; }
}

builds() { # <git directory> <older> <newer> <Dockerfile>: whether the image of the newer one has to be built again, and not only looked up
  local g=$1 changed
  changed=$(git -C "$g" diff --name-only "$2" "$3")
  if git -C "$g" cat-file -e "$3:go.mod" 2> /dev/null; then
    grep -vE '_test\.go$|(^|/)testdata/|^golden-masters/|^docs/|^contracts/' <<< "$changed" | grep -qE '\.(go|sql|html|js|css|tmpl)$' ||
      git -C "$g" diff -U0 "$2" "$3" -- go.mod | grep -E '^[-+][^-+]' | grep -qvE 'golden-masters|^[-+][[:space:]]*(//|$)'
  else git -C "$g" diff -U0 "$2" "$3" -- "$4" | grep -E '^[-+][^-+]' | grep -qvE '^[-+][[:space:]]*#'; fi
}

# pick <name> <repository> <Dockerfile> <how many>: commits of main that build something, and of which all can be fetched. PICKED has them, oldest first.
# The registry deletes all day what only an older commit names, but keeps some. So those that outlived a newer one come first, as they are likely
# to be there in an hour too; else the newest.
pick() {
  local g=$WORK/$2 c needs gone seen=0 newer= found=0 any= older= kept=0 lasting=
  PICKED= WHY=
  history "$2" || { WHY="its history cannot be read"; return 1; }
  if git -C "$g" cat-file -e main:.gitmodules 2> /dev/null; then WHY="it has submodules, and the client of this trial fetches none"; return 1; fi
  for c in $(git -C "$g" log --first-parent --format=%H main); do
    seen=$((seen + 1)); [ $seen -le 40 ] || [ $found -lt "$4" ] || break
    { [ -z "$newer" ] || builds "$g" "$c" "$newer" "$3"; } || { [ -n "$WHY" ] && { [ -z "$older" ] || builds "$g" "$c" "$older" "$3"; }; } || continue
    needs=$(needs_of "$g" "$c" "$3"); ask <<< "$needs"
    gone=$(while read -r p; do [ -z "$p" ] || there "$p" || echo "$p"; done <<< "$needs" | spoken | paste -sd' ')
    if [ -n "$gone" ]; then WHY="${c:0:7} names what is gone: $gone"; continue; fi
    if [ $found -lt "$4" ] && { [ -z "$newer" ] || builds "$g" "$c" "$newer" "$3"; }; then any="$c $any" newer=$c found=$((found + 1)); fi
    if [ -n "$WHY" ] && { [ -z "$older" ] || builds "$g" "$c" "$older" "$3"; }; then lasting="$c $lasting" older=$c kept=$((kept + 1)); fi
    [ $kept -lt "$4" ] || { PICKED=$lasting; return 0; }
  done
  [ $found -lt "$4" ] || { PICKED=$any; return 0; }
  WHY="only $found of $4 commits can be built. ${WHY:-Its main has no more that change the image}"
  return 1
}

chosen() { # <line of IMAGES or CISLOT> <commits, oldest first>: the line, and what each commit needs
  local name repo file target rewrite rest c col=0
  IFS='|' read -r name repo file target rewrite rest <<< "$1"
  printf '%s|%s|%s|%s|%s|%s\n' "$name" "$repo" "$file" "$target" "$rewrite" "$(tr ' ' '|' <<< "${2% }")" >> "$WORK/commits"
  for c in $2; do
    col=$((col + 1)); [ "$name" != ci-slot ] || col=cislot
    needs_of "$WORK/$repo" "$c" "$file" | sort -u | sed "s#^#$name|$col|$c|#" >> "$WORK/needs"
    say "  $name $(case $col in 1) echo fill ;; cislot) echo alone ;; *) echo "round $((col - 1))" ;; esac): ${c:0:7} $(git -C "$WORK/$repo" log -1 --format='%cd %s' --date=format:'%m-%d %H:%M' "$c" | cut -c1-90)"
  done
}

choose() { # the part "commits"
  local line name repo spare used=
  [ -z "${TRIAL_IMAGES:-}" ] || die "TRIAL_IMAGES names the commits already"
  command -v git > /dev/null || die "git is missing"
  WORK=$(mktemp -d); : > "$WORK/commits"; : > "$WORK/needs"
  say "looking for commits of which everything can still be fetched"
  while read -r line; do
    IFS='|' read -r name repo file _ <<< "$line"
    if pick "$name" "$repo" "$file" 3; then chosen "$line" "$PICKED"; continue; fi
    say "$repo: $WHY"
    [ "$name" != editor ] || die "there is no other image like the editor's (one big base image and a download). Its base images go from the registry within hours; try again after its next releases"
    for spare in $SPARE; do
      case " $used " in *" $spare "*) continue ;; esac
      used="$used $spare"
      name=${spare#qits-} name=${name%-goservice} line="$name|$spare|docker/Dockerfile||yes"
      if pick "$name" "$spare" docker/Dockerfile 3; then say "$spare is built instead of $repo"; chosen "$line" "$PICKED"; name=; break; fi
      say "$spare: $WHY"
    done
    [ -z "$name" ] || die "no other Go service can take the place of $repo"
  done <<< "$IMAGES"
  IFS='|' read -r name repo file _ <<< "$CISLOT"
  if pick "$name" "$repo" "$file" 1; then chosen "$CISLOT" "$PICKED"; else die "$repo: $WHY"; fi
  [ ! -s "$DIR/commits" ] || mv "$DIR/commits" "$DIR/commits.before"
  mv "$WORK/needs" "$DIR/needs" && mv "$WORK/commits" "$DIR/commits"; rm -f "$DIR/left-out"
  rm -rf "$WORK"; WORK=
  read_commits
  say "all parts build these from now on: $DIR/commits"
}

read_commits() {
  [ -z "${TRIAL_IMAGES:-}" ] && [ "${TRIAL_COMMITS:-}" != script ] && [ -s "$DIR/commits" ] || return 0
  IMAGES=$(grep -v '^ci-slot|' "$DIR/commits") CISLOT=$(grep '^ci-slot|' "$DIR/commits")
}

# verify <columns, or "all">: stops with the names of what the registry has no more. A clean-up runs there every night, so each part asks anew.
verify() {
  local name col c path gone=
  if [ "${TRIAL_COMMITS:-}" = script ] || [ -n "${TRIAL_IMAGES:-}" ]; then say "WARNING: nobody has checked whether these commits can still be built"; return 0; fi
  [ -s "$DIR/commits" ] && [ -s "$DIR/needs" ] || choose
  CODES=()
  ask < <(awk -F'|' -v want=" $* " 'want == " all " || index(want, " " $2 " ") {print $4}' "$DIR/needs"; case $TOOLS in "$REGISTRY"/*@sha256:*) echo "$TOOLS" | sed "s#^[^/]*/\(.*\)@\(.*\)#v2/\1/manifests/\2#" ;; esac)
  while IFS='|' read -r name col c path; do
    case " $* " in " all "|*" $col "*) there "$path" || gone="$gone  $name ${c:0:7}: $(spoken <<< "$path")"$'\n' ;; esac
  done < "$DIR/needs"
  if [ -n "$gone" ]; then
    sort -u <<< "$gone" | sed '/^$/d'
    if [ "${SOFT:-}" = yes ]; then # in the middle of "all": the other images go on
      awk 'NF {print $1}' <<< "$gone" | sort -u >> "$DIR/left-out"
      say "the registry has no longer what these commits name. These images are left out from now on"
      return 0
    fi
    die "the registry has no longer what these commits name. Choose others with \"commits\". Results of the old ones stay, and the table compares only equal commits: so A needs a \"round 1 C\" and a \"round 2 C\" beside it then"
  fi
  case $TOOLS in "$REGISTRY"/*) there "$(sed "s#^[^/]*/\(.*\)@\(.*\)#v2/\1/manifests/\2#" <<< "$TOOLS")" || say "WARNING: the registry has the tools image no more. It works as long as $NODE still has it" ;; esac
  say "everything that the commits name can be fetched ($(cut -d'|' -f4 "$DIR/needs" | sort -u | wc -l) modules and images)"
}

uuid() { cat /proc/sys/kernel/random/uuid; }

# request <id> <file>: requests it and waits until the node has started it.
request() {
  api PUT "/containers/$1" "$2"
  case $CODE in 200|201) ;; *) say "the request was refused: $CODE $(problem)"; return 1 ;; esac
}
state() { api GET "/containers/$1"; case $CODE in 200) field .state ;; 404) echo unknown ;; *) echo "no-answer" ;; esac; }
over() { case $1 in exited|stopped|failed|gone|unknown) true ;; *) false ;; esac; }
patiently() { # <seconds> <id>: until it is over
  local end=$((SECONDS + $1)) s
  while s=$(state "$2"); ! over "$s"; do [ $SECONDS -lt $end ] || return 1; sleep 2; done
}
logs() { # <id> <file>
  local cursor= next page=0
  : > "$2"
  while [ $page -lt 20 ]; do
    api GET "/containers/$1/logs?limit=1000${cursor:+&cursor=$(jq -rn --arg c "$cursor" '$c | @uri')}"
    [ "$CODE" = 200 ] || { echo "the logs cannot be read: $CODE $(problem)" >> "$2"; return 1; }
    [ "$(field '.lines | length')" != 0 ] || break
    field '.lines[].text' >> "$2"
    next=$(field '.nextCursor // ""'); [ -n "$next" ] || break
    cursor=$next page=$((page + 1))
  done
}
value() { sed -n "s/^@$2 //p" "$1" | head -1; } # <log> <name>

# discard <id>: the container and its volumes, for ever.
discard() {
  local id=$1 s v
  s=$(state "$id")
  [ "$s" != unknown ] || return 0
  if [ "$s" != ending ]; then
    api POST "/containers/$id/stop"
    patiently 60 "$id" || say "$id does not stop"
    api GET "/containers/$id"
    for v in $(field '.volumes[]?.name'); do api DELETE "/containers/$id/volumes/$v"; done
    api DELETE "/containers/$id"
    case $CODE in 202|204|404) ;; *) say "$id could not be given up: $CODE $(problem)" ;; esac
  fi
  for _ in $(seq 40); do [ "$(state "$id")" != unknown ] || return 0; sleep 2; done
  say "$id is given up, and its node has not confirmed the end yet"
}
ours() { # the ids of what the trial has on the node
  api GET "/containers?consumer=$CONSUMER"
  [ "$CODE" = 200 ] || { say "the containers cannot be listed: $CODE $(problem)"; return 1; }
  OURS=$(jq -r --arg c "$CONSUMER" --arg n "$NODE" '.[] | select(.consumer == $c and .node.target == $n) | .id' <<< "$ANSWER")
}
orphans() {
  api GET /orphans
  jq -r --arg c "$CONSUMER" '.[] | select(.consumer == $c and .state != "removing") | "\(.node.id) \(.kind) \(.id)"' <<< "$ANSWER" 2>/dev/null
}
cleanup() {
  local id node kind rc=0
  say "clean-up"
  ours || rc=1
  for id in ${OURS:-}; do discard "$id"; done
  while read -r node kind id; do
    [ -n "$id" ] || continue
    api DELETE "/orphans/$node/$kind/$id"; say "orphan $kind $id: $CODE"
  done <<< "$(orphans)"
  rm -f "$DIR"/[BCD].id "$DIR"/[BCD].store "$DIR"/client.id
  ours && [ -z "$OURS" ] && [ $rc = 0 ] && say "no container of the trial is left on $NODE" || { say "NOT everything is gone. Run \"cleanup\" again, or: qits nodes containers list | grep $CONSUMER, and give-up for each"; rc=1; }
  say "One volume with nothing in it is left. On $NODE itself: docker volume rm $SOCKETS"
  return $rc
}

ACTIVE=
broken() { # the trap: whatever ends this script, nothing of the present run goes on
  local rc=$?
  trap - EXIT INT TERM HUP
  [ -z "${WORK:-}" ] || rm -rf "$WORK"
  [ -z "${SAMPLER:-}" ] || kill "$SAMPLER" 2>/dev/null
  if [ -n "$ACTIVE" ]; then
    say "the present run is broken off, and its containers go"
    for id in $ACTIVE; do discard "$id"; done
    rm -f "$DIR/$RUNS.id" "$DIR/$RUNS.store"
  fi
  [ "${ALL:-}" != yes ] || cleanup
  rm -f "$DIR/answer" "$DIR/curl.err" "$DIR/request"
  exit $rc
}
trap broken EXIT
trap 'exit 130' INT TERM HUP

# ---------------------------------------------------------------- the parts

# container <reference> <memory> <limit in seconds> <script> <sandbox: none, no or yes> <own store: yes or no> <network or ""> <name=value ...>: the request
container() {
  local reference=$1 memory=$2 limit=$3 script=$4 sandbox=$5 store=$6 network=$7
  shift 7
  jq -n --arg consumer "$CONSUMER" --arg reference "qits-5760 $reference" --arg node "$NODE" --arg image "$TOOLS" --argjson memory "$memory" --arg limit "$limit" --arg script "$script" \
    --arg sandbox "$sandbox" --arg store "$store" --arg network "$network" --arg sockets "$SOCKETS" '
    {consumer: $consumer, reference: $reference, node: $node, job: true, image: $image, memoryMb: $memory, user: "1001", init: true, dropCapabilities: true,
     restart: {policy: "no"}, entrypoint: ["/usr/bin/timeout", "-k", "15", $limit, "/bin/bash", "-c"], command: [$script],
     environment: ($ARGS.positional | map(index("=") as $i | {key: .[:$i], value: .[$i + 1:]}) | from_entries)}
    + (if $sandbox == "none" then {} else {imageBuilds: true} end) + (if $sandbox == "yes" then {processSandbox: true} else {} end)
    + (if $store == "yes" then {volumes: [{name: "store", path: "/workspace"}]} else {} end)
    + (if $network == "" then {sharedVolumes: [{name: $sockets, path: "/cache/git"}]} else {network: $network} end)' --args "$@" > "$DIR/request"
}

commits() { # <column, 1 to 3>: the images with that commit, without those that could not be built
  awk -F'|' -v OFS='|' -v c=$((5 + $1)) 'NR == FNR && FILENAME != "-" {out[$1] = 1; next} !($1 in out) {print $1, $2, $3, $4, $5, $c}' "$(left_out)" - <<< "$IMAGES"
}
left_out() { [ -s "$DIR/left-out" ] && echo "$DIR/left-out" || echo /dev/null; }
stamp() { awk -F'|' -v c=$((5 + $1)) '{print $1, $c}' <<< "$IMAGES" | sha256sum | cut -c1-12; } # <column>: tells a store which commits it has
results() { # <run>-<builder>: the path for a new result, never one that exists
  local n=2 at=$DIR/$1
  while [ -e "$at.client.log" ] || [ -e "$at.json" ]; do at=$DIR/$1.$n n=$((n + 1)); done
  echo "$at"
}

memory_of() { case $1 in B) echo "$MEMORY_B" ;; C) echo "$MEMORY_C" ;; D) echo "$MEMORY_D" ;; esac; }

known() { # C and D only after the list of setuid programs of this very image
  case $1 in C|D) [ "$(cat "$DIR/setuid.ok" 2>/dev/null)" = "$TOOLS" ] || die "$1 has processSandbox: run \"setuid\" first, and it has to end well for this image" ;; esac
}

# measure <builder> <name of the run> <images> <limit> <debug or "">
measure() {
  local x=$1 run=$2 images=$3 limit=$4 debug=${5:-} builder client s b look=0 end sandbox=yes
  local log; log=$(results "$run-$x")
  [ "$x" != B ] || sandbox=no
  quiet
  room $(($(memory_of "$x") + CLIENT_MB))
  [ -s "$DIR/$x.id" ] || uuid > "$DIR/$x.id" # stored before the request
  builder=$(cat "$DIR/$x.id") client=$(uuid)
  RUNS=$x ACTIVE="$client $builder"
  container "builder $x, $run" "$(memory_of "$x")" "$limit" "$BUILDER" "$sandbox" yes "" "RUN=$run-$x-$client" "SANDBOX=$sandbox" "DEBUG=$debug" "TABLES=$(tables)"
  request "$builder" "$DIR/request" || exit 1
  container "client of $x, $run" "$CLIENT_MB" "$limit" "$CLIENT" none no "" "RUN=$run-$x-$client" "IMAGES=$images" "GITS=$GITS" "GOPROXY=$GOPROXY" "DOMAIN=$DOMAIN"
  request "$client" "$DIR/request" || exit 1
  say "$run on $x runs, for $limit s at most: builder $builder"
  end=$((SECONDS + limit + 120))
  while sleep 4; s=$(state "$client"); ! over "$s"; do
    look=$((look + 1))
    if [ $((look % 3)) = 0 ]; then
      b=$(building); [ -z "$b" ] || die "releases build on $NODE now: $b. The numbers of this run do not count"
      s=$(state "$builder")
      ! over "$s" || { logs "$builder" "$log.builder.log"; api GET "/containers/$builder"; die "the builder is $s: $(field '.problem // ""') $(grep '^@problem' "$log.builder.log"), see $log.builder.log"; }
    fi
    [ $SECONDS -lt $end ] || die "the client does not end"
  done
  logs "$client" "$log.client.log"
  [ "$s" != failed ] || { api GET "/containers/$client"; die "the client failed: $(field .problem)"; }
  patiently 60 "$builder" || true
  api GET "/containers/$builder"
  OUT=$(field .outOfMemory)
  logs "$builder" "$log.builder.log"
  discard "$client"
  ACTIVE=
  finish "$x" "$run" "$log" "$images"
}

finish() { # <builder> <run> <log> <images>: the result, a line of JSON
  local x=$1 run=$2 log=$3 bad name what other=
  jq -n -c --arg run "$run" --arg builder "$x" --arg out "${OUT:-}" --arg cpu "${CPU:-}" --arg at "$(date -u +%FT%TZ)" --arg images "$4" --rawfile b "$log.builder.log" --rawfile c "$log.client.log" '
    def one($t; $n): [$t | split("\n")[] | select(startswith("@" + $n + " ")) | .[($n | length) + 2:]] | first // null;
    def num($t; $n): one($t; $n) | if . == null or . == "" then null else (tonumber? // null) end;
    ([$images | split("\n")[] | split("|") | select(length > 5) | {key: .[0], value: .[5]}] | from_entries) as $commits
    | ([$c | split("\n")[] | select(startswith("@step ")) | split(" ") | {name: .[1], how: .[2], step: (.[3:] | join(" "))}]) as $steps
    | {run: $run, builder: $builder, at: $at, cpuBefore: $cpu, seconds: (num($c; "all") | if . then . / 10 else null end),
     images: [$c | split("\n")[] | select(startswith("@image ")) | split(" ") | .[1] as $n | {name: $n, commit: $commits[$n],
       cachedSteps: [$steps[] | select(.name == $n and .how == "cached") | .step], builtSteps: [$steps[] | select(.name == $n and .how == "built") | .step], ok: (.[2] == "0"), seconds: ((.[3] | tonumber) / 10), cached: .[4], sizeMb: .[5]}],
     written: num($b; "written"), clientWritten: num($c; "clientwritten"), processes: num($b; "processes"), held: num($b; "held"), container: num($b; "container"),
     kills: num($b; "kills"), outOfMemory: ($out == "true"), snapshotter: one($b; "snapshotter"), store: one($b; "store")}' > "$log.json"
  jq -r '"           \(.builder) \(.run): \(.seconds) s, \([.images[] | "\(.name) \(.seconds)\(if .ok then "" else " FAILED" end)"] | join(", ")), snapshotter \(.snapshotter), kills \(.kills)"' "$log.json"
  bad=$(grep -h '^@problem' "$log.client.log" "$log.builder.log")
  [ -z "$bad" ] || say "$bad"
  [ "$(jq '.images | length' "$log.json")" != 0 ] || { say "nothing was built: see $log.client.log"; return 1; }
  for name in $(jq -r '.images[] | select(.ok | not) | .name' "$log.json"); do
    what=$(sed -n "s/^@missing $name //p" "$log.client.log" | sed 's/: module lookup disabled.*//' | paste -sd' ')
    if [ -n "$what" ]; then
      say "$name was not built, as something is missing and not through the builder: $what. It is left out from now on; the others count. New commits: \"commits\""
      echo "$name" >> "$DIR/left-out"
    else other="$other $name"; fi
  done
  if [ -n "$other" ]; then
    say "not built:$other, see $log.client.log. By the ticket this is a reason to stop and ask the owner. What the others measured is in $log.json"
    return 1
  fi
  [ "$(jq '[.images[] | select(.ok)] | length' "$log.json")" != 0 ] || { say "no image was built at all"; return 1; }
  if [ "$(jq -r .snapshotter "$log.json")" = native ]; then say "THE SNAPSHOTTER IS native. By the ticket: stop and ask the owner"; fi
}

fill() { # <builder> <column of the commits>
  local x=$1
  if [ -s "$DIR/$x.id" ]; then discard "$(cat "$DIR/$x.id")"; rm -f "$DIR/$x.id" "$DIR/$x.store"; fi
  measure "$x" "fill$2" "$(commits "$2")" "$LIMIT_FILL" --debug || { discard "$(cat "$DIR/$x.id")"; rm -f "$DIR/$x.id"; exit 1; }
  stamp "$2" > "$DIR/$x.store"
  say "$x pulled its base images from: $(sed -n 's/^@pulled //p' "$(ls -t "$DIR/fill$2-$x."*builder.log | head -1)" | tr '\n' ',')"
}

round() { # <1 or 2> <builders>
  local r=$1 x
  shift
  for x in "$@"; do known "$x"; done
  verify "$r" "$((r + 1))"
  for x in "$@"; do
    [ "$(cat "$DIR/$x.store" 2>/dev/null)" = "$(stamp "$r")" ] || fill "$x" "$r" # with the commits of the round before
    rm -f "$DIR/$x.store" # a round that is broken off leaves layers that make its repetition too fast
    measure "$x" "round$r" "$(commits $((r + 1)))" "$LIMIT_ROUND" || exit 1
    stamp $((r + 1)) > "$DIR/$x.store"
  done
}

cislot() {
  local x
  verify cislot
  ! grep -qx ci-slot "$(left_out)" || { say "so this part is left out"; return 0; }
  for x in "$@"; do
    case $x in C|D) ;; *) die "ci-slot is only for C and D" ;; esac
    known "$x"
    # Its own container and store, so that neither builder finds a step of it.
    if [ -s "$DIR/$x.id" ]; then discard "$(cat "$DIR/$x.id")"; rm -f "$DIR/$x.id" "$DIR/$x.store"; fi
    measure "$x" cislot "$CISLOT" "$LIMIT_CISLOT" || say "ci-slot was not built on $x"
    discard "$(cat "$DIR/$x.id")"; rm -f "$DIR/$x.id"
  done
}

setuid() {
  local id log=$DIR/setuid.log s bit user group path bad= why
  rm -f "$DIR/setuid.ok"
  quiet
  room 512
  id=$(uuid) RUNS=none ACTIVE=$id
  container "list of setuid programs" 512 "$LIMIT_LIST" "$LIST" no no "" # like B: without processSandbox
  request "$id" "$DIR/request" || exit 1
  patiently $((LIMIT_LIST + 60)) "$id" || die "the list does not end"
  logs "$id" "$log"
  api GET "/containers/$id"; s=$(field '.problem // ""')
  discard "$id"; ACTIVE=
  grep -q '^@end' "$log" || die "the list is not complete: $s, see $log"
  { echo "Setuid and setgid programs and file capabilities of $TOOLS"
    echo
    while read -r bit user group path; do
      why=
      case ${path##*/} in
        su) why="asks for the password of root, which is locked; tried below" ;;
        passwd|chsh|chfn) why="changes the caller's own entry only" ;;
        gpasswd) why="changes a group for its administrator only; there is none" ;;
        newgrp) why="changes the group, never the user" ;;
        mount|umount) why="mounts for others only what /etc/fstab allows; it has nothing, and the container has no right to mount" ;;
        chage|expiry|unix_chkpwd) why="only the group shadow, no user" ;;
      esac
      case $path in /usr/bin/*|/usr/sbin/*|/bin/*|/sbin/*) ;; *) why= ;; esac
      [ "$user" = root ] || why=
      [ -n "$why" ] && echo "- $path ($bit $user:$group): no uid 0 without a password: $why" || echo "- $path ($bit $user:$group): **NOT KNOWN, look at it**"
    done <<< "$(sed -n 's/^@bit //p' "$log")"
    while read -r path bit; do
      case "$path $bit" in
        "/usr/bin/newuidmap cap_setuid=ep"|"/usr/bin/newgidmap cap_setgid=ep") echo "- $path ($bit): no uid 0 of the container: it maps only the ranges of /etc/subuid and /etc/subgid; tried below" ;;
        " ") ;;
        *) echo "- $path ($bit): **NOT KNOWN, look at it**" ;;
      esac
    done <<< "$(sed -n 's/^@cap //p' "$log")"
    echo
    sed -n 's/^@try /- tried as 1001: /p; s/^@problem /- **PROBLEM** /p' "$log"
    echo "- ranges of 1001: $(value "$log" subuid)"
    echo "- root's files that 1001 can write: $(value "$log" writable)"
    echo "- rules of PAM that need no password: $(value "$log" pam)"
    echo "- mounts for users in /etc/fstab: $(value "$log" fstab)"
    echo "- directories that 1001 cannot enter, so neither can it start a program there: $(value "$log" hidden)"
  } > "$DIR/setuid.md"
  cat "$DIR/setuid.md"
  grep -q 'NOT KNOWN\|PROBLEM' "$DIR/setuid.md" && bad="there is something unknown in the list"
  grep -q '^@cap /usr/bin/newuidmap' "$log" || bad="newuidmap has no capability, so the list of capabilities is not to be trusted"
  grep '^@try' "$log" | grep -qE ': 0$|MAPPED' && bad="1001 became uid 0"
  sed -n 's/^@subuid //p' "$log" | tr ' ' '\n' | awk -F: 'NF == 3 && $2 < 65536 {f = 1} END {exit !f}' && bad="1001 may map users of the machine below 65536"
  [ -z "$(value "$log" fstab)" ] || bad="/etc/fstab lets users mount"
  value "$log" pam | grep -qE 'trust|pam_permit.*sufficient|sufficient.*pam_permit' && bad="su lets somebody through without a password"
  [ -z "$bad" ] || die "$bad. No container gets processSandbox before somebody has looked: $DIR/setuid.md"
  printf '%s\n' "$TOOLS" > "$DIR/setuid.ok"
  say "the list is harmless: C and D may run. For the ticket: $DIR/setuid.md"
}

mirror() { # a container on the node asks its mirror for all that the builds will ask for
  local id want log=$DIR/mirror.log
  [ -s "$DIR/needs" ] && [ -z "${TRIAL_IMAGES:-}" ] && [ "${TRIAL_COMMITS:-}" != script ] || return 0
  quiet
  want=$(awk -F'|' '{for (i = 6; i <= NF; i++) print "git", $2, $i}' "$DIR/commits"
    cut -d'|' -f4 "$DIR/needs" | sort -u | grep -v '^artifacts/go/golang/' | sed "s#^v2/#url $CACHE/v2/r/#; s#^artifacts/#url $PACKAGES""artifacts/#")
  id=$(uuid) RUNS=none ACTIVE=$id
  container "what the mirror has" 512 "$LIMIT_WARM" "$PROBE" none no "" "GITS=$GITS" "ACCEPT=$ACCEPT" "WANT=$want"
  request "$id" "$DIR/request" || exit 1
  say "a container asks the mirror for everything, and reads the base images once, for $LIMIT_WARM s at most"
  patiently $((LIMIT_WARM + 60)) "$id" || die "the look at the mirror does not end"
  logs "$id" "$log"; discard "$id"; ACTIVE=
  grep -q '^@end' "$log" || die "a container cannot ask the mirror: $log"
  ! grep '^@gone' "$log" || die "the mirror of $NODE does not give these, although the registry has them"
  say "the mirror of $NODE gives a container all of it ($(value "$log" asked) questions; read once: $(value "$log" warmed))"
  ! grep '^@cold' "$log" || say "not all layers could be read before; the first builder may wait for them"
}

a_there() { # whether the runner has its builder on the node now; its name is in $NAME
  local all
  api GET "/nodes/$NODE/mirror"; ID8=$(field .node.id | cut -c1-8); NAME=qits-system-runner-buildkitd-$ID8
  all=$(qits targets docker ps --target "$NODE" -o json 2>&1) || { WHY="the containers of the runner cannot be listed: $(head -c 300 <<< "$all")"; return 1; }
  grep -qF "$NAME" <<< "$all" || { WHY="the runner has no builder on $NODE now ($NAME). It seems to make one when a release builds an image there; run \"a\" after that"; return 1; }
}

part_a() { # <1 or 2>
  local r=$1 id8 name client before after log i s b have todo
  [ "${TRIAL_A:-}" = yes ] || die "A writes layers into the shared store of the runner's builder, as each release does. Set TRIAL_A=yes if that is wanted"
  a_there || die "$WHY"
  id8=$ID8 name=$NAME have=$(cat "$DIR/A.store" 2>/dev/null)
  if [ "$have" = "$(stamp $((r + 1)))" ] || { [ "$r" = 1 ] && [ "$have" = "$(stamp 3)" ]; }; then die "A has built the commits of round $r already, so it would only find them again. For another try choose newer commits with \"commits\", when main has some"; fi
  todo="$r $((r + 1))"; [ "$have" != "$(stamp "$r")" ] || todo=$((r + 1)) # the commits of the round before first, where they are not there
  verify "$r" "$((r + 1))"
  a_reads() { qits targets docker exec --target "$NODE" --timeout "$1" "$name" -- sh -c "$2"; }
  a_reads 20 'cat /sys/fs/cgroup/io.stat' > "$DIR/a.io" || die "the runner's builder $name is listed and does not answer: $(head -c 300 "$DIR/a.io")"
  a_written() { a_reads 20 'cat /sys/fs/cgroup/io.stat; grep -E "^file_(dirty|writeback) " /sys/fs/cgroup/memory.stat' | awk '{for (i = 2; i <= NF; i++) if (sub(/^wbytes=/, "", $i)) s += $i} /^file_/ {s += $2} END {printf "%.0f\n", s}'; }
  for i in $todo; do
    s=round$r; [ "$i" -gt "$r" ] || s=fill$r
    log=$(results "$s-A")
    quiet; room "$CLIENT_MB"
    client=$(uuid) RUNS=A ACTIVE=$client
    container "client of A, $s" "$CLIENT_MB" "$LIMIT_FILL" "$CLIENT" none no "qits-system-runner-shared-$id8" "RUN=$s" "ADDRESS=tcp://$name:1234" "IMAGES=$(commits "$i")" "GITS=$GITS" "GOPROXY=$GOPROXY" "DOMAIN=$DOMAIN"
    before=$(a_written)
    ( while :; do a_reads 115 'i=0; while [ $i -lt 100 ]; do i=$((i+1)); echo "s $(cat /sys/fs/cgroup/memory.current) $(sed -n "s/^anon //p;s/^shmem //p;s/^kernel //p;s/^slab_reclaimable //p" /sys/fs/cgroup/memory.stat | tr "\n" " ")"; sleep 1; done'; done > "$log.samples" 2>&1 ) &
    SAMPLER=$!
    local kills; kills=$(a_reads 20 'sed -n "s/^oom_kill //p" /sys/fs/cgroup/memory.events')
    stamp "$i" > "$DIR/A.store"
    request "$client" "$DIR/request" || exit 1
    say "$s on A runs"
    local look=0
    while sleep 4; b=$(state "$client"); ! over "$b"; do
      look=$((look + 1)); [ $((look % 3)) != 0 ] || { b=$(building); [ -z "$b" ] || die "releases build on $NODE now: $b"; }
    done
    kill "$SAMPLER" 2>/dev/null; wait "$SAMPLER" 2>/dev/null; SAMPLER=
    after=$(a_written)
    logs "$client" "$log.client.log"; discard "$client"; ACTIVE=
    { echo "@written $((after - before))"
      echo "@snapshotter $(a_reads 20 'buildctl --addr unix:///run/buildkit/buildkitd.sock debug workers -v' | sed -n 's/.*worker.snapshotter:[[:space:]]*//p' | head -1)"
      awk '$1 == "s" {if ($2 > c) c = $2; if ($3 > a) a = $3} END {printf "@container %.0f\n@processes %.0f\n", c, a}' "$log.samples"
      echo "@kills $(($(a_reads 20 'sed -n "s/^oom_kill //p" /sys/fs/cgroup/memory.events') - kills))"; } > "$log.builder.log"
    OUT=false finish A "$s" "$log" "$(commits "$i")" || exit 1
  done
}

table() {
  local files=()
  for f in "$DIR"/*.json; do [ -s "$f" ] && files+=("$f"); done
  [ ${#files[@]} -gt 0 ] || die "there are no results in $DIR"
  jq -r -s '
    def gb: if . == null then "?" else (. / 1e9 * 10 | round / 10 | tostring) + " GB" end;
    def mib: if . == null then "?" else (. / 1048576 | round | tostring) + " MiB" end;
    def order: {"fill1": 0, "round1": 1, "fill2": 2, "round2": 3, "cislot": 4}[.run] * 10 + ({"A": 0, "B": 1, "C": 2, "D": 3}[.builder]);
    def moment: .at | fromdateiso8601;
    def good: [.images[] | select(.ok) | {name, commit}];
    def common($x; $y): ($x | good) as $a | [$y | good[] | select(. as $i | $a | index($i))];
    def same($x; $y): common($x; $y) as $c | ($c | length) == ($x.images | length) and ($c | length) == ($y.images | length);
    def seconds_of($n): [.images[] | select(.name as $i | $n | index($i)) | .seconds] | max;
    def part($a; $b): if $a and $b and $b > 0 then ($a / $b * 100 | round) else null end;
    sort_by(order, .at) as $all
    # each result of a builder beside the nearest in time of the other with the same commits
    | def pair($r; $x; $y): ([$all[] | select(.run == $r and .builder == $x)] | last) as $a
        | if $a == null then null else
            ([$all[] | select(.run == $r and .builder == $y) | select(common(.; $a) | length > 0)] | sort_by((moment - ($a | moment)) | fabs) | first) as $b
            | if $b == null then null else (common($a; $b) | map(.name)) as $n
              | {a: $a, b: $b, same: same($a; $b), time: (if same($a; $b) then part($a.seconds; $b.seconds) else part($a | seconds_of($n); $b | seconds_of($n)) end),
                 back: (if same($a; $b) then part($b.seconds; $a.seconds) else part($b | seconds_of($n); $a | seconds_of($n)) end),
                 written: (if same($a; $b) then part($a.written; $b.written) else null end), backWritten: (if same($a; $b) then part($b.written; $a.written) else null end)} end end;
      def lucky($p): [$p.a.images[] as $i | $p.b.images[] | select(.name == $i.name and .commit == $i.commit) | (.builtSteps // []) as $built | ($i.cachedSteps // [])[] | select(. as $s | $built | index($s)) | "\($i.name) \(.)"];
      def clock: .at[11:16];
    "| Run | Builder | At | All at once | Each image | Written by the builder | by the client | Peak of processes | Peak of the container | Kills | Snapshotter | CPU before |",
    "|---|---|---|---|---|---|---|---|---|---|---|---|",
    ($all[] | "| \(.run) | \(.builder) | \(clock) | \(.seconds) s | \([.images[] | "\(.name) \(.seconds)\(if .ok then "" else " **failed**" end)"] | join(", ")) | \(.written | gb) | \(.clientWritten | gb) | \(.processes | mib) | \(.container | mib) | \(.kills // "?")\(if .outOfMemory then " (container killed)" else "" end) | \(.snapshotter) | \(.cpuBefore) % |"),
    "",
    (("round1", "round2") as $r | pair($r; "A"; "C") | select(.) | "- \($r): C (\(.b | clock)) needs \(.back) % of the time of A (\(.a | clock)), and writes \(.backWritten // "?") %\(if .same then "" else " (only the images that both built)" end)"),
    (("round1", "round2") as $r | pair($r; "B"; "C") | select(.) | "- \($r): C (\(.b | clock)) needs \(.back) % of the time of B (\(.a | clock)), and writes \(.backWritten // "?") %\(if .same then "" else " (only the images that both built)" end)"),
    (("round1", "round2", "cislot") as $r | pair($r; "D"; "C") | select(.) | "- \($r): D (\(.a | clock)) needs \(.time) % of the time of C (\(.b | clock)), and writes \(.written // "?") %\(if .same then "" else " (only the images that both built)" end)"),
    (("round1", "round2") as $r | pair($r; "A"; "C") | select(.) | . as $p | lucky(.) | select(length > 0)
      | "", "**CACHED with A in \($p.a.run), and built with C** (the shared store of A knew them, so A looks faster than it is):", (.[] | "- `\(.)`")),
    "",
    (if ([$all[] | select(.builder == "C" and .snapshotter == "native")] | length) > 0 then "**Stop and ask the owner:** the snapshotter of C is native." else empty end),
    ([$all[] | .images[] | select(.ok | not) | .name] | unique | select(length > 0) | "**Not built at least once:** \(join(", ")). When it is not a missing module (see the logs), stop and ask the owner."),
    ([pair("round1"; "A"; "C"), pair("round2"; "A"; "C")] as $p
      | ([$all[] | select(.run == "round2" and .builder == "C")] | if length > 1 and same(first; last) then part(last.seconds; first.seconds) else null end) as $drift
      | ($drift != null and ($drift > 110 or $drift < 90)) as $moved
      | (if $drift == null then empty else "The last C of round 2 needed \($drift) % of the time of the first\(if $moved then ": the node was not the same, so A counts only against the C beside it, that is in round 2" else "" end)." end),
        (if $moved then [$p[1]] else $p end) as $q
      | if ($q | any(. == null or .back == null or .backWritten == null)) then "The rule \"C at most 15 % slower than A, and 1.3 times the writes\" cannot be decided: it needs A and C with the same images in \(if $moved then "round 2" else "both rounds" end)."
        elif ($q | map(.back) | max) > 115 or ($q | map(.backWritten) | max) > 130 then "**\(if ($q | any(lucky(.) | length > 0)) then "Not decided" else "Stop and ask the owner" end):** C is more than 15 % slower than A, or writes more than 1.3 times as much\(if ($q | any(lucky(.) | length > 0)) then ", but A found steps in its store that C had to build" else "" end)."
        else "**Go on:** C is at most 15 % slower than A, and writes at most 1.3 times as much." end),
    ([("round1", "round2", "cislot") as $r | pair($r; "D"; "C") | select(.) | .time] as $t | [$all[] | select(.builder == "D") | .kills // 0] as $k
      | if ($t | length) == 0 then "D cannot be judged yet: that needs a round with both C and D."
        elif ($t | max) > 110 or ($k | add) > 0 then "**Memory:** 4096 MiB are not enough (D more than 10 % slower than C, or something killed): take 6144 on workstation and ws-proof."
        else "**Memory:** 4096 MiB are enough: D is at most 10 % slower than C, and nothing was killed." end)
  ' "${files[@]}" > "$DIR/table.md" || die "the table cannot be made from the results in $DIR"
  cat "$DIR/table.md"
  say "for the ticket: $DIR/table.md"
}

check() {
  local b left
  say "the tools image: $TOOLS"
  say "the mirror: $GITS, $CACHE"
  room $((MEMORY_B + CLIENT_MB))
  ours && [ -n "$OURS" ] && say "the trial has containers there already: $(tr '\n' ' ' <<< "$OURS")"
  left=$(orphans); [ -z "$left" ] || say "and orphans: $left"
  b=$(building)
  [ -z "$b" ] && say "no release builds on $NODE now" || say "RELEASES BUILD THERE: $b. No other part would run now"
  echo
  echo "For a quiet hour the desk can keep new release leases from $NODE. This script never does it. Running leases end first:"
  echo "  before:  qits targets maintenance start --target $NODE --until 90m --reason 'qits-5760: measuring image builders'"
  echo "  after:   qits targets maintenance end --target $NODE"
}

mkdir -p "$DIR" || exit 2
part=${1:-}; shift
case $part in check|commits|setuid|round|cislot|a|table|cleanup|all) ;; *) sed -n '2,19p' "$0" | cut -c3-; trap - EXIT; exit 2 ;; esac
for c in curl jq awk sha256sum; do command -v $c > /dev/null || die "$c is missing"; done
if [ "$part" = table ]; then table; exit; fi
exec 8> "$DIR/lock"; flock -n 8 || { trap - EXIT; echo "another part runs already"; exit 2; }
if [ "$part" = cleanup ]; then cleanup; exit; fi
command -v qits > /dev/null || die "the qits CLI is missing"
read_commits
[ "$part" != commits ] || { began=$SECONDS; choose; say "\"commits\" is over after $((SECONDS - began)) s"; exit; }
case $part in check|setuid|all) prepare yes ;; *) prepare no ;; esac
began=$SECONDS
case $part in
  check) check; verify all ;;
  setuid) setuid; verify all; mirror ;;
  round) r=${1:-}; shift; case $r in 1) [ $# -gt 0 ] || set -- B C D ;; 2) [ $# -gt 0 ] || set -- D C B ;; *) die "round 1 or round 2" ;; esac
    for x in "$@"; do case $x in B|C|D) ;; *) die "there is no builder $x here" ;; esac; done; round "$r" "$@" ;;
  cislot) [ $# -gt 0 ] || set -- C D; cislot "$@" ;;
  a) case ${1:-} in 1|2) part_a "$1" ;; *) die "a 1 or a 2" ;; esac ;;
  all) ALL=yes
    check; quiet
    [ "${TRIAL_A:-}" != yes ] || a_there || say "A will be left out unless this changes: $WHY"
    [ "${TRIAL_COMMITS:-}" = script ] || [ -n "${TRIAL_IMAGES:-}" ] || choose
    setuid; verify all; mirror; SOFT=yes
    round 1 B C D; round 2 D C B
    cislot C D
    if [ "${TRIAL_A:-}" = yes ]; then # last and alone, with C once more beside it
      if a_there; then part_a 1; part_a 2; round 2 C; else say "A is left out: $WHY"; fi
    fi
    table ;;
esac
say "\"$part\" is over after $(((SECONDS - began) / 60)) min $(((SECONDS - began) % 60)) s"

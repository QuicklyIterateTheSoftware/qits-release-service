#!/bin/bash
# qits-5760, step 1: measures image builders on one node. For the desk (qits:desk-admin). It needs bash, curl, jq and the qits CLI.
#
#   builder-trial.sh check            looks only: node, room, releases that build, what is left of an earlier trial     (seconds)
#   builder-trial.sh setuid           setuid programs and file capabilities of the tools image, in a container like B    (1-2 min)
#   builder-trial.sh round 1 [B C D]  round 1; fills the store of each builder first with earlier commits (the slow part)
#   builder-trial.sh round 2 [D C B]  round 2, in the other order
#   builder-trial.sh cislot [C D]     ci-slot alone, from an empty cache of its own steps, on C and D
#   builder-trial.sh a 1 | a 2        builder A, only with TRIAL_A=yes (see below)
#   builder-trial.sh table            the table for the ticket
#   builder-trial.sh cleanup          removes every container and volume of the trial
#   builder-trial.sh all              all of these in turn, A too with TRIAL_A=yes; cleans up at its end, also after a break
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
LIMIT_FILL=${TRIAL_LIMIT_FILL:-900} LIMIT_ROUND=${TRIAL_LIMIT_ROUND:-600} LIMIT_CISLOT=${TRIAL_LIMIT_CISLOT:-1500} LIMIT_LIST=240

# name|repository|Dockerfile|target|rewrite timestamps|commit that fills the store|commit of round 1|commit of round 2
IMAGES='editor|qits-workspace-editor-oci|Dockerfile||yes|7ca1ab616f38823a52e44d58eaea8da1ec506b59|440f5bfa0554e452097971b2749ae1ff5302ffef|85afea7d2727816d8bef8f8072413200b80b1888
projects|qits-projects-goservice|docker/Dockerfile||yes|c310ca72b3b4275c1c2e4bcd5d337e0b350dd52d|eb7fba61590d79abe9edb2da689e254169b988bb|c360d8d5f2e36a76f04e2db3fee4ae5de6976c92
dns|qits-dns-service|docker/Dockerfile||yes|95925f8dafd7b4d1647711821cc1672f98f7b07d|17b25fdcb2aaf0aac66f1953afb3642c54d5410d|93ed3b9ede33d20832cd5ca32a899722af407260
orchestrator|qits-orchestrator-goservice|docker/Dockerfile||yes|6d3d3c7444c7dd925700de5d477ac4b125226e4d|b95c3032087a0083e68236c701ea166c29a8ab3c|bbec622b492e30ee4d0131784f5ac3b36627ddb1
events|qits-events-goservice|docker/Dockerfile||yes|186e8a09694b0ad85b1a3ac7012c63b255dfe225|5ab0cc08e84b94551b3f94e2456945fa62be05c3|673e185d3292dd64ba1acddb39c69af6693dfc02'
CISLOT='ci-slot|qits-build-images-oci|ci-slot/Dockerfile|ci-slot|no|eb63180a167008cd30a5701e798aeb096bc3d206'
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
grep -hoE "trial-says.*" /tmp/*.log | grep -v "[\"\$]"
for l in /tmp/*.log; do
  n=$(basename $l .log); echo "== $n: steps of 2 s and more"
  awk "/^#[0-9]+ \[/ && !(\$1 in s) {k=\$1; \$1=\"\"; s[k]=substr(\$0,1,110)} /^#[0-9]+ (DONE|ERROR)/ {t=\$3; sub(/s\$/,\"\",t); if (t+0 >= 2) print \"  \" t \" s \" s[\$1]}" $l
  grep -q "^error" $l && { echo "== $n failed"; tail -n 40 $l | cut -c1-400; }
done
echo "@end"'

# shellcheck disable=SC2016
PROBE='set -u; export HOME=/tmp
git init -q /tmp/e; git -C /tmp/e -c credential.helper= fetch -q --depth 120 "$GITS/$REPO" main || { echo "@problem no git from the mirror"; exit 5; }
curl -fsS -o /dev/null "$CACHE/v2/" && echo "@mirror images answer" || echo "@problem the image cache does not answer"
for c in $PINNED $(git -C /tmp/e log --format=%H -30 FETCH_HEAD -- Dockerfile); do
  t=$(git -C /tmp/e show $c:Dockerfile 2>/dev/null | sed -n "s/^ARG WORKSPACE_IMAGE=.*workspace:\([0-9.]*\)$/\1/p")
  [ -z "$t" ] || echo "@editor $c $t $(curl -s -o /dev/null -w "%{http_code}" -H "Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json" "$CACHE/v2/r/qits/workspace/manifests/$t")"
done; echo "@end"'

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
  GOPROXY=$(field .reported.addresses.packages)artifacts/go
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

commits() { # <column, 1 to 3>: the images with that commit
  local editor=
  [ ! -s "$DIR/editor-commits" ] || editor=$(sed -n "$1p" "$DIR/editor-commits")
  awk -F'|' -v OFS='|' -v c=$((5 + $1)) -v e="$editor" '{print $1, $2, $3, $4, $5, ($1 == "editor" && e != "" ? e : $c)}' <<< "$IMAGES"
}

memory_of() { case $1 in B) echo "$MEMORY_B" ;; C) echo "$MEMORY_C" ;; D) echo "$MEMORY_D" ;; esac; }

known() { # C and D only after the list of setuid programs of this very image
  case $1 in C|D) [ "$(cat "$DIR/setuid.ok" 2>/dev/null)" = "$TOOLS" ] || die "$1 has processSandbox: run \"setuid\" first, and it has to end well for this image" ;; esac
}

# measure <builder> <name of the run> <images> <limit> <debug or "">
measure() {
  local x=$1 run=$2 images=$3 limit=$4 debug=${5:-} builder client s b look=0 end sandbox=yes
  local log=$DIR/$run-$x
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
  finish "$x" "$run" "$log"
}

finish() { # <builder> <run> <log>: the result, a line of JSON
  local x=$1 run=$2 log=$3 bad
  jq -n -c --arg run "$run" --arg builder "$x" --arg out "${OUT:-}" --arg cpu "${CPU:-}" --arg at "$(date -u +%FT%TZ)" --rawfile b "$log.builder.log" --rawfile c "$log.client.log" '
    def one($t; $n): [$t | split("\n")[] | select(startswith("@" + $n + " ")) | .[($n | length) + 2:]] | first // null;
    def num($t; $n): one($t; $n) | if . == null or . == "" then null else (tonumber? // null) end;
    {run: $run, builder: $builder, at: $at, cpuBefore: $cpu, seconds: (num($c; "all") | if . then . / 10 else null end),
     images: [$c | split("\n")[] | select(startswith("@image ")) | split(" ") | {name: .[1], ok: (.[2] == "0"), seconds: ((.[3] | tonumber) / 10), cached: .[4], sizeMb: .[5]}],
     written: num($b; "written"), clientWritten: num($c; "clientwritten"), processes: num($b; "processes"), held: num($b; "held"), container: num($b; "container"),
     kills: num($b; "kills"), outOfMemory: ($out == "true"), snapshotter: one($b; "snapshotter"), store: one($b; "store")}' > "$log.json"
  jq -r '"           \(.builder) \(.run): \(.seconds) s, \([.images[] | "\(.name) \(.seconds)\(if .ok then "" else " FAILED" end)"] | join(", ")), snapshotter \(.snapshotter), kills \(.kills)"' "$log.json"
  bad=$(grep -h '^@problem' "$log.client.log" "$log.builder.log")
  [ -z "$bad" ] || say "$bad"
  if [ "$(jq '[.images[] | select(.ok | not)] | length' "$log.json")" != 0 ] || [ "$(jq '.images | length' "$log.json")" = 0 ]; then
    say "an image was not built: see $log.client.log. By the ticket this is a reason to stop and ask the owner"
    return 1
  fi
  if [ "$(jq -r .snapshotter "$log.json")" = native ]; then say "THE SNAPSHOTTER IS native. By the ticket: stop and ask the owner"; fi
}

fill() { # <builder> <column of the commits>
  local x=$1
  if [ -s "$DIR/$x.id" ]; then discard "$(cat "$DIR/$x.id")"; rm -f "$DIR/$x.id" "$DIR/$x.store"; fi
  measure "$x" "fill$2" "$(commits "$2")" "$LIMIT_FILL" --debug || { discard "$(cat "$DIR/$x.id")"; rm -f "$DIR/$x.id"; exit 1; }
  echo "$2" > "$DIR/$x.store"
  say "$x pulled its base images from: $(sed -n 's/^@pulled //p' "$DIR/fill$2-$x.builder.log" | tr '\n' ',')"
}

round() { # <1 or 2> <builders>
  local r=$1 x
  shift
  for x in "$@"; do known "$x"; done
  for x in "$@"; do
    [ "$(cat "$DIR/$x.store" 2>/dev/null)" = "$r" ] || fill "$x" "$r" # with the commits of the round before
    rm -f "$DIR/$x.store" # a round that is broken off leaves layers that make its repetition too fast
    measure "$x" "round$r" "$(commits $((r + 1)))" "$LIMIT_ROUND" || exit 1
    echo $((r + 1)) > "$DIR/$x.store"
  done
}

cislot() {
  local x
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
  local id log=$DIR/setuid.log s bit user group path bad= why pinned have
  rm -f "$DIR/setuid.ok" "$DIR/editor-commits"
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
  # Which commits of the editor can still be built: old base images go from the registry within hours.
  if grep -q '^editor|' <<< "$IMAGES"; then
    pinned=$(awk -F'|' '$1 == "editor" {print $6, $7, $8}' <<< "$IMAGES")
    id=$(uuid) ACTIVE=$id
    container "what the mirror has" 512 "$LIMIT_LIST" "$PROBE" none no "" "GITS=$GITS" "CACHE=$CACHE" "REPO=qits-workspace-editor-oci" "PINNED=$pinned"
    request "$id" "$DIR/request" || exit 1
    patiently $((LIMIT_LIST + 60)) "$id" || die "the look at the mirror does not end"
    logs "$id" "$DIR/mirror.log"; discard "$id"; ACTIVE=
    grep -q '^@end' "$DIR/mirror.log" && ! grep '^@problem' "$DIR/mirror.log" || die "a container cannot read from the mirror: $DIR/mirror.log"
    # oldest first, by the version of the base image
    have=$(sed -n 's/^@editor \([0-9a-f]*\) \([0-9.]*\) 200$/\2 \1/p' "$DIR/mirror.log" | sort -t. -k1,1n -k2,2n -k3,3n | awk '!s[$2]++ {print $2}')
    if [ "$(for c in $pinned; do grep -x "$c" <<< "$have"; done | wc -l)" != 3 ]; then
      [ "$(wc -l <<< "$have")" -ge 3 ] || die "the mirror has the base images of fewer than three commits of the editor. Try again after its next releases"
      tail -n 3 <<< "$have" > "$DIR/editor-commits"
      say "the base images of the commits in this script are gone. The editor is built at $(tr '\n' ' ' < "$DIR/editor-commits")instead, by all builders"
    fi
  fi
  printf '%s\n' "$TOOLS" > "$DIR/setuid.ok"
  say "the list is harmless: C and D may run. For the ticket: $DIR/setuid.md"
}

part_a() { # <1 or 2>
  local r=$1 id8 name client before after log=$DIR/round$1-A i s b
  [ "${TRIAL_A:-}" = yes ] || die "A writes layers into the shared store of the runner's builder, as each release does. Set TRIAL_A=yes if that is wanted"
  [ "$(cat "$DIR/A.store" 2>/dev/null || echo 0)" -le "$r" ] || die "A has built the commits of round $r already, so it would only find them again"
  api GET "/nodes/$NODE/mirror"; id8=$(field .node.id | cut -c1-8)
  name=qits-system-runner-buildkitd-$id8
  a_reads() { qits targets docker exec --target "$NODE" --timeout "$1" "$name" -- sh -c "$2"; }
  a_reads 20 'cat /sys/fs/cgroup/io.stat' > "$DIR/a.io" || die "the runner's builder $name cannot be read: $(head -c 300 "$DIR/a.io")"
  a_written() { a_reads 20 'cat /sys/fs/cgroup/io.stat; grep -E "^file_(dirty|writeback) " /sys/fs/cgroup/memory.stat' | awk '{for (i = 2; i <= NF; i++) if (sub(/^wbytes=/, "", $i)) s += $i} /^file_/ {s += $2} END {printf "%.0f\n", s}'; }
  for i in $([ "$(cat "$DIR/A.store" 2>/dev/null)" = "$r" ] && echo "$((r + 1))" || echo "$r $((r + 1))"); do # the commits of the round before first, where they are not there
    s=round$r; [ "$i" -gt "$r" ] || s=fill$r
    log=$DIR/$s-A
    quiet; room "$CLIENT_MB"
    client=$(uuid) RUNS=A ACTIVE=$client
    container "client of A, $s" "$CLIENT_MB" "$LIMIT_FILL" "$CLIENT" none no "qits-system-runner-shared-$id8" "RUN=$s" "ADDRESS=tcp://$name:1234" "IMAGES=$(commits "$i")" "GITS=$GITS" "GOPROXY=$GOPROXY" "DOMAIN=$DOMAIN"
    before=$(a_written)
    ( while :; do a_reads 115 'i=0; while [ $i -lt 100 ]; do i=$((i+1)); echo "s $(cat /sys/fs/cgroup/memory.current) $(sed -n "s/^anon //p;s/^shmem //p;s/^kernel //p;s/^slab_reclaimable //p" /sys/fs/cgroup/memory.stat | tr "\n" " ")"; sleep 1; done'; done > "$log.samples" 2>&1 ) &
    SAMPLER=$!
    local kills; kills=$(a_reads 20 'sed -n "s/^oom_kill //p" /sys/fs/cgroup/memory.events')
    echo "$i" > "$DIR/A.store"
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
    OUT=false finish A "$s" "$log" || exit 1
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
    sort_by(order) as $all
    | def total($r; $b): [$all[] | select(.run == $r and .builder == $b)] | first;
      def ratio($r; $x; $y; f): (total($r; $x) | f) as $a | (total($r; $y) | f) as $b | if $a and $b and $b > 0 then ($a / $b * 100 | round) else null end;
    "| Run | Builder | All at once | Each image | Written by the builder | by the client | Peak of processes | Peak of the container | Kills | Snapshotter | CPU before |",
    "|---|---|---|---|---|---|---|---|---|---|---|",
    ($all[] | "| \(.run) | \(.builder) | \(.seconds) s | \([.images[] | "\(.name) \(.seconds)\(if .ok then "" else " **failed**" end)"] | join(", ")) | \(.written | gb) | \(.clientWritten | gb) | \(.processes | mib) | \(.container | mib) | \(.kills // "?")\(if .outOfMemory then " (container killed)" else "" end) | \(.snapshotter) | \(.cpuBefore) % |"),
    "",
    (["C A", "C B", "D C"][] | split(" ") as [$x, $y] | ("round1", "round2", "cislot") as $r
      | ratio($r; $x; $y; .seconds) as $t | ratio($r; $x; $y; .written) as $w | select($t)
      | "- \($r): \($x) needs \($t) % of the time of \($y), and writes \($w // "?") %"),
    "",
    (if ([$all[] | select(.builder == "C" and .snapshotter == "native")] | length) > 0 then "**Stop and ask the owner:** the snapshotter of C is native." else empty end),
    (if ([$all[] | .images[] | select(.ok | not)] | length) > 0 then "**Stop and ask the owner:** an image was not built." else empty end),
    ([ratio("round1"; "C"; "A"; .seconds), ratio("round2"; "C"; "A"; .seconds)] as $t | [ratio("round1"; "C"; "A"; .written), ratio("round2"; "C"; "A"; .written)] as $w
      | if ($t + $w | any(. == null)) then "Without both rounds of A the rule \"at most 15 % slower and 1.3 times the writes\" cannot be decided."
        elif ($t | max) <= 115 and ($w | max) <= 130 then "**Go on:** C is at most 15 % slower than A in both rounds, and writes at most 1.3 times as much."
        else "**Stop and ask the owner:** C is more than 15 % slower than A, or writes more than 1.3 times as much." end),
    ([("round1", "round2", "cislot") as $r | ratio($r; "D"; "C"; .seconds) | select(.)] as $t | [$all[] | select(.builder == "D") | .kills // 0] as $k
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
case $part in check|setuid|round|cislot|a|table|cleanup|all) ;; *) sed -n '2,14p' "$0" | cut -c3-; trap - EXIT; exit 2 ;; esac
for c in curl jq; do command -v $c > /dev/null || die "$c is missing"; done
if [ "$part" = table ]; then table; exit; fi
exec 8> "$DIR/lock"; flock -n 8 || { trap - EXIT; echo "another part runs already"; exit 2; }
if [ "$part" = cleanup ]; then cleanup; exit; fi
command -v qits > /dev/null || die "the qits CLI is missing"
case $part in check|setuid|all) prepare yes ;; *) prepare no ;; esac
began=$SECONDS
case $part in
  check) check ;;
  setuid) setuid ;;
  round) r=${1:-}; shift; case $r in 1) [ $# -gt 0 ] || set -- B C D ;; 2) [ $# -gt 0 ] || set -- D C B ;; *) die "round 1 or round 2" ;; esac
    for x in "$@"; do case $x in B|C|D) ;; *) die "there is no builder $x here" ;; esac; done; round "$r" "$@" ;;
  cislot) [ $# -gt 0 ] || set -- C D; cislot "$@" ;;
  a) case ${1:-} in 1|2) part_a "$1" ;; *) die "a 1 or a 2" ;; esac ;;
  all) ALL=yes
    check; quiet; setuid
    [ "${TRIAL_A:-}" != yes ] || part_a 1
    round 1 B C D; round 2 D C B
    [ "${TRIAL_A:-}" != yes ] || part_a 2
    cislot C D; table ;;
esac
say "\"$part\" is over after $(((SECONDS - began) / 60)) min $(((SECONDS - began) % 60)) s"

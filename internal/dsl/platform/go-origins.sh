# qits-release: every Go module here builds from what GOPROXY serves, hashes checked (epic qits-3101).
set -eu
: "${QITS_DOMAIN:?this step was told no QITS_DOMAIN, so no Go module origin can be checked}"
platform="qits.$QITS_DOMAIN"
# The platform's own modules: under another prefix where the sources carry another domain (qits-4823).
internal="${QITS_GO_MODULE_PREFIX:-$platform}"
# Bytes, not characters: every match below is by byte, whatever locale the step runs in.
LC_ALL=C
export LC_ALL
# Every go.mod and go.work. find hands each path to a shell as one argument, so no byte in a name
# can split or expand it; that shell checks the path against a safe set of bytes and prints
# `file <path>` when it passes, and `unsafe <path, each other byte shown as ?>` when it does not.
# So every line of the listing is one path, and a path with a space, a newline, a glob character
# or a non-ASCII byte is refused before anything iterates over it.
listing=$(find . \( -name .git -o -name node_modules -o -name target -o -name vendor \) -prune \
  -o -type f \( -name go.mod -o -name go.work \) -exec sh -c '
    for f do
      case "$f" in
        *[!A-Za-z0-9._/@+-]*)
          printf "unsafe %s\n" "$(printf "%s" "$f" | tr -c "A-Za-z0-9._/@+-" "?")" ;;
        *) printf "file %s\n" "$f" ;;
      esac
    done' sh {} + | sort)
if [ -z "$listing" ]; then
  exit 0
fi
unsafe=$(printf '%s\n' "$listing" | sed -n 's/^unsafe /  /p')
if [ -n "$unsafe" ]; then
  echo "qits-release: these Go files sit on paths with bytes outside A-Z a-z 0-9 . _ / @ + -," \
    "which this check does not read; rename the directories:" >&2
  printf '%s\n' "$unsafe" >&2
  exit 1
fi
if ! command -v go >/dev/null 2>&1; then
  echo "qits-release: this tree has Go modules and this step has no go command to read them" >&2
  exit 1
fi
refused=0
refuse() {
  message=$1
  shift
  for part in "$@"; do
    message="$message $part"
  done
  echo "qits-release: $message" >&2
  refused=1
}
# THE ENVIRONMENT AS GO READS IT: the process env, the user's go env file and GOROOT/go.env.
if ! values=$(go env GOFLAGS GOINSECURE GONOSUMDB GOPRIVATE GONOPROXY GOPROXY GOSUMDB GOWORK); then
  refuse "go env could not be read, so the Go environment cannot be checked"
  values=
fi
value() {
  printf '%s\n' "$values" | sed -n "$1p"
}
goflags=$(value 1)
# GOFLAGS as go splits it: fields. A flag spelled --x is -x; a value is after = or is the next field.
goflag() {
  shown=$1${2:+=$2}
  case "$1" in
    -insecure)
      refuse "GOFLAGS carries $shown, which fetches modules without TLS" ;;
    -modfile)
      refuse "GOFLAGS carries $shown, which builds from a go.mod other than the committed one" ;;
    -mod)
      if [ "$2" = mod ]; then
        refuse "GOFLAGS carries -mod=mod, which rewrites go.mod and go.sum during the build;" \
          "no lockfile is rewritten on this platform"
      fi ;;
  esac
}
pending=
set -f
for field in $goflags; do
  if [ -n "$pending" ]; then
    case "$field" in
      -*) goflag "$pending" '' ;;
      *)
        goflag "$pending" "$field"
        pending=
        continue ;;
    esac
    pending=
  fi
  case "$field" in
    --*) field=-${field#--} ;;
    -*) ;;
    *)
      refuse "GOFLAGS carries '$field', which is no flag"
      continue ;;
  esac
  case "$field" in
    *=*) goflag "${field%%=*}" "${field#*=}" ;;
    *) pending=$field ;;
  esac
done
set +f
if [ -n "$pending" ]; then
  goflag "$pending" ''
fi
goinsecure=$(value 2)
if [ -n "$goinsecure" ]; then
  refuse "GOINSECURE is set ($goinsecure); every module is fetched over TLS and checked"
fi
for name in GONOSUMCHECK GONOVERIFY; do
  case "$name" in
    GONOSUMCHECK) setting=${GONOSUMCHECK:-} ;;
    *) setting=${GONOVERIFY:-} ;;
  esac
  if [ -n "$setting" ]; then
    refuse "$name is set ($setting); every module is fetched over TLS and checked"
  fi
done
lower() {
  printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}
lower_platform=$(lower "$platform")
# GOSUMDB, an allowlist: Go's own database, by name or with its official key, optionally reached
# through an https address under the platform (the mirror's pass-through, qits-3107).
gosumdb=$(value 7)
sumdb_name=${gosumdb%% *}
sumdb_url=$(printf '%s' "${gosumdb#"$sumdb_name"}" | sed 's/^[[:space:]]*//')
case "$sumdb_name" in
  '' | sum.golang.org | sum.golang.org+033de0ae+Ac4zctda0e5eza+HJyk9SxEdh+s3Ux18htTTAD8OuAn8) ;;
  *) refuse "GOSUMDB names '$gosumdb'; only sum.golang.org checks the modules here" ;;
esac
if [ -n "$sumdb_url" ]; then
  sumdb_host=
  case "$(lower "$sumdb_url")" in
    https://*)
      sumdb_host=$(lower "$sumdb_url")
      sumdb_host=${sumdb_host#https://}
      sumdb_host=${sumdb_host%%/*} ;;
  esac
  case "$sumdb_host" in
    *@* | '') sumdb_host= ;;
  esac
  case "${sumdb_host%%:*}" in
    "$lower_platform" | *".$lower_platform") ;;
    *) refuse "GOSUMDB reaches sum.golang.org through '$sumdb_url'; only an https address under" \
      "$platform may stand in for it" ;;
  esac
fi
# GOPROXY, an allowlist: every entry https://, direct or off, whatever its case. One exception
# (qits-3308): where the node's runner routes this lease through its node mirror, it also sets
# QITS_NODE_GOPROXY, and an entry may then be exactly one of that variable's plain http
# entries, each http://<IPv4>:<port>/artifacts/registry|mirror/<path>. Go sends no credential
# over http, and go.sum and the checksum database still check every module.
old_ifs=$IFS
set -f
IFS=',|'
node_nl=$(printf '\nx')
node_nl=${node_nl%x}
node_proxies=
case "${QITS_NODE_GOPROXY:-}" in
  *"$node_nl"*) refuse "QITS_NODE_GOPROXY spans several lines, so it names no node mirror" ;;
  *)
    for entry in ${QITS_NODE_GOPROXY:-}; do
      case "$entry" in
        '' | off) ;;
        *)
          if printf '%s\n' "$entry" | grep -Eqx \
            'http://[0-9]{1,3}(\.[0-9]{1,3}){3}:[0-9]{1,5}/artifacts/(registry|mirror)/[A-Za-z0-9._/-]+'; then
            node_proxies="$node_proxies,$entry"
          else
            refuse "QITS_NODE_GOPROXY names $entry, which is no node mirror address"
          fi ;;
      esac
    done ;;
esac
for proxy in $(value 6); do
  case "$(lower "$proxy")" in
    '' | direct | off | https://?*) continue ;;
  esac
  case "$node_proxies," in
    *",$proxy,"*) ;;
    *)
      if [ -n "$node_proxies" ]; then
        refuse "GOPROXY names $proxy; an entry is an https:// address, direct, off" \
          "or this lease's node mirror"
      else
        refuse "GOPROXY names $proxy; an entry is an https:// address, direct or off"
      fi ;;
  esac
done
set +f
for line in 3:GONOSUMDB 4:GOPRIVATE 5:GONOPROXY; do
  IFS=$old_ifs
  patterns=$(value "${line%%:*}")
  IFS=,
  for pattern in $patterns; do
    case "$pattern" in
      '' | "$internal" | "$internal/"* | "$platform" | "$platform/"*) ;;
      *)
        refuse "${line#*:} names $pattern; only the platform's own modules ($internal)" \
          "skip the checksum database" ;;
    esac
  done
done
IFS=$old_ifs
# THE DIRECTORIES A REPLACE OR USE NAMES, as go itself parses the file: a replacement with no
# version is a directory. One row each, `<directive><TAB><path>`, the JSON string decoded; a path
# still holding a backslash is one this reader cannot decode, and is refused.
root=$(pwd -P)
tab=$(printf '\t')
nl='
'
# GOWORK, as go resolves it from here (it looks upward too): none, off, or a go.work in this
# checkout, which the loop below reads like any other.
gowork=$(value 8)
case "$gowork" in
  '' | off) ;;
  *)
    gowork_dir=$(cd "${gowork%/*}" 2>/dev/null && pwd -P) || gowork_dir=
    case "$gowork_dir" in
      "$root" | "$root"/*)
        gowork_file=.${gowork_dir#"$root"}/${gowork##*/}
        case "$nl$listing$nl" in
          *"${nl}file $gowork_file$nl"*)
            case "$gowork_file" in
              */go.work) ;;
              *) refuse "GOWORK names $gowork, which is no go.work file" ;;
            esac ;;
          *) refuse "GOWORK names $gowork, which is no go.work file this check reads" ;;
        esac ;;
      *) refuse "GOWORK names $gowork, outside this checkout" ;;
    esac ;;
esac
modules=0
while IFS= read -r entry; do
  file=${entry#file }
  # The listing's own check, again where the path is used: nothing outside the safe bytes.
  case "$file" in
    '' | *[!A-Za-z0-9._/@+-]*)
      refuse "a Go file path this check cannot read safely"
      continue ;;
  esac
  modules=$((modules + 1))
  dir=${file%/*}
  case "$file" in
    */go.work) verb=work ;;
    *) verb=mod ;;
  esac
  # GOFLAGS pinned to a harmless value: the environment's own was checked above, and a flag this
  # go does not know would stop it reading the file.
  if ! json=$(cd "$dir" && GOFLAGS=-mod=readonly go "$verb" edit -json "${file##*/}" 2>&1 </dev/null); then
    refuse "$file: go cannot read it: $json"
    continue
  fi
  rows=$(printf '%s\n' "$json" | awk '
    function decoded(line) {
      sub(/^[^:]*: "/, "", line)
      sub(/",?[[:space:]]*$/, "", line)
      gsub(/\\u003c/, "<", line)
      gsub(/\\u003e/, ">", line)
      gsub(/\\u0026/, "\\&", line)
      gsub(/\\"/, "\"", line)
      return line
    }
    /"Module": \{/ { part = "module"; next }
    /"Old": \{/ { part = "old"; next }
    part != "" && /"Path": / {
      named = decoded($0)
      if (part == "module") print "module\t" named
    }
    part != "" && /^[[:space:]]*\}/ { part = ""; next }
    /"New": \{/ { inside = 1; path = ""; version = ""; next }
    inside && /"Path": / { path = decoded($0) }
    inside && /"Version": / { version = decoded($0) }
    inside && /^[[:space:]]*\}/ {
      inside = 0
      if (version == "" && named ~ /-golden-masters$/) print "masters\t" named
      if (version == "") print "replace\t" path
      next
    }
    /"DiskPath": / { print "use\t" decoded($0) }')
  [ -n "$rows" ] || continue
  while IFS="$tab" read -r kind target; do
    # RECORDINGS COME FROM A RELEASE (qits-5150): a consumer's pacts are built from the golden masters a
    # provider released. A module of them in a checkout is a local override that was committed.
    case "$kind $target" in
      "module $internal/"*-golden-masters | "masters $internal/"*-golden-masters)
        refuse "$file: ${target} is a directory of this checkout; golden masters come only from their" \
          "provider's release. An override for local tests stays outside the repository (qits help guide)"
        continue ;;
      "module "* | "masters "*) continue ;;
    esac
    case "$target" in
      *\\*)
        refuse "$file: $kind $target is a path this check cannot read"
        continue ;;
      /*)
        refuse "$file: $kind $target is an absolute path, which builds whatever sits there" \
          "on the machine"
        continue ;;
    esac
    resolved=$(cd "$dir" && cd "$target" 2>/dev/null && pwd -P) || resolved=
    case "$resolved" in
      "$root" | "$root"/*) ;;
      '') refuse "$file: $kind $target names no directory in this checkout" ;;
      *) refuse "$file: $kind $target leaves the checkout ($resolved)" ;;
    esac
  done <<QITS_GO_ROWS
$rows
QITS_GO_ROWS
done <<QITS_GO_FILES
$listing
QITS_GO_FILES
if [ "$refused" -ne 0 ]; then
  echo "qits-release: a Go build here builds only from this checkout and from GOPROXY, every" \
    "module checked against go.sum and the checksum database" >&2
  exit 1
fi
echo "qits-release: Go module origins checked ($modules files)" >&2

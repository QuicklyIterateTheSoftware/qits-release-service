# qits-release: every migration lineage here holds each version once, none behind main's (qits-1669).
set -eu
pattern='(^|/)(src/main/resources/(.*/)?db/(.*/)?|migrations/)V[0-9]+__[^/]*\.sql$'
# One row per migration, `<dir>|<version>|<file>`, the version without its leading zeros so V057
# and V57 are the same number, sorted by directory and then numerically by version.
rows() {
  grep -E "$pattern" | sed -E 's#^(.*)/V0*([0-9]+)__[^/]*$#\1|\2|&#' | sort -t '|' -k1,1 -k2,2n
}
# The highest version $2's rows hold in directory $1, into $top; empty when they hold none.
highest() {
  top=
  while IFS='|' read -r hd hv hf; do
    if [ "$hd" = "$1" ]; then top=$hv; fi
  done <<EOF
$2
EOF
}
here=$(find . \( -name target -o -name node_modules -o -name .git \) -prune \
  -o -type f -name 'V*__*.sql' -print | sed 's#^\./##' | rows)
if [ -z "$here" ]; then
  echo "qits-release: no migrations here" >&2
  exit 0
fi
refused=0
lineages=0
pd=
pv=
pf=
while IFS='|' read -r d v f; do
  if [ "$d" != "$pd" ]; then
    lineages=$((lineages + 1))
  elif [ "$v" = "$pv" ]; then
    highest "$d" "$here"
    echo "qits-release: $d has more than one migration with version $v: $pf $f" >&2
    echo "qits-release: rename one of them to V$((top + 1))__..." >&2
    refused=1
  fi
  pd=$d
  pv=$v
  pf=$f
done <<EOF
$here
EOF
# The store, never the worktree's .git: a step that ran the repository's code may have written it.
export GIT_DIR="$QITS_RELEASE_ROOT/git"
if [ -n "${QITS_VERSION:-}" ] && git rev-parse --git-dir >/dev/null 2>&1; then
  if ! git rev-parse --verify --quiet refs/qits/migration-check-main >/dev/null 2>&1; then
    qits_retry git fetch -q "${QITS_CI_REPOSITORY_URL:?this step was told no QITS_CI_REPOSITORY_URL}" \
      '+refs/heads/main:refs/qits/migration-check-main'
  fi
  main=$(git ls-tree -r --name-only refs/qits/migration-check-main | rows)
  nl='
'
  while IFS='|' read -r d v f; do
    case "$nl$main$nl" in
      *"|$f$nl"*) continue ;;
    esac
    highest "$d" "$main"
    if [ -n "$top" ] && [ "$v" -le "$top" ]; then
      echo "qits-release: $f is version $v, but main already has V$top in $d;" \
        "production would refuse it as out of order" >&2
      highest "$d" "$here"
      echo "qits-release: rename it to V$((top + 1))__..." >&2
      refused=1
    fi
  done <<EOF
$here
EOF
fi
if [ "$refused" -ne 0 ]; then
  exit 1
fi
echo "qits-release: migration versions checked ($lineages lineages)" >&2

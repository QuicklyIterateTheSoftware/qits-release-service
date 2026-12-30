year=${QITS_VERSION%%.*}
month_day=${QITS_VERSION#*.}
time=${month_day#*.}
month_day=${month_day%%.*}
case "$month_day" in ???) month_day=0$month_day ;; esac
go_version=v0.$year$month_day.$time
case "$go_version" in
  v0.[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9].[0-9]*) ;;
  *)
    echo "release $QITS_VERSION makes no Go version (v0.YYYYMMDD.HMMSS): $go_version" >&2
    exit 1 ;;
esac
tree=$(pwd -P)
sbom_tree=$(mktemp -d)/tree
# The release worktree stands at the release commit; its clone is
# tagged with the Go version so the SBOM names it.
git -c advice.detachedHead=false clone --quiet --no-tags --depth 1 \
  "file://$tree" "$sbom_tree"
git -C "$sbom_tree" tag "$go_version"
printf '%s\n' "$flow" | while IFS= read -r entry; do
  [ -n "$entry" ] || continue
  name=$(printf '%s' "$entry" | sed -n 's/.*[{,][[:space:]]*name:[[:space:]]*"\{0,1\}\([^",}[:space:]]*\).*/\1/p')
  path=$(printf '%s' "$entry" | sed -n 's/.*[{,][[:space:]]*path:[[:space:]]*\([^,}[:space:]]*\).*/\1/p')
  module_sbom=$(printf '%s' "$entry" | sed -n 's/.*[{,][[:space:]]*sbom:[[:space:]]*\([^,}[:space:]]*\).*/\1/p')
  path=${path:-.}
  for value in "$path" "$module_sbom"; do
    case "$value" in
      '' | /* | *..* | *[!A-Za-z0-9._/-]*)
        echo "release.yml's go artifact $name names a path outside this tree: '$value'" >&2
        exit 1 ;;
    esac
  done
  module=$(sed -n 's/^module[[:space:]]\{1,\}"\{0,1\}\([^"[:space:]]*\).*/\1/p' "$path/go.mod")
  if [ "$module" != "$module_prefix/$name" ]; then
    echo "release.yml's go artifact $name is published as $module_prefix/$name, and" \
      "$path/go.mod names module '$module'" >&2
    exit 1
  fi
  (cd "$path" && go build ./...)
  mkdir -p "$(dirname "$module_sbom")"
  cyclonedx-gomod mod -json -output "$tree/$module_sbom" "$sbom_tree/$path"
  echo "wrote $module_sbom for $module at $go_version"
done

# qits-release: every npm lockfile here resolves from the platform's two registries (qits-731).
set -eu
: "${QITS_DOMAIN:?this step was told no QITS_DOMAIN, so no lockfile origin can be checked}"
# The COMMITTED origins, never $QITS_NPM_*: those are where this step reads (qits-3004).
registry="https://registry.qits.$QITS_DOMAIN/"
mirror="https://mirror.qits.$QITS_DOMAIN/"
find . \( -name target -o -name node_modules -o -name .git \) -prune -o -name package-lock.json -print | {
  refused=0
  while IFS= read -r lock; do
    foreign=$(grep -o '"resolved": *"[^"]*"' "$lock" \
      | sed -e 's/^"resolved": *"//' -e 's/"$//' \
      | awk -v r="$registry" -v m="$mirror" \
        'index($0, "://") && index($0, r) != 1 && index($0, m) != 1')
    if [ -n "$foreign" ]; then
      count=$(printf '%s\n' "$foreign" | wc -l | tr -d ' ')
      echo "qits-release: $lock resolves $count package(s) outside $registry and $mirror:" >&2
      printf '%s\n' "$foreign" | head -n 5 | sed 's/^/  /' >&2
      refused=1
    fi
  done
  if [ "$refused" -ne 0 ]; then
    echo "qits-release: no lockfile is rewritten on this platform. Regenerate it against the" \
      "public registries (npm_config_registry=${mirror}npm/npmjs/," \
      "npm_config_@qits:registry=${registry}artifacts/npm/npm/) and commit it." >&2
    exit 1
  fi
}

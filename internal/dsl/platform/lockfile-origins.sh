# qits-release: every npm and pnpm lockfile here resolves from the platform's two registries (qits-731).
set -eu
: "${QITS_DOMAIN:?this step was told no QITS_DOMAIN, so no lockfile origin can be checked}"
# The COMMITTED origins, never $QITS_NPM_*: those are where this step reads (qits-3004).
registry="https://registry.qits.$QITS_DOMAIN/"
mirror="https://mirror.qits.$QITS_DOMAIN/"
# Every lockfile of the JavaScript package managers. No -type f: a lockfile that is a link is
# read like any other, never skipped.
find . \( -name target -o -name node_modules -o -name .git \) -prune -o \
  \( -name package-lock.json -o -name npm-shrinkwrap.json -o -name pnpm-lock.yaml \
  -o -name yarn.lock -o -name bun.lock -o -name bun.lockb \) -print | {
  refused=0
  while IFS= read -r lock; do
    case "$lock" in
      */package-lock.json | */npm-shrinkwrap.json)
        # npm fetches each package from its "resolved" URL. Only a value with :// is an address;
        # a workspace or file: link is a relative path.
        foreign=$(grep -o '"resolved": *"[^"]*"' "$lock" \
          | sed -e 's/^"resolved": *"//' -e 's/"$//' \
          | awk -v r="$registry" -v m="$mirror" \
            'index($0, "://") && index($0, r) != 1 && index($0, m) != 1') ;;
      */pnpm-lock.yaml)
        # pnpm fetches a package from its "tarball:" URL when it has one, and a git dependency from
        # its "repo:". An address is a value with ://, or a repo in git's user@host:path form; a
        # file: tarball and a plain version are not.
        foreign=$( (grep -oE "(^|[[:space:]{,])(tarball|repo):[[:space:]]*['\"]?[^'\",}[:space:]]+" "$lock" || true) \
          | sed -E "s/^[[:space:]{,]*(tarball|repo):[[:space:]]*['\"]?/\\1 /" \
          | awk -v r="$registry" -v m="$mirror" '
              index($2, r) == 1 || index($2, m) == 1 { next }
              index($2, "://") || ($1 == "repo" && $2 ~ /^[^@\/]*@[^:\/]*:/) { print $2 }') ;;
      *)
        echo "qits-release: $lock is a lockfile this check cannot read, so its origins are" \
          "unchecked; use npm (package-lock.json) or pnpm (pnpm-lock.yaml)" >&2
        refused=1
        continue ;;
    esac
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

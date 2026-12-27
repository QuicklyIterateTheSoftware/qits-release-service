if ! jq -e '.scripts["test:browser"]' package.json >/dev/null 2>&1; then
  echo "this repository has no test:browser script - there are no screenshot tests to render" >&2
  exit 1
fi

# The same install the `app` QA step runs: the lockfile as committed, resolving against the
# platform's two public registries, and nothing rewritten (qits-731). An entry naming any
# other host fails `npm ci` itself.
# THE ADDRESSES ARE CODE: the platform's public domain is the one input, and the hosts and
# paths are constants under it. A step is always told the domain; the `:?` stops one that
# is not, here, rather than at a host named `registry.qits.`.
qits_domain=${QITS_DOMAIN:?this step was told no QITS_DOMAIN}
npm_hosted_origin="https://registry.qits.$qits_domain"
npm_proxy_origin="https://registry.qits.$qits_domain"
npm_hosted_path=/artifacts/npm/npm/
# A LOCKFILE INSTALL READS THROUGH THE NODE MIRROR TOO (qits-3294): `npm ci` fetches every
# tarball from the lockfile's `resolved` url, which names the platform hosts, not from the
# registry. While the runner routed the proxy registry at its node's mirror, npm's
# `replace-registry-host=always` fetches each from that registry's host instead (the @qits
# Unrouted, npm's default; `replace-registry-host=always` sends @qits and npmjs tarballs
# through the node mirror when present. The lockfile itself is never rewritten.
npm_lock_registry="${QITS_NPM_PROXY_URL:-$npm_proxy_origin/artifacts/npm/npmjs/}"
case "$npm_lock_registry" in
  "$npm_proxy_origin"/*)
    npm_replace_host=npmjs
    # Told another module prefix, the lockfiles may name the sources' registry (qits-4826): each
    # tarball is fetched from the platform's instead. Its root is the registry of this install,
    # because npm puts a replaced url's path under the registry's own.
    if [ -n "${QITS_GO_MODULE_PREFIX:-}" ]; then
      npm_replace_host=always
      npm_lock_registry="$npm_proxy_origin/"
    fi ;;
  *) npm_replace_host=always ;;
esac
# A pnpm-lock.yaml and no package-lock.json is a pnpm repository (qits-5494). The dependencies phase
# installed it in this worktree, so this only checks that the install matches the lockfile. It
# retries a copy that raced the filesystem, and only that (ERR_PNPM_EAGAIN, qits-618).
if [ -f pnpm-lock.yaml ] && [ ! -f package-lock.json ]; then
  # pnpm 10 reads npm_config_*, newer ones pnpm_config_*; a scope's registry only a flag gives both.
  pnpm_registry=${QITS_NPM_PROXY_URL:-$npm_proxy_origin/artifacts/npm/npmjs/}
  # A log of its own: other commands may share this /tmp.
  _log=$(mktemp /tmp/qits-pnpm-install.XXXXXX)
  trap 'rm -f -- "$_log"' EXIT
  _attempt=1
  while :; do
    _status=0
    env CI=true npm_config_registry="$pnpm_registry" pnpm_config_registry="$pnpm_registry" \
        pnpm "--config.@qits:registry=${QITS_NPM_REGISTRY_URL:-$npm_hosted_origin$npm_hosted_path}" \
          install --frozen-lockfile --ignore-scripts > "$_log" 2>&1 || _status=$?
    cat "$_log"
    [ "$_status" != 0 ] || break
    if [ "$_attempt" -ge 3 ] || ! grep -q ERR_PNPM_EAGAIN "$_log"; then
      exit "$_status"
    fi
    echo "pnpm install hit ERR_PNPM_EAGAIN (attempt $_attempt of 3, ZFS block cloning, qits-618) - retrying in 10s" >&2
    sleep 10
    _attempt=$((_attempt + 1))
  done
else
  env npm_config_registry="$npm_lock_registry" \
      "npm_config_@qits:registry=${QITS_NPM_REGISTRY_URL:-$npm_hosted_origin$npm_hosted_path}" \
      npm_config_replace_registry_host="$npm_replace_host" \
      npm ci --ignore-scripts --no-audit --no-fund
fi

# A repository that keeps its baselines in the blob store (qits-3013, qits-3418) - `.baselines/`
# at its root says so - matches screenshots against `.baselines/` without downloading and relies
# on the platform publish step to upload newly rendered files and commit their `.ref` pointers.
# Clear any stale gitignored baseline directories left on the standing worktree by an earlier run.
if [ -d .baselines ]; then
  find . \( -path './.git' -o -path './node_modules' -o -path './.baselines' \) -prune \
    -o -type d \( -name '__screenshots__' -o -path '*/testing/browser/freezes' \) -exec rm -rf {} +
fi

# Writes every reference that is missing or differs. A spec that fails for any
# other reason fails the run, and nothing is committed.
UPDATE_SNAPSHOT=all npm run test:browser

# Deletes the references no test asked for in the run above (a deleted spec, a renamed
# screenshot). The postlude stages the deletions with the new images (or `.baselines/*.ref`
# deletions). A repository without the script keeps its orphans.
npm run --if-present screenshots:prune

# Fails on what the update run above only lists, such as a fold no screenshot shows open (qits-4746).
npm run --if-present screenshots:check

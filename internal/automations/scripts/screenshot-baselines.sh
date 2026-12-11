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
npm_proxy_origin="https://mirror.qits.$qits_domain"
npm_hosted_path=/artifacts/npm/npm/
# A LOCKFILE INSTALL READS THROUGH THE NODE MIRROR TOO (qits-3294): `npm ci` fetches every
# tarball from the lockfile's `resolved` url, which names the platform hosts, not from the
# registry. While the runner routed the proxy registry at its node's mirror, npm's
# `replace-registry-host=always` fetches each from that registry's host instead (the @qits
# scope's too), keeping the lockfile path the mirror answers by. Unrouted, npm's default:
# `always` would send @qits tarballs to mirror.qits. The lockfile itself is never rewritten.
case "${QITS_NPM_PROXY_URL:-$npm_proxy_origin/}" in
  "$npm_proxy_origin"/*) npm_replace_host=npmjs ;;
  *) npm_replace_host=always ;;
esac
env npm_config_registry="${QITS_NPM_PROXY_URL:-$npm_proxy_origin/npm/npmjs/}" \
    "npm_config_@qits:registry=${QITS_NPM_REGISTRY_URL:-$npm_hosted_origin$npm_hosted_path}" \
    npm_config_replace_registry_host="$npm_replace_host" \
    npm ci --ignore-scripts --no-audit --no-fund

# A repository that keeps its baselines in the blob store (qits-3013) - `.baselines/` at its root
# says so - has none of the files in its checkout, so every referenced one is downloaded first:
# the tree then holds what a checkout of committed files held. That is what keeps a reference the
# run does not re-render (a test that skipped itself, qits-2107): without this pull, the push below
# would delete the reference of every baseline this run did not render. No --include: everything
# referenced. Under `-e`: a missing or mismatched blob fails the run (and QA's check).
if [ -d .baselines ] && [ -n "${QITS_TOKEN:-}" ]; then
  qits artifacts baselines pull
fi

# Writes every reference that is missing or differs. A spec that fails for any
# other reason fails the run, and nothing is committed.
UPDATE_SNAPSHOT=all npm run test:browser

# Deletes the references no test asked for in the run above (a deleted spec, a renamed
# screenshot). The postlude stages the deletions with the new images. A repository without
# the script keeps its orphans.
npm run --if-present screenshots:prune

# The opted-in repository's other half (qits-3013): upload what the run rendered and refresh the
# references under `.baselines/`, which are what the postlude then commits. A reference is deleted
# only when its file is gone, and after the pull above that means the prune deleted it - the same
# rule as for committed files. Here, before the postlude, so nothing is pushed that names a blob
# the store lacks. Without the directory nothing is pulled or uploaded and the files themselves are
# committed, as always. Under `-e`: a failed upload fails the run (and QA's check).
if [ -d .baselines ] && [ -n "${QITS_TOKEN:-}" ]; then
  qits artifacts baselines push \
    --include '**/__screenshots__/**' --include '**/testing/browser/freezes/**'
fi

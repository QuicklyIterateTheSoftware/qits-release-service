if [ ! -f package.json ]; then
  echo "no package.json: golden-recordings-npm re-records an npm repository's pacts; a root pom.xml is golden-recordings-maven's" >&2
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

# A PNPM REPOSITORY INSTALLS AND TESTS WITH PNPM (qits-1914): a root pnpm-lock.yaml and no
# package-lock.json is one whose `packageManager` is pnpm, and `npm ci` refuses it for want of
# a package-lock.json. The npm-library archetype's own install - the lockfile as committed,
# under the same two registries - with its
# retry of a copy that raced the filesystem, and only that (ERR_PNPM_EAGAIN, qits-618: read
# the rationale there).
if [ -f pnpm-lock.yaml ] && [ ! -f package-lock.json ]; then
  # A log of its own: other commands may share this /tmp.
  _log=$(mktemp /tmp/qits-pnpm-install.XXXXXX)
  trap 'rm -f -- "$_log"' EXIT
  # pnpm 10 reads npm_config_*, newer ones pnpm_config_*; a scope's registry only a flag gives both.
  pnpm_registry=${QITS_NPM_PROXY_URL:-$npm_proxy_origin/artifacts/npm/npmjs/}
  pnpm_install() {
    _attempt=1
    while :; do
      _status=0
      env CI=true npm_config_registry="$pnpm_registry" pnpm_config_registry="$pnpm_registry" \
          pnpm "--config.@qits:registry=${QITS_NPM_REGISTRY_URL:-$npm_hosted_origin$npm_hosted_path}" \
            install --frozen-lockfile --ignore-scripts > "$_log" 2>&1 || _status=$?
      cat "$_log"
      [ "$_status" = 0 ] && return 0
      if [ "$_attempt" -ge 3 ] || ! grep -q ERR_PNPM_EAGAIN "$_log"; then
        return "$_status"
      fi
      echo "pnpm install hit ERR_PNPM_EAGAIN (attempt $_attempt of 3, ZFS block cloning, qits-618) - retrying in 10s" >&2
      sleep 10
      _attempt=$((_attempt + 1))
    done
  }
  pnpm_install
  # The unit tests in update mode, as below - pnpm's `run` takes the same `--if-present`.
  CI=true QITS_GOLDEN_UPDATE=true pnpm run --if-present test
  # Tests may regenerate checked-in files outside pacts/ (such as schema exports);
  # restore everything except pacts/*.json so publish only sees the recordings this automation owns.
  # The worktree's index lives in the request's git store, which the request's container
  # mounts read-only (qits-3510): restore through a private copy of the index, so git
  # never takes the store's index.lock; touch keeps its time, which git reads to tell a file
  # changed in the second the index was written. Not cp -p: cp of a file just written can wait
  # for all the node's disks (it asks ZFS for holes, qits-5574).
  if git -c safe.directory='*' rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    qits_index=$(mktemp)
    qits_store_index=$(git -c safe.directory='*' rev-parse --git-path index)
    cat < "$qits_store_index" > "$qits_index"
    touch -r "$qits_store_index" -- "$qits_index"
    GIT_INDEX_FILE=$qits_index git -c safe.directory='*' checkout -- ':!pacts/*.json'
    rm -f -- "$qits_index" "$qits_index.lock"
  fi
  exit 0
fi

env npm_config_registry="$npm_lock_registry" \
    "npm_config_@qits:registry=${QITS_NPM_REGISTRY_URL:-$npm_hosted_origin$npm_hosted_path}" \
    npm_config_replace_registry_host="$npm_replace_host" \
    npm ci --ignore-scripts --no-audit --no-fund

# The unit tests, in update mode: the QA steps' own `npm run --if-present test` (every
# consumer's `test` is `ng test`, the jsdom target), run once - no TTY, and CI=true says so to
# vitest as well - with the switch the recording specs read from the environment.
CI=true QITS_GOLDEN_UPDATE=true npm run --if-present test
# The worktree's index lives in the request's git store, which the request's container
# mounts read-only (qits-3510): restore through a private copy of the index, so git
# never takes the store's index.lock; touch keeps its time, which git reads to tell a file
# changed in the second the index was written. Not cp -p: cp of a file just written can wait
# for all the node's disks (it asks ZFS for holes, qits-5574).
if git -c safe.directory='*' rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  qits_index=$(mktemp)
  qits_store_index=$(git -c safe.directory='*' rev-parse --git-path index)
  cat < "$qits_store_index" > "$qits_index"
  touch -r "$qits_store_index" -- "$qits_index"
  GIT_INDEX_FILE=$qits_index git -c safe.directory='*' checkout -- ':!pacts/*.json'
  rm -f -- "$qits_index" "$qits_index.lock"
fi

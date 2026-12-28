if [ -f pom.xml ] || [ ! -f go.mod ]; then
  echo "no root go.mod, or a root pom.xml: pacts-go re-records a Go repository's pacts; a maven build's are golden-recordings-maven's" >&2
  exit 1
fi

# Every package with the test, as ./<dir>, once each. vendor/ and testdata/ are no part of the
# repository's own tests.
packages=$(grep -rlE --include='*_test.go' --exclude-dir=vendor --exclude-dir=testdata \
  --exclude-dir=node_modules '^func TestOwnPacts\(' . | sed 's#/[^/]*$##' | sort -u)
if [ -z "$packages" ]; then
  set -- pacts/*.json
  if [ -f "$1" ]; then
    echo "a Go repository that commits pacts/*.json and has no TestOwnPacts: nothing re-records them (qits-integrations-golib contracts)" >&2
    exit 1
  fi
  echo "no TestOwnPacts and no pacts/*.json: this Go repository records no pacts"
  exit 0
fi

export CGO_ENABLED=1
for package in $packages; do
  echo "re-recording the pacts of $package"
  (cd "$package" && QITS_GOLDEN_UPDATE=true go test -count=1 -run '^TestOwnPacts$' .)
done

# Only TestOwnPacts ran, but a test may still export other files as a side effect. Restore
# tracked files outside pacts/*.json so publish's strict allowlist check sees only the pact
# recordings, matching qits-maintenance's path-scoped add.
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

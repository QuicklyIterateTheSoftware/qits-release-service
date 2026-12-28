if [ ! -f pom.xml ]; then
  echo "no pom.xml: golden-recordings-maven re-records a maven repository's pacts; a root package.json is golden-recordings-npm's" >&2
  exit 1
fi

# The platform registry and the Central mirror, composed exactly as java-service's QA step
# composes them: both are code under the platform's public domain (qits-731), which the
# composed prelude has already demanded.
qits_domain=${QITS_DOMAIN:?this step was told no QITS_DOMAIN}
# READS take the lease's value: the runner may point it at its node's mirror (qits-3004).
export QITS_MAVEN_REPOSITORY_URL="${QITS_MAVEN_REPOSITORY_URL:-https://registry.qits.$qits_domain/artifacts/maven/maven}"
export QITS_MAVEN_CENTRAL_URL="${QITS_MAVEN_CENTRAL_URL:-https://registry.qits.$qits_domain/artifacts/maven/central}"

# The repository's own settings when it keeps them: the exact-id mirror there is what passes
# Maven's HTTP blocker, and its servers read the run's credential from the step environment.
settings=""
if [ -f .qits-maven-settings.xml ]; then
  settings="-s .qits-maven-settings.xml"
fi

# THE REACTOR'S POMS (qits-1887): the root pom.xml and every pom it declares as a module,
# walked down, printed one path per line. Not every pom.xml in the tree: a repository keeps
# copies of other repositories' poms as test fixtures
# (`src/test/resources/estate/*/files/pom.xml`), which are no part of its build, so they
# must not decide how its build runs. Every `<module>` counts, a profile's too: a superset
# of any one activation, which errs towards the flag some module of the reactor may need. A
# module naming a directory is its pom.xml, one ending in `.xml` is that file; a
# commented-out module does not count, a missing pom is skipped, and a pom outside the
# checkout is never read. Each pom is read once and the walk stops 16 levels down, so a
# cycle in the declarations ends. Plain sh and sed, because a step image's sh may be dash or
# busybox: no find, realpath or xmllint. Ported from golden-recordings-maven.yml, one path
# per line here (the archetypes' cli.yml and java-service.yml keep Java's text: they are the
# repository's own build, which runs its code anyway).
qits_reactor_poms() {
  # One path per line (review of qits-3378): a module name with a space is one path, never two.
  qits_reactor_ifs=$IFS
  IFS='
'
  qits_reactor_level=./pom.xml
  qits_reactor_seen='
'
  qits_reactor_depth=0
  while [ -n "$qits_reactor_level" ] && [ "$qits_reactor_depth" -lt 16 ]; do
    qits_reactor_next=""
    for qits_reactor_pom in $qits_reactor_level; do
      case "$qits_reactor_seen" in *"
$qits_reactor_pom
"*) continue ;; esac
      case "$qits_reactor_pom" in ./../*) continue ;; esac
      [ -f "$qits_reactor_pom" ] || continue
      qits_reactor_seen="$qits_reactor_seen$qits_reactor_pom
"
      printf '%s\n' "$qits_reactor_pom"
      qits_reactor_dir=${qits_reactor_pom%/*}
      qits_reactor_next="$qits_reactor_next
$(
        for qits_reactor_module in $(sed -n -e ':j' -e '$!N' -e '$!bj' \
          -e 's/<!--[^-]*\(-[^-][^-]*\)*-->//g' \
          -e ':m' -e '/<module>[^<]*<\/module>/!d' -e 'h' \
          -e 's/<module>\([^<]*\)<\/module>.*/<module>\1/' -e 's/.*<module>//p' \
          -e 'g' -e 's/<module>[^<]*<\/module>//' -e 'bm' "$qits_reactor_pom"); do
          case "$qits_reactor_module" in
            *.xml) printf '%s\n' "$qits_reactor_dir/$qits_reactor_module" ;;
            *) printf '%s\n' "$qits_reactor_dir/$qits_reactor_module/pom.xml" ;;
          esac
        done | sed -e 's|//*|/|g' -e ':n' -e 's|/\./|/|' -e 's|/[^/.][^/]*/\.\./|/|' \
          -e 's|/\.[^/.][^/]*/\.\./|/|' -e 's|/\.\.[^/][^/]*/\.\./|/|' -e 'tn'
      )"
    done
    qits_reactor_level=$qits_reactor_next
    qits_reactor_depth=$((qits_reactor_depth + 1))
  done
  IFS=$qits_reactor_ifs
}

# Both decisions below read the reactor's poms, the root and the modules it declares, and not
# every pom.xml in the tree: a test fixture copying another repository's pom carries that
# repository's markers, and it must not change how this suite runs (qits-1887).
# set -f: a <module> holding a glob character expands to nothing. Every path starts with
# "./", so none reads as an option, and each is passed below one per line, never word-split.
reactor_poms=$(set -f; qits_reactor_poms)
reactor_grep() {
  printf '%s\n' "$reactor_poms" | grep -v '^$' | tr '\n' '\0' | xargs -0 grep -qs -e "$1" --
}

# Passed as a property ONLY when a pom of the reactor reads ${qits.maven.repository.url}, as
# cli.yml does: Maven forwards a user property into surefire's test JVM, and a module with a
# strict `qits` ConfigMapping refuses one it does not map (SRCFG00050, qits-bootstrap-cli's
# WebViewTest in qits-1516's first live runs).
maven_repository_property=""
if reactor_grep 'qits.maven.repository.url'; then
  maven_repository_property="-Dqits.maven.repository.url=$QITS_MAVEN_REPOSITORY_URL"
fi

# Quinoa off ONLY where a pom of the reactor has Quinoa: the clone does not recurse, so a webui
# submodule is an empty directory - the one state Quinoa calls a misconfiguration. Anywhere else
# Quarkus warns about an unrecognized key on stdout, and a CLI test that compares its output
# fails (qits-platform-access-cli's AccessCliTest in qits-1516's live runs).
quinoa_property=""
if reactor_grep 'quarkus-quinoa'; then
  quinoa_property="-Dquarkus.quinoa=false"
fi

# The suite, in update mode. `test`, not `verify`: the recordings are surefire's, so no IT runs
# and nothing is packaged.
# No test-port override: the suite runs exactly as the repository's own QA runs it (qits-1516
# measured a test-port override of 0 breaking qits-platform-access-cli's McpServiceTest, whose
# test reads the port back and dialled localhost:0).
# `clean` first (qits-3958): the automation's worktree is kept across a request's folds, so a
# test class compiled for a branch that has left the fold since would still run, against
# classes it no longer matches (qsyss-rr-48: ReleaseIsolationTest of ticket/qits-3510).
QITS_GOLDEN_UPDATE=true ./mvnw -B -ntp ${settings} clean test \
  ${maven_repository_property:+"$maven_repository_property"} \
  ${quinoa_property:+"$quinoa_property"} \
  -Dgolden.update=true

# The surefire suite also runs tests that export other files as side effects (e.g.
# OpenApiSchemaExportTest rewriting docs/openapi.yml, EntityExposureTest rewriting
# docs/entities.json). Restore tracked files outside pacts/*.json so publish's strict
# allowlist check sees only the pact recordings, matching qits-maintenance's path-scoped add.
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

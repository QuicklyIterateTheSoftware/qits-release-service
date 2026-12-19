# A GO SERVICE (qits-3182) has no pom: its own TestEntityExposure, from qits-integrations-golib's
# entitydocs package, writes the entity map from the migrations and the sqlc models, in update mode.
# Only the packages that hold the test run, with CGO on as in go-service's QA step (a package
# may link pact-go). A Go repository without the test has nothing that writes the file, which
# is a failure, not an empty run.
if [ ! -f pom.xml ] && [ -f go.mod ]; then
  packages=$(grep -rlE --include='*_test.go' '^func TestEntityExposure\(' . | sed 's#/[^/]*$##' | sort -u)
  if [ -z "$packages" ]; then
    echo "a Go repository with no TestEntityExposure: nothing writes the entity map (qits-integrations-golib entitydocs)" >&2
    exit 1
  fi
  export CGO_ENABLED=1
  QITS_GOLDEN_UPDATE=true go test -count=1 -run '^TestEntityExposure$' $packages
  exit 0
fi

if [ ! -f pom.xml ]; then
  echo "no pom.xml: entity-exposure regenerates a maven service's EntityExposureTest map" >&2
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

# `clean` first (qits-3958): the worktree is kept across folds, and a class of a branch that
# left the fold since would still be analysed.
# The one test, in update mode. `test`, not `verify`: no IT runs and nothing is packaged.
# Quinoa off as in java-service's QA step: the clone does not recurse, so a webui submodule is
# an empty directory, the one state Quinoa calls a misconfiguration.
QITS_GOLDEN_UPDATE=true ./mvnw -B -ntp ${settings} \
  -Dqits.maven.repository.url="$QITS_MAVEN_REPOSITORY_URL" \
  -Dquarkus.quinoa=false \
  -Dgolden.update=true \
  -Dtest=EntityExposureTest -Dsurefire.failIfNoSpecifiedTests=false \
  clean test

# A GO SERVICE (qits-3182) has no pom: its own TestEntityDiagram, from qits-integrations-golib's
# entitydocs package, writes the diagrams from the migrations and the sqlc models, in update mode.
# Only the packages that hold the test run, with CGO on as in go-service's QA step (a package
# may link pact-go). A Go repository without the test has nothing that writes the file, which
# is a failure, not an empty run.
if [ ! -f pom.xml ] && [ -f go.mod ]; then
  packages=$(grep -rlE --include='*_test.go' '^func TestEntityDiagram\(' . | sed 's#/[^/]*$##' | sort -u)
  if [ -z "$packages" ]; then
    echo "a Go repository with no TestEntityDiagram: nothing writes the diagrams (qits-integrations-golib entitydocs)" >&2
    exit 1
  fi
  export CGO_ENABLED=1
  QITS_GOLDEN_UPDATE=true go test -count=1 -run '^TestEntityDiagram$' $packages
  exit 0
fi

if [ ! -f pom.xml ]; then
  echo "no pom.xml: only JPA/Hibernate entity diagrams are generated today" >&2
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

# The classes and the runtime classpath the generator reads. Quinoa off: the SPA is no input,
# and the clone does not recurse, so a webui submodule is an empty directory here.
# test-compile, not compile: a sibling module's test-jar only resolves in the reactor from
# test-compile on, and `compile` fails there (qits-projects-service). -Dmaven.test.skip=true
# keeps that phase from compiling or running any tests, so this still runs no tests. And
# -DincludeScope, not -Dmdep.includeScope: that is dependency:build-classpath's actual user
# property, so the Dmdep spelling was silently ignored.
# `clean` first (qits-3958): the worktree is kept across folds, so a class of a branch that left
# the fold since would still be drawn.
./mvnw -B -ntp ${settings} \
  -Dqits.maven.repository.url="$QITS_MAVEN_REPOSITORY_URL" \
  -Dmaven.test.skip=true -Dquarkus.quinoa=false \
  clean test-compile dependency:build-classpath \
  -Dmdep.outputFile=target/qits-classpath.txt \
  -DincludeScope=runtime

# No compiled classes means nothing to draw, not a failure: the CLI would refuse with "compile
# first", and QA's output check must never read that as a stale diagram.
if [ -z "$(find . -path ./node_modules -prune -o -type d -path '*/target/classes' -print | head -1)" ]; then
  echo "no compiled classes: there is no entity diagram to draw"
  exit 0
fi

# Writes every unit's file and deletes only the generated ones it did not produce this time.
qits database diagram --root . --out docs/database

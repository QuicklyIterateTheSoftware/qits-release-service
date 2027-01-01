# The dependency-bump kind's run (qits-3378): qits-ci's automations/dependency-bump.yml script,
# ported. It runs the repository's code and holds no token, so it only edits manifests and
# lockfiles. Everything that needed a token or the network in Java's script is the service's now:
#
#   - the changes come from QITS_BUMP_CHANGES (JSON, checked by the service: only internal
#     dependencies, every value in the charsets below), not QITS_EVENT_PAYLOAD;
#   - a gitlink is not here at all: the service resolved the tag to its commit at the githost
#     and the publish step writes the gitlink (no `git ls-remote` beside repository code);
#   - the files the commit may take are QITS_BUMP_COMMIT_PATHS and the fold's tracked poms
#     QITS_BUMP_POMS, both the service's (no `git ls-files` of the volume's git);
#   - the npm registry is QITS_BUMP_REGISTRY_ORIGIN, which the
#     service sets to https://registry.qits.<domain>;
#   - the commit message (the body, the changelogs and the tickets of `qits changelog
#     bump-message`) is the service's; the publish step commits what this run left.
#
# Every awk program and every edit below is Java's, verbatim. The scratch files are in a
# directory of this run's own, not "$work"/bump-*.
work=$(mktemp -d)
for origin in "$QITS_BUMP_REGISTRY_ORIGIN"; do
  case "$origin" in
    http://*|https://*) ;;
    *) echo "refusing an implausible registry origin: $origin" >&2; exit 1 ;;
  esac
  case "${origin#*://}" in
    ''|*[!0-9A-Za-z.:-]*) echo "refusing an implausible registry origin: $origin" >&2; exit 1 ;;
  esac
done

# --- the changes, one line each ----------------------------------------------------
# A bump of gitlinks only edits no file: the publish step writes them.
if [ "$QITS_BUMP_CHANGES" = "[]" ]; then
  echo "no manifest to edit: the publish step writes the gitlinks"
  rm -rf "$work"
  exit 0
fi

# Separated by US (\037) rather than a tab: a tab is IFS WHITESPACE, so `read` would collapse
# the two tabs around an empty `from` or `location` and shift every field after it.
us=$(printf '\037')
printf '%s' "$QITS_BUMP_CHANGES" | jq -r '
  .
  | if type == "array" and length > 0 then .[]
    else error("refusing a payload whose changes is not a non-empty array") end
  | if type == "object"
       and all(.ecosystem, .manifestPath, .name, .to; type == "string")
       and all(.from, .location; . == null or type == "string")
    then [.ecosystem, .name, (.from // ""), .to, .manifestPath, (.location // "")]
         | join("\u001f")
    else error("refusing a change that is not {ecosystem, manifestPath, name, from, to, location} strings") end
' > "$work"/bump-changes.txt
count=$(grep -c '' "$work"/bump-changes.txt)

# --- the docker and pact-adopt edits, anchored and counted ----------------------------
# Not a global sed: a bump must change the one element it names or fail loudly. Every
# program exits non-zero unless it matched EXACTLY once.
# A docker pin sits on one of two kinds of line and `location` says which. A `line:<n>` is
# not used: a line number goes stale the moment an earlier edit lands, and the image name is
# the thing that is actually true about the line.
cat > "$work"/bump-from.awk <<'AWK'
BEGIN { n = 0; pfx = img ":" }
{
  if (match($0, /^[ \t]*[Ff][Rr][Oo][Mm][ \t]+(--[^ \t]+[ \t]+)*/)) {
    # Both halves are cut BEFORE the next match(), which overwrites RSTART.
    head = substr($0, 1, RSTART + RLENGTH - 1)
    rest = substr($0, RSTART + RLENGTH)
    host = ""
    slash = index(rest, "/")
    if (slash > 1) {
      first = substr(rest, 1, slash - 1)
      if (first !~ /[ \t]/ && (first ~ /[.:$]/ || first == "localhost")) {
        nopen = gsub(/\{/, "&", first)
        nclose = gsub(/\}/, "&", first)
        if (nopen == nclose) {
          host = substr(rest, 1, slash)
          rest = substr(rest, slash + 1)
        }
      }
    }
    if (index(rest, pfx) == 1) {
      tail = substr(rest, length(pfx) + 1)
      after = ""
      if (match(tail, /[ \t]/)) after = substr(tail, RSTART)
      $0 = head host pfx to after
      n++
    }
  }
  print
}
END {
  if (n != 1) {
    printf("matched %d FROM lines for %s, expected 1\n", n, img) > "/dev/stderr"
    exit 3
  }
}
AWK

# An `arg:<name>` location IS the anchor: `ARG <name>=[<host>/]<image>:<tag>` with a
# `FROM ${<name>}` below it. A leading registry host is stepped over and written back
# untouched (the inventory records the portable name), and the image name is checked as well
# as the argument's, so a payload naming the wrong one edits nothing rather than the wrong thing.
cat > "$work"/bump-arg.awk <<'AWK'
BEGIN { n = 0; pfx = img ":" }
{
  if (match($0, "^[ \t]*[Aa][Rr][Gg][ \t]+" arg "=")) {
    # Both halves are cut BEFORE the next match(), which overwrites RSTART.
    head = substr($0, 1, RSTART + RLENGTH - 1)
    rest = substr($0, RSTART + RLENGTH)
    host = ""
    slash = index(rest, "/")
    if (slash > 1) {
      first = substr(rest, 1, slash - 1)
      if (first !~ /[ \t]/ && (first ~ /[.:$]/ || first == "localhost")) {
        nopen = gsub(/\{/, "&", first)
        nclose = gsub(/\}/, "&", first)
        if (nopen == nclose) {
          host = substr(rest, 1, slash)
          rest = substr(rest, slash + 1)
        }
      }
    }
    if (index(rest, pfx) == 1) {
      tail = substr(rest, length(pfx) + 1)
      after = ""
      if (match(tail, /[ \t]/)) after = substr(tail, RSTART)
      $0 = head host pfx to after
      n++
    }
  }
  print
}
END {
  if (n != 1) {
    printf("matched %d ARG %s lines for %s, expected 1\n", n, arg, img) > "/dev/stderr"
    exit 3
  }
}
AWK

# A pact adopt's template (qits-1952): the consumer T of the LAST `<T><sfx>` artifactId in the
# first file, in argument order, that names one at all. The root pom is passed first, so the
# copy lands at the end of its list of consumers; "last" also steps past the first entry, the
# one a group's explaining comment usually sits inside.
cat > "$work"/bump-pact-template.awk <<'AWK'
BEGIN { file = ""; t = "" }
{
  if (match($0, /<artifactId>[^<]*<\/artifactId>/)) {
    a = substr($0, RSTART + 12, RLENGTH - 25)
    if (length(a) > length(sfx) && substr(a, length(a) - length(sfx) + 1) == sfx) {
      if (file == "") file = FILENAME
      if (FILENAME == file) t = substr(a, 1, length(a) - length(sfx))
    }
  }
}
END { if (t != "") print t }
AWK

# A pact adopt's copy of the template's pin in ONE pom (qits-1952): each <properties> line
# naming the template and each <dependency> block of its artifactId is printed, then printed
# again for the consumer right below it. A property's name is renamed by its consumer token,
# matched between dots or the name's ends so `ci-service` never matches inside `foo-ci-service`:
# `tf`/`cf` are the template's and the consumer's `<name>-pacts-<provider>`, `ts`/`cs` the same
# without a leading `qits-` (`qits.docs-service-pacts-...version`). What was copied is appended
# to `stats` - `prop <name>`, `ref <name>`, `dep` - for the checks the step makes afterwards.
cat > "$work"/bump-pact-adopt.awk <<'AWK'
function renamed(n,   w, i, r) {
  w = "." n "."
  i = index(w, "." tf ".")
  if (i > 0) {
    r = substr(w, 1, i) cf substr(w, i + 1 + length(tf))
    return substr(r, 2, length(r) - 2)
  }
  if (ts != tf) {
    i = index(w, "." ts ".")
    if (i > 0) {
      r = substr(w, 1, i) cs substr(w, i + 1 + length(ts))
      return substr(r, 2, length(r) - 2)
    }
  }
  return ""
}
function clone(   i, line, s, v, x, nx, nv) {
  for (i = 1; i <= nb; i++) {
    line = buf[i]
    s = index(line, "<artifactId>" ta "</artifactId>")
    if (s > 0) line = substr(line, 1, s - 1) "<artifactId>" na "</artifactId>" substr(line, s + length(ta) + 25)
    if (match(line, /<version>[^<]*<\/version>/)) {
      v = substr(line, RSTART + 9, RLENGTH - 19)
      if (substr(v, 1, 2) == "${" && substr(v, length(v)) == "}") {
        x = substr(v, 3, length(v) - 3)
        nx = renamed(x)
        if (nx == "") {
          printf("%s's <version>%s</version> is no property of its own to rename\n", ta, v) > "/dev/stderr"
          bad = 1
          nv = v
        } else {
          nv = "${" nx "}"
          print "ref " nx >> stats
        }
      } else nv = to
      line = substr(line, 1, RSTART - 1) "<version>" nv "</version>" substr(line, RSTART + RLENGTH)
    }
    print line
  }
  print "dep" >> stats
}
BEGIN { inprops = 0; inblock = 0; nb = 0; bad = 0 }
{
  # Anchored at both ends of the line: prose in a comment ("adding a <dependency> was the whole
  # change") must not open a block that swallows everything down to the next real one.
  if (inblock == 0 && $0 ~ /^[ \t]*<dependency>/) { inblock = 1; nb = 0; a = "" }
  if (inblock == 1) {
    nb++
    buf[nb] = $0
    if (a == "" && match($0, /<artifactId>[^<]*<\/artifactId>/)) a = substr($0, RSTART + 12, RLENGTH - 25)
    if ($0 ~ /<\/dependency>[ \t]*$/) {
      for (i = 1; i <= nb; i++) print buf[i]
      if (a == ta) clone()
      inblock = 0
      nb = 0
    }
    next
  }
  if ($0 ~ /^[ \t]*<properties>/) inprops = 1
  if (inprops == 1 && match($0, /<[A-Za-z0-9._-]+>[^<]*<\/[A-Za-z0-9._-]+>/)) {
    # Both halves are cut BEFORE renamed() runs index(), and nothing here calls match() again.
    head = substr($0, 1, RSTART - 1)
    el = substr($0, RSTART, RLENGTH)
    tail = substr($0, RSTART + RLENGTH)
    o = index(el, ">")
    name = substr(el, 2, o - 2)
    # The element opens the line, as a property does; one quoted inside a comment does not.
    if (head ~ /^[ \t]*$/ && substr(el, length(el) - length(name) - 2) == "</" name ">") {
      nn = renamed(name)
      if (nn != "") {
        print
        print head "<" nn ">" to "</" nn ">" tail
        print "prop " nn >> stats
        next
      }
    }
  }
  if ($0 ~ /^[ \t]*<\/properties>/) inprops = 0
  print
}
END {
  for (i = 1; i <= nb; i++) print buf[i]
  if (bad) exit 4
}
AWK

# --- apply, every ecosystem in turn -------------------------------------------------
# Every value reaches an argv, an awk -v, a URL or an index entry, so the charset is refused
# rather than quoted. Nothing legitimate needs a character outside these sets.
: > "$work"/bump-body.txt
: > "$work"/bump-applied.tsv
# The paths the apply touched, as the positional parameters: the "nothing changed" test below
# reads these and no others.
set --
# The files the publish step may commit, one per line in "$work"/bump-commit-files.txt: the
# service's QITS_BUMP_COMMIT_PATHS, exact paths (Java asked the volume's git for its commitPaths).
# A pact adopt and a go bump check against it that nothing they edit is left behind.
commit_files() {
  printf '%s\n' "$QITS_BUMP_COMMIT_PATHS" > "$work"/bump-commit-files.txt
}
while IFS="$us" read -r ecosystem name from to manifest location <&3; do
  case "$to" in ''|*[!0-9A-Za-z._+-]*) echo "refusing an implausible version: $to" >&2; exit 1 ;; esac
  # `from` is not checked: it reaches the commit body and nothing else.
  case "$manifest" in
    ''|/*|-*|*..*|*[!0-9A-Za-z._/-]*) echo "refusing an implausible manifest: $manifest" >&2; exit 1 ;;
  esac
  # A gitlink's path is a DIRECTORY - an empty one, or since qits-1541 a populated checkout,
  # because the step's worktree initialises its submodules (see the gitlink arm). Never a file,
  # so the file test guards the three ecosystems that edit a file, and no more.
  if [ "$ecosystem" != "gitlink" ] && [ ! -f "$manifest" ]; then
    echo "no such manifest: $manifest" >&2
    exit 1
  fi

  # What the body and the log say of the change; a pact adopt says it differently.
  line="- $ecosystem $name $from -> $to ($manifest)"
  said="bumped $name to $to in $manifest"
  case "$ecosystem" in
    maven)
      case "$name" in ''|*[!0-9A-Za-z._:-]*) echo "refusing an implausible dependency: $name" >&2; exit 1 ;; esac
      # qits-3378: ONLY THE PLATFORM'S OWN GROUPS (owner ruling, qits-1164), and the thing edited
      # is the thing named: a check on the name alone would let a change name an internal
      # coordinate and edit a third party's.
      case "${name%%:*}" in
        eu.wohlben.qits|eu.wohlben.qits.*) ;;
        *) echo "refusing to bump $name: only the platform's own Maven groups (eu.wohlben.qits) are bumped" >&2; exit 1 ;;
      esac
      case "$location" in
        property:* | dependency:*)
          # NOT EDITED HERE (review of qits-3378): a pom or a Gradle version catalog has no lockfile
          # to refresh, so the publish step makes this edit itself, in Go, after reading every
          # tracked pom with an XML parser, or the catalog with a TOML parser, and refusing a
          # version any third party also uses (manifests.go, catalog.go). A pom or catalog this
          # step changed anyway fails the publish.
          ;;
        pact-adopt:*:*)
          # A consumer's first pact pin, copied from a sibling consumer's (qits-1952, see the
          # header). The name and the location say the same coordinates, or nothing is guessed.
          coords=${location#pact-adopt:}
          gid=${coords%%:*}
          aid=${coords#*:}
          for part in "$gid" "$aid"; do
            case "$part" in
              ''|*[!0-9A-Za-z._-]*) echo "refusing implausible coordinates: $location" >&2; exit 1 ;;
            esac
          done
          if [ "$name" != "$coords" ]; then
            echo "refusing a pact adopt whose name $name is not its location's $coords" >&2
            exit 1
          fi
          # `<consumer>-pacts-<provider>`, split at the FIRST `-pacts-`: no repository name
          # carries the word, so the consumer is everything before it and the provider after.
          case "$aid" in
            ?*-pacts-?*) ;;
            *) echo "refusing to adopt $aid: not a <consumer>-pacts-<provider> artifact" >&2; exit 1 ;;
          esac
          consumer=${aid%%-pacts-*}
          provider=${aid#*-pacts-}
          # Every tracked pom, the root first: the template is looked for there before anywhere
          # else. A path outside the charset is refused, so the list word-splits safely below.
          printf '%s\n' "$QITS_BUMP_POMS" | grep -v '^$' > "$work"/bump-poms-all.txt || :
          { grep -x 'pom.xml' "$work"/bump-poms-all.txt || :; grep -vx 'pom.xml' "$work"/bump-poms-all.txt || :; } \
            > "$work"/bump-poms.txt
          # Every path is read as an argument below, so none may look like an option or split:
          # the charset holds no space, quote, glob or control character, and no segment
          # starts with `-`. Each is still passed as `./<path>`, one per line, never word-split.
          if grep -q '[^0-9A-Za-z._/-]' "$work"/bump-poms.txt || grep -Eq '(^|/)-' "$work"/bump-poms.txt; then
            echo "refusing to adopt $aid: a tracked pom.xml has an implausible path" >&2
            exit 1
          fi
          sed 's|^|./|' "$work"/bump-poms.txt | tr '\n' '\0' > "$work"/bump-poms.args
          if [ ! -s "$work"/bump-poms.txt ]; then
            echo "refusing to adopt $aid: the repository tracks no pom.xml" >&2
            exit 1
          fi
          # IDEMPOTENT: a pom that already names the artifact means the adopt happened (an earlier
          # run's commit is in the fold, or a person pinned it by hand). Moving that pin is a
          # `property:`/`dependency:` change's job, so this one records nothing at all.
          pinned=$(xargs -0 grep -lF -e "<artifactId>$aid</artifactId>" -- < "$work"/bump-poms.args | head -n 1 || :)
          pinned=${pinned#./}
          if [ -n "$pinned" ]; then
            echo "$pinned already pins $aid: nothing to adopt"
            continue
          fi
          template=$(xargs -0 awk -v sfx="-pacts-$provider" -f "$work"/bump-pact-template.awk -- < "$work"/bump-poms.args)
          if [ -z "$template" ]; then
            echo "refusing to adopt $aid: $provider pins no consumer pact to copy; the first consumer pact of a provider is set up by hand" >&2
            exit 1
          fi
          short_t=${template#qits-}
          short_c=${consumer#qits-}
          # Every pom is edited into a scratch copy first, and nothing is moved into place until
          # all the checks below pass: a refusal leaves the tree as the fold had it.
          : > "$work"/bump-adopt-stats
          : > "$work"/bump-adopt-edited.txt
          i=0
          while IFS= read -r pom; do
            i=$((i + 1))
            # Every copy appends a line to the stats, so a pom whose count did not move is one the
            # program left as it was - and it is left alone rather than rewritten.
            before=$(grep -c '' "$work"/bump-adopt-stats || :)
            awk -v tf="$template-pacts-$provider" -v cf="$aid" \
                -v ts="$short_t-pacts-$provider" -v cs="$short_c-pacts-$provider" \
                -v ta="$template-pacts-$provider" -v na="$aid" -v to="$to" \
                -v stats="$work"/bump-adopt-stats -f "$work"/bump-pact-adopt.awk -- "./$pom" > "$work/bump-adopt.$i"
            if [ "$(grep -c '' "$work"/bump-adopt-stats || :)" != "$before" ]; then
              printf '%s %s\n' "$work/bump-adopt.$i" "$pom" >> "$work"/bump-adopt-edited.txt
            fi
          done < "$work"/bump-poms.txt
          if ! grep -qx 'dep' "$work"/bump-adopt-stats; then
            echo "refusing to adopt $aid: $template-pacts-$provider has no <dependency> block to copy" >&2
            exit 1
          fi
          # A copied `${property}` must name a property that was copied too, or the new pin would
          # resolve to nothing at all.
          sed -n 's/^ref //p' "$work"/bump-adopt-stats > "$work"/bump-adopt-refs
          while IFS= read -r ref; do
            if ! grep -qx "prop $ref" "$work"/bump-adopt-stats; then
              echo "refusing to adopt $aid: its copied version reads \${$ref}, which no <properties> line of $template's declares" >&2
              exit 1
            fi
          done < "$work"/bump-adopt-refs
          # A property the consumer's pin would be declared under twice is a half-done adopt by
          # hand, and a person's to finish: maven refuses a duplicated tag.
          sed -n 's/^prop //p' "$work"/bump-adopt-stats > "$work"/bump-adopt-props
          while IFS= read -r prop; do
            if xargs -0 grep -qF -e "<$prop>" -- < "$work"/bump-poms.args; then
              echo "refusing to adopt $aid: <$prop> is already declared, with no dependency naming the artifact" >&2
              exit 1
            fi
          done < "$work"/bump-adopt-props
          # The postlude stages `commitPaths` and nothing else, so a pom edited outside them
          # would be an edit left behind while the commit claims the adopt.
          commit_files
          adopted=
          while read -r edited pom; do
            if ! grep -qxF "$pom" "$work"/bump-commit-files.txt; then
              echo "refusing to adopt $aid: $pom carries $template's pin but is not among the payload's commitPaths" >&2
              exit 1
            fi
            adopted="$adopted${adopted:+, }$pom"
          done < "$work"/bump-adopt-edited.txt
          # NOT MOVED INTO PLACE HERE (same rule as property:/dependency:): a pom has no lockfile
          # to refresh, so the publish step computes and commits the pact adopt in Go alongside
          # any version change on the same pom (manifests.go).
          rm -f "$work"/bump-adopt.*
          line="- maven $name adopt $consumer's pact $to, copying $template's ($adopted)"
          said="adopted $name at $to in $adopted, copying $template's pin"
          ;;
        *)
          echo "unknown maven location: $location" >&2
          exit 1
          ;;
      esac
      ;;
    npm)
      case "$name" in ''|*[!@A-Za-z0-9._/-]*) echo "refusing an implausible dependency: $name" >&2; exit 1 ;; esac
      # qits-3378: only the platform's own scope, as qits-maintenance's rule reads it.
      case "$(printf '%s' "$name" | tr 'A-Z' 'a-z')" in
        @qits/?*) ;;
        *) echo "refusing to bump $name: only the platform's own npm scope (@qits/) is bumped" >&2; exit 1 ;;
      esac
      # THE TWO NPM ROOTS ARE CODE (qits-731): the hosted @qits scope and the npmjs cache are
      # constant paths under registry.qits.<domain>, and the
      # platform's public domain is the one input. The composed prelude has demanded it.
      # NOT $QITS_NPM_REGISTRY_URL/$QITS_NPM_PROXY_URL (qits-3004): this install WRITES the lock,
      # and a node mirror's address must never land in a committed `resolved`.
      registry_origin="$QITS_BUMP_REGISTRY_ORIGIN"
      dir=$(dirname "$manifest")
      lock="$dir/package-lock.json"
      pnpm_lock="$dir/pnpm-lock.yaml"
      # THE LOCK BESIDE THE MANIFEST PICKS THE TOOL (qits-1914). A package-lock.json is npm's,
      # as it always was, and wins when both are present; a pnpm-lock.yaml alone is a pnpm
      # repository's (`packageManager: pnpm@...`), which npm cannot update without writing a
      # second lock nobody installs from.
      if [ -f "$lock" ]; then
        manager=npm
      elif [ -f "$pnpm_lock" ]; then
        manager=pnpm
      else
        echo "neither package-lock.json nor pnpm-lock.yaml beside $manifest" >&2
        exit 1
      fi
      # THE SPECIFIER KEEPS ITS SHAPE. Read from whichever section holds the entry: an exact
      # pin stays exact, a `^`/`~` range keeps its operator around the new version. Anything
      # else - a wider range, a tag, a file: or git: source - is not a version a bump can move
      # without changing what it means, so it is refused rather than rewritten to `^<to>`,
      # which is what npm would do. Both flags are always passed, so a repository's own .npmrc
      # `save-exact` cannot turn a `^` into a pin or a pin into a `^`.
      current=$(BUMP_MANIFEST="$manifest" BUMP_NAME="$name" node -p '
        const m = JSON.parse(require("fs").readFileSync(process.env.BUMP_MANIFEST, "utf8"));
        const hit = ["dependencies", "devDependencies", "optionalDependencies"]
          .map((s) => (m[s] || {})[process.env.BUMP_NAME])
          .find((v) => typeof v === "string");
        hit === undefined ? "" : hit')
      case "$current" in
        '') echo "$manifest declares no dependency on $name" >&2; exit 1 ;;
        [0-9]*) exact=true; prefix= ;;
        '^'[0-9]*) exact=false; prefix='^' ;;
        '~'[0-9]*) exact=false; prefix='~' ;;
        *) echo "refusing to bump $name: $manifest pins it as '$current', which is not an exact version, ^ or ~" >&2; exit 1 ;;
      esac
      # This step holds no token, so npm and pnpm read packuments through the node mirror
      # (QITS_NPM_PROXY_URL / QITS_NPM_REGISTRY_URL, which authenticate to the platform registries)
      # when present, falling back to the public origins otherwise. For npm, any node-mirror prefix
      # the packument rewriter put into `resolved` is mapped back to the public origin so a node
      # mirror address never lands in a committed lockfile (qits-3004); pnpm v9 records integrity
      # only for packages from its configured registries.
      npm_read_proxy="${QITS_NPM_PROXY_URL:-$registry_origin/artifacts/npm/npmjs/}"
      npm_read_registry="${QITS_NPM_REGISTRY_URL:-$registry_origin/artifacts/npm/npm/}"
      if [ "$manager" = npm ]; then
        # Environment rather than a file, because a committed project .npmrc outranks ~/.npmrc and
        # `npm_config_*` outranks both.
        ( cd "$dir" \
          && env npm_config_registry="$npm_read_proxy" \
                 "npm_config_@qits:registry=$npm_read_registry" \
                 npm install --package-lock-only --ignore-scripts --no-audit --no-fund \
                   "--save-exact=$exact" "--save-prefix=$prefix" "$name@$to" )
        if [ "$npm_read_registry" != "$registry_origin/artifacts/npm/npm/" ] \
          || [ "$npm_read_proxy" != "$registry_origin/artifacts/npm/npmjs/" ]; then
          BUMP_LOCK="$lock" \
          BUMP_READ_REGISTRY="$npm_read_registry" \
          BUMP_READ_PROXY="$npm_read_proxy" \
          BUMP_PUBLIC_REGISTRY="$registry_origin/artifacts/npm/npm/" \
          BUMP_PUBLIC_PROXY="$registry_origin/artifacts/npm/npmjs/" \
          node -e '
            const fs = require("fs");
            const file = process.env.BUMP_LOCK;
            const norm = (u) => u.endsWith("/") ? u : u + "/";
            const pairs = [
              [norm(process.env.BUMP_READ_REGISTRY), norm(process.env.BUMP_PUBLIC_REGISTRY)],
              [norm(process.env.BUMP_READ_PROXY), norm(process.env.BUMP_PUBLIC_PROXY)],
            ].filter(([from, to]) => from && from !== to);
            const text = fs.readFileSync(file, "utf8");
            const doc = JSON.parse(text);
            let changed = false;
            const walk = (v) => {
              if (!v || typeof v !== "object") return;
              if (typeof v.resolved === "string") {
                for (const [from, to] of pairs) {
                  if (v.resolved.startsWith(from)) {
                    v.resolved = to + v.resolved.slice(from.length);
                    changed = true;
                    break;
                  }
                }
              }
              for (const k of Object.keys(v)) walk(v[k]);
            };
            walk(doc);
            if (changed) {
              const indent = (text.match(/^[{[]\r?\n([ \t]+)/) || [null, "  "])[1];
              fs.writeFileSync(file, JSON.stringify(doc, null, indent) + (text.endsWith("\n") ? "\n" : ""));
            }'
        fi
        # EVERY ORIGIN IN THE LOCK IS THE PLATFORM'S, OR THE BUMP FAILS: a lock naming any other
        # host keeps those entries across the install, and committing it would push a lockfile
        # no step can install from. It is a migration the repository owes, said here with the
        # entries named, rather than papered over by a rewrite.
        # Told another module prefix, the sources' registry is admitted too (qits-4826): what this
        # install did not touch keeps that host, and every `npm ci` here fetches it from the platform.
        sources_origin="$registry_origin"
        if [ -n "${QITS_GO_MODULE_PREFIX:-}" ]; then
          case "$QITS_GO_MODULE_PREFIX" in
            *[!0-9a-z.-]*) echo "refusing an implausible module prefix: $QITS_GO_MODULE_PREFIX" >&2; exit 1 ;;
            qits.?*) sources_origin="https://registry.$QITS_GO_MODULE_PREFIX" ;;
            *) echo "refusing an implausible module prefix: $QITS_GO_MODULE_PREFIX" >&2; exit 1 ;;
          esac
        fi
        foreign=$(grep -o '"resolved": *"[^"]*"' "$lock" \
          | sed -e 's/^"resolved": *"//' -e 's/"$//' \
          | awk -v r="$registry_origin/" -v s="$sources_origin/" \
              'index($0, r) != 1 && index($0, s) != 1' \
          | head -n 5)
        if [ -n "$foreign" ]; then
          echo "$lock resolves packages outside $registry_origin, for example:" >&2
          printf '%s\n' "$foreign" | sed 's/^/  /' >&2
          echo "regenerate the lockfile against that registry before this dependency can be bumped" >&2
          exit 1
        fi
        set -- "$@" "$lock"
      else
        # PNPM GETS THE SPECIFIER WRITTEN FOR IT, then only re-locks. The manifest is edited here,
        # in the section that already holds the entry, to exactly `<prefix><to>`, and
        # `pnpm install --lockfile-only` resolves the lock against it. Not `pnpm add`: it decides
        # the prefix from its own save-exact/save-prefix configuration rather than from what the
        # manifest said, and at a workspace root it refuses without `-w`. `--lockfile-only`
        # writes pnpm-lock.yaml and never node_modules, `--ignore-scripts` keeps every lifecycle
        # script out of it, and `--no-frozen-lockfile` because pnpm freezes the lock by default
        # wherever CI is set - which is the one thing this run is here to change. A `^`/`~` range
        # locks at its highest match, as any fresh install of that range would.
        BUMP_MANIFEST="$manifest" BUMP_NAME="$name" BUMP_SPEC="$prefix$to" node -e '
          const fs = require("fs");
          const file = process.env.BUMP_MANIFEST;
          const text = fs.readFileSync(file, "utf8");
          const m = JSON.parse(text);
          const section = ["dependencies", "devDependencies", "optionalDependencies"]
            .find((s) => typeof (m[s] || {})[process.env.BUMP_NAME] === "string");
          m[section][process.env.BUMP_NAME] = process.env.BUMP_SPEC;
          const indent = (text.match(/^[{[]\r?\n([ \t]+)/) || [null, "  "])[1];
          fs.writeFileSync(file, JSON.stringify(m, null, indent) + (text.endsWith("\n") ? "\n" : ""));'
        # The same two registries: pnpm 10 reads npm_config_*, newer ones pnpm_config_*, and a
        # scope's registry only a flag gives both (qits-5494). A repository on pnpm 12 lists @qits/*
        # in minimumReleaseAgeExclude, as a bump takes a release of minutes ago.
        ( cd "$dir" \
          && env npm_config_registry="$npm_read_proxy" pnpm_config_registry="$npm_read_proxy" \
                 pnpm "--config.@qits:registry=$npm_read_registry" \
                   install --lockfile-only --ignore-scripts --no-frozen-lockfile )
        # The same refusal as npm's, over what a v9 lock records of an origin: usually nothing,
        # since a package from the configured registry carries only its integrity, and a
        # `tarball:` for anything fetched from somewhere else. The platform's registry only: pnpm
        # replaces no host, so it would fetch from the sources' registry itself.
        foreign=$(grep -o 'tarball: *[^,} ]*' "$pnpm_lock" \
          | sed -e 's/^tarball: *//' -e "s/^['\"]//" -e "s/['\"]$//" \
          | awk -v r="$registry_origin/" \
              'index($0, r) != 1' \
          | head -n 5)
        if [ -n "$foreign" ]; then
          echo "$pnpm_lock resolves packages outside $registry_origin, for example:" >&2
          printf '%s\n' "$foreign" | sed 's/^/  /' >&2
          echo "regenerate the lockfile against that registry before this dependency can be bumped" >&2
          exit 1
        fi
        set -- "$@" "$pnpm_lock"
      fi
      ;;
    docker)
      case "$name" in ''|*[!@A-Za-z0-9._/-]*) echo "refusing an implausible image: $name" >&2; exit 1 ;; esac
      # qits-3378: only the platform's own images; the edit is anchored on this name.
      case "$name" in
        qits/?*) ;;
        *) echo "refusing to bump $name: only the platform's own images (qits/...) are bumped" >&2; exit 1 ;;
      esac
      case "$location" in
        arg:*)
          # The argument's name reaches an awk -v AND is interpolated into that program's
          # own regex, so it is held to what docker allows a build argument to be called.
          argument=${location#arg:}
          case "$argument" in
            ''|[0-9]*|*[!0-9A-Za-z_]*)
              echo "refusing an implausible build argument: $argument" >&2
              exit 1
              ;;
          esac
          awk -v arg="$argument" -v img="$name" -v to="$to" \
              -f "$work"/bump-arg.awk "$manifest" > "$work"/bump-edited
          ;;
        *)
          awk -v img="$name" -v to="$to" -f "$work"/bump-from.awk "$manifest" > "$work"/bump-edited
          ;;
      esac
      mv "$work"/bump-edited "$manifest"
      ;;
    go)
      # AN INTERNAL GO MODULE, MOVED BY GO ITSELF (qits-3116): `go get <module>@<version>` then
      # `go mod tidy`, so go.mod and go.sum are written by the tool that reads them, with go.sum's
      # hashes taken from what GOPROXY serves. Every step is told GOPROXY (the registry, then the
      # mirror) and GONOSUMDB (the platform's own prefix), this one included, and no token: it
      # reads the two the way the dependency phase does.
      if ! command -v go > /dev/null 2>&1; then
        echo "go is not on PATH: the ci-slot image has no Go toolchain yet (qits-3103)" >&2
        exit 1
      fi
      : "${GOPROXY:?this step was told no GOPROXY, so no Go module can be fetched}"
      case "$QITS_DOMAIN" in
        ''|*[!0-9A-Za-z.-]*) echo "refusing an implausible platform domain: $QITS_DOMAIN" >&2; exit 1 ;;
      esac
      # ONLY THE PLATFORM'S OWN MODULES (owner ruling, epic qits-3101): their paths start with
      # QITS_GO_MODULE_PREFIX, or `qits.<QITS_DOMAIN>` where the step is told none. A third-party
      # module is never bumped. The path is also held to Go's own module path rules: no empty,
      # `.` or `..` element, none starting or ending with a dot.
      internal="${QITS_GO_MODULE_PREFIX:-qits.$QITS_DOMAIN}"
      case "$name" in "$internal"/?*) ;; *) echo "refusing to bump $name: only the platform's own Go modules ($internal/...) are bumped" >&2; exit 1 ;; esac
      case "$name" in */|*.|*//*|*/.*|*./*|*[!0-9A-Za-z._~/-]*) echo "refusing an implausible Go module path: $name" >&2; exit 1 ;; esac
      case "$manifest" in
        go.mod|*/go.mod) ;;
        *) echo "refusing a Go bump whose manifest is not a go.mod: $manifest" >&2; exit 1 ;;
      esac
      # THE VERSION, AS GO SPELLS IT. Maintenance names a module's version as GOPROXY lists it,
      # `v0.<YYYYMMDD>.<time>`; a release calver `<YYYY>.<MDD>.<time>` (2026.1204.81632) is
      # turned into that spelling (v0.20261204.81632). Month and day are padded INSIDE the date
      # number; the time stays unpadded, since semver forbids a leading zero.
      case "$to" in
        v0.*)
          version=$to
          ;;
        [0-9][0-9][0-9][0-9].*.*)
          year=${to%%.*}
          rest=${to#*.}
          monthday=${rest%%.*}
          time=${rest#*.}
          case "$monthday" in
            [0-9]|[0-9][0-9]|[0-9][0-9][0-9]|[0-9][0-9][0-9][0-9]) ;;
            *) echo "refusing an implausible release version: $to" >&2; exit 1 ;;
          esac
          case "$time" in ''|*[!0-9]*) echo "refusing an implausible release version: $to" >&2; exit 1 ;; esac
          # Leading zeros go before any arithmetic, which would read them as octal.
          monthday=$(printf '%s' "$monthday" | sed 's/^0*//')
          time=$(printf '%s' "$time" | sed 's/^0*//')
          version=$(printf 'v0.%s%02d%02d.%s' "$year" "$((${monthday:-0} / 100))" \
            "$((${monthday:-0} % 100))" "${time:-0}")
          ;;
        *)
          echo "refusing a Go version that is neither v0.<YYYYMMDD>.<time> nor a release calver: $to" >&2
          exit 1
          ;;
      esac
      # Whichever way it came, the result is checked as the one shape a platform release has.
      rest=${version#v0.}
      date=${rest%%.*}
      time=${rest#*.}
      month=${date#????}
      month=${month%??}
      day=${date#??????}
      case "$date" in [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]) ;; *) date= ;; esac
      case "$month" in 0[1-9]|1[0-2]) ;; *) date= ;; esac
      case "$day" in 0[1-9]|[12][0-9]|3[01]) ;; *) date= ;; esac
      case "$time" in 0|[1-9]|[1-9]*[0-9]) case "$time" in *[!0-9]*) date= ;; esac ;; *) date= ;; esac
      if [ -z "$date" ]; then
        echo "refusing an implausible Go version for $name: $version (from $to)" >&2
        exit 1
      fi
      dir=$(dirname "$manifest")
      sum="$dir/go.sum"
      [ "$dir" != . ] || sum=go.sum
      if [ -f "$dir/vendor/modules.txt" ]; then
        echo "refusing to bump $name: $dir vendors its modules, and a bump does not rewrite vendor/" >&2
        exit 1
      fi
      # The module must already be required: a bump moves a pin, it never adds one. Read by go.
      if ! required=$(cd "$dir" && GOWORK=off GOTOOLCHAIN=local go mod edit -json | jq -r --arg m "$name" \
          '[.Require[]? | select(.Path == $m)] | length'); then
        echo "could not read $manifest" >&2
        exit 1
      fi
      if [ "$required" != 1 ]; then
        echo "$manifest requires no module $name" >&2
        exit 1
      fi
      # GOWORK=off: this module's go.mod alone decides, never a go.work beside it. GOTOOLCHAIN=local:
      # a go.mod asking for a newer Go fails rather than downloading one.
      # A TRANSIENT REGISTRY FAILURE IS TRIED AGAIN (qits-3757): go itself never retries a GOPROXY
      # read, and the registry stalls now and then before its handler. Three attempts in all,
      # waiting 2 s then 5 s, and only when go's error names a timeout, a failed connection or a
      # 5xx; a 404/410 (no such version) or any other failure fails at once, as before.
      attempt=1
      while :; do
        rc=0
        ( cd "$dir" \
          && GOWORK=off GOTOOLCHAIN=local go get "$name@$version" \
          && GOWORK=off GOTOOLCHAIN=local go mod tidy ) 2> "$work"/bump-go.err || rc=$?
        cat "$work"/bump-go.err >&2
        [ "$rc" -ne 0 ] || break
        if [ "$attempt" -ge 3 ] || ! grep -Eqi 'timeout|timed out|connection refused|connection reset|unexpected EOF|: 5[0-9][0-9] [A-Za-z]' "$work"/bump-go.err; then
          exit "$rc"
        fi
        case "$attempt" in 1) wait_s=2 ;; *) wait_s=5 ;; esac
        echo "retrying go get $name@$version (attempt $attempt of 3 failed transiently; waiting ${wait_s}s)" >&2
        sleep "$wait_s"
        attempt=$((attempt + 1))
      done
      written=$(cd "$dir" && GOWORK=off GOTOOLCHAIN=local go mod edit -json | jq -r --arg m "$name" \
        '[.Require[]? | select(.Path == $m) | .Version] | join(" ")')
      if [ "$written" != "$version" ]; then
        echo "$manifest requires $name at '$written' after the bump, expected $version" >&2
        exit 1
      fi
      # go.sum is committed with go.mod or the bump is broken: a build reads both. The postlude
      # stages `commitPaths` and nothing else, so a go.sum outside them is refused here.
      if [ -f "$sum" ]; then
        commit_files
        if ! grep -qxF "$sum" "$work"/bump-commit-files.txt; then
          echo "refusing to bump $name: $sum changes with $manifest but is not among the payload's commitPaths" >&2
          exit 1
        fi
        set -- "$@" "$sum"
      fi
      line="- go $name $from -> $version ($manifest)"
      said="bumped $name to $version in $manifest"
      ;;
    *)
      echo "unknown ecosystem: $ecosystem" >&2
      exit 1
      ;;
  esac
  echo "$line" >> "$work"/bump-body.txt
  printf '%s\t%s\n' "$ecosystem" "$name" >> "$work"/bump-applied.tsv
  echo "$said"
  set -- "$@" "$manifest"
done 3< "$work"/bump-changes.txt
rm -rf "$work"

# qits-release: put the finished app, its Dockerfile and its source maps where the image build and
# the publish step read them (qits-5522).
#
# The app is the one the fold's build made and tested, when all of this holds: qits-release says the
# release commit changes only the version in package.json (QITS_APP_FOLD names the fold then), this
# volume still has the build of that very commit, and no file of it holds the version it was built
# with. Otherwise it is built here, from the release commit. An image is never made without one.
app=.qits-app
kept=$QITS_RELEASE_ROOT/bundle
fold=${QITS_APP_FOLD:-}
rm -rf -- "$app" .qits-sourcemaps
mkdir -- "$app"
why=
if [ -z "$fold" ]; then
  why="the release commit changes more than its version"
elif [ ! -f "$kept/commit" ] || [ ! -d "$kept/dist" ]; then
  why="this volume holds no build of the fold"
elif [ "$(cat "$kept/commit")" != "$fold" ]; then
  why="the build kept here is of $(cat "$kept/commit"), not of the fold $fold"
else
  version=$(cat "$kept/version")
  if [ -n "$version" ] && [ "$version" != "$QITS_VERSION" ]; then
    found=0
    grep -rqF -e "$version" -- "$kept/dist" || found=$?
    [ "$found" -eq 1 ] || why="the app holds the version it was built with, $version"
  fi
fi
if [ -z "$why" ]; then
  echo "qits-release: the image gets the app built and tested at the fold $fold" >&2
  cp -al -- "$kept/dist" "$app/dist" 2>/dev/null || {
    rm -rf -- "$app/dist"
    cp -a -- "$kept/dist" "$app/dist"
  }
else
  echo "qits-release: building the app from the release commit: $why" >&2
  rm -rf -- dist
  if [ -f pnpm-lock.yaml ] && [ ! -f package-lock.json ]; then
    pnpm run build
  else
    npm run build
  fi
  if [ -L dist ] || [ ! -d dist ]; then
    echo "qits-release: the build left no dist/, so there is no app to make an image of" >&2
    exit 1
  fi
  mv -- dist "$app/dist"
fi
set -- "$app"/dist/*/server/server.mjs
if [ "$#" -ne 1 ] || [ ! -s "$1" ]; then
  echo "qits-release: the image runs dist/<name>/server/server.mjs, and the build must leave exactly one; it left:" >&2
  ls -d "$app"/dist/* "$app"/dist/*/server/server.mjs >&2 || true
  exit 1
fi
mv -- "${1%/server/server.mjs}" "$app/bundle"
rm -rf -- "$app/dist"
# The process runs as another user than the one who owns these files.
chmod -R u=rwX,go=rX "$app/bundle"

if [ -n "${QITS_APP_SOURCEMAPS:-}" ]; then
  # Published flat, by file name: an error report names a script by its basename alone.
  maps=$QITS_STEP_TMP/maps
  if [ -d "$app/bundle/browser" ]; then
    find "$app/bundle/browser" -type f -name '*.map' > "$maps"
  else
    : > "$maps"
  fi
  if [ ! -s "$maps" ]; then
    echo "qits-release: release.yml declares source maps, and the build wrote none under browser/; build hidden source maps" >&2
    exit 1
  fi
  twice=$(sed 's#.*/##' "$maps" | sort | uniq -d)
  if [ -n "$twice" ]; then
    echo "qits-release: two source maps share a name: $twice" >&2
    exit 1
  fi
  find "$app/bundle/browser" -type f -name '*.js' -exec grep -l '^//# sourceMappingURL=' {} + > "$maps.named" || true
  if [ -s "$maps.named" ]; then
    echo "qits-release: a browser script names its source map, so the maps are not hidden:" >&2
    cat "$maps.named" >&2
    exit 1
  fi
  mkdir -- .qits-sourcemaps
  while IFS= read -r map; do
    mv -- "$map" .qits-sourcemaps/
  done < "$maps"
fi
# None ships, declared or not: they hold the sources.
find "$app/bundle" -type f -name '*.map' -delete
printf '%s\n' '*' "!$app/bundle" > "$app/Dockerfile.dockerignore"

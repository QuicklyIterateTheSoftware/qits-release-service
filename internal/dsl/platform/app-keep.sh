# qits-release: keep the app this build made for the image of its release (qits-5522). The move to
# the release commit removes dist/, so a copy goes beside the worktree, with the commit it was built
# from: app-bundle.sh takes it for that commit alone. The copy is hard links, so it writes nothing.
keep=$QITS_RELEASE_ROOT/bundle
rm -rf -- "$keep" "$keep.new" # an older fold's
: "${QITS_CI_SHA:?this step was told no QITS_CI_SHA, so it cannot say what this build is of}"
if [ -L dist ] || [ ! -d dist ]; then
  echo "qits-release: the build left no dist/, so the release builds the app itself" >&2
  exit 0
fi
mkdir -- "$keep.new"
cp -al -- dist "$keep.new/dist" 2>/dev/null || {
  rm -rf -- "$keep.new/dist"
  cp -a -- dist "$keep.new/dist"
}
node -p 'require("./package.json").version || ""' > "$keep.new/version"
printf '%s\n' "$QITS_CI_SHA" > "$keep.new/commit"
mv -T -- "$keep.new" "$keep"
echo "qits-release: kept the app built from $QITS_CI_SHA for its release" >&2

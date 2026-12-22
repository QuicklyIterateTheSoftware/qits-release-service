
# --- A release in its fold's worktree (qits-4251). ---
# The checkout above moved the fold's directory in place to the release commit, which may be the
# fold itself: then it removed nothing. Whatever the fold's build left goes in either case, but the
# installed packages, so the release builds from a clean tree and never publishes a file stamped
# with the fold's version (qits_clean).
qits_drop_token
qits_clean "$rel" built qits_wt_git || exit
# The stage and publish steps run the tools image's binary, which lags this service and takes no
# worktree but rel/<version> (internal/publish, volumeOf): that name is a link to the fold's
# directory. They open it from the volume's root, so it leads nowhere outside the volume.
version=${QITS_VERSION:-}
case "$version" in
  '' | .* | *[!0-9.]*) qits_refuse "QITS_VERSION is not a release version" ;;
esac
qits_into "$volume" rel make || exit
rm -rf -- "./$version" || exit 1
ln -sT -- ../fold "./$version" || exit 1 # -T: never into a directory of that name
echo "qits-release: $wt is lent to the release $version; nothing the fold built is left but installed packages"

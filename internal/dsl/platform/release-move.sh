
# --- A release in its fold's worktree (qits-4251). ---
# The checkout above moved the fold's directory in place to the release commit, which may be the
# fold itself: then it removed nothing. Whatever the fold's build left goes in either case, but the
# installed packages, so the release builds from a clean tree and never publishes a file stamped
# with the fold's version. Installed packages are a node_modules in a directory git tracks: one
# inside build output is output. What tools keep in it (.cache, .vite) goes too.
qits_drop_token
# qits_clean_built TREE GIT...: removes from TREE all that GIT, a git command in it, does not track.
qits_clean_built() {
  local tree=$1 list f
  shift
  list=$(mktemp) || return 1
  # A directory with nothing tracked is one entry, whatever it holds; no submodule is entered.
  "$@" ls-files --others --directory -z > "$list" || return 1
  while IFS= read -r -d '' f; do
    f=${f%/}
    case "$f" in '' | . | .. | /* | ../*) continue ;; esac
    if [ "${f##*/}" = node_modules ] && [ -d "$tree/$f" ] && [ ! -L "$tree/$f" ]; then
      rm -rf -- "$tree/$f/.cache" "$tree/$f/.vite" "$tree/$f/.vite-temp" || return 1
    else
      rm -rf -- "$tree/$f" || return 1
    fi
  done < "$list"
  rm -f -- "$list"
}
qits_clean_built "$wt" qits_wt_git || exit 1
# The stage and publish steps run the tools image's binary, which lags this service and takes no
# worktree but rel/<version> (internal/publish, volumeOf): that name is a link to the fold's
# directory. They open it from the volume's root, so it leads nowhere outside the volume.
version=${QITS_VERSION:-}
case "$version" in
  '' | .* | *[!0-9.]*) qits_refuse "QITS_VERSION is not a release version" ;;
esac
[ ! -L "$volume/rel" ] || qits_refuse "$volume/rel is a link; the release's name is not made through it"
mkdir -p -- "$volume/rel" || exit 1
rm -rf -- "$volume/rel/$version"
ln -s -- ../fold "$volume/rel/$version"
echo "qits-release: $wt is lent to the release $version; nothing the fold built is left but installed packages"

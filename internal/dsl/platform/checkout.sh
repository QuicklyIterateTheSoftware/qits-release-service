# qits-release: the worktree $QITS_WORKTREE at $QITS_CI_SHA of $QITS_CI_BRANCH. The volume holds
# one object store; every worktree shares it, so a moved source fetches only the new objects.
# Nothing is cleaned: build output and installed packages stay for the next build.
: "${QITS_CI_REPOSITORY_URL:?this step was told no QITS_CI_REPOSITORY_URL}"
: "${QITS_CI_BRANCH:?this step was told no QITS_CI_BRANCH}"
: "${QITS_CI_SHA:?this step was told no QITS_CI_SHA}"
git_dir=/workspace/git
if [ ! -d "$git_dir/objects" ]; then
  git init --quiet --bare "$git_dir"
fi
git -C "$git_dir" fetch --quiet --no-tags "$QITS_CI_REPOSITORY_URL" \
  "+refs/heads/$QITS_CI_BRANCH:refs/qits/sources/$QITS_CI_BRANCH"
if [ -e "$QITS_WORKTREE/.git" ]; then
  git -C "$QITS_WORKTREE" checkout --quiet --force --detach "$QITS_CI_SHA"
else
  git -C "$git_dir" worktree add --quiet --detach "$QITS_WORKTREE" "$QITS_CI_SHA"
fi
echo "qits-release: $QITS_WORKTREE is at $QITS_CI_SHA ($QITS_CI_BRANCH)"

# qits-release: the fold's worktree at the release tag. The tag is the fold plus the version
# commit, so everything the build left in the worktree stays useful.
: "${QITS_VERSION:?the release carried no version}"
: "${QITS_CI_REPOSITORY_URL:?this step was told no QITS_CI_REPOSITORY_URL}"
git fetch --quiet "$QITS_CI_REPOSITORY_URL" "refs/tags/$QITS_VERSION:refs/tags/$QITS_VERSION"
git checkout --quiet --force --detach "$QITS_VERSION"
echo "qits-release: $QITS_WORKTREE is at the tag $QITS_VERSION"

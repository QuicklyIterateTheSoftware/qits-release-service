# qits-release: the pinned qits CLI, fetched once onto the volume. A step that declares
# qits-cli: true finds it on PATH, also as qits-publish.
: "${QITS_ARTIFACTS_CLI_PACKAGE:?a step needs the qits CLI, and no qits CLI package is configured}"
: "${QITS_ARTIFACTS_CLI_VERSION:?a step needs the qits CLI, and no qits CLI version is pinned}"
case "$QITS_ARTIFACTS_CLI_VERSION" in
  .* | *[!A-Za-z0-9._-]*)
    echo "qits-release: the qits CLI version '$QITS_ARTIFACTS_CLI_VERSION' is not a version" >&2
    exit 1 ;;
esac
dir=/workspace/tools/qits/$QITS_ARTIFACTS_CLI_VERSION
if [ -x "$dir/qits" ]; then
  ln -sf qits "$dir/qits-publish"
  echo "qits-release: the qits CLI $QITS_ARTIFACTS_CLI_VERSION is on the volume"
  exit 0
fi
mkdir -p "$dir"
part=$(mktemp "$dir/qits.part.XXXXXX")
url="https://registry.qits.$QITS_DOMAIN/artifacts/daemons/$QITS_ARTIFACTS_CLI_PACKAGE/$QITS_ARTIFACTS_CLI_VERSION"
attempt=1
while :; do
  if curl -fsSL --connect-timeout 10 --speed-limit 10240 --speed-time 30 \
    ${QITS_TOKEN:+-H} ${QITS_TOKEN:+"Authorization: Bearer $QITS_TOKEN"} -o "$part" "$url"; then
    break
  fi
  if [ "$attempt" -ge 5 ]; then
    rm -f "$part"
    echo "qits-release: could not fetch $QITS_ARTIFACTS_CLI_PACKAGE $QITS_ARTIFACTS_CLI_VERSION" >&2
    exit 1
  fi
  echo "qits-release: could not fetch the qits CLI (attempt $attempt), retrying" >&2
  attempt=$((attempt + 1))
  sleep 3
done
chmod 755 "$part"
mv -f "$part" "$dir/qits"
ln -sf qits "$dir/qits-publish"
echo "qits-release: fetched $QITS_ARTIFACTS_CLI_PACKAGE $QITS_ARTIFACTS_CLI_VERSION"

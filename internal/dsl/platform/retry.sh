# qits_retry runs a network command again after a transient failure: a 5xx,
# a 429, a refused or cut connection, a timeout, a name that did not resolve.
# It waits 3, 6, 12, 24, 30 and 30 s (QITS_RETRY_DELAYS), so a githost or
# registry redeploy of up to about two minutes does not fail the step. Any
# other failure (a 401, a 404, a bad object) fails at once. The command's
# stderr is kept and shown after each try.
qits_retry() {
  _qits_err=$(mktemp /tmp/qits-retry.XXXXXX) || return 1
  for _qits_wait in ${QITS_RETRY_DELAYS-3 6 12 24 30 30} last; do
    _qits_status=0
    "$@" 2> "$_qits_err" || _qits_status=$?
    cat "$_qits_err" >&2
    if [ "$_qits_status" = 0 ]; then
      rm -f -- "$_qits_err"
      return 0
    fi
    if [ "$_qits_wait" = last ] || ! grep -Eqi 'returned error: (5[0-9][0-9]|429|408)|(^|[^0-9])(502|503|504)([^0-9]|$)|service unavailable|bad gateway|gateway time-?out|could not resolve host|failed to connect|connection (refused|reset|timed out)|operation timed out|early eof|rpc failed|empty reply|remote end hung up|unexpected disconnect|ssl_error_syscall|curl: \((6|7|28|35|52|55|56)\)' "$_qits_err"; then
      rm -f -- "$_qits_err"
      return "$_qits_status"
    fi
    echo "qits-release: a transient network error; trying again in ${_qits_wait}s" >&2
    sleep "$_qits_wait"
  done
}
# qits_node_registry prints the node mirror's address of registry.qits.<domain>, with no slash at
# the end, when the runner routes this step's artifacts through it (qits-3986): the runner's
# QITS_MAVEN_REPOSITORY_URL is then http://<gateway>:47380/artifacts/registry/artifacts/maven/maven,
# and the mirror adds the node's own bearer to every read. It prints nothing when the step reads
# from the platform.
qits_node_registry() {
  case "${QITS_MAVEN_REPOSITORY_URL:-}" in
    http://*/artifacts/registry/artifacts/maven/maven) printf '%s\n' "${QITS_MAVEN_REPOSITORY_URL%/artifacts/maven/maven}" ;;
  esac
}

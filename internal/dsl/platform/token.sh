# The step's token (qits-3510). A runner that hands secrets as files writes it to a 0400 file
# on a tmpfs and exports only QITS_TOKEN_FILE (and QITS_TOKEN_SUBJECT_FILE), so the token is in
# no process's environment; an older runner exports QITS_TOKEN itself, which is read then. The
# token never goes on a command line: printf is the shell's own, and curl reads its header from
# a file (qits_bearer_header).
qits_token() {
  if [ -n "${QITS_TOKEN_FILE:-}" ]; then
    cat -- "$QITS_TOKEN_FILE" 2> /dev/null || true
  else
    printf '%s' "${QITS_TOKEN:-}"
  fi
}
qits_token_subject() {
  if [ -n "${QITS_TOKEN_SUBJECT_FILE:-}" ]; then
    cat -- "$QITS_TOKEN_SUBJECT_FILE" 2> /dev/null || true
  else
    printf '%s' "${QITS_TOKEN_SUBJECT:-}"
  fi
}
# Whether the step was given a token.
qits_has_token() {
  [ -n "$(qits_token)" ]
}
# qits_bearer_header FILE writes the step's bearer as a header line for curl -H @FILE, 0600.
qits_bearer_header() {
  (
    umask 077
    printf 'Authorization: Bearer %s\n' "$(qits_token)" > "$1"
  )
}
# The token out of reach of what the step runs next: its files removed, its variables unset.
qits_drop_token() {
  [ -z "${QITS_TOKEN_FILE:-}" ] || rm -f -- "$QITS_TOKEN_FILE"
  [ -z "${QITS_TOKEN_SUBJECT_FILE:-}" ] || rm -f -- "$QITS_TOKEN_SUBJECT_FILE"
  unset QITS_TOKEN QITS_TOKEN_SUBJECT QITS_TOKEN_FILE QITS_TOKEN_SUBJECT_FILE
}

if [ ! -f tapes/prepare.sh ]; then
  echo "this repository has no tapes (no tapes/prepare.sh) - there is nothing to play"
  exit 0
fi
if ! command -v vhs > /dev/null 2>&1; then
  echo "cli-tapes: vhs is not on PATH in this step's container, so no tape can be played (it needs vhs, ttyd, ffmpeg and a chromium)" >&2
  exit 1
fi
# A step container is no place for chromium's user-namespace sandbox.
export VHS_NO_SANDBOX="${VHS_NO_SANDBOX:-true}"

# When the preceding platform IMAGE_BUILD step exported the tapes-kit into the
# worktree (qits-3750), point tapes/prepare.sh at it so it needs no buildctl.
if [ -d .qits-tapes-kit ]; then
  export QITS_TAPES_KIT="$PWD/.qits-tapes-kit"
fi

# The repository's hook, SOURCED: what it exports (PATH, QITS_URL_*) reaches every tape.
. ./tapes/prepare.sh

# When .baselines/ is present (the norm for CLI tape GIFs), clear any stale
# gitignored recordings left on the standing worktree by an earlier run, and
# track GIFs via .baselines/tapes/recordings/<name>.gif.ref. The platform
# publish step uploads newly rendered GIFs to ci-baselines before committing
# their .ref files.
if [ -d .baselines ]; then
  rm -rf tapes/recordings
fi
mkdir -p tapes/golden tapes/recordings
tapes_dir=$(mktemp -d "${TMPDIR:-/tmp}/qits-tapes.XXXXXX")

# A copy of tape $1 whose one Output is $2, written to $3.
retarget() {
  printf 'Output %s\n' "$2" > "$3"
  grep -Ev '^[[:space:]]*Output([[:space:]]|$)' "$1" >> "$3" || true
}

played=0
for tape in tapes/*.tape; do
  [ -f "$tape" ] || continue
  name=$(basename "$tape" .tape)
  case "$name" in
    ''|*[!A-Za-z0-9._-]*)
      echo "cli-tapes: refusing the tape $tape - a tape is named [A-Za-z0-9._-]+.tape" >&2
      exit 1 ;;
  esac
  golden="tapes/golden/$name.txt"
  gif="tapes/recordings/$name.gif"

  retarget "$tape" "$golden" "$tapes_dir/$name.text.tape"
  echo "cli-tapes: playing $tape into $golden"
  if ! vhs "$tapes_dir/$name.text.tape"; then
    echo "cli-tapes: vhs failed playing $tape into $golden" >&2
    exit 1
  fi

  if [ -d .baselines ]; then
    ref=".baselines/$gif.ref"
    if [ -n "$(git status --porcelain --untracked-files=all -- "$golden")" ] || [ ! -f "$ref" ]; then
      retarget "$tape" "$gif" "$tapes_dir/$name.gif.tape"
      echo "cli-tapes: $golden changed or $ref is missing - playing $tape into $gif"
      if ! vhs "$tapes_dir/$name.gif.tape"; then
        echo "cli-tapes: vhs failed playing $tape into $gif" >&2
        exit 1
      fi
      # In an automation worktree (*/auto/*), leave .ref creation to the
      # tokenized automation-publish step so a .ref is never committed unless
      # the GIF has been uploaded to ci-baselines. Outside */auto/* (QA's
      # check-outputs step), write the expected .ref so staleness is caught.
      case "${QITS_WORKTREE:-}" in
        */auto/*) ;;
        *)
          mkdir -p "$(dirname "$ref")"
          sha=$(sha256sum "$gif" | awk '{print $1}')
          size=$(wc -c < "$gif" | tr -d ' ')
          printf 'sha256:%s %s\n' "$sha" "$size" > "$ref"
          ;;
      esac
    else
      echo "cli-tapes: $golden unchanged and $ref present - no GIF render"
    fi
  else
    if [ -n "$(git status --porcelain --untracked-files=all -- "$golden")" ] || [ ! -f "$gif" ]; then
      retarget "$tape" "$gif" "$tapes_dir/$name.gif.tape"
      echo "cli-tapes: $golden changed or $gif is missing - playing $tape into $gif"
      if ! vhs "$tapes_dir/$name.gif.tape"; then
        echo "cli-tapes: vhs failed playing $tape into $gif" >&2
        exit 1
      fi
    else
      echo "cli-tapes: $golden unchanged and $gif present - no GIF render"
    fi
  fi
  played=$((played + 1))
done

# Goldens, GIFs and baseline refs whose tape is gone. The postlude stages the deletions with the rest.
for output in tapes/golden/*.txt tapes/recordings/*.gif .baselines/tapes/recordings/*.gif.ref; do
  [ -f "$output" ] || continue
  name=$(basename "$output")
  name=${name%.ref}
  name=${name%.*}
  if [ ! -f "tapes/$name.tape" ]; then
    echo "cli-tapes: deleting $output - no tapes/$name.tape any more"
    rm -f "$output"
  fi
done

rm -rf "$tapes_dir" .qits-tapes-kit
echo "cli-tapes: played $played tape(s)"

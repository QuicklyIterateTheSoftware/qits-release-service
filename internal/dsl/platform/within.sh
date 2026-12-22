# How the platform's checkout steps write and delete in a worktree (qits-4252). A process that a
# build left may still change the worktree meanwhile, so nothing here looks at a path and then uses
# it: each step stands in the directory it works on (qits_into) and names only what is in it.

# qits_clean TREE built|moved GIT... removes from TREE, a directory of the volume, what GIT, a git
# command that works in it, does not track; no submodule is entered. "moved" leaves every
# node_modules, wherever it is. "built" leaves only the installed packages: a node_modules in a
# directory git tracks, without what tools keep in it. git only lists: it deletes by path. It
# starts and ends in TREE.
qits_clean() {
  qits_rm_tree=$1 qits_rm_how=$2
  shift 2
  qits_rm_list=$(mktemp) || return 1
  # A path of its own on each line: a directory that goes whole is one, and git quotes one that
  # holds a newline, another control character, a quote or a backslash.
  if [ "$qits_rm_how" = built ]; then
    "$@" -c core.quotePath=false ls-files --others --directory > "$qits_rm_list" || return 1
  else
    (
      export LC_ALL=C
      "$@" -c core.quotePath=false clean --dry-run -ffdx -e node_modules
    ) > "$qits_rm_list.git" || return 1
    LC_ALL=C sed -n 's/^Would remove //p' "$qits_rm_list.git" > "$qits_rm_list" || return 1
  fi
  qits_rm_at=
  set --
  while IFS= read -r qits_rm; do
    case "$qits_rm" in
      \"*\")
        qits_rm=${qits_rm#\"}
        qits_rm=$(printf '%s' "${qits_rm%\"}" | LC_ALL=C sed 's/%/%%/g; s/\\\\/\\134/g; s/\\"/\\042/g')
        # shellcheck disable=SC2059 # git's escapes are printf's
        qits_rm=$(printf -- "${qits_rm}x")
        qits_rm=${qits_rm%x} ;;
    esac
    qits_rm=${qits_rm%/}
    case "/$qits_rm/" in // | */./* | */../* | *//*) continue ;; esac
    case "$qits_rm" in
      */*) qits_rm_dir=${qits_rm%/*} ;;
      *) qits_rm_dir= ;;
    esac
    if [ "$qits_rm_dir" != "$qits_rm_at" ]; then
      [ "$#" -eq 0 ] || rm -rf -- "$@" || return 1
      set --
      [ -d "$QITS_RELEASE_ROOT/$qits_rm_tree/$qits_rm_dir" ] || continue # gone already
      qits_into "$QITS_RELEASE_ROOT" "$qits_rm_tree/$qits_rm_dir" || return
      qits_rm_at=$qits_rm_dir
    fi
    if [ "$qits_rm_how" = built ] && [ "${qits_rm##*/}" = node_modules ] && [ -d ./node_modules ] && [ ! -L ./node_modules ]; then
      (qits_into "$QITS_RELEASE_ROOT" "$qits_rm_tree/$qits_rm" && rm -rf -- ./.cache ./.vite ./.vite-temp) || return
      continue
    fi
    set -- "$@" "./${qits_rm##*/}"
    if [ "$#" -ge 200 ]; then
      rm -rf -- "$@" || return 1
      set --
    fi
  done < "$qits_rm_list"
  [ "$#" -eq 0 ] || rm -rf -- "$@" || return 1
  rm -f -- "$qits_rm_list" "$qits_rm_list.git"
  qits_into "$QITS_RELEASE_ROOT" "$qits_rm_tree"
}

# git writes many directories by their paths and looks at each only before. So the kernel holds it: qits_confined DIR... -- COMMAND runs COMMAND so that it writes, makes and removes nothing
# outside the directories DIR as they are when it starts (Landlock), whatever a path leads to by
# then. It may read everything. A DIR that cannot be opened stops it before COMMAND.
qits_confined() {
  PERL_BADLANG=0 perl -e '
    use strict;
    use Fcntl;
    use POSIX ();
    my @dirs;
    while (@ARGV) { my $dir = shift; last if $dir eq "--"; push @dirs, $dir }
    my %prctl = (x86_64 => 157, aarch64 => 167);
    my $prctl = $prctl{(POSIX::uname())[4]} or die "qits-release: no confinement on this machine\n";
    my $abi = syscall(444, 0, 0, 1);
    die "qits-release: no confinement by this kernel\n" if $abi < 2;
    # Every right to write, make, remove and move; from version 3 on, to truncate.
    my $all = 1 << 1;
    $all |= 1 << $_ for 4 .. ($abi >= 3 ? 14 : 13);
    my $file = $all & (1 << 1 | 1 << 14);
    my $attr = pack("Q", $all);
    my $rules = syscall(444, $attr, 8, 0);
    die "qits-release: no confinement: $!\n" if $rules < 0;
    my @open;
    for my $dir (@dirs, "/dev/null") {
      sysopen(my $fh, $dir, O_RDONLY) or die "qits-release: $dir: $!\n";
      push @open, $fh;
      my $rule = pack("Ql", $dir eq "/dev/null" ? $file : $all, fileno($fh));
      syscall(445, $rules, 1, $rule, 0) == 0 or die "qits-release: no confinement to $dir: $!\n";
    }
    syscall($prctl, 38, 1, 0, 0, 0) == 0 or die "qits-release: no confinement: $!\n";
    syscall(446, $rules, 0) == 0 or die "qits-release: no confinement: $!\n";
    exec { $ARGV[0] } @ARGV or die "qits-release: $ARGV[0]: $!\n";
  ' -- "$@"
}
# qits_confine_on finds out whether this node confines, and says so when it does not: git then runs
# as it is, from inside the worktree.
qits_confine_on() {
  qits_confine=
  if qits_confined -- true 2> /dev/null; then
    qits_confine=1
  else
    echo "qits-release: this node's kernel does not confine git to the worktree; git alone minds its paths" >&2
  fi
}
# qits_within DIR... -- COMMAND is qits_confined where the node can, and COMMAND alone elsewhere.
qits_within() {
  if [ -n "$qits_confine" ]; then
    qits_confined "$@"
  else
    while [ "$1" != -- ]; do shift; done
    shift
    "$@"
  fi
}

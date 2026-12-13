# Behavioral tests for package manager aliases in aliases.zsh
# -----------------------------------------------------------------------------

describe "AliasesTest"

typeset -g TEST_WORKSPACE_DIR=""
typeset -g STUB_BIN_DIR=""
typeset -g OLD_PATH=""

SetUp() {
  OLD_PATH="$PATH"
  TEST_WORKSPACE_DIR="$(mktemp -d "${${TMPDIR:-/tmp}%/}/aliases_test_XXXXXX")"
  STUB_BIN_DIR="$TEST_WORKSPACE_DIR/bin"
  mkdir -p "$STUB_BIN_DIR"
}

TearDown() {
  PATH="$OLD_PATH"
  rehash
  if [[ -n "$TEST_WORKSPACE_DIR" && -d "$TEST_WORKSPACE_DIR" ]]; then
    rm -rf "$TEST_WORKSPACE_DIR"
  fi
}

make_stub_bins() {
  local name
  for name in "$@"; do
    print -r -- "#!/bin/sh" > "$STUB_BIN_DIR/$name"
    chmod +x "$STUB_BIN_DIR/$name"
  done
}

test_package_manager_aliases_prefer_termux_pkg_without_sudo() {
  make_stub_bins pkg apt
  local result_file="$TEST_WORKSPACE_DIR/termux_aliases"

  # Termux PREFIX alone (SSH session where TERMUX_VERSION is stripped, isolated from OSTYPE).
  (
    PATH="$STUB_BIN_DIR"
    rehash
    unset TERMUX_VERSION
    OSTYPE="linux-gnu"
    PREFIX="/data/data/com.termux/files/usr"
    unalias y yy yu yi 2>/dev/null || true
    source "$CATSTAR_ROOT/src/share/zsh/catstar/aliases.zsh"
    print -r -- "y=${aliases[y]}|yy=${aliases[yy]}|yu=${aliases[yu]}|yi=${aliases[yi]}" > "$result_file"
  )
  assert_status 0
  expect_eq "$(<"$result_file")" "y=pkg|yy=pkg update|yu=pkg upgrade|yi=pkg show"

  # TERMUX_VERSION alone and OSTYPE=linux-android alone also select Termux pkg (even under shwordsplit).
  (
    setopt shwordsplit
    PATH="$STUB_BIN_DIR"
    rehash
    unset PREFIX
    OSTYPE="linux-gnu"
    TERMUX_VERSION="0.119.0"
    unalias y yy yu yi 2>/dev/null || true
    source "$CATSTAR_ROOT/src/share/zsh/catstar/aliases.zsh"
    print -r -- "y=${aliases[y]}|yy=${aliases[yy]}|yu=${aliases[yu]}|yi=${aliases[yi]}" > "$result_file"
  )
  assert_status 0
  expect_eq "$(<"$result_file")" "y=pkg|yy=pkg update|yu=pkg upgrade|yi=pkg show"

  (
    PATH="$STUB_BIN_DIR"
    rehash
    unset TERMUX_VERSION PREFIX
    OSTYPE="linux-android"
    unalias y yy yu yi 2>/dev/null || true
    source "$CATSTAR_ROOT/src/share/zsh/catstar/aliases.zsh"
    print -r -- "y=${aliases[y]}|yy=${aliases[yy]}|yu=${aliases[yu]}|yi=${aliases[yi]}" > "$result_file"
  )
  assert_status 0
  expect_eq "$(<"$result_file")" "y=pkg|yy=pkg update|yu=pkg upgrade|yi=pkg show"
}

test_package_manager_aliases_ignore_non_termux_pkg() {
  make_stub_bins pkg apt
  local result_file="$TEST_WORKSPACE_DIR/non_termux_aliases"

  (
    PATH="$STUB_BIN_DIR"
    rehash
    unset TERMUX_VERSION PREFIX
    OSTYPE="freebsd14.0"
    unalias y yy yu yi 2>/dev/null || true
    source "$CATSTAR_ROOT/src/share/zsh/catstar/aliases.zsh"
    print -r -- "y=${aliases[y]}|yy=${aliases[yy]}|yu=${aliases[yu]}|yi=${aliases[yi]}" > "$result_file"
  )
  assert_status 0
  expect_eq "$(<"$result_file")" "y=sudo apt|yy=sudo apt update|yu=sudo apt update && sudo apt upgrade|yi=apt show"

  # FreeBSD host with only pkg (no apt) must not bind Termux pkg aliases.
  rm -f "$STUB_BIN_DIR/apt"
  (
    PATH="$STUB_BIN_DIR"
    rehash
    unset TERMUX_VERSION PREFIX
    OSTYPE="freebsd14.0"
    unalias y yy yu yi 2>/dev/null || true
    source "$CATSTAR_ROOT/src/share/zsh/catstar/aliases.zsh"
    print -r -- "${+aliases[y]}:${+aliases[yy]}:${+aliases[yu]}:${+aliases[yi]}" > "$result_file"
  )
  assert_status 0
  expect_eq "$(<"$result_file")" "0:0:0:0"
}

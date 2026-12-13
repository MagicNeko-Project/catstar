# Behavioral tests for svc, the service manager front end
# -----------------------------------------------------------------------------

describe "SvcTest"

typeset -g TEST_WORKSPACE_DIR=""
typeset -g STUB_BIN_DIR=""
typeset -g CALL_LOG=""
typeset -g SUPERVISOR_CONFIG=""
typeset -g INCLUDE_DIR=""
typeset -g OLD_HOME=""
typeset -g OLD_PATH=""

SetUp() {
  OLD_PATH="$PATH"
  TEST_WORKSPACE_DIR="$(mktemp -d "${${TMPDIR:-/tmp}%/}/svc_test_XXXXXX")"
  STUB_BIN_DIR="$TEST_WORKSPACE_DIR/bin"
  CALL_LOG="$TEST_WORKSPACE_DIR/calls"
  mkdir -p "$STUB_BIN_DIR" "$TEST_WORKSPACE_DIR/home"

  # svc enable and disable manage links and down markers with the real ln, rm, and touch.
  ln -s "${commands[ln]}" "$STUB_BIN_DIR/ln"
  ln -s "${commands[rm]}" "$STUB_BIN_DIR/rm"
  ln -s "${commands[touch]}" "$STUB_BIN_DIR/touch"

  OLD_HOME="$HOME"
  export HOME="$TEST_WORKSPACE_DIR/home"
  export XDG_CONFIG_HOME="$TEST_WORKSPACE_DIR/config"
  SUPERVISOR_CONFIG="$XDG_CONFIG_HOME/supervisor/supervisord.conf"
  INCLUDE_DIR="$XDG_CONFIG_HOME/supervisor/conf.d"
  OSTYPE="linux-gnu"
  unset SVC_BACKEND SVDIR LOGDIR PREFIX TERMUX_VERSION \
    STUB_EXIT_STATUS STUB_STATUS_OUTPUT STUB_STATUS_EXIT STUB_PID_EXIT \
    STUB_REQUIRE_USER STUB_RECORD_SVDIR
}

TearDown() {
  PATH="$OLD_PATH"
  rehash
  export HOME="$OLD_HOME"
  if [[ -n "$TEST_WORKSPACE_DIR" && -d "$TEST_WORKSPACE_DIR" ]]; then
    chmod -R u+rwx "$TEST_WORKSPACE_DIR" 2>/dev/null
    rm -rf "$TEST_WORKSPACE_DIR"
  fi
}

# Restricts PATH to recording stand-ins for the given commands, so call this after any setup
# that needs other programs. sudo forwards via exec (clearing SVDIR/LOGDIR like env_reset) so
# privilege escalation exercises real status propagation and logs once via the invoked stub.
use_stub_commands() {
  PATH="$OLD_PATH"
  rehash
  rm -f "$STUB_BIN_DIR"/*(N.)
  local zsh_bin="${commands[zsh]}"
  local command_name
  for command_name in "$@"; do
    rm -f -- "$STUB_BIN_DIR/$command_name"
    if [[ $command_name == sudo ]]; then
      cat > "$STUB_BIN_DIR/sudo" <<EOF
#!$zsh_bin
export SVC_TEST_SUDO_PREFIX="sudo "
unset SVDIR LOGDIR
exec "\$@"
EOF
    else
      cat > "$STUB_BIN_DIR/$command_name" <<EOF
#!$zsh_bin
if [[ "\$1" == pid ]] && (( \$+STUB_PID_EXIT )); then
  exit \${STUB_PID_EXIT}
fi
if [[ "\$1" == status || ( "\$1" == -c && "\$3" == status ) ]] && (( \$+STUB_STATUS_OUTPUT )); then
  print -r -- "\$STUB_STATUS_OUTPUT"
  exit \${STUB_STATUS_EXIT:-0}
fi
if [[ "\$STUB_REQUIRE_USER" == 1 && -z "\$USER" ]]; then
  print -u2 -r -- "USER env missing"
  exit 99
fi
svdir_prefix=""
if [[ "\$STUB_RECORD_SVDIR" == 1 ]]; then
  svdir_prefix="[SVDIR=\${SVDIR-<unset>}] "
fi
print -r -- "\${svdir_prefix}\${SVC_TEST_SUDO_PREFIX}$command_name\${1:+ }\${(j: :)\${(q-)@}}" >> "$CALL_LOG"
exit \${STUB_EXIT_STATUS:-0}
EOF
    fi
    chmod +x "$STUB_BIN_DIR/$command_name"
  done
  PATH="$STUB_BIN_DIR"
  rehash
}

create_supervisor_user_config() {
  local target_config="${1:-$SUPERVISOR_CONFIG}"
  mkdir -p "${target_config:h}/conf.d"
  print -r -- "[include]
files = %(here)s/conf.d/*.conf" > "$target_config"
}

recorded_calls() {
  [[ -f "$CALL_LOG" ]] && print -r -- "$(<"$CALL_LOG")"
}

clear_recorded_calls() {
  : >| "$CALL_LOG"
}

# --- detection and help ---

test_detection_requires_booted_systemd_when_systemctl_exists() {
  create_supervisor_user_config
  use_stub_commands systemctl supervisorctl sudo

  svc status web 2>/dev/null

  if [[ -d /run/systemd/system ]]; then
    expect_eq "$(recorded_calls)" "systemctl status web"
  else
    expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG status web"
  fi
}

test_supervisor_requires_config_or_live_daemon_for_detection() {
  use_stub_commands supervisorctl
  local stderr_file="$TEST_WORKSPACE_DIR/stderr"

  export STUB_PID_EXIT=4
  svc status web 2>"$stderr_file"

  if [[ -S /run/supervisor.sock || -S /var/run/supervisor.sock ]]; then
    expect_status 0
    expect_eq "$(recorded_calls)" "supervisorctl status web"
  else
    expect_status 1
    expect_contains "$(<"$stderr_file")" "no supported service manager is running here"
    expect_eq "$(recorded_calls)" ""
  fi

  export STUB_PID_EXIT=0
  svc status web 2>/dev/null
  expect_status 0 "a reachable non-XDG supervisord (e.g. Homebrew) must be detected"
  expect_eq "$(recorded_calls)" "supervisorctl status web"
}

test_supervisor_falls_back_to_home_config_when_xdg_differs() {
  export XDG_CONFIG_HOME="$TEST_WORKSPACE_DIR/empty-xdg"
  local home_config="$HOME/.config/supervisor/supervisord.conf"
  create_supervisor_user_config "$home_config"
  use_stub_commands supervisorctl

  svc status web 2>/dev/null

  expect_eq "$(recorded_calls)" "supervisorctl -c $home_config status web"
}

test_reports_when_no_service_manager_is_running() {
  use_stub_commands
  local stderr_file="$TEST_WORKSPACE_DIR/stderr"

  svc status web 2>"$stderr_file"

  expect_status 1
  expect_contains "$(<"$stderr_file")" "no supported service manager is running here"
}

test_rejects_an_unknown_backend_override() {
  export SVC_BACKEND=launchd
  use_stub_commands systemctl supervisorctl
  local stderr_file="$TEST_WORKSPACE_DIR/stderr"

  svc status web 2>"$stderr_file"

  expect_status 1
  expect_contains "$(<"$stderr_file")" "unknown SVC_BACKEND 'launchd'"
  expect_eq "$(recorded_calls)" ""
}

test_help_names_the_service_manager_in_use() {
  create_supervisor_user_config
  use_stub_commands supervisorctl

  local help_output
  help_output="$(svc help)"

  expect_contains "$help_output" "Usage: svc"
  expect_contains "$help_output" "Service manager: supervisor"
  expect_eq "$(recorded_calls)" "" "single-word help must not run the service manager"
}

# --- systemd ---

test_systemd_lists_services_without_a_verb() {
  export SVC_BACKEND=systemd
  use_stub_commands systemctl sudo

  svc 2>/dev/null

  expect_eq "$(recorded_calls)" "systemctl list-units --type=service"
}

test_systemd_runs_read_only_queries_and_help_unprivileged() {
  export SVC_BACKEND=systemd
  use_stub_commands systemctl sudo

  svc status nginx 2>/dev/null
  svc list-timers --all 2>/dev/null
  svc --failed 2>/dev/null
  svc whoami 2>/dev/null
  svc help nginx 2>/dev/null
  svc restart --help 2>/dev/null
  svc -M worker status nginx 2>/dev/null
  svc --machine worker status nginx 2>/dev/null
  local stdout_leak
  stdout_leak="$(svc -a '-?' status nginx 2>/dev/null)"
  expect_eq "$stdout_leak" "" "repeated short options must not leak local variables to stdout"

  expect_eq "$(recorded_calls)" "systemctl status nginx
systemctl list-timers --all
systemctl --failed
systemctl whoami
systemctl help nginx
systemctl restart --help
systemctl -M worker status nginx
systemctl --machine worker status nginx
systemctl -a '-?' status nginx"
}

test_systemd_elevates_state_changes_even_with_leading_options() {
  export SVC_BACKEND=systemd
  use_stub_commands systemctl sudo

  svc restart nginx 2>/dev/null
  svc --now enable nginx 2>/dev/null
  svc -s HUP kill nginx 2>/dev/null
  svc -t service mask legacy-daemon 2>/dev/null
  svc -H status restart nginx 2>/dev/null
  svc --host status restart nginx 2>/dev/null

  local privilege_prefix="sudo "
  (( EUID == 0 )) && privilege_prefix=""
  expect_eq "$(recorded_calls)" "${privilege_prefix}systemctl restart nginx
${privilege_prefix}systemctl --now enable nginx
${privilege_prefix}systemctl -s HUP kill nginx
${privilege_prefix}systemctl -t service mask legacy-daemon
${privilege_prefix}systemctl -H status restart nginx
${privilege_prefix}systemctl --host status restart nginx"
}

test_systemd_user_scope_applies_before_double_dash_only() {
  export SVC_BACKEND=systemd
  use_stub_commands systemctl sudo

  svc --user restart app 2>/dev/null
  svc restart --user app 2>/dev/null
  svc show -- --user 2>/dev/null

  expect_eq "$(recorded_calls)" "systemctl --user restart app
systemctl --user restart app
systemctl show -- --user"
}

test_systemd_logs_preserve_options_and_wrap_unit_names() {
  export SVC_BACKEND=systemd
  use_stub_commands journalctl sudo

  svc logs nginx 2>/dev/null
  svc logs -f nginx -n 20 2>/dev/null
  svc logs nginx --follow 2>/dev/null
  svc logs -n 50 --since today nginx 2>/dev/null
  svc logs -fn 20 nginx 2>/dev/null
  svc logs -r nginx 2>/dev/null
  svc logs -b nginx 2>/dev/null
  svc logs -b -1 nginx 2>/dev/null
  svc logs nginx php-fpm 2>/dev/null
  svc logs -.mount 2>/dev/null
  svc logs -- -.mount 2>/dev/null
  svc logs nginx _PID=42 2>/dev/null
  svc logs 2>/dev/null
  svc --user logs -f app 2>/dev/null
  local logs_stdout
  logs_stdout="$(svc logs -f '-?' nginx 2>/dev/null)"
  expect_eq "$logs_stdout" "" "repeated short options must not leak local variables to stdout"

  expect_eq "$(recorded_calls)" "journalctl -e -u nginx
journalctl -f -u nginx -n 20
journalctl -u nginx --follow
journalctl -n 50 --since today -u nginx
journalctl -fn 20 -u nginx
journalctl -r -u nginx
journalctl -e -b -u nginx
journalctl -e -b -1 -u nginx
journalctl -e -u nginx -u php-fpm
journalctl -e -u -.mount
journalctl -e -u -.mount
journalctl -e -u nginx _PID=42
journalctl -e
journalctl --user -f -u app
journalctl -f '-?' -u nginx"
}

test_svc_propagates_native_exit_status_including_through_sudo() {
  export SVC_BACKEND=systemd STUB_EXIT_STATUS=3
  use_stub_commands systemctl sudo

  svc status nginx 2>/dev/null
  expect_status 3 "unprivileged calls must propagate the native exit status"

  svc restart nginx 2>/dev/null
  expect_status 3 "sudo-elevated calls must propagate the native exit status"
}

test_svc_prints_quoted_command_with_backslashes_intact() {
  export SVC_BACKEND=systemd
  use_stub_commands systemctl sudo
  local stderr_file="$TEST_WORKSPACE_DIR/stderr"

  svc status 'web app' 2>"$stderr_file"
  expect_eq "$(<"$stderr_file")" "+ systemctl status 'web app'"

  svc status 'dev-disk-by\x2duuid-1234.device' 2>"$stderr_file"
  expect_eq "$(<"$stderr_file")" "+ systemctl status 'dev-disk-by\\x2duuid-1234.device'"
}

test_svc_tty_trace_preserves_backslashes() {
  zmodload zsh/zpty || return 0
  local zsh_bin="${commands[zsh]}"
  export SVC_BACKEND=systemd
  use_stub_commands systemctl sudo

  local pty_script="$TEST_WORKSPACE_DIR/pty_trace.zsh"
  print -r -- "fpath=(${(j: :)${(@q)fpath}})
autoload -Uz svc
PATH=${(q)PATH}
SVC_BACKEND=systemd
svc status 'dev-disk-by\\x2duuid-1234.device' >/dev/null" > "$pty_script"

  zpty svc_trace_pty "$zsh_bin" -f "$pty_script"
  local pty_output="" line
  while zpty -r svc_trace_pty line; do
    pty_output+="$line"
  done
  zpty -d svc_trace_pty 2>/dev/null

  expect_contains "$pty_output" 'dev-disk-by\x2duuid-1234.device'
}

test_svc_preserves_caller_reply_and_exports_user_for_child() {
  create_supervisor_user_config
  use_stub_commands supervisorctl
  export STUB_REQUIRE_USER=1
  unset USER

  REPLY="caller_scalar"
  reply=(caller one)

  svc status web 2>/dev/null
  expect_status 0 "svc must export USER to child processes when unexported"
  expect_eq "$REPLY" "caller_scalar"
  expect_eq "${reply[*]}" "caller one"
  expect_eq "${+USER}" "0" "caller USER presence must not be altered"
}

# --- supervisor ---

test_supervisor_passes_verbs_through_with_the_user_config() {
  create_supervisor_user_config
  use_stub_commands supervisorctl

  svc 2>/dev/null
  svc restart web 2>/dev/null
  svc daemon-reload 2>/dev/null
  svc avail 2>/dev/null
  svc help status 2>/dev/null

  expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG status
supervisorctl -c $SUPERVISOR_CONFIG restart web
supervisorctl -c $SUPERVISOR_CONFIG update
supervisorctl -c $SUPERVISOR_CONFIG avail
supervisorctl -c $SUPERVISOR_CONFIG help status"
}

test_supervisor_logs_support_maintail_tail_and_byte_counts() {
  create_supervisor_user_config
  use_stub_commands supervisorctl

  svc logs web 2>/dev/null
  svc logs -f web stderr 2>/dev/null
  svc logs -100 web 2>/dev/null
  svc logs web -100 2>/dev/null
  svc logs -500 2>/dev/null
  svc logs -f 2>/dev/null

  expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG tail web
supervisorctl -c $SUPERVISOR_CONFIG tail -f web stderr
supervisorctl -c $SUPERVISOR_CONFIG tail -100 web
supervisorctl -c $SUPERVISOR_CONFIG tail -100 web
supervisorctl -c $SUPERVISOR_CONFIG maintail -500
supervisorctl -c $SUPERVISOR_CONFIG maintail -f"

  svc logs --invalid-flag web 2>/dev/null
  expect_status 1 "unsupported supervisor log flags must fail before calling supervisorctl"
}

test_supervisor_refuses_reload_and_user_scope() {
  create_supervisor_user_config
  use_stub_commands supervisorctl
  local stderr_file="$TEST_WORKSPACE_DIR/stderr"

  svc reload web 2>"$stderr_file"
  expect_status 1 "reload would restart every program, so svc must refuse it"
  expect_contains "$(<"$stderr_file")" "svc restart NAME"

  svc --user status 2>/dev/null
  expect_status 1 "supervisor has no user manager"

  expect_eq "$(recorded_calls)" "" "Refused requests must not reach supervisorctl"
}

test_supervisor_without_user_config_uses_default_config_search() {
  export SVC_BACKEND=supervisor
  use_stub_commands supervisorctl

  svc status web 2>/dev/null

  expect_eq "$(recorded_calls)" "supervisorctl status web"
}

test_supervisor_enable_links_and_supports_now_in_either_position() {
  create_supervisor_user_config
  local program_file="$TEST_WORKSPACE_DIR/supervisor.conf"
  print -r -- "[program:web-app]
command=/bin/true" > "$program_file"
  use_stub_commands supervisorctl

  svc enable "$program_file" 2>/dev/null
  expect_status 0
  svc enable --now "$program_file" 2>/dev/null
  expect_status 0 "Enabling an already enabled program must succeed and start with --now"
  svc --now enable "$program_file" 2>/dev/null
  expect_status 0

  local link_path="$INCLUDE_DIR/web-app.conf"
  expect_eq "${link_path:A}" "${program_file:A}"
  expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG update
supervisorctl -c $SUPERVISOR_CONFIG update
supervisorctl -c $SUPERVISOR_CONFIG start web-app
supervisorctl -c $SUPERVISOR_CONFIG update
supervisorctl -c $SUPERVISOR_CONFIG start web-app"
}

test_supervisor_enable_names_special_sections_bundles_and_symlinks() {
  zmodload -F zsh/stat b:zstat
  create_supervisor_user_config
  mkdir -p "$TEST_WORKSPACE_DIR/releases/v1"
  ln -s "$TEST_WORKSPACE_DIR/releases/v1" "$TEST_WORKSPACE_DIR/current"

  local fcgi_file="$TEST_WORKSPACE_DIR/current/app.conf"
  printf '[fcgi-program:api]' > "$fcgi_file"

  local group_file="$TEST_WORKSPACE_DIR/workers.conf"
  print -r -- "[group:workers]
programs=w1,w2" > "$group_file"

  local bundle_file="$TEST_WORKSPACE_DIR/suite.conf"
  print -r -- "[program:alpha]
[program:beta]" > "$bundle_file"

  use_stub_commands supervisorctl

  svc enable --now "$fcgi_file" "$group_file" "$bundle_file" 2>/dev/null
  expect_status 0

  local -a api_link_target
  zstat -A api_link_target -L +link "$INCLUDE_DIR/api.conf"
  expect_eq "${api_link_target[1]}" "$TEST_WORKSPACE_DIR/current/app.conf" "symlinks must keep lexical target via :a"
  [[ -L "$INCLUDE_DIR/workers.conf" && -L "$INCLUDE_DIR/suite.conf" ]]
  expect_status 0

  expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG update
supervisorctl -c $SUPERVISOR_CONFIG start api 'workers:*' alpha beta"
}

test_supervisor_enable_never_overwrites_and_fails_atomically() {
  create_supervisor_user_config
  print -r -- "hand-written" > "$INCLUDE_DIR/web-app.conf"
  local valid_file="$TEST_WORKSPACE_DIR/valid.conf"
  local conflict_file="$TEST_WORKSPACE_DIR/conflict.conf"
  print -r -- "[program:fresh-app]" > "$valid_file"
  print -r -- "[program:web-app]" > "$conflict_file"
  use_stub_commands supervisorctl

  svc enable "$valid_file" "$conflict_file" 2>/dev/null
  expect_status 1

  [[ ! -L "$INCLUDE_DIR/fresh-app.conf" ]]
  expect_status 0 "failing validation on a later argument must not leave partial links"
  expect_eq "$(<"$INCLUDE_DIR/web-app.conf")" "hand-written"
  expect_eq "$(recorded_calls)" ""
}

test_supervisor_disable_accepts_name_conf_or_file_and_fails_atomically() {
  create_supervisor_user_config
  local app_a="$TEST_WORKSPACE_DIR/a.conf"
  local app_b="$TEST_WORKSPACE_DIR/b.conf"
  local app_c="$TEST_WORKSPACE_DIR/c.conf"
  print -r -- "[program:app-a]" > "$app_a"
  print -r -- "[program:app-b]" > "$app_b"
  print -r -- "[program:app-c]" > "$app_c"
  print -r -- "[program:hand-written]" > "$INCLUDE_DIR/hand-written.conf"
  use_stub_commands supervisorctl
  svc enable "$app_a" "$app_b" "$app_c" 2>/dev/null
  clear_recorded_calls

  svc disable app-a hand-written 2>/dev/null
  expect_status 1 "partial disable with a regular file must fail before unlinking anything"
  [[ -L "$INCLUDE_DIR/app-a.conf" ]]
  expect_status 0
  expect_eq "$(recorded_calls)" ""

  svc disable app-a app-b.conf "$app_c" 2>/dev/null
  expect_status 0

  [[ ! -L "$INCLUDE_DIR/app-a.conf" && ! -L "$INCLUDE_DIR/app-b.conf" && ! -L "$INCLUDE_DIR/app-c.conf" ]]
  expect_status 0
  [[ -f "$INCLUDE_DIR/hand-written.conf" ]]
  expect_status 0
  expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG update"
}

# --- completion ---

_run_svc_completion_harness() {
  COMPLETED_CANDIDATES=()
  REPLY="sentinel_scalar"
  reply=(sentinel array)
  MATCH="sentinel_match"
  match=(sentinel_m)
  BASH_REMATCH=(sentinel_br)

  compadd() {
    local is_array=false
    while [[ $1 == -* ]]; do
      [[ $1 == -a ]] && is_array=true
      if [[ $1 == -- ]]; then
        shift
        break
      fi
      shift
    done
    if [[ $is_array == true ]]; then
      local arr_name=$1
      COMPLETED_CANDIDATES+=("${(@P)arr_name}")
    else
      COMPLETED_CANDIDATES+=("$@")
    fi
  }
  _wanted() {
    shift 3
    "$@"
  }
  _describe() {
    local arr_name=$argv[-1]
    local entry
    for entry in "${(@P)arr_name}"; do
      COMPLETED_CANDIDATES+=("${entry%%:*}")
    done
  }
  _signals() {
    COMPLETED_CANDIDATES+=(TERM HUP)
  }
  _files() {
    if [[ $1 == -/ ]]; then
      COMPLETED_CANDIDATES+=(__DIRS__)
    else
      COMPLETED_CANDIDATES+=(__FILES__)
    fi
  }

  local -a words=("$@")
  local -i CURRENT=${#words}
  _svc
}

test_completion_filters_supervisor_errors_and_follows_subcommand_grammar() {
  create_supervisor_user_config
  use_stub_commands supervisorctl

  local -a COMPLETED_CANDIDATES

  export STUB_STATUS_OUTPUT="unix:///var/run/supervisor.sock no such file"
  export STUB_STATUS_EXIT=4
  _run_svc_completion_harness svc restart ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "exit-4 connection error text must never complete"
  expect_eq "$REPLY" "sentinel_scalar"
  expect_eq "${reply[*]}" "sentinel array"

  export STUB_STATUS_OUTPUT="web   RUNNING   pid 101, uptime 0:01:00
worker   STOPPED   Not started"
  export STUB_STATUS_EXIT=3
  _run_svc_completion_harness svc restart ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "web worker"

  _run_svc_completion_harness svc logs web ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "stdout stderr"

  _run_svc_completion_harness svc logs -- ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "web worker"

  _run_svc_completion_harness svc --now enable -
  expect_eq "${COMPLETED_CANDIDATES[*]}" "__FILES__"

  _run_svc_completion_harness svc enable -- -
  expect_eq "${COMPLETED_CANDIDATES[*]}" "__FILES__"

  _run_svc_completion_harness svc --now restart ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""

  _run_svc_completion_harness svc logs --bad ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""

  _run_svc_completion_harness svc signal ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "TERM HUP"

  _run_svc_completion_harness svc daemon-reload ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""

  _run_svc_completion_harness svc --user ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""
}

# --- runit ---

create_runit_service() {
  local dir=$1 with_supervise=${2:-yes}
  mkdir -p "$dir"
  print -r -- "#!/bin/sh" > "$dir/run"
  chmod +x "$dir/run"
  if [[ $with_supervise == yes ]]; then
    mkdir -p "$dir/supervise"
    : > "$dir/supervise/ok"
    : > "$dir/supervise/status"
    : > "$dir/supervise/control"
  fi
}

host_has_active_runit() {
  local dir
  local -a supervised=()
  for dir in /run/runit/service /var/service /etc/service /service; do
    [[ -d $dir ]] || continue
    supervised=("$dir"/*/supervise(N-/Y1))
    (( ${#supervised} > 0 )) && return 0
    [[ -d /run/runit ]] && return 0
  done
  return 1
}

test_runit_detection_honors_svdir_prefix_and_precedence_over_supervisor() {
  create_supervisor_user_config
  local prefix_dir="$TEST_WORKSPACE_DIR/termux-prefix"
  local svdir="$TEST_WORKSPACE_DIR/services"
  mkdir -p "$prefix_dir/var/service" "$prefix_dir/bin" "$svdir"
  use_stub_commands sv supervisorctl

  # Without SVDIR, active supervise, or Termux markers, empty PREFIX/var/service and PREFIX=/ stay inactive.
  if ! host_has_active_runit; then
    export PREFIX=/
    svc status web 2>/dev/null
    expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG status web"
    clear_recorded_calls

    export PREFIX="$prefix_dir"
    svc status web 2>/dev/null
    expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG status web"
    clear_recorded_calls
  fi

  # Explicit nonexistent SVDIR must not activate runit.
  unset PREFIX
  export SVDIR="$TEST_WORKSPACE_DIR/missing"
  svc status web 2>/dev/null
  expect_eq "$(recorded_calls)" "supervisorctl -c $SUPERVISOR_CONFIG status web"
  clear_recorded_calls

  # Valid SVDIR (even with trailing slashes) activates runit ahead of supervisor.
  export SVDIR="$svdir///"
  svc status web 2>/dev/null
  expect_eq "$(recorded_calls)" "sv status web"
  clear_recorded_calls

  # Termux service-daemon marker activates runit even on an empty PREFIX/var/service.
  unset SVDIR
  export PREFIX="$prefix_dir/"
  print -r -- "#!/bin/sh" > "$prefix_dir/bin/service-daemon"
  PATH="$OLD_PATH" chmod +x "$prefix_dir/bin/service-daemon"
  svc status sshd 2>/dev/null
  expect_eq "$(recorded_calls)" "sv status sshd"
  clear_recorded_calls

  # Unset SVDIR with active supervise under PREFIX/var/service detects runit without markers.
  rm -f "$prefix_dir/bin/service-daemon"
  PATH="$OLD_PATH" create_runit_service "$prefix_dir/var/service/sshd"
  svc status sshd 2>/dev/null
  expect_eq "$(recorded_calls)" "sv status sshd"
  clear_recorded_calls

  local help_output
  help_output="$(svc help)"
  expect_contains "$help_output" "Service manager: runit"
  expect_contains "$help_output" "systemd, runit, supervisor"
}

test_runit_lists_services_exports_svdir_and_preserves_caller_env() {
  local prefix_dir="$TEST_WORKSPACE_DIR/termux"
  local svdir="$prefix_dir/var/service"
  local linked_src="$TEST_WORKSPACE_DIR/linked-src"
  local empty_sv="$TEST_WORKSPACE_DIR/empty-sv"
  mkdir -p "$empty_sv"
  create_runit_service "$svdir/alpha"
  create_runit_service "$linked_src"
  ln -s "$linked_src" "$svdir/beta"
  create_runit_service "$svdir/.hidden"
  : > "$svdir/README"
  export PREFIX="$prefix_dir"
  export STUB_RECORD_SVDIR=1
  use_stub_commands sv

  REPLY="caller_scalar"
  reply=(caller one)
  MATCH="caller_match"
  match=(caller_m)

  svc 2>/dev/null
  svc status 2>/dev/null
  svc -v 2>/dev/null
  svc -w 5 status 2>/dev/null

  expect_eq "$(recorded_calls)" "[SVDIR=$svdir] sv status alpha beta
[SVDIR=$svdir] sv status alpha beta
[SVDIR=$svdir] sv -v status alpha beta
[SVDIR=$svdir] sv -w 5 status alpha beta"
  expect_eq "${+SVDIR}" "0" "caller SVDIR presence must not be mutated"
  expect_eq "$REPLY" "caller_scalar"
  expect_eq "${reply[*]}" "caller one"
  expect_eq "$MATCH" "caller_match"
  expect_eq "${match[*]}" "caller_m"

  # Empty SVDIR succeeds with notice and does not invoke sv.
  clear_recorded_calls
  export SVDIR="$empty_sv"
  local stderr_file="$TEST_WORKSPACE_DIR/stderr"
  svc 2>"$stderr_file"
  expect_status 0
  expect_contains "$(<"$stderr_file")" "no services in $SVDIR"
  expect_eq "$(recorded_calls)" ""

  if (( EUID != 0 )); then
    PATH="$OLD_PATH" chmod 000 "$SVDIR"
    svc 2>"$stderr_file"
    expect_status 1 "unreadable SVDIR must fail instead of claiming empty"
    expect_contains "$(<"$stderr_file")" "permission denied"
    PATH="$OLD_PATH" chmod 755 "$SVDIR"
  fi
}

test_runit_passes_valid_verbs_and_blocks_first_char_collisions() {
  local svdir="$TEST_WORKSPACE_DIR/services"
  create_runit_service "$svdir/sshd"
  export SVDIR="$svdir"
  use_stub_commands sv

  svc start sshd 2>/dev/null
  svc stop sshd 2>/dev/null
  svc restart sshd 2>/dev/null
  svc reload sshd 2>/dev/null
  svc -v up sshd 2>/dev/null
  svc -w 15 restart sshd 2>/dev/null
  svc -w10 stop sshd 2>/dev/null
  svc u sshd 2>/dev/null
  svc -- status sshd 2>/dev/null

  expect_eq "$(recorded_calls)" "sv start sshd
sv stop sshd
sv restart sshd
sv reload sshd
sv -v up sshd
sv -w 15 restart sshd
sv -w10 stop sshd
sv u sshd
sv status sshd"
  clear_recorded_calls

  # daemon-reload is a safe no-op explaining runsvdir auto-watch; extra args fail.
  local stderr_file="$TEST_WORKSPACE_DIR/stderr"
  svc daemon-reload 2>"$stderr_file"
  expect_status 0
  expect_contains "$(<"$stderr_file")" "watches $svdir automatically"
  svc daemon-reload extra 2>/dev/null
  expect_status 1

  # First-char collisions, invalid options, zero-arg control verbs, and --user must never hit sv.
  local -a rejected_invocations=(
    "is-active sshd"
    "is-enabled sshd"
    "edit sshd"
    "cat sshd"
    "help sshd"
    "s sshd"
    "-w"
    "-w status sshd"
    "-wabc status sshd"
    "--bogus status sshd"
    "--now status sshd"
    "-v enable sshd"
    "-v daemon-reload"
    "restart"
    "--user status sshd"
  )
  local invocation
  for invocation in "${rejected_invocations[@]}"; do
    svc ${=invocation} 2>/dev/null
    expect_status 1 "rejected invocation must fail: svc $invocation"
  done
  expect_eq "$(recorded_calls)" "" "refused runit invocations must never reach sv"
}

test_runit_elevates_root_owned_dirs_and_qualifies_explicit_svdir_through_sudo() {
  local svdir="$TEST_WORKSPACE_DIR/sys-sv"
  create_runit_service "$svdir/sshd"

  # Without sudo installed, falls back cleanly to direct sv with exported SVDIR.
  export SVDIR="$svdir"
  export STUB_RECORD_SVDIR=1
  use_stub_commands sv
  svc restart sshd 2>/dev/null
  expect_eq "$(recorded_calls)" "[SVDIR=$svdir] sv restart sshd"
  clear_recorded_calls

  (( EUID == 0 )) && return 0

  PATH="$OLD_PATH" chmod 000 "$svdir/sshd/supervise"
  PATH="$OLD_PATH" chmod 555 "$svdir"

  # Relative SVDIR must be absolutized and bare args (including sshd/log) qualified across sudo env_reset.
  (
    cd "$TEST_WORKSPACE_DIR" || return 1
    export SVDIR="sys-sv"
    export STUB_RECORD_SVDIR=1
    use_stub_commands sv sudo
    svc status sshd sshd/log ./local-svc /abs/svc trailing/ 2>/dev/null
    svc -w 5 restart sshd 2>/dev/null
  )
  expect_eq "$(recorded_calls)" "[SVDIR=<unset>] sudo sv status $svdir/sshd $svdir/sshd/log ./local-svc /abs/svc trailing/
[SVDIR=<unset>] sudo sv -w 5 restart $svdir/sshd"
  clear_recorded_calls

  # Unwritable supervise/ok inside 0755 supervise (with readable status) must still elevate status.
  unset STUB_RECORD_SVDIR
  PATH="$OLD_PATH" chmod 755 "$svdir" "$svdir/sshd/supervise"
  PATH="$OLD_PATH" chmod 000 "$svdir/sshd/supervise/ok"
  PATH="$OLD_PATH" chmod 444 "$svdir/sshd/supervise/status"
  PATH="$OLD_PATH" chmod 444 "$svdir/sshd/supervise/control"
  PATH="$OLD_PATH" chmod 555 "$svdir"
  export SVDIR="$svdir"
  use_stub_commands sv sudo
  svc status sshd 2>/dev/null
  expect_eq "$(recorded_calls)" "sudo sv status $svdir/sshd"
  clear_recorded_calls

  # Delegated supervise permissions: writable ok + readable status skips sudo; unwritable control elevates.
  PATH="$OLD_PATH" chmod 644 "$svdir/sshd/supervise/ok"
  svc status sshd 2>/dev/null
  svc restart sshd 2>/dev/null
  expect_eq "$(recorded_calls)" "sv status sshd
sudo sv restart $svdir/sshd"
  clear_recorded_calls

  # Filesystem mutations in enable/disable elevate through sudo when parent dir is non-writable.
  local repo_dir="$TEST_WORKSPACE_DIR/ro-repo"
  PATH="$OLD_PATH" chmod 755 "$svdir"
  PATH="$OLD_PATH" create_runit_service "$repo_dir/web" no
  PATH="$OLD_PATH" create_runit_service "$svdir/worker"
  : > "$svdir/sshd/down"
  PATH="$OLD_PATH" chmod 555 "$svdir/sshd" "$svdir/worker" "$svdir"
  use_stub_commands sv sudo ln rm touch
  svc enable "$repo_dir/web" sshd 2>/dev/null
  svc disable worker 2>/dev/null
  expect_eq "$(recorded_calls)" "sudo rm -- $svdir/sshd/down
sudo ln -s -- $repo_dir/web $svdir/web
sudo touch -- $svdir/worker/down"
}

test_runit_enable_and_disable_down_file_workflow_for_real_dirs() {
  local svdir="$TEST_WORKSPACE_DIR/services"
  create_runit_service "$svdir/sshd"
  create_runit_service "$svdir/cloudflared"
  mkdir -p "$svdir/not-a-service"
  : > "$svdir/sshd/down"
  : > "$svdir/cloudflared/down"
  export SVDIR="$svdir"
  use_stub_commands sv

  # Enable without --now removes down only.
  svc enable sshd 2>/dev/null
  expect_status 0
  [[ ! -e "$svdir/sshd/down" ]]
  expect_status 0
  expect_eq "$(recorded_calls)" ""

  # Enable with --now (either position) removes down, deduplicates, and starts.
  svc enable --now sshd cloudflared cloudflared 2>/dev/null
  expect_status 0
  [[ ! -e "$svdir/cloudflared/down" ]]
  expect_status 0
  svc --now enable sshd 2>/dev/null
  expect_status 0
  expect_eq "$(recorded_calls)" "sv start sshd cloudflared
sv start sshd"
  clear_recorded_calls

  # Disable without --now creates down only (leaves running daemons up, safe over SSH).
  svc disable sshd 2>/dev/null
  expect_status 0
  [[ -f "$svdir/sshd/down" ]]
  expect_status 0
  expect_eq "$(recorded_calls)" ""

  # Disable with --now (either position) creates down and calls sv stop.
  svc disable --now cloudflared cloudflared 2>/dev/null
  expect_status 0
  [[ -f "$svdir/cloudflared/down" ]]
  expect_status 0
  svc --now disable sshd 2>/dev/null
  expect_status 0
  expect_eq "$(recorded_calls)" "sv stop cloudflared
sv stop sshd"
  clear_recorded_calls

  # Refuses enabling or disabling non-service directories and broken down symlinks.
  svc enable not-a-service 2>/dev/null
  expect_status 1
  svc disable not-a-service 2>/dev/null
  expect_status 1
  [[ ! -e "$svdir/not-a-service/down" ]]
  expect_status 0

  rm -f "$svdir/sshd/down"
  ln -s "$TEST_WORKSPACE_DIR/missing-down-target" "$svdir/sshd/down"
  svc disable sshd 2>/dev/null
  expect_status 1 "broken down symlink must be rejected rather than followed by touch"
  [[ ! -e "$TEST_WORKSPACE_DIR/missing-down-target" ]]
  expect_status 0
}

test_runit_enable_and_disable_symlink_workflow_and_atomic_validation() {
  zmodload -F zsh/stat b:zstat
  local prefix_dir="$TEST_WORKSPACE_DIR/prefix"
  local svdir="$TEST_WORKSPACE_DIR/svdir"
  local repo_dir="$prefix_dir/etc/sv"
  mkdir -p "$svdir" "$repo_dir" "$TEST_WORKSPACE_DIR/releases/v1" "$TEST_WORKSPACE_DIR/alt"
  ln -s "$TEST_WORKSPACE_DIR/releases/v1" "$TEST_WORKSPACE_DIR/current"

  create_runit_service "$repo_dir/web" no
  : > "$repo_dir/web/down"
  create_runit_service "$TEST_WORKSPACE_DIR/current/api" no
  create_runit_service "$TEST_WORKSPACE_DIR/alt/api" no
  mkdir -p "$TEST_WORKSPACE_DIR/no-run" "$TEST_WORKSPACE_DIR/.hidden-svc"
  print -r -- "#!/bin/sh" > "$TEST_WORKSPACE_DIR/.hidden-svc/run"

  export PREFIX="$prefix_dir"
  export SVDIR="$svdir"
  use_stub_commands sv

  # Repo lookup + lexical symlink path: removes source down before linking; new links do not sv start.
  svc enable --now web "$TEST_WORKSPACE_DIR/current/api///" 2>/dev/null
  expect_status 0
  [[ -L "$svdir/web" && ! -e "$repo_dir/web/down" ]]
  expect_status 0
  local -a api_link_target
  zstat -A api_link_target -L +link -- "$svdir/api"
  expect_eq "${api_link_target[1]}" "$TEST_WORKSPACE_DIR/current/api" "symlinks must keep lexical :a path"
  expect_eq "$(recorded_calls)" "" "brand-new symlinks must not call sv start before runsvdir picks them up"

  # Re-enabling an already-linked service (mixed bare name + path) deduplicates and starts on --now.
  svc enable --now web "$repo_dir/web" 2>/dev/null
  expect_status 0
  expect_eq "$(recorded_calls)" "sv start web"
  clear_recorded_calls

  # Atomic validation rejects conflicts, missing run, traversal, broken links, and dotfiles.
  create_runit_service "$repo_dir/fresh" no
  ln -s "$TEST_WORKSPACE_DIR/gone-svc" "$svdir/broken-link"

  svc enable fresh "$TEST_WORKSPACE_DIR/alt/api" 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0
  svc enable fresh "$TEST_WORKSPACE_DIR/no-run" 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0
  svc enable fresh "$TEST_WORKSPACE_DIR/.hidden-svc" 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0
  svc enable fresh . 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0
  svc enable fresh .. 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0
  svc enable fresh / 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0
  svc enable fresh broken-link 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0
  svc enable fresh "$TEST_WORKSPACE_DIR/current/api" "$TEST_WORKSPACE_DIR/alt/api" 2>/dev/null; expect_status 1
  [[ ! -e "$svdir/fresh" && ! -L "$svdir/fresh" ]]; expect_status 0

  # Disable --now stops before unlinking; if sv stop fails, symlink remains intact.
  export STUB_EXIT_STATUS=1
  svc disable --now web 2>/dev/null
  expect_status 1
  [[ -L "$svdir/web" ]]
  expect_status 0 "failed sv stop must abort unlinking the symlink"
  clear_recorded_calls

  unset STUB_EXIT_STATUS
  svc disable --now web 2>/dev/null
  expect_status 0
  [[ ! -L "$svdir/web" ]]
  expect_status 0
  expect_eq "$(recorded_calls)" "sv stop web"
  clear_recorded_calls

  # Broken relative symlink disable via source path exercises _svc_runit_read_link directly.
  ln -s "../prefix/etc/sv/deleted-rel" "$svdir/deleted-rel"
  svc disable --now "$repo_dir/deleted-rel" 2>/dev/null
  expect_status 0 "broken relative symlink must disable by source path without calling sv stop"
  [[ ! -L "$svdir/deleted-rel" ]]
  expect_status 0
  expect_eq "$(recorded_calls)" ""

  # Unrelated path rejection, valid path disable, and broken symlink bare-name cleanup.
  svc disable "$TEST_WORKSPACE_DIR/alt/api" 2>/dev/null
  expect_status 1 "unrelated directory with same basename must not disable api"
  [[ -L "$svdir/api" ]]
  expect_status 0

  svc disable "$TEST_WORKSPACE_DIR/current/api" broken-link 2>/dev/null
  expect_status 0
  [[ ! -L "$svdir/api" && ! -L "$svdir/broken-link" ]]
  expect_status 0

  svc disable . 2>/dev/null; expect_status 1
  svc disable .. 2>/dev/null; expect_status 1
}

test_runit_logs_resolves_priority_portable_flags_and_permissions() {
  local svdir="$TEST_WORKSPACE_DIR/svdir"
  local logdir="$TEST_WORKSPACE_DIR/logdir"
  local prefix_dir="$TEST_WORKSPACE_DIR/prefix"
  create_runit_service "$svdir/local-svc"
  create_runit_service "$svdir/termux-svc"
  create_runit_service "$svdir/prefix-svc"
  create_runit_service "$svdir/unlogged-svc"
  mkdir -p "$svdir/local-svc/log/main" "$logdir/sv/local-svc" "$logdir/sv/termux-svc" \
    "$prefix_dir/var/log/sv/termux-svc" "$prefix_dir/var/log/sv/prefix-svc" "$logdir/generic-only"
  : > "$svdir/local-svc/log/main/current"
  : > "$logdir/sv/local-svc/current"
  : > "$logdir/sv/termux-svc/current"
  : > "$prefix_dir/var/log/sv/termux-svc/current"
  : > "$prefix_dir/var/log/sv/prefix-svc/current"

  export SVDIR="$svdir"
  export LOGDIR="$logdir"
  export PREFIX="$prefix_dir"
  use_stub_commands sv tail sudo

  # Service-local beats LOGDIR, LOGDIR beats PREFIX, PREFIX resolves when LOGDIR lacks service.
  svc logs local-svc local-svc/log 2>/dev/null
  svc logs -f termux-svc 2>/dev/null
  svc logs --follow=descriptor termux-svc 2>/dev/null
  svc logs -100 termux-svc 2>/dev/null
  svc logs -fn 20 --quiet termux-svc 2>/dev/null
  svc logs --bytes=1KiB -s 0.5 prefix-svc 2>/dev/null
  svc logs 2>/dev/null

  expect_eq "$(recorded_calls)" "tail -n 50 -- $svdir/local-svc/log/main/current
tail -F -- $logdir/sv/termux-svc/current
tail -f -- $logdir/sv/termux-svc/current
tail -n 100 -- $logdir/sv/termux-svc/current
tail -F -n 20 -q -- $logdir/sv/termux-svc/current
tail -c 1KiB -s 0.5 -- $prefix_dir/var/log/sv/prefix-svc/current
tail -n 50 -- $svdir/local-svc/log/main/current $prefix_dir/var/log/sv/prefix-svc/current $logdir/sv/termux-svc/current"
  clear_recorded_calls

  # Invalid flags, traversal against an EXISTING service name, and partial/empty misses fail fast.
  svc logs --pid=1 termux-svc 2>/dev/null; expect_status 1
  svc logs -n termux-svc 2>/dev/null; expect_status 1
  svc logs -n 2>/dev/null; expect_status 1
  svc logs -c 1kmg termux-svc 2>/dev/null; expect_status 1
  svc logs --unknown termux-svc 2>/dev/null; expect_status 1
  svc logs local-svc missing-svc 2>/dev/null; expect_status 1
  svc logs ../../etc/termux-svc 2>/dev/null; expect_status 1
  svc logs .. 2>/dev/null; expect_status 1
  expect_eq "$(recorded_calls)" ""

  # Empty no-arg logs fails with exit 1 instead of running bare tail.
  (
    local empty_sv="$TEST_WORKSPACE_DIR/empty-log-sv"
    PATH="$OLD_PATH" mkdir -p "$empty_sv/silent"
    export SVDIR="$empty_sv"
    unset LOGDIR PREFIX
    svc logs 2>/dev/null
    expect_status 1
  )
  expect_eq "$(recorded_calls)" ""

  # Simulating root-owned 0600 file inside 0755 dir, 0700 runit dir, 0750 grandparent, and 0700 generic dir.
  if (( EUID != 0 )); then
    PATH="$OLD_PATH" chmod 000 "$logdir/sv/termux-svc/current"
    svc logs termux-svc 2>/dev/null
    expect_eq "$(recorded_calls)" "sudo tail -n 50 -- $logdir/sv/termux-svc/current"
    clear_recorded_calls
    PATH="$OLD_PATH" chmod 644 "$logdir/sv/termux-svc/current"

    PATH="$OLD_PATH" chmod 000 "$logdir/sv/termux-svc"
    svc logs termux-svc 2>/dev/null
    expect_eq "$(recorded_calls)" "sudo tail -n 50 -- $logdir/sv/termux-svc/current"
    clear_recorded_calls
    PATH="$OLD_PATH" chmod 755 "$logdir/sv/termux-svc"

    # Generic unsearchable dir must NOT false-positive into sudo tail.
    PATH="$OLD_PATH" chmod 000 "$logdir/generic-only"
    svc logs generic-only 2>/dev/null
    expect_status 1 "unsearchable generic log dir must not trigger sudo tail"
    expect_eq "$(recorded_calls)" ""
    PATH="$OLD_PATH" chmod 755 "$logdir/generic-only"

    # Unsearchable runit grandparent dir elevates explicit requests (when no lower-priority file shadows).
    PATH="$OLD_PATH" chmod 000 "$logdir/sv"
    (
      unset PREFIX
      svc logs termux-svc 2>/dev/null
    )
    expect_eq "$(recorded_calls)" "sudo tail -n 50 -- $logdir/sv/termux-svc/current"
    PATH="$OLD_PATH" chmod 755 "$logdir/sv"
  fi
}

test_completion_handles_runit_options_verbs_repos_and_guardrails() {
  local prefix_dir="$TEST_WORKSPACE_DIR/prefix"
  local svdir="$TEST_WORKSPACE_DIR/svdir"
  mkdir -p "$svdir" "$prefix_dir/etc/sv/avail-svc" "$prefix_dir/etc/sv/no-run-dir"
  create_runit_service "$svdir/sshd"
  ln -s "$TEST_WORKSPACE_DIR/missing-target" "$svdir/broken"
  print -r -- "#!/bin/sh" > "$prefix_dir/etc/sv/avail-svc/run"

  export PREFIX="$prefix_dir"
  export SVDIR="$svdir"
  use_stub_commands sv

  local -a COMPLETED_CANDIDATES

  # Verb menu with default, --now, and -v leading options; preserves REPLY/MATCH/BASH_REMATCH.
  _run_svc_completion_harness svc ""
  expect_contains " ${COMPLETED_CANDIDATES[*]} " " logs "
  expect_contains " ${COMPLETED_CANDIDATES[*]} " " enable "
  expect_eq "$REPLY" "sentinel_scalar"
  expect_eq "${reply[*]}" "sentinel array"
  expect_eq "$MATCH" "sentinel_match"
  expect_eq "${match[*]}" "sentinel_m"
  expect_eq "${BASH_REMATCH[*]}" "sentinel_br"

  _run_svc_completion_harness svc --now ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "enable disable"

  _run_svc_completion_harness svc --now -- ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "leading --now followed by -- must reject completion"

  _run_svc_completion_harness svc -- logs ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "logs after -- is invalid at runtime"

  _run_svc_completion_harness svc -v ""
  expect_contains " ${COMPLETED_CANDIDATES[*]} " " status "
  expect_eq "${COMPLETED_CANDIDATES[(Ie)logs]}" "0" "logs must not complete after -v"
  expect_eq "${COMPLETED_CANDIDATES[(Ie)enable]}" "0" "enable must not complete after -v"

  _run_svc_completion_harness svc -w ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "numeric timeout expected after -w"

  _run_svc_completion_harness svc -w abc ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "non-numeric -w timeout must reject completion"

  _run_svc_completion_harness svc -w10 ""
  expect_contains " ${COMPLETED_CANDIDATES[*]} " " restart "

  # Service completions for verbs, 1-char shorthands, enable, disable, and logs.
  _run_svc_completion_harness svc restart ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "sshd"

  _run_svc_completion_harness svc u ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "sshd"

  _run_svc_completion_harness svc enable ""
  expect_contains " ${COMPLETED_CANDIDATES[*]} " " sshd "
  expect_contains " ${COMPLETED_CANDIDATES[*]} " " avail-svc "
  expect_eq "${COMPLETED_CANDIDATES[(Ie)no-run-dir]}" "0" "directories missing run must not complete"

  _run_svc_completion_harness svc enable -
  expect_eq "${COMPLETED_CANDIDATES[*]}" "--now"

  _run_svc_completion_harness svc --now enable -
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "must not offer flags or services for - after --now"

  _run_svc_completion_harness svc enable --bogus ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "unsupported flag before -- must reject completion"

  _run_svc_completion_harness svc enable -- -
  expect_eq "${COMPLETED_CANDIDATES[(Ie)--now]}" "0" "must not suggest --now after --"

  _run_svc_completion_harness svc enable ./
  expect_eq "${COMPLETED_CANDIDATES[*]}" "__DIRS__"

  _run_svc_completion_harness svc disable ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "sshd broken"

  _run_svc_completion_harness svc disable ./
  expect_eq "${COMPLETED_CANDIDATES[*]}" "__FILES__"

  _run_svc_completion_harness svc logs -100 ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "sshd"
  expect_eq "${BASH_REMATCH[*]}" "sentinel_br" "numeric log flags must not clobber BASH_REMATCH"

  _run_svc_completion_harness svc logs -fn ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "" "value expected after -fn"

  _run_svc_completion_harness svc logs -n20 ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" "sshd"

  _run_svc_completion_harness svc logs --bad ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""

  _run_svc_completion_harness svc logs -z ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""

  _run_svc_completion_harness svc logs -- -
  expect_eq "${COMPLETED_CANDIDATES[*]}" "sshd"

  # Guardrails: --user, daemon-reload, and invalid verbs return no candidates.
  _run_svc_completion_harness svc --user ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""

  _run_svc_completion_harness svc daemon-reload ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""

  _run_svc_completion_harness svc is-active ""
  expect_eq "${COMPLETED_CANDIDATES[*]}" ""
}

# Catstar General Aliases
# -----------------------------------------------------------------------------
# This file defines general-purpose aliases and smart wrappers for system tools.
# It prioritizes modern, color-enabled, and human-readable output.
# -----------------------------------------------------------------------------

# --- Navigation & File Listing ---
alias ls='ls --color=auto'
alias ll='ls -lAh --color=auto --time-style=long-iso'
alias llt='ls -lAhtr --color=auto --time-style=long-iso'

# --- Network Utilities ---
alias wgetr='wget -r -np -R "index.html*"'

# --- Media Download (yt-dlp) ---
# Common presets for high-quality downloads and audio extraction
alias ydla='yt-dlp -o "%(title)s.%(ext)s" -f mp4 --extract-audio --write-thumbnail --write-description'
alias ydl4='yt-dlp -o "%(title)s.%(ext)s" -f mp4'
alias ydl='yt-dlp -o "%(title)s.%(ext)s"'
alias ydlbest='yt-dlp -o "%(title)s.%(ext)s" -f "bestvideo+bestaudio[ext=m4a]/bestvideo+bestaudio/best" --merge-output-format mp4'
alias ydlbest4='yt-dlp -o "%(title)s.%(ext)s" -f "bestvideo[ext=mp4]+bestaudio[ext=m4a]/bestvideo+bestaudio/best" --merge-output-format mp4'

# --- Media Player ---
alias m='mpv'

# --- System Maintenance ---
alias reload='sudo killall -SIGUSR1'
alias dns='sudo killall -SIGHUP mDNSResponder'

# --- Universal Package Manager Wrapper ---
# Support 'y' as the primary package manager, 'yy' for upgrade, 'yu' for update, and 'yi' for info.
# This abstraction allows using the same muscle memory across different OSs.
() {
  local -A pms
  pms=(
    paru    "paru;paru -Sy;paru -Syu;paru -Si"
    yay     "yay;yay -Sy;yay -Syu;yay -Si"
    pacman  "sudo pacman;sudo pacman -Sy;sudo pacman -Syu;pacman -Si"
    brew    "brew;brew update;brew update && brew upgrade;brew info"
    termux  "pkg;pkg update;pkg upgrade;pkg show"
    apt     "sudo apt;sudo apt update;sudo apt update && sudo apt upgrade;apt show"
    dnf     "sudo dnf;sudo dnf check-update;sudo dnf upgrade;dnf info"
    zypper  "sudo zypper;sudo zypper ref;sudo zypper dup;zypper info"
    apk     "sudo apk;sudo apk update;sudo apk update && sudo apk upgrade;apk info"
  )

  local pm
  local -a cmds
  # Priority list for detection (detect Termux pkg explicitly to avoid colliding with FreeBSD pkg)
  for pm in paru yay pacman brew termux apt dnf zypper apk; do
    if [[ $pm == termux ]]; then
      (( $+commands[pkg] )) || continue
      [[ -n $TERMUX_VERSION || $OSTYPE == linux-android* || ( -n $PREFIX && ${PREFIX:a} == */com.termux/files/usr ) ]] || continue
    elif (( ! $+commands[$pm] )); then
      continue
    fi
    cmds=("${(@s:;:)pms[$pm]}")
    alias y="$cmds[1]"
    alias yy="$cmds[2]"
    alias yu="$cmds[3]"
    alias yi="$cmds[4]"
    break
  done
}

# --- Utility Aliases ---
if (($+commands[uuid])); then
  alias u='uuid -v4'
elif (($+commands[uuidgen])); then
  alias u='uuidgen'
fi



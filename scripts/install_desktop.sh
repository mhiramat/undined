#!/usr/bin/env bash
# ==============================================================================
# Project UndineD - Linux Desktop Entry & Application Icon Installer
# ==============================================================================
# Installs the XDG .desktop launcher and application icons (PNG/SVG) so UndineD
# can be launched from application menus and desktop docks as a standalone app.
# ==============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(dirname "$SCRIPT_DIR")"
TEMPLATE_FILE="$PROJECT_ROOT/desktop/undined.desktop"
ICON_PNG_SRC="$PROJECT_ROOT/frontend/icon.png"
ICON_SVG_SRC="$PROJECT_ROOT/frontend/favicon.svg"

BIN_PATH=""
BROWSER_CMD=""
WM_CLASS=""
DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}"
UNINSTALL=false
QUIET=false

show_help() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

Install or remove the UndineD Linux .desktop launcher and application icons.

Options:
  --bin <path>       Path to the undined executable (default: repo bin/undined or PATH)
  --browser <cmd>    Browser binary to pass via --browser (e.g. google-chrome, chromium)
  --wm-class <cls>   Override StartupWMClass (default: chrome-127.0.0.1__-Default)
  --data-dir <dir>   Target XDG data directory (default: \${XDG_DATA_HOME:-~/.local/share})
  --uninstall        Remove installed .desktop entry and application icons
  -q, --quiet        Suppress informational output
  -h, --help         Show this help message and exit
EOF
}

log_info() {
    if [[ "$QUIET" == false ]]; then
        printf '%s\n' "$*"
    fi
}

escape_desktop_exec_arg() {
    local arg="$1"
    arg="${arg//%/%%}"
    if [[ "$arg" =~ [[:space:]\"\'\\\>\<\~\|\&\;\$\*\?\#\(\)\`] ]]; then
        arg="${arg//\\/\\\\}"
        arg="${arg//\"/\\\"}"
        arg="${arg//\$/\\\$}"
        arg="${arg//\`/\\\`}"
        printf '"%s"' "$arg"
    else
        printf '%s' "$arg"
    fi
}

resolve_abs_path() {
    local p="$1"
    if [[ -d "$p" ]]; then
        (cd "$p" && pwd)
        return
    fi
    if [[ "$p" == /* ]]; then
        printf '%s' "$p"
        return
    fi
    local dir base
    dir="$(dirname "$p")"
    base="$(basename "$p")"
    if [[ -d "$dir" ]]; then
        printf '%s/%s' "$(cd "$dir" && pwd)" "$base"
    else
        printf '%s/%s' "$(pwd)" "${p#./}"
    fi
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --bin)
            if [[ -z "${2:-}" ]]; then
                echo "Error: --bin requires a path argument" >&2
                exit 1
            fi
            BIN_PATH="$2"
            shift 2
            ;;
        --browser)
            if [[ -z "${2:-}" ]]; then
                echo "Error: --browser requires a command or path argument" >&2
                exit 1
            fi
            BROWSER_CMD="$2"
            shift 2
            ;;
        --wm-class)
            if [[ -z "${2:-}" || -z "${2//[[:space:]]/}" ]]; then
                echo "Error: --wm-class requires a non-empty class string" >&2
                exit 1
            fi
            if [[ "$2" =~ [[:cntrl:]] || "$2" == *\\* ]]; then
                echo "Error: --wm-class must not contain control characters or backslashes" >&2
                exit 1
            fi
            WM_CLASS="$2"
            shift 2
            ;;
        --data-dir)
            if [[ -z "${2:-}" ]]; then
                echo "Error: --data-dir requires a directory path" >&2
                exit 1
            fi
            DATA_DIR="$2"
            shift 2
            ;;
        --uninstall)
            UNINSTALL=true
            shift
            ;;
        -q|--quiet)
            QUIET=true
            shift
            ;;
        -h|--help)
            show_help
            exit 0
            ;;
        *)
            echo "Error: Unknown option '$1'" >&2
            show_help >&2
            exit 1
            ;;
    esac
done

DATA_DIR="$(resolve_abs_path "$DATA_DIR")"
APPLICATIONS_DIR="$DATA_DIR/applications"
ICON_PNG_DIR="$DATA_DIR/icons/hicolor/512x512/apps"
ICON_SVG_DIR="$DATA_DIR/icons/hicolor/scalable/apps"
DESKTOP_TARGET="$APPLICATIONS_DIR/undined.desktop"
ICON_PNG_TARGET="$ICON_PNG_DIR/undined.png"
ICON_SVG_TARGET="$ICON_SVG_DIR/undined.svg"

if [[ "$UNINSTALL" == true ]]; then
    rm -f "$DESKTOP_TARGET" "$ICON_PNG_TARGET" "$ICON_SVG_TARGET"
    if command -v update-desktop-database >/dev/null 2>&1 && [[ -d "$APPLICATIONS_DIR" ]]; then
        update-desktop-database "$APPLICATIONS_DIR" >/dev/null 2>&1 || true
    fi
    if [[ -f "$DATA_DIR/icons/hicolor/index.theme" ]] && command -v gtk-update-icon-cache >/dev/null 2>&1; then
        gtk-update-icon-cache -f -t "$DATA_DIR/icons/hicolor" >/dev/null 2>&1 || true
    fi
    log_info "Removed UndineD desktop launcher and icons from $DATA_DIR"
    exit 0
fi

for required in "$TEMPLATE_FILE" "$ICON_PNG_SRC" "$ICON_SVG_SRC"; do
    if [[ ! -f "$required" ]]; then
        echo "Error: Required source file not found: $required" >&2
        exit 1
    fi
done

if [[ -n "$BIN_PATH" ]]; then
    if [[ "$BIN_PATH" == */* ]]; then
        BIN_PATH="$(resolve_abs_path "$BIN_PATH")"
    elif resolved_in_path="$(type -P "$BIN_PATH" 2>/dev/null)"; then
        BIN_PATH="$resolved_in_path"
    else
        echo "Error: Binary '$BIN_PATH' not found in PATH" >&2
        exit 1
    fi
    if [[ ! -x "$BIN_PATH" ]]; then
        log_info "Note: $BIN_PATH is not executable yet."
    fi
else
    if [[ -x "$PROJECT_ROOT/bin/undined" ]]; then
        BIN_PATH="$PROJECT_ROOT/bin/undined"
    elif resolved_in_path="$(type -P undined 2>/dev/null)"; then
        BIN_PATH="$resolved_in_path"
    else
        BIN_PATH="$PROJECT_ROOT/bin/undined"
        log_info "Note: $BIN_PATH does not exist yet; run 'make build' before launching."
    fi
fi

mkdir -p "$APPLICATIONS_DIR" "$ICON_PNG_DIR" "$ICON_SVG_DIR"

install -m 0644 "$ICON_PNG_SRC" "$ICON_PNG_TARGET"
install -m 0644 "$ICON_SVG_SRC" "$ICON_SVG_TARGET"

escaped_bin="$(escape_desktop_exec_arg "$BIN_PATH")"
exec_line="$escaped_bin --daemon --open-app"
if [[ -n "$BROWSER_CMD" ]]; then
    escaped_browser="$(escape_desktop_exec_arg "$BROWSER_CMD")"
    exec_line="$exec_line --browser $escaped_browser"
fi
quit_exec_line="$escaped_bin --quit"

tmp_desktop="$(mktemp)"
cleanup_tmp() {
    rm -f "$tmp_desktop"
}
trap cleanup_tmp EXIT

section=""
{
    while IFS= read -r line || [[ -n "$line" ]]; do
        if [[ "$line" =~ ^\[.*\]$ ]]; then
            section="$line"
            printf '%s\n' "$line"
            continue
        fi
        if [[ "$section" == "[Desktop Entry]" && "$line" == Exec=* ]]; then
            printf 'Exec=%s\n' "$exec_line"
            continue
        fi
        if [[ -n "$WM_CLASS" && "$section" == "[Desktop Entry]" && "$line" == StartupWMClass=* ]]; then
            printf 'StartupWMClass=%s\n' "$WM_CLASS"
            continue
        fi
        if [[ "$section" == "[Desktop Action Quit]" && "$line" == Exec=* ]]; then
            printf 'Exec=%s\n' "$quit_exec_line"
            continue
        fi
        printf '%s\n' "$line"
    done < "$TEMPLATE_FILE"
} > "$tmp_desktop"

install -m 0644 "$tmp_desktop" "$DESKTOP_TARGET"

if command -v desktop-file-validate >/dev/null 2>&1; then
    desktop-file-validate "$DESKTOP_TARGET"
fi

if command -v update-desktop-database >/dev/null 2>&1; then
    update-desktop-database "$APPLICATIONS_DIR" >/dev/null 2>&1 || true
fi
if [[ -f "$DATA_DIR/icons/hicolor/index.theme" ]] && command -v gtk-update-icon-cache >/dev/null 2>&1; then
    gtk-update-icon-cache -f -t "$DATA_DIR/icons/hicolor" >/dev/null 2>&1 || true
fi

log_info "Installed UndineD desktop entry: $DESKTOP_TARGET"
log_info "Installed icons:"
log_info "  - $ICON_PNG_TARGET"
log_info "  - $ICON_SVG_TARGET"
log_info "Exec: $exec_line"

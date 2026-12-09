#!/bin/bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

set -e

# Detect if running on MSYS2/MinGW/Cygwin (Windows)
is_msys2() {
    case "$(uname -s)" in
        MSYS*|MINGW*|CYGWIN*)
            return 0
            ;;
        *)
            return 1
            ;;
    esac
}

# Check for root privileges (skip on MSYS2/Windows)
check_root()
{
    if is_msys2; then
        # Root is not required/meaningful on MSYS2
        return 0
    fi
    if [[ $EUID -ne 0 ]]; then
        echo "ERROR: This script must be run as root" >&2
        echo "Example: sudo ./install.sh" >&2
        exit 1
    fi
}

# Make sure we are root before proceeding (unless on MSYS2)
check_root

# Detect the project root directory
# This works whether the script is called from project root, Docker, or anywhere else
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OPENPLC_DIR="$SCRIPT_DIR"
VENV_DIR="$OPENPLC_DIR/venvs/runtime"
SCRIPTS_DIR="$OPENPLC_DIR/scripts"

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

# Helper functions
log_info() {
    echo -e "${BLUE}[INFO]${NC} $1"
}

log_success() {
    echo -e "${GREEN}[SUCCESS]${NC} $1"
}

log_warning() {
    echo -e "${YELLOW}[WARNING]${NC} $1"
}

log_error() {
    echo -e "${RED}[ERROR]${NC} $1"
}

# Check if systemd is available and functional
# Returns 0 if systemd is available, 1 otherwise
has_systemd_support() {
    # Skip on MSYS2/Windows
    if is_msys2; then
        return 1
    fi

    # Check if systemctl command exists
    if ! command -v systemctl >/dev/null 2>&1; then
        return 1
    fi

    # Check if systemd is running as PID 1
    # This handles Docker containers and GitHub Actions where systemctl may exist but systemd isn't PID 1
    if [ ! -d "/run/systemd/system" ]; then
        return 1
    fi

    # Additional check: verify PID 1 is actually systemd
    if [ -f "/proc/1/comm" ]; then
        local pid1_name
        pid1_name=$(cat /proc/1/comm 2>/dev/null)
        if [ "$pid1_name" != "systemd" ]; then
            return 1
        fi
    fi

    # Final check: can we actually communicate with systemd?
    # Use 'if' to prevent set -e from aborting on failure
    if ! systemctl show-environment >/dev/null 2>&1; then
        return 1
    fi

    return 0
}

# Install systemd service for OpenPLC Runtime
install_systemd_service() {
    local service_file="/etc/systemd/system/openplc-runtime.service"

    log_info "Installing OpenPLC Runtime systemd service..."

    # Create the service file
    cat > "$service_file" <<EOF
[Unit]
Description=OpenPLC Runtime v4 Service
After=network.target

[Service]
Type=simple
Restart=always
RestartSec=5
User=root
Group=root
WorkingDirectory=$OPENPLC_DIR
ExecStart=$OPENPLC_DIR/start_openplc.sh

[Install]
WantedBy=multi-user.target
EOF

    # Reload systemd daemon to recognize the new service
    systemctl daemon-reload

    # Enable and start the service
    log_info "Enabling and starting OpenPLC Runtime service..."
    systemctl enable --now openplc-runtime.service

    log_success "OpenPLC Runtime service installed and started"
    return 0
}

# Ensure we're in the project directory
cd "$OPENPLC_DIR"

# Default install mode is Docker; --native triggers the source build.
# Docker installs no toolchain and compiles nothing. --native stays a
# supported path for MSYS2 and container-less targets.
INSTALL_MODE="docker"
declare -a INSTALL_ARGS=()
for arg in "$@"; do
    case "$arg" in
        --native) INSTALL_MODE="native" ;;
        *)        INSTALL_ARGS+=("$arg") ;;
    esac
done

# MSYS2 has no container engine, so it is always a source build regardless of
# what was asked for. Saying so beats failing later inside a docker command.
if is_msys2 && [ "$INSTALL_MODE" = "docker" ]; then
    echo "Platform: MSYS2/Windows - installing from source (Docker is not available here)"
    INSTALL_MODE="native"
fi

if [ "$INSTALL_MODE" = "docker" ]; then
    exec bash "$SCRIPTS_DIR/install-docker.sh" --repo-root "$OPENPLC_DIR" "${INSTALL_ARGS[@]}"
fi

NATIVE_STEP_NAMES="deps venvs compile"
declare -a NATIVE_STEPS=("${INSTALL_ARGS[@]}")
for step in "${NATIVE_STEPS[@]}"; do
    case " $NATIVE_STEP_NAMES " in
        *" $step "*) ;;
        *)
            echo "ERROR: unknown install step: $step" >&2
            echo "Usage: ./install.sh --native [deps] [venvs] [compile]  (no step runs them all)" >&2
            exit 2
            ;;
    esac
done

# Succeeds when no step was named, that is, for the full install.
full_install() {
    [ "${#NATIVE_STEPS[@]}" -eq 0 ]
}

# Succeeds when the given step was named, or when no step was named.
step_selected() {
    local step
    full_install && return 0
    for step in "${NATIVE_STEPS[@]}"; do
        [ "$step" = "$1" ] && return 0
    done
    return 1
}

echo "OpenPLC Runtime Installation (source build)"
echo "Project directory: $OPENPLC_DIR"
echo "Working directory: $(pwd)"

install_dependencies()
{
    # Check for MSYS2 first (before trying to detect package manager)
    if is_msys2; then
        echo "Platform: MSYS2/Windows"
        install_deps_msys2
        return $?
    fi

    # Detect package manager instead of distro for broader compatibility
    # This automatically supports all distros using these package managers
    if command -v apt-get >/dev/null 2>&1; then
        echo "Package manager: apt (Debian/Ubuntu/Mint/Pop!_OS/etc.)"
        install_deps_apt
    elif command -v dnf >/dev/null 2>&1; then
        echo "Package manager: dnf (Fedora/RHEL 8+/Rocky/AlmaLinux/etc.)"
        install_deps_dnf
    elif command -v yum >/dev/null 2>&1; then
        echo "Package manager: yum (RHEL 7/CentOS 7)"
        install_deps_yum
    elif command -v pacman >/dev/null 2>&1; then
        echo "Package manager: pacman (Arch/Manjaro/EndeavourOS/etc.)"
        install_deps_pacman
    elif command -v zypper >/dev/null 2>&1; then
        echo "Package manager: zypper (openSUSE/SUSE)"
        install_deps_zypper
    elif command -v apk >/dev/null 2>&1; then
        echo "Package manager: apk (Alpine Linux)"
        install_deps_apk
    else
        echo "ERROR: No supported package manager found" >&2
        echo "Supported package managers: apt, dnf, yum, pacman, zypper, apk" >&2
        return 1
    fi
}

CMAKE_MIN_VERSION="3.28"

# Succeeds when version $1 is a dotted number at least version $2.
version_at_least() {
    [[ "$1" =~ ^[0-9]+(\.[0-9]+)*$ ]] &&
        printf '%s\n%s\n' "$2" "$1" | sort -V | head -1 | grep -qx "$2"
}

# Prints the upstream version of the cmake package apt would install, or nothing.
apt_cmake_candidate() {
    command -v apt-cache >/dev/null 2>&1 || return 0
    apt-cache policy cmake 2>/dev/null | awk '/Candidate:/ { print $2 }' | sed 's/^[0-9]*://; s/[-+~].*$//'
}

install_cmake() {
    # Check if system cmake already meets the minimum version
    if command -v cmake >/dev/null 2>&1; then
        local current_version
        current_version=$(cmake --version | head -1 | grep -oP '[0-9]+\.[0-9]+(\.[0-9]+)?')
        if version_at_least "$current_version" "$CMAKE_MIN_VERSION"; then
            echo "CMake $current_version already meets minimum requirement ($CMAKE_MIN_VERSION)"
            return 0
        fi
        echo "CMake $current_version is too old (need $CMAKE_MIN_VERSION+), installing newer version..."
    fi

    local apt_version
    apt_version=$(apt_cmake_candidate)
    if version_at_least "$apt_version" "$CMAKE_MIN_VERSION"; then
        echo "Installing CMake $apt_version from apt..."
        apt-get install -y --no-install-recommends cmake
        return $?
    fi

    local arch
    arch=$(uname -m)
    case "$arch" in
        x86_64)  arch="x86_64" ;;
        aarch64) arch="aarch64" ;;
        *)
            echo "WARNING: No prebuilt CMake binary for $arch, falling back to pip"
            pip3 install --break-system-packages cmake
            return $?
            ;;
    esac

    local cmake_version="3.31.6"
    local cmake_url="https://github.com/Kitware/CMake/releases/download/v${cmake_version}/cmake-${cmake_version}-linux-${arch}.tar.gz"
    echo "Installing CMake ${cmake_version} from official release..."
    curl -fsSL "$cmake_url" | tar xz -C /usr/local --strip-components=1
    echo "CMake $(cmake --version | head -1) installed"
}

# `ccache` is installed by every package set. Makefile.strucpp picks
# it up automatically and caches .o files by content hash so repeated
# editor uploads reuse unchanged TUs. Optional: runtime builds without it.

# For apt-based distros (Debian, Ubuntu, Linux Mint, Pop!_OS, elementary OS, Zorin, MX Linux, etc.)
install_deps_apt() {
    apt-get update && \
    apt-get install -y --no-install-recommends \
        build-essential \
        python3-dev python3-pip python3-venv \
        gcc \
        make \
        ccache \
        pkg-config \
        libffi-dev \
        libssl-dev \
        ethtool \
        git \
        ca-certificates \
        curl
    # Install CMake 3.28+ (required by SOEM/EtherCAT plugin)
    # Debian Bookworm only ships 3.25 which is too old
    install_cmake
}

# For yum-based distros (RHEL 7, CentOS 7, Amazon Linux)
install_deps_yum() {
    yum install -y \
        gcc gcc-c++ make cmake ccache git \
        python3 python3-devel python3-pip \
        openssl-devel \
    && yum clean all
}

# For dnf-based distros (Fedora, RHEL 8+, CentOS Stream, Rocky Linux, AlmaLinux, Oracle Linux 8+)
install_deps_dnf() {
    dnf install -y \
        gcc gcc-c++ make cmake ccache git \
        python3 python3-devel python3-pip \
        openssl-devel \
    && dnf clean all
}

# For pacman-based distros (Arch Linux, Manjaro, EndeavourOS, Garuda, ArcoLinux, etc.)
install_deps_pacman() {
    pacman -Sy --noconfirm
    pacman -S --noconfirm --needed \
        base-devel \
        gcc \
        make \
        cmake \
        ccache \
        git \
        pkgconf \
        openssl \
        python \
        python-pip \
        python-setuptools
}

# For zypper-based distros (openSUSE, SUSE Linux Enterprise)
install_deps_zypper() {
    zypper refresh && \
    zypper install -y \
        gcc gcc-c++ make cmake ccache git \
        python3 python3-devel python3-pip \
        pkg-config \
        libopenssl-devel
}

# For apk-based distros (Alpine Linux)
install_deps_apk() {
    apk update && \
    apk add --no-cache \
        build-base \
        gcc \
        make \
        cmake \
        ccache \
        git \
        pkgconf \
        openssl-dev \
        python3 python3-dev py3-pip
}

# For MSYS2 on Windows
install_deps_msys2() {
    echo "Installing dependencies via pacman (MSYS2)..."
    # python-cryptography via pacman: pip cannot build Rust packages on
    # MSYS2/Cygwin. Plugin venvs use --system-site-packages. bcrypt is
    # skipped (OPC-UA plugin falls back to PBKDF2).
    local pkgs=(
        base-devel
        gcc
        make
        cmake
        pkg-config
        openssl-devel
        python
        python-pip
        python-setuptools
        python-cryptography
        git
        sqlite3
        msys2-w32api-headers
        msys2-w32api-runtime
    )
    # pacman does not support partial upgrades (-Sy then -S): a newer package can land
    # without the newer libraries it links against. Leave a complete bundle untouched,
    # otherwise upgrade the whole system together with the install.
    if ! pacman -T "${pkgs[@]}" >/dev/null; then
        pacman -Syu --noconfirm --needed "${pkgs[@]}"
    fi
    # Repair an install already broken by an earlier partial upgrade
    if ! cmake --version >/dev/null 2>&1; then
        echo "cmake does not run, upgrading MSYS2 packages to repair it..."
        pacman -Syu --noconfirm
        if ! cmake --version >/dev/null 2>&1; then
            echo "ERROR: cmake still does not run after upgrading MSYS2 packages" >&2
            exit 1
        fi
    fi
}

compile_plc() {
    echo "Preparing build directory..."

    # Always clean build directory for Docker environment or when CMake cache exists
    # This prevents cross-contamination between Linux and Docker builds
    if [ -d "$OPENPLC_DIR/build" ] && [ -f "$OPENPLC_DIR/build/CMakeCache.txt" ]; then
        echo "Cleaning existing build directory to ensure clean build..."
        rm -rf "$OPENPLC_DIR/build"
    fi

    # Create build directory
    if ! mkdir -p "$OPENPLC_DIR/build"; then
        echo "ERROR: Failed to create build directory" >&2
        return 1
    fi

    cd "$OPENPLC_DIR/build" || {
        echo "ERROR: Failed to change to build directory" >&2
        return 1
    }

    echo "Running cmake configuration..."
    if ! cmake ..; then
        echo "ERROR: CMake configuration failed" >&2
        cd "$OPENPLC_DIR"
        return 1
    fi

    echo "Compiling with make (using $(nproc) cores)..."
    if ! make -j"$(nproc)"; then
        echo "ERROR: Compilation failed" >&2
        cd "$OPENPLC_DIR"
        return 1
    fi

    cd "$OPENPLC_DIR" || {
        echo "ERROR: Failed to return to main directory" >&2
        return 1
    }

    echo "SUCCESS: OpenPLC compiled successfully!"
    return 0
}

# Function to setup plugin virtual environments
setup_plugin_venvs() {
    local plugins_dir="$OPENPLC_DIR/core/src/drivers/plugins/python"
    local manage_script="$OPENPLC_DIR/scripts/manage_plugin_venvs.sh"

    log_info "Checking for plugins that need virtual environments..."

    # Check if plugins directory exists
    if [ ! -d "$plugins_dir" ]; then
        log_warning "Plugins directory not found: $plugins_dir"
        return 0
    fi

    # Find directories with requirements.txt for all plugins (regardless of enabled status)
    local plugins_with_requirements=()
    while IFS= read -r -d '' requirements_file; do
        # Get the directory name (plugin name)
        local plugin_dir plugin_name
        plugin_dir=$(dirname "$requirements_file")
        plugin_name=$(basename "$plugin_dir")

        # Skip if it's in examples or shared directories (common libraries)
        if [[ "$plugin_dir" == *"/examples/"* ]] || [[ "$plugin_dir" == *"/shared/"* ]]; then
            log_info "Skipping $plugin_name (in examples/shared directory)"
            continue
        fi

        plugins_with_requirements+=("$plugin_name")
        log_info "Found plugin with requirements: $plugin_name"
    done < <(find "$plugins_dir" -name "requirements.txt" -type f -print0)

    # If no plugins found, return
    if [ ${#plugins_with_requirements[@]} -eq 0 ]; then
        log_info "No plugins with requirements.txt found"
        return 0
    fi

    log_info "Found ${#plugins_with_requirements[@]} plugin(s) that need virtual environments"

    # Create virtual environments for each plugin
    for plugin_name in "${plugins_with_requirements[@]}"; do
        local venv_path="$OPENPLC_DIR/venvs/$plugin_name"
        local requirements_file="$plugins_dir/$plugin_name/requirements.txt"

        if [ -d "$venv_path" ]; then
            log_info "Virtual environment already exists for $plugin_name"

            # Check if requirements.txt is newer than the venv (dependencies may have changed)
            if [ "$requirements_file" -nt "$venv_path" ]; then
                log_warning "Requirements file is newer than venv for $plugin_name"
                log_info "Updating dependencies for $plugin_name..."

                if bash "$manage_script" install "$plugin_name"; then
                    log_success "Dependencies updated for $plugin_name"
                else
                    log_error "Failed to update dependencies for $plugin_name"
                    return 1
                fi
            else
                log_info "Dependencies are up to date for $plugin_name"
            fi
        else
            log_info "Creating virtual environment for plugin: $plugin_name"

            if bash "$manage_script" create "$plugin_name"; then
                log_success "Virtual environment created for $plugin_name"
            else
                log_error "Failed to create virtual environment for $plugin_name"
                return 1
            fi
        fi
    done

    log_success "All plugin virtual environments are ready"
    return 0
}

# Function to build native plugins that have CMakeLists.txt
build_native_plugins() {
    local native_plugins_dir="$OPENPLC_DIR/core/src/drivers/plugins/native"
    local plugins_output_dir="$OPENPLC_DIR/build/plugins"

    log_info "Scanning for native plugins to build..."

    # Check if native plugins directory exists
    if [ ! -d "$native_plugins_dir" ]; then
        log_warning "Native plugins directory not found: $native_plugins_dir"
        return 0
    fi

    # Create plugins output directory
    mkdir -p "$plugins_output_dir"


    # Find directories with CMakeLists.txt (indicates buildable plugin)
    local plugins_found=0
    local plugins_built=0
    local plugins_failed=0

    for plugin_dir in "$native_plugins_dir"/*/; do
        # Skip if not a directory
        [ -d "$plugin_dir" ] || continue

        local plugin_name
        plugin_name=$(basename "$plugin_dir")
        local cmake_file="$plugin_dir/CMakeLists.txt"

        # Skip if no CMakeLists.txt
        if [ ! -f "$cmake_file" ]; then
            continue
        fi

        plugins_found=$((plugins_found + 1))
        log_info "Found native plugin: $plugin_name"

        # Create build directory for this plugin
        local plugin_build_dir="$plugin_dir/build"

        # Clean existing build directory
        if [ -d "$plugin_build_dir" ]; then
            log_info "Cleaning existing build directory for $plugin_name..."
            rm -rf "$plugin_build_dir"
        fi

        mkdir -p "$plugin_build_dir"

        # Build the plugin
        log_info "Building $plugin_name..."
        (
            cd "$plugin_build_dir" || exit 1

            # Configure with cmake, passing OpenPLC root directory
            if ! cmake -DOPENPLC_ROOT="$OPENPLC_DIR" ..; then
                log_error "CMake configuration failed for $plugin_name"
                exit 1
            fi

            # Build with make
            if ! make -j"$(nproc)"; then
                log_error "Compilation failed for $plugin_name"
                exit 1
            fi
        )

        if [ $? -eq 0 ]; then
            # Copy built plugin to central plugins directory
            local built_lib
            built_lib=$(find "$plugin_build_dir" -name "*.so" -type f 2>/dev/null | head -1)
            if [ -n "$built_lib" ] && [ -f "$built_lib" ]; then
                cp "$built_lib" "$plugins_output_dir/"
                log_success "Built and installed: $plugin_name ($(basename "$built_lib"))"
                plugins_built=$((plugins_built + 1))
            else
                log_warning "No .so file found after building $plugin_name"
                plugins_failed=$((plugins_failed + 1))
            fi
        else
            log_error "Failed to build $plugin_name"
            plugins_failed=$((plugins_failed + 1))
        fi
    done

    if [ $plugins_found -eq 0 ]; then
        log_info "No native plugins with CMakeLists.txt found"
        return 0
    fi

    log_info "Native plugin build summary: $plugins_built/$plugins_found succeeded"

    if [ $plugins_failed -gt 0 ]; then
        log_warning "$plugins_failed plugin(s) failed to build"
        # Don't fail installation if some plugins fail - they may be optional
    fi

    if [ $plugins_built -gt 0 ]; then
        log_success "Native plugins built and installed to: $plugins_output_dir"
    fi

    return 0
}


# EtherDOG, the EtherCAT master service supervised by the webserver. Its source stays in the install.
ETHERDOG_REPO="${ETHERDOG_REPO:-https://github.com/Autonomy-Logic/EtherDOG.git}"
# A release tag: the runtime is tested against this EtherDOG and no other.
ETHERDOG_REF="${ETHERDOG_REF:-v1.0.0}"

build_etherdog() {
    local src="${ETHERDOG_SRC:-}"
    if [ -z "$src" ] && [ -f "$OPENPLC_DIR/etherdog/CMakeLists.txt" ]; then
        src="$OPENPLC_DIR/etherdog"
    fi
    if [ -z "$src" ]; then
        src="$OPENPLC_DIR/third_party/etherdog"
        if [ -d "$src/.git" ]; then
            log_info "Updating EtherDOG ($ETHERDOG_REF)..."
            if ! { git -C "$src" fetch --quiet --depth 1 origin "$ETHERDOG_REF" &&
                   git -C "$src" checkout --quiet --force FETCH_HEAD &&
                   git -C "$src" submodule update --quiet --init --recursive --depth 1; }; then
                log_warning "Could not update EtherDOG; building the existing copy."
            fi
        elif [ ! -f "$src/CMakeLists.txt" ]; then
            log_info "Fetching EtherDOG ($ETHERDOG_REF) from $ETHERDOG_REPO..."
            rm -rf "$src"
            mkdir -p "$(dirname "$src")"
            if ! git clone --quiet --depth 1 --branch "$ETHERDOG_REF" --recurse-submodules \
                    --shallow-submodules "$ETHERDOG_REPO" "$src"; then
                log_warning "Could not fetch EtherDOG; EtherCAT will be unavailable."
                return 0
            fi
        fi
    fi

    log_info "Building EtherDOG from $src..."
    local build_dir="$src/build"
    if ! cmake -S "$src" -B "$build_dir" -DCMAKE_BUILD_TYPE=Release >/dev/null ||
       ! cmake --build "$build_dir" -j"$(nproc 2>/dev/null || echo 2)"; then
        log_warning "EtherDOG build failed; EtherCAT will be unavailable."
        return 0
    fi

    local exe="$build_dir/etherdog"
    [ -f "$exe.exe" ] && exe="$exe.exe"
    mkdir -p "$OPENPLC_DIR/build"
    cp "$exe" "$OPENPLC_DIR/build/"
    log_success "EtherDOG installed to $OPENPLC_DIR/build/$(basename "$exe")"
}

# Setup runtime directory (needed for both Linux and Docker)
# On MSYS2, use /run/runtime which maps to the MSYS2 installation directory
if is_msys2; then
    mkdir -p /run/runtime 2>/dev/null || true
    chmod 775 /run/runtime 2>/dev/null || true
else
    mkdir -p /var/run/runtime
    chmod 775 /var/run/runtime 2>/dev/null || true  # Ignore permission errors in Docker

    # Create persistent data directory for native Linux installs
    # This directory stores .env and database files that must survive reboot
    # In Docker, /var/run/runtime is mounted as a persistent volume instead
    if has_systemd_support; then
        mkdir -p /var/lib/openplc-runtime
        chmod 755 /var/lib/openplc-runtime
        log_info "Created persistent data directory at /var/lib/openplc-runtime"
        if bash "$OPENPLC_DIR/scripts/hardware-id.sh" --store /var/lib/openplc-runtime/hardware-id; then
            log_info "Hardware ID: $(head -n 1 /var/lib/openplc-runtime/hardware-id)"
        else
            log_warning "No hardware ID can be derived on this device; runtime licences cannot be bound to it."
        fi
    fi
fi

# Make scripts executable
chmod +x "$OPENPLC_DIR/install.sh" 2>/dev/null || true
chmod +x "$OPENPLC_DIR/scripts/"* 2>/dev/null || true
chmod +x "$OPENPLC_DIR/start_openplc.sh" 2>/dev/null || true

# Creates the runtime venv and one venv per Python plugin with requirements.
setup_venvs() {
    python3 -m venv "$VENV_DIR"
    "$VENV_DIR/bin/python3" -m pip install --upgrade pip setuptools wheel
    "$VENV_DIR/bin/python3" -m pip install -r "$OPENPLC_DIR/requirements.txt"
    "$VENV_DIR/bin/python3" -m pip install -e .

    echo "Dependencies installed..."
    echo "Virtual environment created at $VENV_DIR"

    setup_plugin_venvs
}

# Compiles the runtime core, the native plugins and EtherDOG, then writes the installation marker.
compile_runtime() {
    echo "Compiling OpenPLC..."
    if ! compile_plc; then
        echo "ERROR: Build process failed!" >&2
        echo "Please check the error messages above for details." >&2
        exit 1
    fi
    echo "Build process completed successfully!"

    # Build native plugins after main compilation
    echo "Building native plugins..."
    build_native_plugins

    echo "Building EtherDOG (EtherCAT master service)..."
    build_etherdog

    # Create installation marker (must be done before starting the service)
    touch "$OPENPLC_DIR/.installed"
    echo "Installation completed at $(date)" > "$OPENPLC_DIR/.installed"
}

if step_selected deps; then
    install_dependencies
fi
if step_selected venvs; then
    setup_venvs
fi
if step_selected compile; then
    compile_runtime
fi

if ! full_install; then
    echo "Install steps completed: ${NATIVE_STEPS[*]}"
    exit 0
fi

SYSTEMD_SERVICE_INSTALLED=0
if has_systemd_support; then
    log_info "Systemd detected. Installing OpenPLC Runtime service..."
    if install_systemd_service; then
        SYSTEMD_SERVICE_INSTALLED=1
    else
        log_warning "Failed to install systemd service. You can start the runtime manually."
    fi
else
    log_info "Systemd not available. Skipping service installation."
fi

echo ""
echo "OpenPLC Runtime v4 is ready to use."
echo ""

if [ "$SYSTEMD_SERVICE_INSTALLED" -eq 1 ]; then
    echo "The OpenPLC Runtime service has been installed and started."
    echo "The runtime will automatically start on system boot."
    echo ""
    echo "Useful commands:"
    echo "  sudo systemctl status openplc-runtime   - Check service status"
    echo "  sudo systemctl stop openplc-runtime     - Stop the service"
    echo "  sudo systemctl start openplc-runtime    - Start the service"
    echo "  sudo systemctl restart openplc-runtime  - Restart the service"
    echo "  sudo journalctl -u openplc-runtime -f   - View service logs"
else
    echo "To start the OpenPLC Runtime v4, run:"
    echo "sudo ./start_openplc.sh"
fi

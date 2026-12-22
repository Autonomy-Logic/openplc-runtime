# OpenPLC Runtime - Windows Installer

This directory contains the infrastructure for building a Windows installer for OpenPLC Runtime using MSYS2 and Inno Setup.

## Overview

The Windows installer bundles a complete MSYS2 environment with all required dependencies (GCC, Python, etc.) so users can run OpenPLC Runtime on Windows without needing to install any additional software.

## Files

- `setup.iss` - Inno Setup script that creates the Windows installer
- `StartOpenPLC.bat` - Windows launcher script that starts the runtime inside MSYS2
- `provision-msys2.sh` - Script to install packages and configure MSYS2 (used during CI build)
- `msys2-packages.lock` - The MSYS2 packages the installer bundles, one `<sha256>  <file>` per line
- `install-msys2-packages.sh` - Downloads the packages of the lock from the MSYS2 repository, checks them and installs them

## Building the Installer

### Automated Build (GitHub Actions)

The installer is automatically built by GitHub Actions when:
- A tag starting with `v` is pushed (e.g., `v4.0.0`)
- The workflow is manually triggered via `workflow_dispatch`

The workflow:
1. Extracts a pinned MSYS2 base on a Windows runner (`MSYS2_BASE_RELEASE`, checked against
   `MSYS2_BASE_SHA256`)
2. Installs the exact packages listed in `msys2-packages.lock` (GCC, Python, CMake, etc.) with
   `install-msys2-packages.sh`, each checked against its SHA-256, and stops when the Python it gets
   is not the version named by `BUNDLED_PYTHON`
3. Builds the OpenPLC Runtime with `install.sh --native`, and stops when that changed any MSYS2
   package (`pacman -Q` before and after)
4. Creates a Python virtual environment with all dependencies
5. Packages everything into an Inno Setup installer
6. Uploads the installer to GitHub Releases (for tag pushes)

### Pinned MSYS2 versions

MSYS2 is a rolling distribution: it ships one version of each package at a time and replaces it
without notice. The installer build takes nothing from the current state of the distribution. The
base (`MSYS2_BASE_RELEASE`, `MSYS2_BASE_FILE` and `MSYS2_BASE_SHA256` in the workflow) and every
package (`msys2-packages.lock`) are fixed, so two builds of the same commit bundle the same MSYS2,
the same compiler and the same Python.

To move to newer versions, change them together in one commit:

1. Set the three `MSYS2_BASE_*` values to a release of
   https://github.com/msys2/msys2-installer/releases (the `.sfx.exe` file and its SHA-256).
2. Replace the lines of `msys2-packages.lock` with the new package files of
   https://repo.msys2.org/msys/x86_64/ and their SHA-256. The list must hold the packages
   `install.sh --native` asks for and everything they depend on that the base does not have;
   `pacman -U` refuses the list when a dependency is missing.
3. Set `BUNDLED_PYTHON` to the Python minor version of the lock, and check that every plugin's
   `requirements.txt` has releases for it (`asyncua` in the OPC-UA plugin is chosen by Python
   version).

### Manual Build

To build the installer manually on a Windows machine:

These steps take the current MSYS2 packages, not the pinned ones. For the versions the released
installer bundles, start from the pinned base and run `windows/install-msys2-packages.sh` in place of
the `pacman` commands of step 2.

1. Install MSYS2 from https://www.msys2.org/
2. Open MSYS2 MSYS terminal and run:
   ```bash
   pacman -Syu --noconfirm
   pacman -S --noconfirm base-devel gcc make cmake pkg-config openssl-devel python python-pip git sqlite3
   ```
3. Clone and build OpenPLC Runtime:
   ```bash
   git clone https://github.com/Autonomy-Logic/openplc-runtime.git
   cd openplc-runtime
   python3 -m venv venvs/runtime
   ./venvs/runtime/bin/python3 -m pip install -r requirements.txt
   ./venvs/runtime/bin/python3 -m pip install -e .
   mkdir build && cd build && cmake .. && make
   ```
4. Install Inno Setup from https://jrsoftware.org/isinfo.php
5. Create the payload directory structure:
   ```
   windows/
     payload/
       msys64/     <- Copy your MSYS2 installation here
       openplc-runtime/  <- Copy the runtime files here
   ```
6. Run Inno Setup compiler:
   ```
   "C:\Program Files (x86)\Inno Setup 6\ISCC.exe" windows\setup.iss
   ```

## Installation

The installer creates a per-user installation (no admin rights required) at:
```
%LOCALAPPDATA%\OpenPLC Runtime\
```

This includes:
- `msys64/` - Complete MSYS2 environment
- `openplc-runtime/` - OpenPLC Runtime files
- `StartOpenPLC.bat` - Launcher script

## Usage

After installation, users can:
1. Use the Start Menu shortcut "Start OpenPLC Runtime"
2. Or run `StartOpenPLC.bat` directly

The runtime will start and be accessible at https://localhost:8443

## Size Considerations

The installer is large (~500MB-1GB compressed) because it includes:
- Complete MSYS2 environment
- GCC toolchain (needed for compiling PLC programs)
- Python with all dependencies
- OpenPLC Runtime

To reduce size, the build process:
- Cleans pacman package cache
- Removes unnecessary log files
- Excludes test files and development tools

## Troubleshooting

### Runtime fails to start
- Ensure the installation path does not contain spaces
- Try running as administrator if permission issues occur
- Check that antivirus is not blocking MSYS2 executables

### Compilation errors
- The GCC toolchain is bundled with the installer
- If compilation fails, check that the build directory exists

### Socket errors
- The runtime uses Unix domain sockets via MSYS2
- Ensure no other instance is running
- Check that the `/run/runtime` directory exists in MSYS2

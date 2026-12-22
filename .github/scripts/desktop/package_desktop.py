#!/usr/bin/env python3
"""Assemble desktop packages from native Go backend and UI build artifacts."""

from __future__ import annotations

import argparse
from datetime import datetime, timezone
import os
from pathlib import Path
import plistlib
import re
import shutil
import stat
import subprocess
import tempfile
import zipfile


ROOT = Path(__file__).resolve().parents[3]
SERVICES = ROOT / "runtime" / "services"
WINDOWS_LOGO = ROOT / "ui" / "windows" / "logo.png"
MACOS_ICON = ROOT / "ui" / "apple" / "macos" / "AppIcon.icns"
MACOS_PRIVACY_MANIFEST = ROOT / "ui" / "apple" / "macos" / "PrivacyInfo.xcprivacy"
LINUX_INSTALLER = ROOT / "ui" / "linux" / "installer"
VERSION_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+$")
ZIP_DATE = (1980, 1, 1, 0, 0, 0)


def fail(message: str) -> "NoReturn":
    raise SystemExit(f"[!] {message}")


def required(path: Path, *, executable: bool = False) -> Path:
    if not path.is_file():
        fail(f"required desktop payload is missing: {path}")
    if executable and not os.access(path, os.X_OK):
        fail(f"required desktop payload is not executable: {path}")
    return path


def copy_file(source: Path, destination: Path, *, executable: bool = False) -> None:
    required(source, executable=executable)
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source, destination)
    mode = destination.stat().st_mode
    if executable:
        mode |= stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH
    destination.chmod(mode)


def copy_directory(source: Path, destination: Path) -> None:
    if not source.is_dir():
        fail(f"required directory is missing: {source}")
    for path in sorted(source.rglob("*")):
        if path.is_symlink():
            fail(f"directory contains an unexpected symbolic link: {path}")
        if path.is_file():
            target = destination / path.relative_to(source)
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(path, target)
            target.chmod(path.stat().st_mode)


def copy_license_documents(destination: Path) -> None:
    for name in ("LICENSE", "THIRD_PARTY_NOTICES"):
        copy_file(ROOT / name, destination / name)
    copy_directory(ROOT / "LICENSES", destination / "LICENSES")


def normalize_macos_payload_permissions(bundle: Path) -> None:
    """Public app data is readable and directories/executables traversable by users."""
    for path in (bundle, *sorted(bundle.rglob("*"))):
        if path.is_symlink():
            fail(f"unexpected symbolic link in unsigned macOS payload: {path}")
        path.chmod(0o755 if path.is_dir() or path.stat().st_mode & 0o111 else 0o644)


def write_zip(root: Path, output: Path) -> None:
    output.parent.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(output, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        for path in sorted(root.rglob("*")):
            if not path.is_file():
                continue
            relative = path.relative_to(root).as_posix()
            info = zipfile.ZipInfo(relative, ZIP_DATE)
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = (path.stat().st_mode & 0xFFFF) << 16
            archive.writestr(info, path.read_bytes())


def stage_windows_icon(published: Path, destination: Path) -> None:
    required(published)
    required(WINDOWS_LOGO)
    try:
        from PIL import Image
    except ImportError as error:
        fail(f"Pillow is required to check the Windows icon: {error}")
    try:
        with Image.open(WINDOWS_LOGO) as source:
            logo = source.convert("RGBA")
        if logo.getchannel("A").getextrema() != (0, 255):
            fail(f"expected a transparent background and opaque details in {WINDOWS_LOGO}")
        sizes = [(n, n) for n in (16, 32, 64, 128, 256)]
        # Regenerate ui/windows/DobbyVPN.Windows/app.ico with logo.save(path, format="ICO", sizes=sizes).
        with Image.open(published, formats=["ICO"]) as icon:
            if icon.info["sizes"] != set(sizes):
                fail(f"unexpected Windows icon sizes in {published}")
            for size in sizes:
                icon.size = size
                if icon.convert("RGBA").tobytes() != logo.resize(size, Image.Resampling.LANCZOS).tobytes():
                    fail(f"regenerate app.ico from {WINDOWS_LOGO}: {size} differs")
    except Exception as error:
        fail(f"could not check the Windows icon: {error}")

    # Keep one loose copy at the existing MSI path, using the same bytes as the WinUI build.
    destination.parent.mkdir(parents=True, exist_ok=True)
    published.replace(destination)


def package_windows(version: str, output: Path, source: Path) -> None:
    with tempfile.TemporaryDirectory(prefix="dobbyvpn-desktop-windows-") as temporary:
        root = Path(temporary)
        binary = root / "bin"
        copy_directory(source / "frontend", binary)
        for name in ("DobbyVPN.exe", "DobbyVPN.dll", "dobby-cli.exe", "dobbyvpn-backend.exe", "dobby_bridge.dll", "wintun.dll"):
            staged = source / name
            if staged.exists():
                copy_file(staged, binary / name, executable=False)
        for name in ("dobby-cli.exe", "dobbyvpn-backend.exe", "dobby_bridge.dll", "wintun.dll"):
            required(binary / name)
        required(binary / "DobbyVPN.exe")
        stage_windows_icon(binary / "app.ico", root / "app" / "app.ico")
        copy_license_documents(root / "app" / "licenses")
        write_zip(root, output / f"dobby-vpn-{version}-windows-amd64.zip")


def package_macos(version: str, output: Path, *, arch: str, source: Path, debug: bool = False) -> None:
    with tempfile.TemporaryDirectory(prefix=f"dobbyvpn-desktop-macos-{arch}-") as temporary:
        root = Path(temporary)
        bundle = root / "Dobby VPN.app"
        contents = bundle / "Contents"
        executable = contents / "MacOS" / "DobbyVPNMacApp"
        resources = contents / "Resources"
        copy_file(source / "DobbyVPNMacApp", executable, executable=True)
        copy_file(source / "dobbyvpn-backend", resources / "dobbyvpn-backend", executable=True)
        copy_file(source / "dobby-cli", resources / "dobby-cli", executable=True)
        from macos_extensions import stage
        # sysextd keeps the existing executable when both version strings
        # match. Give each package build, including Debug, its own identity.
        built = datetime.now(timezone.utc)
        seconds = built.hour * 3600 + built.minute * 60 + built.second
        build_version = f"{built.year}.{built.timetuple().tm_yday}.{seconds * 2 + int(not debug)}"
        stage(contents, source, version, build_version)
        copy_file(MACOS_ICON, resources / "AppIcon.icns")
        copy_file(MACOS_PRIVACY_MANIFEST, resources / "PrivacyInfo.xcprivacy")
        copy_license_documents(resources / "licenses")
        if debug:
            copy_directory(source / "DebugSymbols", resources / "DebugSymbols")
        info = {
            "CFBundleDisplayName": "Dobby VPN",
            "CFBundleExecutable": "DobbyVPNMacApp",
            "CFBundleIconFile": "AppIcon",
            "CFBundleIdentifier": "vpn.dobby.desktop",
            "CFBundleName": "Dobby VPN",
            "CFBundleURLTypes": [{"CFBundleURLName": "DobbyVPN", "CFBundleURLSchemes": ["dobbyvpn"]}],
            "CFBundlePackageType": "APPL",
            "CFBundleShortVersionString": version,
            "CFBundleVersion": build_version,
            "DobbySourceCommit": os.environ.get("GITHUB_SHA", "N/A"),
            "LSMinimumSystemVersion": "13.0",
        }
        with (contents / "Info.plist").open("wb") as handle:
            plistlib.dump(info, handle, sort_keys=True)
        normalize_macos_payload_permissions(bundle)
        write_zip(root, output / f"dobby-vpn-{version}-mac-{arch}.zip")


def write_linux_control(debian: Path, version: str) -> None:
    debian.mkdir(parents=True, exist_ok=True)
    (debian / "control").write_text(
        required(LINUX_INSTALLER / "control").read_text(encoding="utf-8").replace("@VERSION@", version),
        encoding="utf-8",
    )
    for name in ("preinst", "postinst", "prerm", "postrm"):
        copy_file(LINUX_INSTALLER / name, debian / name, executable=True)


def package_linux(version: str, output: Path, source: Path) -> None:
    with tempfile.TemporaryDirectory(prefix="dobbyvpn-desktop-linux-") as temporary:
        root = Path(temporary)
        app = root / "opt" / "dobbyvpn"
        copy_file(source / "dobbyvpn-backend", app / "bin" / "dobbyvpn-backend", executable=True)
        copy_file(source / "dobby-cli", app / "bin" / "dobby-cli", executable=True)
        copy_license_documents(root / "usr" / "share" / "doc" / "dobbyvpn")
        for name in ("libdobby_bridge.so", "libc++.so.1", "libc++abi.so.1"):
            copy_file(source / name, app / "lib" / name)

        unit = root / "usr" / "lib" / "systemd" / "system" / "dobbyvpn.service"
        copy_file(LINUX_INSTALLER / "dobbyvpn.service", unit)
        link = root / "usr" / "local" / "bin" / "dobby-cli"
        link.parent.mkdir(parents=True, exist_ok=True)
        link.symlink_to("/opt/dobbyvpn/bin/dobby-cli")
        write_linux_control(root / "DEBIAN", version)
        output_path = output / f"dobby-vpn_{version}_amd64.deb"
        output_path.parent.mkdir(parents=True, exist_ok=True)
        try:
            subprocess.run(
                [
                    "dpkg-deb",
                    "--build",
                    "--root-owner-group",
                    "-Zxz",
                    "-z9",
                    "-Sextreme",
                    "--threads-max=1",
                    str(root),
                    str(output_path),
                ],
                check=True,
                text=True,
                env={**os.environ, "SOURCE_DATE_EPOCH": "0"},
            )
        except FileNotFoundError:
            fail("dpkg-deb is required to build the Linux package")


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="Package native DobbyVPN desktop payloads.")
    parser.add_argument("--version", required=True, help="Marketing version x.y.z")
    parser.add_argument("--debug", action="store_true")
    parser.add_argument("--output", type=Path, default=ROOT / "output")
    parser.add_argument("--staging-root", type=Path, default=SERVICES)
    parser.add_argument(
        "--platform",
        choices=("all", "linux", "windows", "macos"),
        default="all",
        help="Build all desktop archives or only one platform archive.",
    )
    parser.add_argument(
        "--arch",
        choices=("amd64", "arm64", "aarch64", "x86_64", "universal"),
        help="One macOS architecture when --platform=macos.",
    )
    return parser.parse_args()


def main() -> None:
    args = parse_args()
    if not VERSION_RE.fullmatch(args.version):
        fail("--version must be a numeric x.y.z version")
    output = args.output.resolve()
    staging = args.staging_root.resolve()
    if args.platform == "all":
        if args.arch is not None:
            fail("--arch is valid only with --platform=macos")
        package_windows(args.version, output, staging / "windows-amd64")
        package_macos(args.version, output, arch="aarch64", source=staging / "macos-arm64", debug=args.debug)
        package_macos(args.version, output, arch="amd64", source=staging / "macos-amd64", debug=args.debug)
        package_linux(args.version, output, staging / "linux-amd64")
    elif args.platform == "linux":
        if args.arch not in (None, "amd64"):
            fail("Linux desktop packages are supported only for amd64")
        package_linux(args.version, output, staging / "linux-amd64")
    elif args.platform == "windows":
        if args.arch not in (None, "amd64"):
            fail("Windows desktop packages are supported only for amd64")
        package_windows(args.version, output, staging / "windows-amd64")
    elif args.platform == "macos":
        if args.arch is None:
            fail("--arch is required with --platform=macos")
        if args.arch == "universal":
            package_macos(args.version, output, arch="universal", source=staging / "macos-universal", debug=args.debug)
        elif args.arch in {"arm64", "aarch64"}:
            package_macos(args.version, output, arch="aarch64", source=staging / "macos-arm64", debug=args.debug)
        else:
            package_macos(args.version, output, arch="amd64", source=staging / "macos-amd64", debug=args.debug)
    print(f"[+] Wrote desktop packages to {output}")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Derive the complete public package inventory for a release version."""
from __future__ import annotations

from version_metadata import parse_version


_ASSET_NAMES = (
    "DobbyVPN-v{version}-android-provenance.json",
    "DobbyVPN-v{version}-sign.apk",
    "dobbyVPN-android.apk",
    "DobbyVPN-v{version}-unsign.apk",
    "version.txt",
    "dobbyVPN-linux.deb",
    "dobbyVPN-windows-amd64.msi",
    "dobbyVPN-linux-debug.deb",
    "dobbyVPN-windows-amd64-debug.msi",
    "DobbyVPN.xcarchive-debug.tar.gz",
    "DobbyVPN-v{version}-debug.apk",
    "DobbyVPN-v{version}-build-identity.json",
)


def macos_package_names(version: str) -> tuple[str, ...]:
    value = parse_version(version)
    release = (value.major, value.minor, value.maintenance)
    architectures = ("universal",) if release >= (1, 5, 16) else ("aarch64", "amd64")
    return tuple(
        f"dobbyVPN-macos-{arch}{suffix}.pkg"
        for arch in architectures for suffix in ("", "-debug")
    )


def expected_assets(version: str) -> tuple[str, ...]:
    return tuple(sorted((*macos_package_names(version), *(name.format(version=version) for name in _ASSET_NAMES))))

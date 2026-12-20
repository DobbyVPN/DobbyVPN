#!/usr/bin/env python3
"""Parse VERSION and derive the stable Android version code."""

from __future__ import annotations

import argparse
from dataclasses import dataclass
from pathlib import Path
import re


VERSION_RE = re.compile(r"(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
CONTROL_RE = re.compile(r"[\x00-\x1f\x7f-\x9f\u2028\u2029]")
ANDROID_MAX_VERSION_CODE = 2_100_000_000


@dataclass(frozen=True)
class VersionMetadata:
    major: int
    minor: int
    maintenance: int

    @property
    def version_name(self) -> str:
        return f"{self.major}.{self.minor}.{self.maintenance}"

    @property
    def android_version_code(self) -> int:
        return self.major * 1_000_000 + self.minor * 1_000 + self.maintenance

    def outputs(self) -> dict[str, str]:
        return {
            "major": str(self.major),
            "minor": str(self.minor),
            "maintenance": str(self.maintenance),
            "version_name": self.version_name,
            "android_version_code": str(self.android_version_code),
        }

    def update_document(self) -> str:
        """Return the exact document consumed by the HTTP version updater."""
        return f"versionCode={self.android_version_code}\nversionName={self.version_name}\n"


def _lf_lines(content: str) -> list[str]:
    """Split only at LF, preserving embedded controls for validation."""
    return [line[:-1] if line.endswith("\r") else line for line in content.split("\n")]


def parse_version(raw: str) -> VersionMetadata:
    lines = _lf_lines(raw)
    if any(CONTROL_RE.search(line) for line in lines):
        raise ValueError("version must not contain control characters or line separators")
    value = "\n".join(lines).strip()
    match = VERSION_RE.fullmatch(value)
    if not match:
        raise ValueError("version must use canonical X.Y.Z numeric format")

    metadata = VersionMetadata(*(int(part) for part in match.groups()))
    if metadata.minor >= 1_000 or metadata.maintenance >= 1_000:
        raise ValueError("minor and maintenance components must be below 1000")
    if not 1 <= metadata.android_version_code <= ANDROID_MAX_VERSION_CODE:
        raise ValueError("derived Android versionCode is outside the supported range")
    return metadata


def check_android_gradle(metadata: VersionMetadata, properties: str) -> None:
    """Require exactly one canonical assignment of each derived version key."""
    expected = {
        "versionName": f"versionName={metadata.version_name}",
        "versionCode": f"versionCode={metadata.android_version_code}",
    }
    seen: set[str] = set()
    for line in _lf_lines(properties):
        match = re.match(r"(versionName|versionCode)(?:\s|[=:]|$)", line.lstrip())
        if match is None:
            continue
        key = match[1]
        if CONTROL_RE.search(line) or key in seen or line != expected[key]:
            raise ValueError(f"Android {key} must occur exactly once as {expected[key]}")
        seen.add(key)
    if seen != expected.keys():
        raise ValueError("Android properties must define versionName and versionCode exactly once")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser()
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--version")
    source.add_argument("--version-file", type=Path)
    parser.add_argument("--github-output", type=Path)
    parser.add_argument("--field", choices=VersionMetadata(1, 2, 3).outputs())
    parser.add_argument("--update-file", type=Path, help="write the HTTP version update document")
    parser.add_argument("--check-android-gradle", type=Path, help="check Android version properties against VERSION")
    args = parser.parse_args(argv)

    # Text-mode universal newlines would hide embedded CR property separators.
    raw = args.version if args.version is not None else args.version_file.read_bytes().decode("utf-8")
    metadata = parse_version(raw)
    if args.check_android_gradle:
        check_android_gradle(metadata, args.check_android_gradle.read_bytes().decode("utf-8"))
    outputs = metadata.outputs()

    if args.update_file:
        args.update_file.write_text(metadata.update_document(), encoding="utf-8")

    if args.github_output:
        with args.github_output.open("a", encoding="utf-8") as output:
            for key, value in outputs.items():
                output.write(f"{key}={value}\n")
    if args.field:
        print(outputs[args.field])
    elif not args.github_output:
        for key, value in outputs.items():
            print(f"{key}={value}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

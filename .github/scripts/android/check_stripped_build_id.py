#!/usr/bin/env python3
"""Check Gradle's shipped Android libraries and paired symbols before upload."""
import argparse
import hashlib
from pathlib import Path
import shutil
import sys
import tempfile
import zipfile

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "release"))
from symbol_manifest import elf_build_id, elf_sections, normalize_android_build_id, sha256_of
from verify_android_native_payloads import ANDROID_ABIS


def verify(build_dir: Path, apk: Path) -> None:
    with tempfile.TemporaryDirectory(prefix="android-build-id-") as temporary, zipfile.ZipFile(apk) as archive:
        for abi in ANDROID_ABIS:
            relative = Path(abi) / "libdobby_vpn.so"
            stripped = build_dir / "generated/go-libs-stripped/release" / relative
            symbols = build_dir / "generated/go-symbols/release" / relative
            kept = elf_sections(symbols)
            if not all(kept.get(section) for section in (".debug_info", ".symtab")):
                raise ValueError(f"{abi}: retained symbols lack debug information")
            observed = elf_build_id(stripped)
            # Recalculate on copies: the check must reject a missing Gradle
            # normalization step, never repair the outputs it is verifying.
            probe = Path(temporary)
            shipped_copy, symbols_copy = probe / "shipped.so", probe / "symbols.so"
            shutil.copyfile(stripped, shipped_copy)
            shutil.copyfile(symbols, symbols_copy)
            expected = normalize_android_build_id(shipped_copy, symbols_copy)
            if observed != expected:
                raise ValueError(f"{abi}: Gradle output has an unnormalized GNU build ID")
            entry = f"lib/{abi}/libdobby_vpn.so"
            with archive.open(entry) as stream:
                packaged = hashlib.file_digest(stream, "sha256").hexdigest()
            if packaged != sha256_of(stripped):
                raise ValueError(f"{abi}: APK library differs from normalized Gradle output")
            print(f"{abi}: Gradle symbols and APK share normalized GNU build ID {expected}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--build-dir", type=Path, default=Path("ui/android/app/build"))
    parser.add_argument("--apk", type=Path, required=True)
    args = parser.parse_args()
    verify(args.build_dir, args.apk)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

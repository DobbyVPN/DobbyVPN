#!/usr/bin/env python3
"""Fail early if discarded debug data changes the shipped GNU build ID."""
from pathlib import Path
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "release"))
from symbol_manifest import elf_build_id, normalize_android_build_id


def main():
    with tempfile.TemporaryDirectory(prefix="android-build-id-") as temporary:
        root = Path(temporary)
        shipped = []
        for name in ("first", "second"):
            source = root / (name + ".c")
            source.write_text("int dobby_build_id_probe(void) { return 7; }\n")
            symbols, stripped = root / (name + ".so"), root / (name + "-stripped.so")
            subprocess.run(["cc", "-g", "-shared", "-fPIC", "-Wl,--build-id=sha1", str(source), "-o", str(symbols)], check=True)
            subprocess.run(["strip", "--strip-all", "-o", str(stripped), str(symbols)], check=True)
            normalize_android_build_id(stripped, symbols)
            if elf_build_id(stripped) != elf_build_id(symbols):
                raise ValueError("stripped and symbol build IDs differ")
            shipped.append(stripped.read_bytes())
        if shipped[0] != shipped[1]:
            raise ValueError("discarded debug inputs changed stripped ELF bytes or GNU build ID")
    print("Stripped GNU build ID is independent of debug inputs")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

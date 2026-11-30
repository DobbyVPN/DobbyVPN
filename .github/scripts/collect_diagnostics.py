#!/usr/bin/env python3
"""Build one complete, binary-safe diagnostics directory."""

from __future__ import annotations

import argparse
import hashlib
import json
import mimetypes
import os
from pathlib import Path
import sys


_TEXT_SUFFIXES = frozenset({".json", ".jsonl", ".log", ".txt", ".out", ".err", ".xml", ".md"})


class CollectionError(RuntimeError):
    pass


def _sha256(payload: bytes) -> str:
    return hashlib.sha256(payload).hexdigest()


def _looks_text(path: Path, payload: bytes) -> bool:
    if path.suffix.lower() in _TEXT_SUFFIXES:
        return True
    if b"\x00" in payload:
        return False
    try:
        payload.decode("utf-8")
    except UnicodeDecodeError:
        return False
    return True


def _forward_text_payload(relative: Path, payload: bytes) -> None:
    """Forward the exact stored bytes with path boundaries on stderr."""
    path = relative.as_posix()
    stream = sys.stderr
    binary = getattr(stream, "buffer", None)
    if binary is not None:
        binary.write(f"[diagnostic path={path} stream=text begin]\n".encode("utf-8"))
        binary.write(payload)
        if payload and not payload.endswith(b"\n"):
            binary.write(b"\n")
        binary.write(f"[diagnostic path={path} stream=text end]\n".encode("utf-8"))
        binary.flush()
        return
    rendered = payload.decode("utf-8", errors="backslashreplace")
    stream.write(f"[diagnostic path={path} stream=text begin]\n")
    stream.write(rendered)
    if rendered and not rendered.endswith("\n"):
        stream.write("\n")
    stream.write(f"[diagnostic path={path} stream=text end]\n")
    stream.flush()


def _source_files(source: Path, errors: list[Exception]) -> list[Path]:
    """Enumerate every regular file and fail visibly on unreadable folders."""

    pending = [source]
    files: list[Path] = []
    while pending:
        directory = pending.pop()
        try:
            with os.scandir(directory) as entries:
                for entry in entries:
                    path = Path(entry.path)
                    if entry.is_symlink():
                        errors.append(CollectionError(
                            f"diagnostics source contains a symlink: {path}"
                        ))
                        continue
                    if entry.is_dir(follow_symlinks=False):
                        pending.append(path)
                    elif entry.is_file(follow_symlinks=False):
                        files.append(path)
        except OSError as error:
            error.add_note(f"diagnostics source directory could not be read: {directory}")
            errors.append(error)
    return sorted(files)


def collect(sources: list[Path], output: Path, *, partial_setup: bool = False) -> list[dict[str, object]]:
    if output.exists():
        raise CollectionError("diagnostics output already exists")
    output_resolved = output.resolve()
    output.mkdir(mode=0o700, parents=True)
    output.chmod(0o700)
    records: list[dict[str, object]] = []
    seen_destinations: set[Path] = set()
    errors: list[Exception] = []
    for source in sources:
        if partial_setup:
            try:
                source.lstat()
            except FileNotFoundError:
                continue
            except OSError as error:
                error.add_note(f"diagnostics source could not be inspected: {source}")
                errors.append(error)
                continue
        if not source.is_dir() or source.is_symlink():
            errors.append(CollectionError(f"diagnostics source is unavailable: {source}"))
            continue
        source_resolved = source.resolve()
        if output_resolved == source_resolved or output_resolved.is_relative_to(source_resolved):
            raise CollectionError("diagnostics output must not be inside a source directory")
        for path in _source_files(source, errors):
            relative = Path(source.name) / path.relative_to(source)
            destination = output / relative
            if destination in seen_destinations:
                raise CollectionError(f"diagnostics sources overlap at {relative}")
            seen_destinations.add(destination)
            try:
                try:
                    payload = path.read_bytes()
                except OSError as error:
                    raise CollectionError(
                        f"diagnostics source file could not be read: {relative}"
                    ) from error
                if path.suffix.lower() == ".png":
                    kind = "binary"
                    mime = "image/png"
                    stored = payload
                elif _looks_text(path, payload):
                    kind = "text"
                    mime = mimetypes.guess_type(path.name)[0] or "text/plain"
                    stored = payload
                else:
                    kind = "binary"
                    mime = mimetypes.guess_type(path.name)[0] or "application/octet-stream"
                    stored = payload
                if kind == "text" and os.environ.get("DOBBY_COLLECT_VERBOSE_STDERR") == "1":
                    _forward_text_payload(relative, stored)
                destination.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                destination.write_bytes(stored)
                destination.chmod(0o600)
                try:
                    if destination.read_bytes() != stored:
                        raise CollectionError(f"diagnostics transfer verification failed: {relative}")
                except OSError as error:
                    raise CollectionError(f"diagnostics transfer verification failed: {relative}") from error
                record: dict[str, object] = {
                    "path": relative.as_posix(),
                    "kind": kind,
                    "mime_type": mime,
                    "mime": mime,
                    "bytes": len(stored),
                    "line_count": (stored.count(b"\n") + int(bool(stored) and not stored.endswith(b"\n"))) if kind == "text" else None,
                    "sha256": _sha256(stored),
                }
                records.append(record)
                print(json.dumps(record, sort_keys=True))
            except (OSError, CollectionError) as error:
                error.add_note(f"diagnostics file: {relative}")
                errors.append(error)
    manifest = {"schema": 4, "files": records}
    manifest_path = output / "manifest.json"
    try:
        manifest_path.write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        manifest_path.chmod(0o600)
    except OSError as error:
        error.add_note(f"diagnostics manifest: {manifest_path}")
        errors.append(error)
    if errors:
        raise CollectionError("diagnostics collection encountered failures") from ExceptionGroup(
            "diagnostic collection failures", errors,
        )
    if not records and not partial_setup:
        raise CollectionError("diagnostics sources contain no readable files")
    return records


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, action="append", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--partial-setup", action="store_true",
                        help="allow uncreated or empty sources when input setup failed")
    args = parser.parse_args(argv)
    collect(args.source, args.output, partial_setup=args.partial_setup)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

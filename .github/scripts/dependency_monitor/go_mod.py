"""Read the Go directives this monitor needs without loading the Go module."""

import re

from github import Inconclusive

TOKEN = re.compile(r'//.*$|"(?:[^"\\]|\\.)*"|=>|[()]|(?:[^\s()"/`]|/(?!/))+')
ESCAPE = re.compile(rb"\\(?:x[0-9a-fA-F]{2}|[0-7]{3}|u[0-9a-fA-F]{4}|U[0-9a-fA-F]{8}|.)")
SIMPLE_ESCAPES = {
    b"a": b"\a", b"b": b"\b", b"f": b"\f", b"n": b"\n", b"r": b"\r",
    b"t": b"\t", b"v": b"\v", b'"': b'"', b"\\": b"\\",
}


def unquote(token):
    def decode_escape(match):
        escape = match[0][1:]
        if len(escape) == 1:
            return SIMPLE_ESCAPES[escape]
        if escape.startswith(b"x"):
            return bytes([int(escape[1:], 16)])
        if escape.startswith((b"u", b"U")):
            code_point = int(escape[1:], 16)
            if code_point > 0x10FFFF:
                raise ValueError("invalid Unicode code point")
            return chr(code_point).encode()
        return bytes([int(escape, 8)])

    try:
        # Go hex and octal escapes emit bytes. Decode only after joining them.
        return ESCAPE.sub(decode_escape, token[1:-1].encode()).decode(errors="surrogateescape")
    except (KeyError, ValueError):
        raise Inconclusive("unsupported go.mod quoted token") from None


def parse(text):
    directives = {"require": [], "replace": [], "module": [], "go": []}
    block = None
    for line in text.splitlines():
        words = []
        offset = 0
        for match in TOKEN.finditer(line):
            if line[offset:match.start()].strip():
                raise Inconclusive("unsupported go.mod syntax")
            offset = match.end()
            token = match[0]
            if token.startswith("//"):
                break
            if token.startswith('"'):
                token = unquote(token)
            words.append(token)
        if line[offset:].strip():
            raise Inconclusive("unsupported go.mod syntax")
        if not words:
            continue
        if block:
            if words == [")"]:
                block = None
            elif block in directives:
                directives[block].append(words)
            continue
        name, *arguments = words
        if arguments == ["("]:
            block = name
        elif name in directives:
            directives[name].append(arguments)
    if block:
        raise Inconclusive("unclosed go.mod directive block")
    if any(len(entry) != 2 for entry in directives["require"]):
        raise Inconclusive("invalid go.mod require directive")
    return directives


def effective(directives, module):
    versions = [version for path, version in directives["require"] if path == module]
    if len(versions) != 1:
        raise Inconclusive("missing or ambiguous go.mod requirement")
    version = versions[0]
    matches = {1: [], 2: []}
    for words in directives["replace"]:
        if words and words[0] == module:
            if (words.count("=>") != 1 or words.index("=>") not in matches
                    or len(words) - words.index("=>") not in (2, 3)):
                raise Inconclusive("invalid go.mod replace directive")
            split = words.index("=>")
            if split == 1 or words[1] == version:
                matches[split].append(words[split + 1:])
    chosen = matches[2] or matches[1]
    if len(chosen) > 1:
        raise Inconclusive("ambiguous go.mod replacement")
    replacement = chosen[0] if chosen else [module, version]
    # Do not expose local paths (or arbitrary unversioned strings) in outputs.
    if len(replacement) == 1:
        return version, None, None
    return version, *replacement


def directive(parsed, name):
    values = parsed[name]
    if len(values) != 1 or len(values[0]) != 1:
        raise Inconclusive(f"missing or ambiguous candidate {name} directive")
    return values[0][0]

"""Read the Go directives this monitor needs without loading the Go module."""

import json
import re

from github import Inconclusive

TOKEN = re.compile(r'//.*$|"(?:[^"\\]|\\.)*"|`[^`]*`|=>|[()]|[^\s()"]+')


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
                try:
                    token = json.loads(token)
                except ValueError:
                    raise Inconclusive("unsupported go.mod quoted token") from None
            words.append(token)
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

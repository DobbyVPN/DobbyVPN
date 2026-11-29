"""Require the selected protocol tests and their package to pass in Go JSON output."""

import json
from pathlib import Path
import sys


PACKAGE = "core/sessionapi"
TESTS = {"TestWebSocketProtocolFixtures", "TestTrustTunnelProtocolFixture"}


def verify(lines):
    started = set()
    passed = set()
    package_passed = False
    for line in lines:
        # The source-check driver also emits ordinary command/progress lines.
        if not line.lstrip().startswith("{"):
            continue
        event = json.loads(line)
        if event.get("Package") != PACKAGE:
            continue
        action, test = event.get("Action"), event.get("Test")
        if action == "fail":
            raise ValueError(f"Protocol fixture failed: {test or PACKAGE}")
        if test in TESTS:
            if action == "run":
                started.add(test)
            elif action == "pass" and test in started:
                passed.add(test)
        elif not test and action == "pass":
            package_passed = True
    missing = TESTS - passed
    if missing:
        raise ValueError("Selected protocol fixture tests did not execute and pass: " + ", ".join(sorted(missing)))
    if not package_passed:
        raise ValueError(f"Protocol fixture package did not pass: {PACKAGE}")


def main(path):
    try:
        with Path(path).open(encoding="utf-8") as stream:
            verify(stream)
    except (ValueError, OSError) as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1]))

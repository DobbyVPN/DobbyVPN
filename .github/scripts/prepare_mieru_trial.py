"""Install the diagnostic sources only in the temporary runner checkout."""
import json
from pathlib import Path
import shutil
import stat
import subprocess


def prepare(module, version, name, patch, files):
    info = json.loads(subprocess.check_output(["go", "mod", "download", "-json", module]))
    if info["Version"] != version or "Replace" in info:
        raise RuntimeError(f"Unexpected {module} dependency")
    dest = Path("..", name).resolve()
    shutil.copytree(info["Dir"], dest)
    for path in [dest, *dest.rglob("*")]:
        if path.is_dir() or path.relative_to(dest).as_posix() in files:
            path.chmod(path.stat().st_mode | stat.S_IWUSR)
    subprocess.run(
        ["git", "-c", "core.autocrlf=false", "apply", "--unidiff-zero", "--directory=" + name, "-"],
        input=Path("../.github", patch).read_text(encoding="utf-8").encode(),
        cwd=dest.parent, check=True,
    )
    subprocess.run(["go", "mod", "edit", "-replace", module + "=../" + name], check=True)
    selected = json.loads(subprocess.check_output(["go", "list", "-m", "-json", module]))
    if not dest.samefile(selected["Dir"]):
        raise RuntimeError("Unexpected module selection")
    # Torturer copies only paths in the disposable runner's Git index.
    subprocess.run(["git", "add", "--force", "--", name], cwd=dest.parent, check=True)
    listed = set(subprocess.check_output(
        ["git", "ls-files", "--cached", "-z", "--", name], cwd=dest.parent,
    ).decode().split("\0"))
    for filename, marker in files.items():
        if f"{name}/{filename}" not in listed or marker not in (dest / filename).read_text(encoding="utf-8"):
            raise RuntimeError(f"Missing staged trial input: {filename}")
    print(f"Verified {module} {version} with diagnostic patch ({len(listed)-1} files)")


prepare("github.com/DobbyVPN/mieru-dbby", "v0.2.2-0.20261231002838-1c449302214a", "mieru-trial", "mieru-path.patch", {
    "go.mod": "mieru-dbby", "client.go": "pathVersion", "path_change.go": "InvalidateUDPPath",
    "session.go": "opening.retryRTO", "underlay.go": "UDPOpenTiming", "opening_trace.go": "openingTrace",
})
prepare("github.com/xtls/xray-core", "v1.260327.1-0.20261109052709-676eaf66f8f0",
        "xray-trial", "xray-timing.patch", {
            "go.mod": "xray-core", "transport/internet/websocket/dialer.go": "websocket timing us",
        })

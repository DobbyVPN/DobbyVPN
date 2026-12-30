"""Use an isolated copy of the pinned module for the Windows trial."""
import json
from pathlib import Path
import shutil
import stat
import subprocess

module = "github.com/DobbyVPN/mieru-dbby"
info = json.loads(subprocess.check_output(["go", "mod", "download", "-json", module]))
if info["Version"] != "v0.2.1" or "Replace" in info:
    raise RuntimeError("Unexpected MIERU dependency")
dest = Path("../mieru-trial").resolve()
shutil.copytree(info["Dir"], dest)
for file in (dest, dest / "client.go", dest / "underlay.go"):
    file.chmod(file.stat().st_mode | stat.S_IWUSR)
patch = Path("../.github/mieru-path.patch").resolve()
subprocess.run(
    ["git", "apply", "--unidiff-zero", "--directory=mieru-trial", "-"],
    input=patch.read_text(encoding="utf-8").encode(), cwd=dest.parent, check=True,
)
if not (dest / "path_change.go").is_file():
    raise RuntimeError("Missing patched path handler")
subprocess.run(["go", "mod", "edit", "-replace", module + "=../mieru-trial"], check=True)
selected = json.loads(subprocess.check_output(["go", "list", "-m", "-json", module]))
if not dest.samefile(selected["Dir"]):
    raise RuntimeError("Unexpected module selection")
print("Selected MIERU v0.2.1 with the local path change patch")

# Torturer builds a separate source tree from git ls-files --cached.
# Register only this generated directory in the disposable runner's index.
subprocess.run(["git", "add", "--force", "--", dest.name], cwd=dest.parent, check=True)
listed = subprocess.check_output(
    ["git", "ls-files", "--cached", "-z", "--", dest.name], cwd=dest.parent,
).decode().split("\0")
for name in ("go.mod", "client.go", "underlay.go", "path_change.go"):
    if f"{dest.name}/{name}" not in listed:
        raise RuntimeError(f"Missing staged trial input: {name}")
print("Verified MIERU trial inputs for the isolated build")

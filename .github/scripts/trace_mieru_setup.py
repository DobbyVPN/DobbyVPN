"""Instrument a private copy of the exact Go dependency for this diagnostic run."""
import json
from pathlib import Path
import shutil
import subprocess
import tempfile

base = Path(__file__).resolve().parents[2]
core = base / "core"
module = "github.com/DobbyVPN/mieru-dbby"
data = json.loads(subprocess.check_output(["go", "mod", "download", "-json", module], cwd=core))
if data["Version"] != "v0.2.1" or data["Path"] != module:
    raise RuntimeError("Unexpected MIERU module")
folder = Path(tempfile.mkdtemp(prefix="dobbyvpn-trace-")) / "mieru"
shutil.copytree(data["Dir"], folder, copy_function=shutil.copyfile)
for path in [folder, *folder.rglob("*")]:
    if path.is_dir():
        path.chmod(0o755)
subprocess.run(["git", "apply", "--no-index", "--whitespace=error", "-"], cwd=folder, check=True,
               input=(base / ".github/mieru-opening.patch").read_text(encoding="utf-8").encode())
subprocess.run(["go", "mod", "edit", "-replace=" + module + "=" + folder.as_posix()], cwd=core, check=True)
print("MIERU opening diagnostics enabled for", data["Version"])

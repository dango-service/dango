"""Verify owned vendored packages against the exact public modules in go.mod."""
import hashlib
import json
from pathlib import Path
import re
import subprocess

root = Path(__file__).resolve().parents[1]
modules = re.findall(r"^\s*(github\.com/dango-service/go-[\w-]+)\s+(v\S+)",
                     (root / "go.mod").read_text(encoding="utf-8"), re.MULTILINE)
if not modules:
    raise SystemExit("No owned SDK dependencies found")
for module, version in modules:
    result = subprocess.run(["go", "mod", "download", "-json", f"{module}@{version}"],
                            cwd=root, capture_output=True, text=True, check=True)
    source = Path(json.loads(result.stdout)["Dir"])
    vendored = root / "vendor" / module
    names = lambda path: {p.name for p in path.glob("*.go") if not p.name.endswith("_test.go")}
    expected, actual = names(source), names(vendored)
    if expected != actual:
        raise SystemExit(f"{module}: missing={sorted(expected-actual)} stale={sorted(actual-expected)}")
    for name in sorted(expected | {"LICENSE", "README.md"}):
        a = (source / name).read_bytes().replace(b"\r\n", b"\n")
        b = (vendored / name).read_bytes().replace(b"\r\n", b"\n")
        if a != b:
            raise SystemExit(f"{module}: snapshot differs from {version}: {name}")
    digest = hashlib.sha256(b"".join((source / n).read_bytes().replace(b"\r\n", b"\n")
                                    for n in sorted(expected))).hexdigest()
    print(f"PASS {module}@{version}: {len(expected)} source files, sha256={digest}")

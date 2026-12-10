#!/usr/bin/env python3
"""Build a portable Windows x64 release from any Go-supported host."""

import argparse
import hashlib
import os
import pathlib
import re
import shutil
import subprocess
import tempfile
import zipfile


ROOT = pathlib.Path(__file__).resolve().parents[1]
NAME = "Gemini-Gateway-Windows-x64.zip"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", default="go")
    parser.add_argument("--output", type=pathlib.Path, default=ROOT / "dist/windows-x64")
    args = parser.parse_args()
    go = shutil.which(args.go)
    if not go:
        parser.error("Go was not found. Install Go 1.26 or later or pass --go.")
    go = str(pathlib.Path(go).resolve())
    version = (ROOT / "VERSION").read_text(encoding="utf-8").strip()
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version):
        parser.error("VERSION must contain MAJOR.MINOR.PATCH")
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ, GOOS="windows", GOARCH="amd64", GOAMD64="v1", CGO_ENABLED="0")
    with tempfile.TemporaryDirectory(prefix="package-", dir=output) as temp:
        staging = pathlib.Path(temp)
        executable = staging / "GeminiGateway.exe"
        subprocess.run(
            [go, "build", "-trimpath", "-buildvcs=false",
             "-ldflags", f"-H=windowsgui -s -w -X main.version={version}", "-o", str(executable), "."],
            cwd=ROOT / "Windows", env=env, check=True,
        )
        with zipfile.ZipFile(staging / NAME, "w", zipfile.ZIP_DEFLATED) as archive:
            archive.write(executable, executable.name)
            archive.write(ROOT / "docs/WINDOWS.md", "README.md")
        checksum = hashlib.sha256((staging / NAME).read_bytes()).hexdigest()
        (staging / "SHA256SUMS").write_text(f"{checksum}  {NAME}\n", encoding="ascii")
        for filename in (executable.name, NAME, "SHA256SUMS"):
            (staging / filename).replace(output / filename)
    print(output / NAME)


if __name__ == "__main__":
    main()

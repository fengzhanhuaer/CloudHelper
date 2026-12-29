#!/usr/bin/env python3
"""Download and verify the inputs for the native router QUIC executable."""

import argparse
from pathlib import Path
import runpy
import shutil
import subprocess


INPUTS = (
    ("picoquic", "https://codeload.github.com/private-octopus/picoquic/tar.gz/e141c6835a42cdb0fb2e09c5e73c05d1b2f20ab4",
     1675800, "eed6e9b1f4cea45b08d4869408858dc5aa51e32e2e83a609f8e5ac455ec1f24a"),
    ("picotls", "https://api.github.com/repos/h2o/picotls/tarball/e446233b4100ebcdec60901c05bfb7f4cd369c5d",
     664510, "6918d6750a70adb24ba877290a8fde93755784c4a09a3686ba976c392514dfb5"),
    ("picotls/deps/picotest", "https://api.github.com/repos/h2o/picotest/tarball/a99858e0c33b97b24cd09ceae729f2be33ec01e1",
     1829, "29a4e9993f100885f7da0952cc66070c19303ce9f44cb4f3998dfa2e774a367a"),
    ("tools", "https://github.com/Kitware/CMake/releases/download/v3.31.10/cmake-3.31.10-linux-x86_64.tar.gz",
     55010952, "3cb3dd247b6a1de2d0f4b20c6fd4326c9024e984cebc9dc8699758887e566ca7"),
)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("destination", type=Path)
    args = parser.parse_args()
    download = runpy.run_path(str(Path(__file__).with_name("prepare-ci.py")))["download"]
    cache = args.destination / "archives"
    cache.mkdir(parents=True, exist_ok=True)
    for directory, url, size, digest in INPUTS:
        target = args.destination / directory
        stamp = target / ".chvr-stamp"
        if stamp.is_file() and stamp.read_text(encoding="utf-8").strip() == digest:
            continue
        archive = download({"url": url, "bytes": size, "sha256": digest}, cache)
        if target.exists() and directory != "picotls/deps/picotest":
            shutil.rmtree(target)
        target.mkdir(parents=True, exist_ok=True)
        subprocess.run(["tar", "-xzf", str(archive), "-C", str(target), "--strip-components=1"], check=True)
        stamp.write_text(digest + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Compatibility entry point. New stores use the transactional Go engine."""
import os
from pathlib import Path
import sys


def main():
    args = sys.argv[1:]
    base = Path(__file__).resolve().parent
    if len(args) >= 2 and (Path(args[1]) / "cold-v1").exists():
        if args[0] == "export" and len(args) == 3:
            recovery = base / "tools/recover.py"
            os.execv(sys.executable, [sys.executable, str(recovery), *args[1:]])
        sys.exit("v1 is export-only. Run ./cold.py export OLD_STORE NEW_DIRECTORY before importing into a fresh v2 store.")
    binary = base / "bin/coldfs"
    if not binary.exists():
        sys.exit("Build ColdFS first with make build, or run tools/recover.py for offline recovery.")
    os.execv(binary, [str(binary), *args])


if __name__ == "__main__":
    main()

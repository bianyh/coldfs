#!/usr/bin/env python3
"""Assemble and verify a native ColdFS test build. No remote publishing."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import stat
import subprocess
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo

PROJECT = "github.com/bianyh/coldfs"
ROOT = Path(__file__).resolve().parent.parent
SQLITE = "github.com/mattn/go-sqlite3"
COMMON = {SQLITE, "github.com/klauspost/compress", "golang.org/x/sys"}
HOSTS = {"windows": {"github.com/winfsp/cgofuse", "github.com/Microsoft/go-winio"},
         "darwin": {"github.com/hanwen/go-fuse/v2"}, "linux": {"github.com/hanwen/go-fuse/v2"}}


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def run(*cmd):
    return subprocess.check_output(cmd, cwd=ROOT, timeout=180).decode().strip()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def encode(value):
    return (json.dumps(value, sort_keys=True, indent=2) + "\n").encode()


def license_file(path):
    found = [path/name for name in ("LICENSE", "LICENSE.txt") if (path/name).is_file()]
    require(len(found) == 1, "missing or ambiguous dependency license")
    return found[0].read_bytes().replace(b"\r\n", b"\n")


def component(name, version, ref, kind="library"):
    return {"type": kind, "name": name, "version": version, "bom-ref": ref, "purl": ref}


def contents(binary):
    require(run("git", "status", "--porcelain", "--untracked-files=no") == "", "dirty tracked files")
    commit = run("git", "rev-parse", "HEAD")
    require(re.fullmatch("[0-9a-f]{40}", commit), "expected a full commit id")
    go = json.loads(run("go", "version", "-m", "-json", binary))
    require(go["Path"] == PROJECT+"/cmd/coldfs" and go["Main"]["Path"] == PROJECT,
            "unexpected executable")
    flags = {i["Key"]: i["Value"] for i in go["Settings"]}
    system, arch = flags["GOOS"], flags["GOARCH"]
    require(system in HOSTS and arch in ("amd64", "arm64"), "unsupported platform")
    require(flags.get("-trimpath") == "true" and flags["CGO_ENABLED"] == "1" and
            flags.get("-tags") == "sqlite_omit_load_extension", "unexpected build flags")
    require(go["GoVersion"] == run("go", "env", "GOVERSION"), "Go toolchain differs from build")
    require({d["Path"] for d in go["Deps"]} == COMMON | HOSTS[system], "review changed dependencies")
    require(run(binary, "version") == "coldfs " + commit, "binary version must match HEAD")
    run("go", "mod", "verify")
    name = "coldfs.exe" if system == "windows" else "coldfs"
    data = {name: binary.read_bytes()}
    for f in ("LICENSE", "SECURITY.md", "README.md", "examples/policy.json", "tools/recover.py",
              "go.mod", "go.sum", "THIRD_PARTY.md"):
        data[f] = (ROOT / f).read_bytes()
    for doc in (ROOT / "docs").glob("*.md"):
        data["docs/"+doc.name] = doc.read_bytes()
    main = component("coldfs", commit, "pkg:golang/"+PROJECT+"@"+commit, "application")
    main["hashes"] = [{"alg": "SHA-256", "content": sha(data[name])}]
    main["licenses"] = [{"license": {"id": "MIT"}}]
    main["properties"] = [{"name": "coldfs:"+k, "value": flags[k]}
                          for k in ("GOOS", "GOARCH", "-tags", "CGO_ENABLED")]
    data["licenses/Go.txt"] = license_file(Path(run("go", "env", "GOROOT")))
    std = go["GoVersion"].removeprefix("go")
    components = [component("stdlib", std, "pkg:golang/stdlib@"+std)]
    for dep in go["Deps"]:
        path, version = dep["Path"], dep["Version"]
        resolved = json.loads(run("go", "list", "-m", "-json", path))
        require("Replace" not in dep and "Replace" not in resolved
                and resolved["Version"] == version and dep["Sum"] == resolved["Sum"],
                f"unexpected module metadata for {path}")
        directory = Path(resolved["Dir"])
        data["licenses/"+path.replace("/", "_")+"-"+version+".txt"] = license_file(directory)
        lib = component(path, version, "pkg:golang/"+path+"@"+version)
        lib["properties"] = [{"name": "go:module:sum", "value": dep["Sum"]}]
        components.append(lib)
        if path == SQLITE:
            header = (directory / "sqlite3-binding.h").read_text(encoding="utf-8")
            sql_version, = re.findall(r'(?m)^#define SQLITE_VERSION\s+"([^"]+)"', header)
            source_id, = re.findall(r'(?m)^#define SQLITE_SOURCE_ID\s+"([^"]+)"', header)
            require(source_id.encode() in data[name], "SQLite source id missing from native binary")
            sqlite = component("SQLite", sql_version, "pkg:generic/sqlite@"+sql_version)
            sqlite["properties"] = [{"name": "sqlite:source-id", "value": source_id}]
            components.append(sqlite)
    bom = {"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
           "metadata": {"component": main}, "components": components}
    data["sbom.cdx.json"] = encode(bom)
    data["build.json"] = encode({"commit": commit, "platform": system, "architecture": arch,
                                 "go": go["GoVersion"], "executable": name, "sha256": sha(data[name]),
                                 "source": "https://"+PROJECT+"/tree/"+commit, "signed": False})
    data["SHA256SUMS"] = "".join(f"{sha(buf)}  {path}\n" for path, buf in sorted(data.items())).encode()
    return f"coldfs-{system}-{arch}-{commit[:12]}.zip", data


def verify(archive):
    with ZipFile(archive, "r") as z:
        files = set(z.namelist())
        require(len(files) == len(z.namelist()), "duplicate archive member")
        sums = z.read("SHA256SUMS").decode().splitlines()
        want = [f"{sha(z.read(f))}  {f}" for f in sorted(files-{"SHA256SUMS"})]
        require(sums == want, "incomplete or invalid checksum list")
        metadata = json.loads(z.read("build.json"))
        sbom = json.loads(z.read("sbom.cdx.json"))
        app = sbom["metadata"]["component"]
        require(metadata["sha256"] == sha(z.read(metadata["executable"])) == app["hashes"][0]["content"]
                and metadata["commit"] == app["version"], "build record mismatch")
        return metadata


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("binary", type=Path)
    ap.add_argument("--output", type=Path, default=ROOT / "dist")
    opt = ap.parse_args()
    filename, payload = contents(opt.binary.resolve(strict=True))
    opt.output.mkdir(mode=0o700, parents=True, exist_ok=True)
    target = opt.output / filename
    with ZipFile(target, "x", compression=ZIP_DEFLATED) as z:
        for path, data in sorted(payload.items()):
            info = ZipInfo(path, (1980, 1, 1, 0, 0, 0))
            info.create_system = 3
            mode = 0o755 if path in ("coldfs", "coldfs.exe") else 0o644
            info.external_attr = (stat.S_IFREG | mode) << 16
            z.writestr(info, data, compress_type=ZIP_DEFLATED)
    print(json.dumps(verify(target), sort_keys=True))
    print(f"{sha(target.read_bytes())}  {target.name}")


if __name__ == "__main__":
    main()

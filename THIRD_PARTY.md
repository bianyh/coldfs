# Third-party components

ColdFS source is distributed under the [MIT license](LICENSE). The following projects retain their own notices. The exact module versions and checksums are in [go.mod](go.mod) and [go.sum](go.sum). Test archives include the license text from each linked Go module under `licenses/`.

| Software | Use |
| --- | --- |
| [Go](https://go.dev/LICENSE) | Runtime and standard library |
| [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) | Platform interfaces |
| [klauspost/compress](https://github.com/klauspost/compress) | Zstandard compression and decoding |
| [mattn/go-sqlite3](https://github.com/mattn/go-sqlite3) | Database driver and the bundled [SQLite amalgamation](https://www.sqlite.org/copyright.html) |
| [hanwen/go-fuse](https://github.com/hanwen/go-fuse) | Linux and macOS FUSE interfaces |
| [winfsp/cgofuse](https://github.com/winfsp/cgofuse) | Windows driver adapter |
| [Microsoft/go-winio](https://github.com/Microsoft/go-winio) | Private Windows status pipe |

Drivers, mounting helpers and host libraries are supplied separately. See [WinFsp 2.2 licensing](https://github.com/winfsp/winfsp/blob/v2.2/License.txt), [macFUSE](https://macfuse.github.io/) and [libfuse](https://github.com/libfuse/libfuse) for their terms. The [Linux recovery tool](tools/recover.py) uses the host Python runtime, SQLite and [libzstd](https://github.com/facebook/zstd). No external drivers, Python interpreter, test fixtures or benchmark tools are included in the archives.

## Test archives

An explicitly requested CI package contains the tested native executable, documentation, default policy, source revision, dependency notices and a CycloneDX 1.6 inventory. The inventory covers the embedded Go modules and SQLite. It omits OS libraries, the driver, the C toolchain, build-only dependencies and the libraries on a recovery machine.

Check the ZIP checksum against the publishing job log over a trusted connection. After extraction run `sha256sum -c SHA256SUMS` on Linux, `shasum -a 256 -c SHA256SUMS` on macOS, or compare `(Get-FileHash .\coldfs.exe -Algorithm SHA256).Hash` with `build.json` on Windows. The archive and checksums are unsigned. Checksums inside one archive alone cannot authenticate the publisher. A successful build is not a production qualification.

To build a package on a clean checkout of the intended revision, use `make package` on Linux or macOS. Windows users can build with the [platform instructions](docs/platforms.md) and pass `-ldflags "-X main.version=$(git rev-parse HEAD)"` to `go build` before running `python -B scripts/package.py .\coldfs.exe`. Python 3.10 or later is required. The script rejects a changed dependency list, unexpected build flags or an inconsistent revision, then reads back the ZIP and verifies all entries. It refuses to replace an existing archive.

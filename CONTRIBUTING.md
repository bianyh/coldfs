# Contributing

Use a dedicated test directory and an unprivileged Linux account. Never experiment on the only copy of a store.

1. Build with Go 1.26.12, CGO and a C compiler. Run `make lint test race`.
2. Run `make integration stress` on a machine where `bin/coldfs doctor` passes. The test uses a real FUSE mount and kills its own disposable daemon to exercise recovery.
3. Include a regression test and describe any compatibility, durability, performance or recovery impact. Format changes must address old stores and the independent Python extractor.
4. Do not submit stores, filesystem images, traces with private paths, credentials or benchmark data from confidential workloads.

For private reports, see [SECURITY.md](SECURITY.md). Public changes are distributed under the project's [MIT license](LICENSE).

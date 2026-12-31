# ColdFS

[![Linux CI](https://github.com/bianyh/coldfs/actions/workflows/linux.yml/badge.svg)](https://github.com/bianyh/coldfs/actions/workflows/linux.yml) [![Desktop CI](https://github.com/bianyh/coldfs/actions/workflows/desktop.yml/badge.svg)](https://github.com/bianyh/coldfs/actions/workflows/desktop.yml) [![MIT](https://img.shields.io/badge/license-MIT-00695f)](LICENSE)

ColdFS 是一个面向 **单用户本地数据目录** 的透明压缩文件系统。后台根据访问记录分级压缩，应用通过挂载目录直接读写文件。每次读取只解压需要的块，写入只替换涉及的块。同一存储库中重复的数据块只保存一份。

[English](docs/english.md) · [Windows 和 macOS](docs/platforms.md) · [按目标回收空间](docs/reclaim.md) · [运维与恢复](docs/operations.md) · [格式与一致性](docs/format.md) · [测试与局限](docs/testing.md) · [安全边界](SECURITY.md)

> 当前版本适合小规模试用和验证。请保留独立、可恢复的备份。尚未经过长期生产运行或独立审计。请勿用作系统盘、数据库、虚拟机磁盘或重要数据的唯一副本。

## 适用场景

- 实验输出、重复数据集、历史工作目录和日志。压缩收益取决于重复程度和内容。
- 可以在 ext4 上使用，无需重新分区。支持普通文件、目录、硬链接、软链接、稀疏文件、执行权限和 `user.*` 扩展属性。
- 支持本机文件锁、共享内存映射读写和动态库加载。挂载测试会直接执行压缩的 Python 解释器，导入同一挂载点中的 Python 模块和原生扩展。
- 首次访问有额外开销，重复访问可命中缓存。参见[应用启动、4 KiB 随机读取和磁盘占用实测](docs/testing.md)。
- 对高频小写入较重的工作负载，请先实测。每次 FUSE 写请求都提交 SQLite 事务。压缩包、视频、随机数据和部分模型权重可能几乎没有压缩收益。
- [按目标回收空间](docs/reclaim.md)时以共享块最近一次被使用的时间排序，可先试算有效载荷收益，也可以设定磁盘可用空间目标。
- 对多个版本只在文件头插入少量字节的情况，可试用[偏移对齐去重](docs/format.md#optional-shift-alignment)。先比较两次试算的结果，默认仍使用 v2 固定分块。

## 试算版本间的重复数据

```sh
coldfs plan SOURCE --estimate
coldfs plan SOURCE --estimate --align-shifts
```

若第二次预计节省更多，可用 `coldfs init NEW_STORE --align-shifts` 新建实验性 v3 库，再执行普通 `import` 和 `verify`。`manage` 也接受该开关。v3 只在导入时调整每个文件的首块长度，后续依然能直接定位 128 KiB 数据块。文件的排列顺序、中部插入及内容是否重复都会影响节省量，试算不含数据库和日志开销。`status --json` 中的 `format_version` 和 `shift_aligned_files` 分别表示格式版本和已调整首块的文件数。

v2 库不会自动升级。旧版程序无法打开 v3 库，请连同备份保存兼容的程序和 `tools/recover.py`。要切换格式，请先导出到独立目录，再导入新库并校验。

## 平台

| 平台 | 已验证范围 |
| --- | --- |
| Linux x86-64 | [真实 FUSE 读写、压缩程序及原生依赖、压力和恢复](https://github.com/bianyh/coldfs/actions/runs/52937282583) |
| Windows x64 | [NTFS、WinFsp 盘符、压缩 EXE 和 DLL、只读挂载、异常结束和重挂载](https://github.com/bianyh/coldfs/actions/runs/52937282567/job/163894457637) |
| macOS ARM64 | [APFS 离线操作、备份恢复与文件系统回调](https://github.com/bianyh/coldfs/actions/runs/52937282567/job/163894457241)，实际 macFUSE 挂载仍属实验性 |

上表链接对应版本 `645123f`。平台能力和限制见[安装与验证](docs/platforms.md)。下文中的挂载示例和 POSIX 特性以 Linux 为准。

## Linux 构建

建议使用 Linux 6.1 或更高版本、本地文件系统、Go 1.26.12、C 编译器和 Make。挂载需要 `/dev/fuse`、`fusermount3` 及系统授权。无需安装 SQLite 或 Zstd 开发包。Python 3.10+、SQLite 3.37+ 和系统 libzstd 用于测试及独立救援工具。

```sh
git clone https://github.com/bianyh/coldfs.git
cd coldfs
make build
bin/coldfs version
bin/coldfs doctor
```

使用普通用户运行。若当前会话无法挂载，`plan`、`import`、`scan`、`verify`、`cat`、`backup`、`check` 和 `export` 仍可离线使用。

## 用临时数据试跑

在项目根目录执行。三个路径是相互独立的目录。

| 目录 | 用途 |
|---|---|
| `source` | 原始数据。导入只复制，不重命名、不删除 |
| `store` | 私有存储库。由 ColdFS 创建，请勿手动修改内部文件 |
| `view` | 应用实际使用的挂载点。挂载前必须为空 |

```sh
set -eu
C="$PWD/bin/coldfs"
D=$(mktemp -d "$PWD/demo.XXXXXXXX")
echo "$D"
mkdir "$D/source" "$D/view"
python3 -c 'import sys; sys.stdout.buffer.write(b"sample,42\n"*500000)' > "$D/source/log.csv"

"$C" plan "$D/source" --estimate --days 0
"$C" init "$D/store"
"$C" import "$D/store" "$D/source"
"$C" scan "$D/store" --days 0 --dry-run
"$C" scan "$D/store" --days 0
"$C" verify "$D/store" "$D/source"
"$C" check "$D/store"
"$C" status "$D/store"
"$C" status "$D/store" --html > "$D/report.html"
"$C" export "$D/store" "$D/recovered"
diff -r "$D/source" "$D/recovered"

# 前台运行。下次使用同一存储库只需重新执行 mount。
"$C" mount "$D/store" "$D/view"
```

在另一个终端中，将 D 设为上面打印出的路径。

```sh
head "$D/view/log.csv"
printf 'another,1\n' >> "$D/view/log.csv"
bin/coldfs status "$D/store" --json
bin/coldfs unmount "$D/view"
bin/coldfs check "$D/store"
```

`--days 0` 只用于快速测试。实际使用时去掉这个参数。存储库中保存的是与源目录独立的数据，挂载后请让应用使用 `view`。**同时保留源目录和存储库会增加总占用**。迁移、验证、备份和旧路径切换见[运维指南](docs/operations.md)。

## 自动策略

| 规则 | 默认行为 |
|---|---|
| 闲置不足 7 天 | 保持现有表示，新写的普通块默认不压缩 |
| 闲置 7 / 30 / 90 天 | 分别尝试 Zstd 等级提示 1 / 6 / 12 |
| 过去一天内有访问，连续活跃期累计打开至少 3 次 | 在后续扫描中尝试转回原始块，读取时可立即命中缓存 |
| 文件仍打开、有待提交的访问记录或命中排除规则 | 跳过后台转换 |
| 预计节省不足 10% | 保留当前数据块 |
| 磁盘使用率达到 85% / 95% | 闲置门槛分别缩短到一半 / 四分之一 |
| 系统资源紧张 | 根据 Linux PSI 暂停后台扫描，恢复后继续 |

默认仅处理至少 1 MiB 的文件。扫描在挂载后启动一次，每次完成后等待 6 小时。每个块最大 128 KiB，读缓存预算 64 MiB。完整参数见 [examples/policy.json](examples/policy.json)。

```sh
bin/coldfs policy > my-policy.json
bin/coldfs mount STORE VIEW --config my-policy.json
```

## 常用命令

下列示例假定已在项目根目录执行 `export PATH="$PWD/bin:$PATH"`。

```sh
coldfs plan SOURCE --estimate           # 只读检查，并估算有效载荷
coldfs manage SOURCE NEW_STORE VIEW    # 预检、初始化、按策略导入、比对及前台挂载
coldfs status STORE --watch 5          # 终端实时面板
coldfs status STORE --html > report.html
coldfs unmount VIEW
coldfs scan STORE --dry-run
coldfs reclaim STORE --save-mib 512 --dry-run   # 试算减少 512 MiB 的有效载荷
coldfs reclaim STORE --free-mib 20480           # 实际执行，目标为卷上可用 20 GiB
coldfs restore STORE /dir/file         # 在存储库中展开该文件的数据块
coldfs restore STORE --all
coldfs ls STORE /dir
coldfs cat STORE /dir/file > my-copy
coldfs verify STORE SOURCE              # 源仍一致时使用
coldfs check STORE                      # 不需要原始目录
coldfs backup STORE NEW_STORE           # 可直接重新挂载的快照
coldfs export STORE NEW_DIRECTORY       # 恢复普通文件树
```

挂载期间仅支持用 `status` 查询同一存储库。需要直接写回普通文件树时使用 `export`。原型 v1 存储库请先用 `python3 tools/recover.py OLD_STORE NEW_DIRECTORY` 提取数据，再导入全新的 v2 存储库。

## 开发与验证

```sh
make lint
make test
make race
make integration  # 需要系统允许 FUSE 挂载
make stress       # 挂载后并发读写和自动冷热转换
make bench
make bench-mount  # 对比普通目录、未压缩挂载和压缩挂载
```

[MIT](LICENSE) · 贡献前请阅读 [CONTRIBUTING.md](CONTRIBUTING.md)。

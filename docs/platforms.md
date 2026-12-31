# 安装与平台边界

ColdFS 以普通用户身份管理专用本地存储库。先用可丢弃的文件试用。导入会复制源目录，源与视图之间没有持续同步。保留独立备份直至完成恢复演练。不要把系统目录、软件安装根目录、整块磁盘、云盘或网络共享作为源、存储库或挂载点。

## Windows x64

[原生验证](https://github.com/bianyh/coldfs/actions/runs/52937282567/job/163894457637)使用 Windows Server 2025 测试机、NTFS 和 [WinFsp 2.2](https://github.com/winfsp/winfsp/releases/tag/v2.2)。它实际挂载了空闲盘符，并在启动前确认测试 EXE 和依赖 DLL 各自都有压缩块。Windows 10、11、ARM64 和特定商业程序的兼容性仍需实机确认。

### 从源码构建

安装 Go 1.26.12、64 位 MinGW-w64 GCC 和 [WinFsp](https://winfsp.dev/rel/)，安装时选中 Developer 组件。驱动安装需要系统授权。编译后，离线操作不需要加载 WinFsp。挂载与应用应位于同一普通用户会话。

```powershell
git clone https://github.com/bianyh/coldfs.git
Set-Location coldfs
$env:CGO_ENABLED = "1"
$env:CPATH = Join-Path ${env:ProgramFiles(x86)} "WinFsp\inc\fuse"
go mod verify
go build -trimpath -buildvcs=false -tags sqlite_omit_load_extension -o coldfs.exe ./cmd/coldfs
.\coldfs.exe doctor
go test -tags sqlite_omit_load_extension ./...
python -B scripts/portable_test.py .\coldfs.exe
```

### 试用临时数据

以下示例依次建立独立的源、存储库和视图。确认 Z 盘空闲。测试脚本 `scripts/windows_mount_test.py` 还需要 Python 与 GCC，脚本会自动选择空闲盘符并对自己的测试挂载进行进程崩溃演练。

```powershell
$Base = Join-Path $env:TEMP ("ColdFS-" + [guid]::NewGuid().ToString("N"))
$Source = Join-Path $Base "source"
$Store = Join-Path $Base "store"
New-Item -ItemType Directory -Path $Source | Out-Null
Set-Content -Path (Join-Path $Source "example.txt") -Value ("sample " * 250000)
.\coldfs.exe plan $Source --estimate --days 0
.\coldfs.exe init $Store
.\coldfs.exe import $Store $Source --compress --days 0
.\coldfs.exe verify $Store $Source
.\coldfs.exe check $Store
.\coldfs.exe mount $Store Z:
```

保持第一个窗口打开。在同一用户的另一个 PowerShell 窗口中进入相同仓库目录并执行以下操作。

```powershell
Get-FileHash -Path Z:\example.txt -Algorithm SHA256
.\coldfs.exe unmount Z:
```

挂载进程退出后回到第一个窗口。校验源文件与导出文件的摘要是否相同。

```powershell
.\coldfs.exe check $Store
.\coldfs.exe export $Store (Join-Path $Base "export")
Get-FileHash -Path (Join-Path $Source "example.txt"), (Join-Path $Base "export\example.txt") -Algorithm SHA256
```

### 注意事项

- 仅选用本地 NTFS 子目录和未使用的 D 至 Z 盘符。源目录和内容必须属于当前用户。数据目录使用仅允许当前用户和 SYSTEM 的私有 DACL，视图限制为当前用户。导出使用新的私有目录，不能复制任意 NTFS 安全描述符、创建时间、隐藏标记或审计信息。
- 不支持重解析点、目录联接、EFS、系统文件、占位文件和命名流。发现 `Zone.Identifier` 等额外流会拒绝迁移。不要为了迁移而移除安全标记。对安全性依赖 ACL 或文件标记的数据请保留原文件。
- 在挂载前为每个目录建立保留拼写的大小写无关索引，内存使用随条目数增长。大小写冲突、设备名、尾随空格或点、分隔符和超过 255 个 UTF-8 字节的名称会被拒绝。索引使用 Go Unicode 大写映射，不保证覆盖每个 NTFS 排序规则。
- 支持常规文件读写、截断、目录操作、内存映射读取与本地程序加载。可以导入和导出已有的硬链接。视图内创建 Windows 链接、ACL 修改、ADS 和所有 NTFS 特性的完整仿真超出范围。`--noexec` 在此平台显式拒绝。只执行自己信任的软件。
- `unmount` 仅通知当前登录会话中的 ColdFS 实例。状态信息通过私有本地命名管道传送。崩溃后等待驱动移除旧盘符，运行 `check` 后再挂载。程序无法提供 Windows 系统驱动级容错。
- 详见 [cgofuse 编译说明](https://github.com/winfsp/cgofuse) 和 [WinFsp FAQ](https://winfsp.dev/doc/Frequently-Asked-Questions/)。驱动单独分发，适用其上游许可证。

## macOS

[Apple Silicon 验证](https://github.com/bianyh/coldfs/actions/runs/52937282567/job/163894457241)覆盖本地 APFS、实际导入、压缩、校验、还原、备份、导出、路径防护和文件系统回调。**没有经过真实 macFUSE 挂载验收**。不应把回调测试当成完整的 macOS 应用兼容性测试。

安装 Go 1.26.12 和 Xcode Command Line Tools。离线操作无需系统扩展。

```sh
make build
go test -tags sqlite_omit_load_extension ./...
python3 -B scripts/portable_test.py bin/coldfs
```

可使用 README 中的离线命令。请使用自己拥有的本地 APFS 子目录，HFS+ 路径检查也已实现但未实测。文件系统允许常见的 `/var`、`/tmp` 系统别名，会重新检查它们的规范路径。遇到不支持的扩展属性会停止，例如包含资源叉、隔离标记或 Finder 元数据的文件。未经验证请勿迁移应用程序包。不会自动安装或批准任何系统扩展。

实验挂载需要 [macFUSE](https://macfuse.github.io/) 的传统挂载助手和系统批准。`bin/coldfs doctor` 只检查助手路径。当前适配器通过 go-fuse 调用 `mount_macfuse`，未验证 FSKit 模式。不要为试用而降低机器的安全设置。若已具备环境，可对临时存储库运行 `bin/coldfs mount STORE EMPTY_VIEW --read-only`，在另一终端使用 `bin/coldfs unmount EMPTY_VIEW`。若系统报告的挂载来源不同，ColdFS 会拒绝卸载，请在系统界面核实卷身份。

## Linux

参见 [README](../README.md) 和[测试指南](testing.md)。真实内核挂载、程序启动、共享映射、文件锁、并发写入、崩溃恢复和长时间验证均面向 Linux。仅 Linux 使用 PSI 负载暂停。Linux 和 macOS 可用 `SIGUSR1` 触发维护。所有平台都有常规周期和吞吐限速。独立的 Python 救援程序目前要求 Linux。

## 在平台间移动数据

先卸载，执行 `check`、`backup` 和单独的恢复演练。各平台默认使用 v2 格式，显式选用 `--align-shifts` 才会创建实验性 v3 库。平台的文件名、权限、时间与元数据规则各有差异。不要直接同步运行中的数据库文件或在不同主机之间同时挂载。跨平台交换优先使用 `export` 导出的普通文件树，在目标平台先 `plan`，再导入新建的存储库并做 `verify`。对于不支持的元数据，保留源文件和原平台可读的备份。

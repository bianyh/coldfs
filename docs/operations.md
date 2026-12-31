# 运维与恢复

可在项目目录执行 `export PATH="$PWD/bin:$PATH"`，使当前终端能够直接调用 coldfs。使用拥有源文件、库和挂载点的普通用户运行。不要把 ColdFS 自身、系统库、运行时服务或恢复工具放在它自己的挂载点里。

## 1. 容量评估

先确认目标磁盘容量和工具权限。请把示例路径换成实际路径。使用独立的数据子目录，不要选择整个磁盘挂载点或主目录。

```sh
coldfs doctor
coldfs plan SOURCE
coldfs plan SOURCE --estimate --json
df -h SOURCE STORE_PARENT
```

- `plan` 检查目录、权限、文件类型和扩展属性，统计逻辑大小与原始文件块占用。遇到不兼容条目会返回失败状态并列出最多 20 个示例。
- `--estimate` 读取全部文件内容，模拟首次内联压缩与去重。Linux 上使用 `O_NOATIME` 读取常规文件。读取符号链接目标等操作仍可能更新链接自身的访问时间。
- `estimated_dedup_saved_bytes` 表示重复块少存的原始字节数，`estimated_compression_saved_bytes` 表示只对唯一块编码减少的字节数。空洞和省略的块尾零字节单独影响有效载荷大小。终端会显示有效载荷占原始逻辑大小、实际分配大小的百分比。分母为零时显示 `n/a`。
- 估算按源盘压力选档。导入按目标盘压力选档。估算器每见到 262144 个不同的块会重置去重窗口，窗口之间的重复块可能被重复计算。报告中的 payload 不含数据库、索引、文件系统分配、临时空间和 WAL。
- 给维护预留空间，也给正常写入、数据库整理和故障恢复留出余量。默认 512 MiB 是导入和维护动作的停止阈值，无法为前台写入提供配额保证。大量小文件、不可压缩文件或稀疏文件可能使库的实际占用高于原始文件树。
- 没有足够空间同时容纳原始数据和存储库时，选择另一块磁盘或逐个迁移相互独立的目录。跨库无法去重。工具不会自动删除源文件。

## 2. 导入与比对

先停掉所有写入源目录的程序，直到比对和切换结束。导入保留普通文件、稀疏内容、目录、目标字符串形式的符号链接、库内硬链接关系、权限位、mtime、atime 和 `user.*` 属性。身份统一映射为运行者及其主组。ctime 是内部状态，导出时由目标文件系统生成。

```sh
coldfs init STORE
coldfs import STORE SOURCE --compress --config examples/policy.json
coldfs verify STORE SOURCE
coldfs check STORE
coldfs status STORE
coldfs backup STORE BACKUP_ON_ANOTHER_LOCAL_DISK
```

`--compress` 只处理符合策略的新数据块。默认导入仍会去重并跳过零数据。初次导入可用 `--days 0 --min-kib 0 --compress` 强制尝试更多块。已经共享的对象可能沿用其他文件的表示。

- `verify` 对比目录项、类型、权限、mtime、硬链接关系、符号链接目标、用户属性和文件内容。它忽略 atime、ctime、身份映射及底层块分布。开始在新挂载点工作后，源和库会逐渐不同。
- `check` 校验库内的 SQLite 结构、引用、名称、范围、计数和所有对象的 SHA-256。无需源目录。它不能单独证明源文件与库一致。
- `backup` 需要新路径和足够空间。先生成紧凑数据库，再独立打开副本、校验并发布。首次切换前请验证备份可用，必要时将副本导出并用应用做一次实测。
- 导入中断后保留原目录及库，使用同一源、同一策略重试 `coldfs import STORE SOURCE --compress --resume`。已有进度会检查源路径、设备号、inode、大小、时间等信息。若源发生变化，请从新的空库重新开始。数据库处于导入状态时无法挂载。
- `coldfs manage SOURCE NEW_STORE VIEW` 适合首次设置。它先检查运行条件和目录，再初始化、内联导入、比对、前台挂载。若挂载失败但导入完成，可单独运行 `verify` 和 `mount`。不要对已有库重复执行 `manage`。

## 3. 挂载与原路径切换

```sh
mkdir -m 700 VIEW
coldfs mount STORE VIEW --config examples/policy.json
```

正常退出时从另一终端执行 `coldfs unmount VIEW`，或在前台按 Ctrl+C。遇到忙碌状态请先关闭文件、应用和位于挂载点内的终端。可用 `--read-only` 禁止修改、`--noexec` 禁止直接执行、`--no-scan` 关闭后台整理。不要用 `--debug` 对外分享日志，调试请求可能包含文件名等私有数据。

**需要保留旧路径时**，先在其他路径验证挂载、读写、程序依赖及恢复，再卸载并停止所有相关应用。在同一文件系统上把原目录改名留存，然后新建同名空目录作为 VIEW。手工检查源、库、备份各自的位置和身份，不要用非空目录直接覆盖挂载。切换成功前保留原始文件。外部硬链接、指向旧路径的绝对符号链接、已有打开句柄和进程工作目录需要单独检查。

应用服务应依赖挂载就绪条件。启动前用 `findmnt -n -t fuse.coldfs --mountpoint VIEW` 验证。正常卸载后 VIEW 是普通空目录，向其中继续写入会产生独立文件。ColdFS 会拒绝再次覆盖这个非空挂载点。

[用户服务示例](../examples/coldfs.service) 仅供手工配置。默认不安装、不启用、不调整机器的权限或启动设置。

## 4. 后台策略与监控

```sh
coldfs policy > policy.json
coldfs status STORE --watch 10
coldfs status STORE --json
coldfs status STORE --html > report.html
```

配置文件支持局部覆盖。修改配置后重新挂载。离线 `scan` 和在线 `mount` 需要分别传入相同的 `--config`。配置不写入库。年龄按最后一次记录的使用时间和修改时间中较新者计算，初始来源为文件系统的 atime 和 mtime。源盘的 `relatime`、`noatime` 会影响首次判断。以后挂载进程自行记账，每 3 秒批量提交，也会在 fsync 和正常退出时提交。异常结束可能丢失最近一批热度记录。

| JSON 参数 | 说明 |
|---|---|
| tiers | `days` 和 `level` 严格递增。Zstd 等级 1–19 由编码器映射为速度预设 |
| min_kib | 参与后台压缩的文件最小逻辑大小 |
| min_gain_percent | 与原始块相比至少节约的百分比。重新压缩还必须比当前表示更小 |
| hot_opens | 活跃期内累计打开次数门槛。两次记录间相隔超过 24 小时会重新计数。0 关闭自动展开 |
| exclude_names | 按单个文件名区分大小写的 Go path.Match 通配规则。只影响压缩策略，匹配的文件仍然会被导入 |
| pressure | 根据磁盘占用缩短等待时间。显式 `--days` 或 `--level` 会覆盖多级策略并关掉此调整 |
| pause_under_load | 在线扫描检测 Linux PSI 的 some avg10。CPU ≥60%、内存 ≥10% 或 I/O ≥25% 时暂停。不可用时跳过此检测 |
| reserve_mib | 导入批次和维护动作前检查的可用空间下限。导入另留 4 MiB，扫描另留块大小的三倍作为操作余量 |
| mib_per_second | 扫描转换阶段按未压缩字节限速。0 关闭限速。导入、估算和前台 I/O 不受限 |
| interval_seconds | 一轮扫描完成到下一轮开始之间的时间 |
| cache_mib | 经过校验的原始块和解压块共用的 LRU 缓存预算，0 表示禁用。不含内核页缓存、SQLite、编码器和并发请求的内存 |

同一数据块可由多个文件引用。当仍有活跃的引用文件时，后台转换会跳过这个块。多个冷文件共享一个块时按较热者所需等级处理。每次扫描记录一次状态，不会因读取一次而永久展开整个文件。

`status` 可在线查询。按年龄统计的区间固定为 7、30、90 天，便于比较。逻辑大小按 inode 计一次。稀疏空洞、重复块、压缩节约与数据库开销需要分开理解。文件的 `st_blocks` 按引用的有效载荷估算，跨文件共享的块可能重复计数。查看实际分配使用 `status` 或对未挂载的存储库执行 `du`。对超大库，频繁统计也会产生元数据读取。

`Physical / logical` 是包含数据库与日志的存储库物理分配量除以有名称的普通文件逻辑大小。这个比例可超过 100%，例如文件很小、WAL 较大或有已删除但仍在使用的文件。比较迁移前后的实际节省量时，请同时考虑原目录的物理占用和仍保留的副本。

## 5. 故障与恢复

| 现象 | 处理方式 |
|---|---|
| Operation not permitted | 运行 `coldfs doctor`。检查 /dev/fuse、fusermount3 和登录会话策略。受限环境可先离线操作 |
| store is in use | 先查询 status。已有挂载或管理命令时不要删除锁或 sidecar |
| Transport endpoint is not connected | 停止依赖进程，执行 `coldfs unmount VIEW`。确认卸载，再执行 `coldfs check STORE`。重挂后应用必须重新打开文件 |
| No space left on device | 在同一磁盘的库外腾出空间。检查完整性。不要手动删除 DB、WAL 或共享内存文件 |
| checksum、SQLite 或 EIO 错误 | 立即停止写入。保留整个库和备份。在独立副本上诊断。校验不会自动修复损坏 |
| 源发生变化 | 停止写入源的工作负载。保留旧库，另建新库重新导入并比对 |

原始数据恢复有三种方式。每次都用全新的目的路径。

```sh
coldfs cat STORE /dir/file > new-file
coldfs export STORE NEW_DIRECTORY
python3 -I -S tools/recover.py STORE ANOTHER_NEW_DIRECTORY
```

`cat` 可能在发现损坏前已向 stdout 写入部分内容，务必检查结束状态。`export` 在目标同级创建私有暂存目录，完整后才以不覆盖方式发布。极端异常可能留下 `.coldfs-stage-*` 暂存目录，请先核实归属和内容。独立恢复工具失败时保留未发布的临时目录用于诊断。v1 旧库需要原始的 `user.coldfs` 扩展属性。

`restore STORE FILE` 或 `restore STORE --all` 只在库内展开压缩块，仍保留去重和数据库格式。同时引用这些块的其他文件也可能展开。每个块独立提交，中断后可以重试。退出使用 ColdFS 时请使用 `export` 并验证导出的普通目录。

## 6. 空间回收

应用删除目录项后，仍然打开或由内核引用的文件会继续占用空间。引用消失后，后台分批回收独有的对象，避免单次删除大文件长期占用写锁。正常卸载和下次可写挂载也会处理遗留的无名 inode。离线时可用 `coldfs gc STORE` 手工回收已经没有目录项的对象。它不清理源目录、独立备份、暂存目录或仍被其他文件引用的块。

每批回收前都会核对目录项。如果链接计数为零，但仍有目录项指向该 inode 或以它为父目录，回收会报完整性错误并停止。请保留原库，先在独立副本上运行 `coldfs check`，避免手工修改计数。

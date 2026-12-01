# T06 跨进程历史保护锁（基础组件）

本组件实现保护准入原语，尚未接入所有引用写入及维护发布，因此不关闭T06，也不证明过早快照后新增引用已被端到端保护。R01–R12、V01–V22、S01–S44、T04及T06–T12保持原范围。正式0.2.43、账号盘、真实配置和SK未改变；本组件没有云端、模型、登录或钥匙串调用，也不允许提前安装。

`platform.AcquireHistoryProtection(ctx, profileIdentity, shared)`使用固定OS用户域的`DriveBridge/history/protection`，不从Bridge配置、StateDir、缓存或安装实例派生锁域。已有独立域的manager可调用`AcquireHistoryProtectionAt`，生产时必须传同一OS用户域和已核实账号的IdentityHash；不能传配置内ProfileID/MountID/请求ID。文件名对身份做域分离SHA256，不落身份原文。

共享侧允许多个引用写入者并行；排他侧保留给最终发布协调。锁文件首次创建后始终使用原inode，不截断、替换或删除；等待者不重新创建消失的文件，取得锁后对打开的inode、路径当前inode及普通文件性质再做校验。目录和文件使用既有私有路径检查与权限原语。取消只终止尚未完成的获取；已持有的保护由幂等release或进程退出释放，不因请求context取消而提前丢失。

使用已有gofrs/flock的Unix/Windows真实OS锁适配；本组件没有新增生产测试回调或进程内锁替代。锁序必须是生命周期 → 账号保护屏障 → entry/config/policy/store/history局部锁。协调方持排他锁时，只读保护快照RPC不得重新获取共享准入。私有路径检查沿用项目边界，不是抵御同用户恶意并发替换文件的文件系统沙箱；所有受管代码都必须保留锁inode。

5个主测试涵盖14个场景：共享写入/排他发布与账号隔离、8个goroutine共80次共享/排他获取后inode和原字节不变且release幂等、context取消不提前放弃已持有保护且已取消获取不产生目录、5种无效身份及相对域/符号链接域/非普通锁文件拒绝、三组真实子进程顺序。真实进程组为先worker后发布者、先发布者后worker、排他持有者被kill后新worker重启。三组都通过OS互斥和实际进程终止证明，没有模拟锁。

RED日志使用仅有“未实现”返回的API骨架，5个主测试因缺少实际准入而失败；后续真实实现通过。普通运行的ProcessHelper本身会skip，因为它只供受控子进程入口使用；父级三组验收实际启动了4个子进程，不以helper顶层skip充当测试。

复现：

```sh
go test ./internal/bridge/platform -run '^TestHistoryProtection' -count=1 -v
go test -race ./internal/bridge/platform -count=1 -v
```

Windows/amd64与Linux/amd64仅执行了CGO关闭的测试二进制交叉编译，不能表述为这两个系统的运行验收。macOS执行平台测试、真实跨进程验收与race。

后续必须接入的实际入口已核对：

- `history.Repository.locked`目前先r.mu再history.lock；Pin/LeaseVersion、Ingest、Compact/Clean及升级需在局部锁外接入账号保护。LeaseVersion保留原每版本OS读租约，不能以新屏障替代它。
- `manager.HistoryCompact`目前仍先收集旧HistoryProtection后调用Compact；需要最终排他侧重新核验根成员、参与实例、revision/fence与保护集合，长时间构建不能占用最终排他侧。
- `sync.Engine.entryLock`及syncEntry背景分支直接entry锁、ApplyAIPlan/ExecuteAIRecovery、resolve/poll/namespace/create recovery/observation dispatch必须保持保护先于entry锁；不能仅在Store.update内部补锁来掩盖相反锁序。
- 本地overlay的managed checkpoint/namespace提交和Store独立写调用也会产生引用；不能只覆盖sync Engine。Store.read-only HistoryProtection仍是View，快照RPC必须维持只读，不重入写准入。
- `manager.withStore`当前离线fallback取得runtime锁后调用会迁移的Store.Open再BindScope；最终保护快照不能原样复用该路径并在排他侧重入共享准入，需要先取得确切离线所有权并用独立只读协议。
- Store6/AI3、schema升级备份、带profile/root/instance/revision/fence的完整保护快照、历史根成员、AI原始请求artifact/补偿及pin引用、旧owner/滚动预算/取消/回执交接均未完成。

最终源码 `1fa08dd6904963ed71c54f4bf72bf3eb8b1f29cf`。全量Bridge+CLI、平台race、Node47和上述两平台交叉编译全部终态退出0。全量manager206.848s/history47.623s/store95.793s/sync220.578s/CLI6.519s；平台race5.694s，无失败或数据竞争。完整回归显式提供此前精确旧基线的测试二进制，相关摘要纳入清单。源码在最终全量/race/交叉编译期间未改动。中间平台运行有两个随后删除的重复测试，作为中间证据保留，最终race与全量覆盖提交源码。原始日志及SHA清单附在本目录。

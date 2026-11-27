# T06 历史引用准入与嵌套所有权（组件）

此组件接入历史仓库，不关闭T06。manager完整保护快照/根成员交接、Engine/overlay/Store/AI全部引用写入、Store6/AI3及旧owner/滚动预算迁移仍待完成。完整R01–R12、V01–V22、S01–S44、T04及T06–T12保持不变；正式0.2.43、账号盘、真实配置和SK未改变，没有真实云端、模型、登录或钥匙串调用，没有安装/合并/push。

`platform.AdmitHistoryProtection(ctx, domain, identity, shared)`在既有固定inode OS锁上提供仅在进程内使用的所有权context。作用域同时绑定OS用户域和已验证账号IdentityHash，派生context保留原所有权；不匹配的账号/域需要各自真实准入。内部只读嵌套复用既有所有权，排他协调可调用共享/排他帮助方法；共享升级排他明确返回ErrHistoryProtectionUpgrade，不能在局部锁内等待升级。外层结束后旧context返回ErrHistoryProtectionExpired，不能复活为新准入；已准入子操作通过引用计数保留OS锁，直到全部退出，release并发幂等。该context不序列化，不能当作RPC凭据或替代只读保护快照握手。

History.Options增加内部ProtectionDomain，空值沿用固定OS用户默认域。生产manager明确传m.domain，仓库缓存也校验该域；不从配置/StateDir/ProfileID/MountID派生新的锁域。history/overlay测试显式注入受控临时域，正常测试不写真实账号的锁域。

仓库Open在创建目录和原锁之前准入；Repository.locked在r.mu/history.lock之前准入并把拥有保护的context传给实际回调，供Source/嵌套操作复用；Ingest覆盖原Source读取/归档/回执交接。Pin、版本查询、List、内容查询、DiffContent、Clean及原schema2迁移经过此准入。LeaseVersion在每版本OS读租约注册之前准入，OpenBody和Diff保持组合调用的外层所有权，避免把新OS准入放到局部锁后。cloneRepository保留同一锁域。已有每版本读租约仍保留，流打开成功后释放账号级准入，长时间读取继续由原读租约保护；不让整个流的生命周期占住账号发布锁。

原Compact当前在compact.lock之前取得共享准入，仓库内嵌套操作复用它，避免引入局部锁→新账号锁的倒序。它仍是旧的一次性构建实现，暂时在整个构建期间持共享侧；这不能冒充T07“长构建无最终排他占用、短发布重新核验”的实现。manager.HistoryCompact当前仍未建立带完整根/实例/revision/fence的最终排他快照协议；本组件不能据此宣称过早Store快照的问题已解决，也不允许提前安装。

12个新主测试共20个场景：

- 平台5例：排他外层共享/排他嵌套不重入OS锁；共享升级拒绝；父操作结束后旧context拒绝新工作、已准入子操作继续保留保护至并发release完成；不同账号/域不相互授权且能找到匹配祖先；取消context拒绝复用且不提前释放原所有权。
- 仓库14例：Open/Pin/Lease/Ingest/List/Read/Diff/Compact/Clean九类入口在外部发布排他侧超时拒绝，释放后原操作可恢复；冷Open不提前创建仓库；租约注册不提前触碰原lease文件；等待账号保护期间原history.lock保持可取；已有长读租约在实际发布/清理后仍能读取原body；真实已打开worker子进程在发布侧持锁期间不提交pin，释放后pin在原仓库可见。
- manager1例：同一账号、两个不同配置/状态目录/ProfileID使用同一OS用户屏障，且已有排他所有者能调用两个仓库而不自锁。

5个context例首先对未实现API骨架观察到RED。仓库最终RED明确九类入口全部绕过发布锁，并检出原history.lock被提前占用及实际worker提前提交pin。首次150ms负例有两例因普通Git耗时碰巧超时，且锁序失败时goroutine未及时drain导致夹具清理错误；该初次日志仅保留为中间记录。修正为500ms、所有退出都drain后，九例均以真实缺保护的nil错误失败，无夹具清理错误。

另外实际移除Open/LeaseVersion入口保护的突变运行，分别检出“提前创建仓库”和“提前注册lease文件”；manager故意传受控临时错误域的突变运行检出“config0绕过账号屏障”。两组都是行为突变验收，不伪称旧版本原始基线运行；所有突变已恢复，最终源码摘要记录在冻结清单。已有长读租约是原有行为的保留验证，不声称它在旧实现中首次失败。

下一步Store协议盘点发现不能只改Store.update：jobs.Prepare、GC、EvictCleanEntry、BindScope还有直接db.Update；AIFailuresPage的索引回填也直接Update，需与引用提交及只读快照区分。生产Engine entryLock和背景分支、overlay managed checkpoint/path reservation还要在其局部锁之前准入。离线快照必须实际取得独占所有权，不能在协调排他侧调用会迁移且会重入共享准入的普通Store.Open。

复现定向验证：

```sh
go test ./internal/bridge/history ./internal/bridge/manager ./internal/bridge/platform -run '^(TestHistoryProtection|TestManagerHistoryUsesAccountDomain)' -count=1 -v
```

最终全量/race显式提供精确旧基线f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca编译的既有受控二进制，继续验证旧已打开/新启动/发布后重启三组、旧失败租约释放、已有租约保护及旧Git损坏拒绝。无旧二进制时的兼容skip不算证据。当前worker/helper的普通顶层skip仅表明它们是受控子进程入口，父验收确实启动实际进程。

最终源码 `1d70b25a3945dc7d2125c0bfd1c4ea7709c40178`。定向组件、全量Bridge+CLI、相关platform/history/manager race、Node47及Windows/Linux测试二进制交叉编译全部终态退出0；两个交叉目标只有编译证据，不是目标系统运行验收。全量manager209.645s/history89.112s/store102.303s/sync220.993s/CLI5.401s；race platform7.794s/history68.117s/manager9.134s，共26个主测试，无失败或数据竞争，仅既有macOS linker warning。race原始日志明确确认两个实际旧源码验收及当前worker/长租约/跨配置场景PASS。最终验证开始后12个源/测试文件摘要未变，暂时突变均已恢复；日志、退出码与摘要清单已保存。T06仍未关闭。

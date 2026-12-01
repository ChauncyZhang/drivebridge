# T06 Store6迁移与事务保护快照（组件）

本组件不关闭T06。生产worker与Engine/overlay外层entry/path锁、只读RPC及实际离线所有权、跨配置历史根成员和最终发布快照交接尚需接入；AI repository3及旧owner/滚动预算/取消/意图交接仍未完成。R01–R12、V01–V22、S01–S44、T04及T06–T12保持原范围。正式0.2.43、账号盘、真实配置与SK未改变，没有真实云端、模型、登录或钥匙串调用，没有安装、合并、push。

`OpenProtected(ctx, dir, scope, domain, options)`在目录创建和原worker.lock/bbolt所有权之前取得账号共享准入；获得原独占worker.lock后，在任何索引初始化/恢复写入之前核对完整旧Scope及reader floor。身份、profile、mount、remote或云端根不匹配拒绝，未知schema拒绝；不替换原Scope，不把已有无Scope内容认领给新账号。返回的Store已绑定Scope。

已有数据先用原DB只读事务和完整immutable blobs制作独立备份，校验每个正文、数据库、manifest摘要和原事务ID/Scope；完成文件/目录持久化后，在一次原bbolt提交内写入不可变升级记录、当前实例UUID及reader floor6。记录覆盖BeforeSchema、BeforeRevision、ScopeHash、时间、备份manifest路径/摘要，或原文件确实不存在的证明。事务前崩溃没有floor6，已完成备份保留；重试不复用被旧writer继续写入后的旧快照，也不覆盖旧备份。floor6之后仍有旧seal却被回退到低floor时拒绝，不能默默替换旧证据。原AI备份marker、回执、取消、规则引用和原job均保留；原结果未知状态不变成可重发/已成功。

备份是完整逻辑DB快照和原正文，不宣称是含空闲页的原DB文件逐字节复制。升级重启会核验备份文件和原始Scope/事务/内容摘要；缺失、损坏、未知格式拒绝。备份占用和完整孤立备份必须保留并在后续T07/T10容量中如实呈现，不能为了5GiB预算暗删升级备份。新AI备份若自身已是schema6，会按原相对路径带上唯一的pre6完整锚点；锚点始终pre6，不递归复制后续AI备份链。测试把原数据根整体移走，仅用副本成功打开并读取当前已接受正文。总备份输出（DB、正文、锚点）纳入SpacePolicy，拒绝空间时不提交floor。bbolt.WriteTo把底层错误转成文本，额外保留原错误链，确保ErrSpace/取消仍可被自动等待分类识别。

`AdmitHistoryReferences`供外层先于entry/path/策略锁调用。Store内部update以及Prepare、BindScope、GC、EvictCleanEntry、故障索引回填的直接DB提交，都在s.mu之前准入；PutBlob/ReadBlob、AI升级备份/迁移锁也在各自局部锁之前准入，复用既有进程内保护context。每个受保护写事务先核对同一Scope、floor6、升级seal及实例，损坏时返回ErrIntegrity，避免panic、重建未知元数据或继续提交。旧未升级API保持旧路径，但不能打开floor6，也不能提供受保护快照；生产尚未全部切到新路径，不能宣称部署后保护已完整。

`HistoryProtectionRequest/Snapshot`包含profile、mount、IdentityHash、规范化根、完整Scope的SHA256、实例UUID、原bbolt事务ID作为Revision及本轮Fence。ScopeHash覆盖remote与云端根，Fence要求规范UUID，预期实例可用于拒绝重启后旧证明。引用与Revision在同一个View读出；snapshot不做共享写准入、索引回填、恢复或迁移，因此协调排他侧仍可读取。失败的事务不前进已接受Revision，任何已提交事务（含索引维护）都前进；实例在每次受保护Open时更新，旧实例不能复用。引用投影当前仍沿用原未同步/冲突/namespace/recovery/managed-base逻辑，完整AI引用/归档intent及根集合仍是T06后续工作；不能仅凭schema6就认为所有引用已经齐全并发布。

本组件19个新主测试、51个Store局部场景，与全局S01–S44验收不是同一计数。覆盖两种先后关系：早期快照后新接受正文产生更高Revision且确切原history event进入后续保护集；排他侧先持锁时新引用不能提交，释放后继续。七类提交入口等待期间反复并发读取快照，证实不占s.mu、不改变已接受Revision。把Prepare准入故意挪到s.mu后，测试实际检出快照被堵至超时，突变已恢复。

实际旧producer是精确f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca，tracked生产源码diff为0；只注入受控测试入口。旧程序通过自己的公共API分别创建schema2普通job、schema3 managed base、schema4身份路由、schema5 AI pin/正文。每种数据验证：旧已打开进程持原worker.lock时新升级明确ErrLocked、没有新protocol备份，也不直接读取活跃bbolt；旧进程释放后才备份升级；升级后新启动旧程序及新引用提交后旧程序再启动都按其原schema guard拒绝6。旧job/body、managed引用与AI pin/artifact保留。缺旧二进制时明确skip，不把skip作为兼容证据。受控助手普通顶层skip只是进程入口；实际父验收确实启动旧/崩溃进程。

另有真实进程在完整备份已同步、floor提交前os.Exit77退出，之后旧路径继续接受新正文，再升级生成最新备份并保留旧完成备份。schema5 AI回执/取消/未知job迁移例由当前旧API的合法公共事务构造，不伪称它也是旧二进制producer；它证明受支持的持久字段不被清空、未知job拒绝重发、原补偿输入和codec pin保留，不代表真实模型/云端F3成功。

失败记录均保留：最初未实现API RED；AI副本缺pre6锚点 RED；原validator不接受6 RED；备份忽略空间 RED；bbolt丢失ErrSpace错误身份 RED；旧seal被回退floor后被覆盖 RED；缺meta导致snapshot panic RED。热写入缺seal的初次RED在stage/Prepare触发panic，并因原Prepare未解锁使测试Close挂住；核对实际PID/命令后SIGQUIT取得Mutex/Store.Close栈并终止该受控测试，不把未运行余项当作RED。新增事务前seal核验后七个变体全PASS。旧schema5夹具原本已有合法AI备份，首次误把整个upgrades目录存在视作违规；改为核对无新protection-*备份，保留该夹具错误为非验收证据。中间未使用import的编译错误与较早组件运行也不算最终成功。

复现：

```sh
DRIVEBRIDGE_TEST_OLD_STORE_BINARY=/absolute/path/to/old-store-reader.test go test ./internal/bridge/store -run '^TestProtectedStore' -count=1 -v
```

旧helper源码位于store/testdata，编译时只复制它到精确旧checkout的store包；旧历史helper保留。最终常规/race必须同时明确提供旧Store和旧history二进制。Windows/Linux交叉编译只算编译证据，macOS执行实际运行验收。

额外独立故障探针在前一轮全量/race已经通过后发现：DB文件缺失、原正文仍在时会被误当新盘。该探针只使用公开API和受控临时数据，当前源码在其运行期间仍与此前冻结SHA一致。随后缺DB/有正文、缺DB/有纯metadata备份、空DB/有正文（受保护与旧API）四个RED明确复现。修复在原worker.lock内、bbolt可能初始化前检查正文/升级备份足迹；拒绝生成替代DB、拒绝把零长度损坏文件改写成新库，保留原字节。前一轮全量/race保留为此修复前的中间证据；最终门槛重新执行。完全没有局部足迹的已知历史空根仍需后续持久根成员/source登记核验，不能把这个局部检查夸成完整的根丢失识别。

最终源码 `c0a6a62ad90e60bd07fe04db301e17710f8abafa`。最终定向组件（显式旧Store二进制）、独立公开API故障探针转绿、全量Bridge+CLI、四包完整race、Node47、Windows/Linux测试二进制编译全部终态退出0。全量manager250.485s/history101.812s/store145.903s/sync279.493s/CLI5.222s；完整race platform6.322s/store169.113s/history107.072s/manager295.890s，共532个主测试PASS，无失败或data race，仅既有macOS linker warning。最终两套大门槛同时提供精确旧Store和history二进制，四种旧Store来源、旧历史三组、崩溃/未知AI/缺DB与零DB均在race原始输出中明确PASS。16个源/测试文件在最终门槛期间摘要未变，设计SHA未改；全部日志、退出码、独立探针源码、旧源/helper/binary摘要及中间失败说明均已保存。此处仍不关闭T06/T04或整体目标，也不是正式安装验收。

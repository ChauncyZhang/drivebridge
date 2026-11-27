# T06 Native、离线与原始 source 交接

本批把保护协议接入实际 Native 和全部5个生产 Store 打开入口：Native、离线 Status、withStore、账号凭据守卫、删除审计。openHistoryStore/prepareHistoryStore在正确账号准入内登记持久根、核对原 source 并完成握手；服务返回前持久化完整历史 ownership，保证后续安装审计仍能发现已验证目录。withStore 回调显式接收本次 owned context，避免闭包沿用未准入的 context。多账号守卫按身份排序，先于 runtime/Store 局部锁准入。

Root InitialAbsent只表示未曾对外暴露的新初始化意图。已知ready根和原先有数据库的pending根，哪怕整个目录完全消失，也在创建目录/数据库前拒绝重建。首次新意图中断后允许继续。ExpectedHistorySource在原DB升级/恢复/实例写入之前核对，并在保护事务中持续验证；普通legacy Open不能悄悄忽略该选项。旧队列、原source和接受字节跨重启保持；握手失败关闭原Store所有权。首次夹具误用不存在的OpenBlob、安装回调误用context签名的编译错误保留，均未冒充行为RED；改为实际ReadBlob和原func()签名后验证。

RunWorker在runtime/factory之前准入及登记新意图，拒绝旧factory提供未参与协议的Store，原始事务快照与source绑定完成后才ready。启动锁在服务循环之前释放，长期服务保持取消上下文且不持有启动所有权。已登记的同物理目录配置别名，保留其它别名runtime锁至启动完成，防止先改写现有认证接口、随后才因原worker.lock被占用失败。正常config.Save原本就拒绝共用私有根；最初测试在这里提前失败，原日志保留；使用明确复制的旧配置并只移除新别名锁，真实复现原ipc.json消失，再逐字节恢复新锁保护，最终认证控制接口保持不变。这里只证明已登记别名，未宣称全量旧根bootstrap完成。

27个新增主测试、6个子测试覆盖原source、历史空根、pending含义、失败所有权释放、源被篡改拒绝接受、legacy期待值守卫、离线原队列、上下文继承、生命周期/账号/runtime顺序、启动握手与释放、旧factory、同根别名、缺登录身份、凭据守卫、删除和中断清理、安装归属及未绑定初始状态。原有安装测试重开真实新协议Store的夹具改用保护入口，所有原队列/状态/字节断言保留。新增数量不是S01–S44/160独立样本或真实模型/飞书的验收数量。

真实失败及修复记录全部保留：wrong source原先仍可打开；失败握手defer对已赋nil的返回值Close导致panic；离线原队列、丢失源和屏障三类错误；启动四类错误；账号守卫三类错误；既有删除用例遇到floor6；离线升级失去安装归属。移除live source事务校验会错误接受新代次，突变退出1后源码恢复。

首次广泛门槛发现本次接入引入生命周期自死锁：维护stopAdmitted已经持有排他生命周期，新增公共Status再次取共享侧。原Quiescence定向10秒超时栈准确指向该链，桌面维护原测试也失败。仅向两项owned广泛测试及子进程发SIGTERM，终态-15及完整记录保留，不计通过。新增内部statusAdmitted复用外层生命周期，原测试恢复，没有删断言/拉长产品超时。第二次完整Go退出1仅UI原打开文件夹用例：无身份且从未有数据的停用映射被误报保护错误。添加初始空映射/已知丢失历史源反例，恢复严格只读停用分支；已有owner或不明数据仍拒绝，不创建Store。原UI测试恢复。六包race在该最后只读分支前852主测试退出0，此前源码摘要单独保存，不能当成最终代码的全六包race。

最终source 78e888f1256f144d4985ad137781173b476edb89。最终26个源/测试文件摘要匹配；完整Bridge+CLI+全部vfs子包终态0（manager284.295s/store130.050s/sync260.177s/UI7.527s/CLI5.501s/vfs52.888s/cache47.785s）。最后只读修复后的manager/UI定向race43主测试终态0（27.183s/2.449s），无data race。Node47通过且JS输入未更改。最终Windows/Linux manager编译0；Store源在前一轮相同源码的两平台编译0，所有记录保留。全量Go及较早全六包race显式供给精确f829旧history/Store二进制，旧进程/旧Git损坏反例继续验证。跨平台仅声明编译，不宣称运行。

仍未完成T06：所有旧配置/停用/归档根的完整bootstrap与撤销/回滚证明；最终排他新鲜根revision/source/instance/revision/fence协调；实际删除后的持久退休证明（目前目录删除后全局成员仍ready，不能靠丢成员绕过）；完整AI资源/原请求/Previous/恢复/补偿/验证/规则引用保护；AI3、稳定逻辑owner与原预算迁移；部分缓存外层入口和真实组合跨重启。当前HistoryCompact仍旧早期保护摘要+长shared构建，必须与T07短发布候选作业正确接合。见t06-runtime-next-preflight.md。不能声称全局历史维护/本目标完成，也不运行task-done6。T04/T07–T12及全部R/V/S原范围保留。

正式0.2.43/账号盘/main/配置/SK/钥匙串未更改。无真实模型、飞书、登录、安装或推送，预算和30天/10版本/5GiB政策未变。

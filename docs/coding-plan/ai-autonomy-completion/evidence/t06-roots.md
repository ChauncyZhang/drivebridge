# T06 账号历史根登记基础组件

固定账号域内持久化root成员及revision；与当前config、profile/mount UUID和StateDir的可变配置无关。记录完整历史ownership、pending/ready握手和一次性原Store source。注册同一成员幂等；新增路径和config alias增加revision且保留旧根；不删除/退休成员。一个物理root只允许一个scope/source，同一source不能克隆到另一物理root。只读加载后旧快照不会被后续调用原地修改。

账号共享准入先于根catalogue局部锁；已有排他owner可读最终根清单，等待写者不占局部锁。初始origin身份先持久化，后续更新不替换origin；catalogue或origin任一缺失、schema/identity/instance/成员损坏均拒绝，不当空根成功。此基础实现不声称可证明两个文件同时被全部删除、同instance完整旧快照被回滚的完整性；全局owner迁移/原archive sources对账和最终协调仍须检验。首次origin已落盘而catalogue未落盘的中断也保守等待；没有虚称自动恢复完备。

9个新增主测试、2个子测试，包含跨config/重启加载、不可重绑source、改StateDir保留旧根、已知root完全消失不遗忘、scope/alias/source冲突、catalogue损坏不重写、catalogue/origin任一丢失不重建、6路并发注册+绑定得到全部6根且revision12、排他屏障期间首次注册不创建catalogue/origin/局部lock。初始缺API编译RED保留；真正数据RED复现同物理root两个source被加载接受，现拒绝。真实移除账号准入突变使2项屏障测试失败，源文件逐字节恢复。

source ce673a79479ce60adaba27d321c520d82dc84332。新增根组件与认证snapshot及原account-domain组合定向测试、对应selected race16主测试、Windows/Linux manager编译终态退出0；2文件最终摘要一致。此组件新增API尚无生产调用，未重复跑全量Bridge/Node；之前快照组件source7a83eb4d9的全量/582race/Node47证据在t06-snapshot.md，不能冒充本组件全量。完整全局接入后的广泛门槛仍必需。

T06仍未完成。下一个实际接入是：在lifecycle外层下完整发现installationConfigs/历史owners，持账号准入迁移/握手根；已知ready根缺DB拒绝初始化；Native启动在runtime锁前准入并脱离服务ctx；全部离线status/withStore/guard/remove改为相同保护协议与context传递；根完整性/source唯一性/每根认证新鲜快照在最终排他内核验，pending/未知/失联不发布或清理；显式退休必须有原引用/归档/补偿审计。完整AI引用/AI3/旧预算owner仍须完成。根Snapshot返回pending是库存状态，不是发布许可。

正式0.2.43、账号盘、main、配置、SK/钥匙串未修改；无云端/模型/登录/安装/推送。R01–R12/V01–V22/S01–S44/T04/T06–T12范围不变。

## 删除挂载时保留原历史来源

候选源码 `621a9c1ccf455a95b955e7d80eb38946cc19629a`。正常删除经现有挂载清理日志、账号保护和原运行锁，在删除 Store 文件前将来源、版本保护和最终归档进度提交到已有的双份历史根目录账本。账号维护从该账本核验已退出的来源。已有账本的原来源和历史关系仍保留，账本只接受原来源从就绪进入退出，旧路径不能重新建立生产 Store。

- 基线复现成功删除后的历史维护因缺少原数据库暂停，也复现一个配置能够误删另一配置共同登记的路径。修复后，主动退出且完成归档的根可被后续维护识别。意外缺库、其他配置登记的同一物理 Store 和未归档数据均阻止退出。
- 中断测试在实际写入最终来源记录后暂停，重试沿原清理日志完成。12 个版本的保护记录和正文从独立的历史仓库逐一读回复核，归档进度保留为 13。
- Manager 的删除、双份账本、原挂载握手和维护定向竞态回归共通过 27 个测试及子测试事件。全局 AI 目录和引用交接仍在 T06 范围。

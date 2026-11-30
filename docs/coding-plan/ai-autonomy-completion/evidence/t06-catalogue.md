# T06 历史目录版本门槛与旧进程验收（组件）

本组件不关闭T06。profile跨进程保护屏障、带revision/fence的保护快照、全部引用写路径、Store6/AI3迁移与旧任务/滚动预算交接仍必须完成；完整R01–R12、V01–V22、S01–S44及T07–T12保持不变。正式0.2.43、账号盘、配置与SK未改变，没有真实云端/模型/登录调用。

当前目录迁移在原history.lock独占内，先校验账号ledger、原index/head与原Git完整性，再在一次active.json原子替换中提交schema2、准确v1目录原始字节/摘要/身份和原Git head保护引用。普通发布保持2，清理保留升级备份引用的旧epoch及其数据。无历史数据的新仓库不因此保护空epoch。升级备份占用必须在T07/T10如实报告，不能为了5GiB预算偷偷删备份。

catalogue-v1-backup.json只是已提交权威备份的镜像。缺失或损坏时，从active.json内原子提交的备份重建，损坏原件按实际SHA保存；不靠两个分开提交的文件推断升级完成。原目录缺失/显式v1、错误账号、未知schema和坏JSON、原锁阻塞、反复发布/清理、镜像缺失/损坏、原Git head损坏和原Git blob实际损坏均有正反例。错误账号仍返回IdentityChanged；原Git不完整时不先提交版本门槛。

实际旧进程来自精确旧基线f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca，所有tracked生产源码diff为空；只添加受控测试进程入口。旧进程自己创建legacy Store及历史数据，避免依赖未来当前Store6。三组实测为：旧Repository已经打开后迁移、迁移后新启动旧进程、实际发布新epoch后旧进程再启动。旧Version/Pin/LeaseVersion/Open都按原源码拒绝schema2。旧LeaseVersion失败会释放新取得的锁；迁移前已持有的旧租约仍被当前发布保护。旧租约释放后版本可按政策从当前epoch过期，但升级备份Git blob在清理后仍可读取。

正常套件在未指定旧二进制时会明确skip旧进程验收；这种skip不能当作兼容证据。本轮组件、全量和相关race均显式提供DRIVEBRIDGE_TEST_OLD_HISTORY_BINARY。测试共11个新场景，其中旧生命周期场景包含上述三组真实进程、租约和备份数据检查。破坏Git对象的第一次注入被Git0444权限拒绝，作为夹具错误保留，不算RED；仅对受控临时对象chmod后，确实观察到缺少fsck时错误接受损坏body，再补齐校验。

可在同一源码仓库复现旧进程验收（旧checkout只初始化一次；已有checkout先确认HEAD和tracked diff）：

```sh
history_acceptance_repo=$(git rev-parse --show-toplevel)
history_acceptance_root="$history_acceptance_repo/.superpowers/sdd/development-ai-autonomy-completion"
git worktree add --detach "$history_acceptance_root/old-history-source" f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca
cp "$history_acceptance_repo/internal/bridge/history/testdata/old_reader_helper_test.go" "$history_acceptance_root/old-history-source/internal/bridge/history/drivebridge_old_reader_acceptance_test.go"
(cd "$history_acceptance_root/old-history-source" && go test -c -o "$history_acceptance_root/old-history-reader.test" ./internal/bridge/history)
DRIVEBRIDGE_TEST_OLD_HISTORY_BINARY="$history_acceptance_root/old-history-reader.test" go test -v ./internal/bridge/history -run TestCatalogue -count=1
```

最终源码 `be3f2fd56847cf120ec9b27f201aaa546700ef14`。selected components、全量Bridge+CLI、相关history/manager race及Node47均已退出0；最终所有兼容运行显式提供旧二进制，race原始输出确认两个实际旧源码验收均PASS，无skip或数据竞争。旧源码、harness和编译二进制SHA清单以及原始失败/成功日志一并保存；当前schema2不是允许安装的最终门槛，完整T06及T12必须继续。

全量manager209.058s/history51.194s/store101.890s/sync217.424s/CLI4.976s；相关race23个主测试通过，只有既有macOS linker warning。所有进程已结束，生产源码在最终验证期间未变；此证据不等于T06或整体目标完成。

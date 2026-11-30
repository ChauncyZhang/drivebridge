# T05 partial — 目录中断后验与原恢复回执绑定

本记录仅覆盖目录完整读取落盘后、回执提交前进程退出，以及 runner 对原恢复回执的校验。T04/T05 的整项验收、T06 迁移和原生验收仍未完成。

实际子进程在原 Engine 的目录刷新回调中 `os.Exit(77)`，跳过 Store.Close 和 FinishAIRecovery。重开并绑定原 scope 后，原 intent 存在而 receipt 未落盘。RED 复现：完整目录读取已落盘仍返回 unknown，无法自动补认。

新 intent 在准入事务保存 StartedAt 和准入前 DirectoryVerifiedAt。补认在同一事务核验原 action/hash、scope、对象身份/路径/generation、原诊断周期和准入后完整读取，再保存完成回执。不会调用目录刷新、模型或新建 action ID。缺失准入证据的旧记录保持 unknown；新增持久字段必须纳入 T06 兼容和旧 writer 门禁后才允许安装。

9 个中断场景通过：正常、AI 关闭、取消后的已发生读取可以只读补认；读取前中断、仅清诊断、新失败、身份变更、路径变更、同名替代均不能误认成功。5 个缺失/非法准入证据反例通过，包括旧记录无时间、action hash/version、周期或 input hash 不匹配。缺失 input hash 曾实际错误通过，保留 RED 后增加拒绝。

另一个 RED 发现 runner 只要取得 worker 回执就接受，未校验其与原请求的关系。现在严格绑定 action ID、原 expected、描述符及版本、前后证据、完成时间/结果和 verification hash。10 个场景通过：原回执允许 AI 关闭后只读确认；其余 9 类替换/缺失回执均不能完成或学习，也不重发原动作。RecoveryHash 共享到 model.Digest，原 v1 JSON 字段顺序及排除 ActionID 的契约保持不变。

源码 `e0b13865cc06d2c7320b5d98aedf4aa05c7906c7`。定向 Go、相关 race、Node 47 项和最终完整 `go test ./internal/bridge/... ./cmd/feishu` 均 exit0。首轮全套命令误写不存在的 cmd/drivebridge 路径而 exit1；该轮所有 Bridge 包通过（manager195.505s/store95.245s/sync154.703s），随后正确命令复用这些缓存、CLI 重新通过2.220s。原错误日志和最终 exit0 均保留，未把 exit1 说成通过。race 仅既有 macOS linker warning，无竞态报告。没有读取真实 SK、调用真实模型/云端或改动正式安装。

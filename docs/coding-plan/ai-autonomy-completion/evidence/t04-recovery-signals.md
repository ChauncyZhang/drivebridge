# T04 partial — 旧记录不变时的恢复信号

源码 `613fc375bffdcf8b3daa8243af93be7ea5424e6a` 的定向测试、完整 Bridge+CLI Go、相关race及47项Node均通过，Go/race最终退出码已落盘为0。T04仍未整项完成，整体Goal保持active。正式0.2.43、SK配置和业务内容未修改，无真实模型或云端调用。

## 实现

- Feishu 认证的 `profileStore.Bind` 在已有身份核验成功路径提交配置后，发布按配置/profile/身份绑定的原子恢复标记。退出登录不发布。该标记只有 schema、profile、身份摘要、随机 epoch 和时间，不含 AuthRef、SK、token 或 Cookie；它不是文档写权限证明。
- manager 将当前 epoch 作为进入等待时的基线。新且同身份的核验事件可让凭据/权限等待回到原任务的新鲜捕获；同一 epoch、普通设置变更、标记缺失/损坏/跨身份均不能当作恢复。缺失标记的 unobserved 哨兵不是已核验事件。
- 新事件仍绑定 owner/task/revision，保留 cycle、预算、诊断与等待历史；取消、AIoff及主动停挂载阻止新准入。标记生产者不启动挂载，也不读取SK或钥匙串。
- 中段 IPC 故障使用 worker_available 条件：认证 CaptureAI 成功可继续，即使文档语义未变化；已准入操作继续走原 receipt_observation，不变成新执行。
- Responses 传输错误、超时、429和5xx在原周期内退避重试：30秒指数增长，默认最多30分钟，服务端 RetryAfter 更长时遵守更长等待。只有期限到达、当前挂载可用且原预算仍允许才重新准入。所有实际探测/请求沿用持久预算，没有另开无预算HTTP健康探测。
- 服务重试受预算阻止时，任务转成明确的每日/周期预算等待，不伪装成服务仍不可用；转换不返回“已唤醒”ID，不清零调用数。预算等待保留原恢复阶段和历史。
- needs_observation/wait_external在诊断、规划、恢复阶段均有明确等待去向。needs_observation只可执行白名单中确认为只读的单个动作；携带重试写动作或不合约动作时等待，旧任务则保守停止直至T06采用。unsupported仍保留人工处置，不冒充可恢复。

## 验证范围

- AI：三种assessment×三个阶段；真实只读动作可准入、写动作不能借needs_observation准入，旧owner同样不能绕过；同/新/缺失credential epoch及不相关等待；中段worker恢复；两次真实持久ReserveCall后达到周期上限，不能靠重试清零。
- 认证worker/store/IPC的捕获边界受控，23种场景实际执行：原12种，加credential_restored、credential_same、permission_restored、credential_off、credential_canceled、credential_stopped、foreign_identity_marker、worker_restored、model_service、model_service_future、credential_marker_removed。
- 绑定标记测试验证：普通显示设置不生成事件、退出登录不生成恢复事件、恢复文件不含credential引用/密钥内容、未知schema拒绝。
- 首轮RED为缺少接口/字段；后续行为RED复现了服务预算阻塞仍返回唤醒ID、预算阶段被错误改成stopped、needs_observation携带写动作及旧owner绕过、删除marker被错当恢复。预算阶段问题属于本轮重构引入，已通过加强既有断言修正，不当作用户既有缺陷。
- 删除marker的manager夹具最初将Bind放在spec初始化前，产生编译错误；修正夹具后独立运行实际复现了错误唤醒。该夹具错误不是产品证据。

## 最终日志与中断记录

定向最终结果为 `t04-signals-green.log`。完整命令 `go test ./internal/bridge/... ./cmd/feishu -count=1` 的最终回归为 `t04-signals-final-go.log/.exit`，exit0，manager197.038s/store101.302s/sync156.069s。相关定向race为 `t04-signals-final-race.log/.exit`，exit0，无race报告，只有既有macOS LC_DYSYMTAB linker warning。47项Node记录为 `t04-signals-node.log`，exit0。

上一轮full-go执行句柄失效，OS也已无对应测试进程，但日志只含前9个包，不能认定完整通过；其记录保留为 `t04-signals-full-go.log`。相关race旧日志虽有两个包ok，未拿到终态退出码，最终另跑并写入exit文件，不使用弱证据补齐验证。

## 后续仍保留

- API设置或SK修正后的可靠唤醒（区别于本轮临时传输故障重试），以及原上游权限/网络异常的完整恢复和后验，继续按T04/T05补齐；重新核验登录不是取得文档ACL权限。
- 已核实 `manager.SaveAISettings` 每次保存新SK会创建新local UUID引用，session保存也产生新引用；下一步可以用规范endpoint/model/SecretRef的配置指纹识别有效更正，普通revision变化不应充当信号，无需读取SK来生成额外标记。仍需覆盖删除密钥、关闭AI、预算耗尽及相同配置等反例。
- T06旧owner/周期/滚动预算、取消/receipt和协议迁移仍是安装前置；不因此把旧任务改成新额度。
- 真实7目录问题、真实模型、原生安装及其余T05–T12/V01–V22/S01–S44门槛不由受控测试代替。

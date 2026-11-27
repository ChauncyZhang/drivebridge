# T04 — AI接口配置修正后的自动唤醒

状态：源码 `158d8a5e87add1cdd8542f6179cbb4cd8e89dde6` 的定向组件、完整Bridge+CLI Go、相关race和47项Node均exit0，退出码已落盘。本记录不是整体Goal完成或正式安装证明。

## 行为

- 规范化endpoint、model和私有SecretRef构成不可逆配置指纹，不读SK值。普通Revision/PolicyRevision、预算或等价URL变更不改变该指纹。实际保存新SK的现有设置流程生成新local UUID引用，无需新增密钥文件观察或nonce。
- credential_unavailable、invalid_configuration、HTTP400/401/403/404、错误流式响应、probe_echo_mismatch和probe_patch_mismatch进入ai_configuration等待。原输入、任务、cycle、已用预算及等待历史保留，不需逐个点击重试。
- 结构化响应的最多2次自动纠正保持。耗尽后规范owner等待实际配置更正；更换模型不重置OutputCorrections，后续不合约输出不能获得另一轮纠正额度。旧非规范任务维持原停止行为，T06采用前不安装。
- 完整认证worker扫描后，manager只在当前接口/模型/密钥引用均有效时发出model_configuration_changed；worker停用、AIoff、取消、配置未变、密钥删除或预算耗尽均不能买到新调用。唤醒回到新鲜捕获，独立probe/校验与原执行器后验仍是写入和完成门槛。
- 设置需要修正时只产生按账号/原因合并的必要通知；UI说明保存新接口、模型或密钥后按原任务和预算检查，避免把OpenAI密钥错误显示成飞书登录问题。

## 已验证

- 配置指纹排除普通设置和规范化等价URL，不暴露密钥引用。九类配置/兼容性错误进入等待；相同配置不重试；缺失密钥不当作修复；正确配置继续同一task/cycle；预算耗尽显示周期等待。
- 最多纠正次数耗尽后，更换模型可重新检查，但纠正次数和cycle保持。
- 真实设置保存测试使用受控临时密钥，确认现有SaveAISettings替换密钥时生成新SecretRef和新指纹；没有读取正式SK。
- 认证IPC场景由23扩展到34：新增key、endpoint、model实际更正，revision、deleted、canceled、off、stopped、budget反例，以及new_origin和new_origin_key。
- 域名改变时config.SaveAISettings原本会清除旧密钥引用。最初endpoint正例误换域名，按正确保护契约应继续等待；修正夹具为同域路径更正，并增加跨域不带新密钥不能唤醒、跨域同时保存新密钥才可继续的两个独立用例。没有放松原保护来让测试通过。
- 新的AI配置等待标签、自动继续说明和历史预算渲染由Node行为测试核验；47项Node全通过。

## 证据与后续

保留model-config-red、runtime-red、compatibility-red和ui-red；最后组件、full-go、race、node各有日志及落盘exit，均exit0。完整命令为 `go test ./internal/bridge/... ./cmd/feishu -count=1`，manager205.180s/store99.136s/sync156.788s。race有既有macOS LC_DYSYMTAB linker warning，无race报告。

T04基础条件及配置恢复接口已可用；原上游读写恢复和最终证明由T05原执行器闭环核验，旧owner/滚动预算/取消和回执采用由T06完成，正式安装前不能跳过。其余T05–T12、当前7项真实目录处置及原生/真实模型门槛保持未通过。账号盘范围、正式0.2.43和实际SK均未修改。

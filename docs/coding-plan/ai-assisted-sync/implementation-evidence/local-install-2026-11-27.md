# macOS 本地独立安装测试

2026-11-27，用户选择“独立测试配置，保留现有 0.2.32”。已安装本地未签名测试版 0.2.33，管理页已打开。

- 启动器：`/Users/rrong/Applications/DriveBridge AI Test/启动 AI 测试.command`
- 配置：`/Users/rrong/Library/Application Support/DriveBridge AI Test/config.json`
- 状态/缓存：上述测试目录内的 `state`、`cache`，均通过配置读取及运行期 descriptor 校验。
- 完整构建产物：`/Users/rrong/Applications/DriveBridge AI Test/.build-artifacts/ai-local-test-0.2.33-isolated-ui/`。
- 产品代码提交：`6d4c0159d`。构建期间尚未提交此处相同源码，二进制 VCS dirty 元数据不作为 clean-release 证明。

正式 `/Applications/DriveBridge.app` 仍为 0.2.32，没有替换其配置、挂载或应用。系统用户级的飞书身份服务仍共享；独立配置并不等同独立 OS 用户凭据域，测试中不要注销/解绑生产账号。

## 实际验证

| 检查 | 结果 |
| --- | --- |
| 完整 macOS arm64 桌面 DMG/PKG/tar 构建 | 退出0；本地 unsigned-test 产物 |
| 安装后 payload 文件清单/哈希校验 | 退出0 |
| 正式版运行期间独立 GUI 启动 | 通过，使用测试 state/ui |
| 本机会话、配置、AI 设置 API 及内嵌 AI 页面资源 | HTTP 校验通过；没有配置或发送 SK |
| desktop/manager/cmd-feishu 相关测试 | 全部退出0；最终 desktop/cmd-feishu race 退出0 |
| `TestNativeMount`，实际 cmount 驱动、受控上游 | 退出0；临时挂载读写/fsync/rename 与注入错误恢复证据已保留 |
| 真实 AI Responses、真实飞书写入、AI 原生安全存储测试 | 未运行；测试账号、挂载、URL/模型/SK 尚待配置 |

本次发现并修复了独立运行故障：GUI 和桌面此前总用系统默认 UI 运行目录；当正式版已运行时，独立配置触发 `UI descriptor identity mismatch`。两入口改用配置生效的 state 根，默认配置保持原路径和身份算法。新增 `TestIndependentConfigUIRunsBesideDefaultHost` 实际 RED→GREEN，并通过相关竞态测试。

最初 HTTP smoke 曾错误地假设公开 `/api/config` 返回私有 state/cache 路径，导致脚本 KeyError；修正为读取本地测试配置核验私有路径。未因此修改产品公开 API。

本记录是先前 audit.json 之后的增量验证，不改变旧审核目标，也不代替真实模型质量、云端和完整平台发布门槛。没有系统级安装器升级、登录启动注册、生产凭据变更或云端写入。

## 人工操作范围

首次需在测试管理页配置账号与专用测试挂载，再填 Responses URL、模型和 SK，选择自动模式和允许范围，可先用仅本次运行密钥。登录/二次验证/新增权限、系统安全存储解锁、服务密钥或额度问题仍需人工处理。

正常可证明的格式修复、内容合并、受限恢复、回读和规则复用无需逐项批准。长期无法核验的派发结果、来源证据不足、内容保护校验反复失败、未支持转换/恢复和自动预算耗尽会停止相应任务，需人工排查或修正文档/配置。当前没有专用的一键重试 stopped 任务入口；不能承诺额度恢复或次日自动重试所有已停止任务。临时 worker 离线和远端等待属于自动等待；主动停止的挂载需要人工重新启动。

错误结果可人工撤销、停用相关规则；确定性的规则证据退化已有自动隔离。关闭模型和关闭已学习规则是两个独立开关。

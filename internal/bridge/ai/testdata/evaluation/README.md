# AI 自动处理评测

`synthetic-120.json` 是内部编写的 120 个合成样例，包含独立修改、数值冲突、格式转换、未知写入、权限等待和资源保护。它不含真实业务数据，也没有独立人工复核。**文件存在或单元测试通过不代表真实模型达到质量目标。**

模型请求与结果评分分开：评分使用确定性候选验证、给定的预期结果、格式不变量和恢复 descriptor；模型自己的成功判断不计分。格式规则复用率是纯规则回放指标，不能代替云端 F3 确认或长期生产命中率。

真实模型评测入口为 integration 包的 `TestAIModelEvaluation`。显式设置 `DRIVEBRIDGE_AI_EVALUATE=1`、`DRIVEBRIDGE_LIVE=1`、`DRIVEBRIDGE_AI_TEST_SETTINGS` 和 `DRIVEBRIDGE_AI_EVAL_CORPUS` 后才会访问模型；密钥必须在 OS 安全存储中，不接受 env/argv 传入 SK。评测设置的每日调用预算至少为样例数加 2。

发布必需模式 `DRIVEBRIDGE_AI_REQUIRE_EVALUATION=1` 要求至少 120 例、`independently_reviewed=true` 和有效复核引用。应由独立人员校验并扩充脱敏样例后生成单独的语料文件，不能把本文件直接改一个标志当成复核证据。目标为完成率至少 85%、格式规则回放至少 90%；真实云端和双平台原生验收另行运行。

# T06 缓存启动与服务所有权

缓存构造在创建目录、replay、reconcile之前取得账号引用准入。构造结束释放本次所有权，长期服务、清理器、异步writeback与managed worker使用保留取消/截止时间/配置值且脱离全部账号所有权链的context；后续每次工作独立准入。

真实初始RED包括继承所有权释放后保存报expired，以及两种构造路径在等待屏障前创建缓存目录。新增平台3个主测试和缓存3个主测试（managed/legacy-enable共5个缓存场景）。异步writeback核验实际接受字节且队列清空；最初夹具包装local object导致部分上传rename失败，保留原日志，改用夹具Inplace上传后才接受最终GREEN。无生产选项变更。

两次实际突变均退出1：删除context脱离后活跃排他所有权和跨账号链测试失败；writeback恢复旧构造context后真实上传连续expired并超时。生产源码逐字节恢复，最终5文件摘要在全部门槛期间一致。

最终source 359b0a67ae590d09625db092b3f4f619c398dc8d。全量Bridge+CLI+vfs所有子包、完整七包race、Node47、Windows/Linux platform和vfscache编译终态退出0。race656个主测试通过，无data race；全量manager279.180s/sync305.922s/store171.682s/vfs74.350s/cache62.154s，race manager315.591s。全量/race显式使用原f829旧history/Store二进制；macOS已有linker warning保留。跨平台仅声明编译。

仍未完成T06：全局历史根/修订、认证新鲜快照和离线独占、Native/全部离线路径接入、完整AI保护引用、AI3与旧owner/预算迁移；缓存其余独立入口及真实保护Store+VFS+WAL重启组合仍待完成。T04/T06及全部后续R/V/S/T07–T12保持原范围。正式0.2.43、账号盘、配置、SK、钥匙串、main未变，无真实模型/云端/安装/推送。

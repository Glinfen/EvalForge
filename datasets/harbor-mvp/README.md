# EvalForge 的 Harbor MVP 题集

六题从已锁定的 PatchLoop `benchmarks/coding_tasks.json` 转换，原 fixture 字节、指纹、测试命令、必需修改和禁止修改文件均保留在各题 `acp-task.json`。PatchLoop 源码集合指纹为 `491edf68aa1876d25764682dd8623eced59cd76fea2b3ed4c54190abbeaeea3f`；转换器验证全部来源文件，运行时调用原有 `acp_runner.grading.grade`，没有另写一套判题逻辑。

`task.toml.in` 是构建模板，不能直接用于执行。`scripts/build_agent_tasks.py` 先构建固定工具链和各题镜像，再把不可变镜像 ID 写入独立 task 目录。`scripts/prepare_harbor_tasks.py install` 验证目录清单并安装到 `DATA_ROOT/tasks/<source_sha256>/tasks/`；已有同指纹目录内容不一致时拒绝覆盖。新镜像或验证器产生新的 dataset revision。

Harbor 收集整个 `/workspace/repo`，排除 Git 元数据、PatchLoop 会话和 Python 缓存。agent 结束时的 hook 记录文件哈希、长度、执行位与基线；独立 verifier 恢复后必须逐项相同，保留增加、修改及删除语义。这个内部恢复清单不等于 TASK-08 的发布产物或下载 API。

固定补丁来自 `testdata/vnext/task07/patches.json`，正确补丁应通过，错误补丁只添加注释并保留缺陷。修改测试/配置属于有效的文件策略失败；基线不符、产物缺失、测试启动失败或超时属于 verifier error，不发布 false reward。验证器不接收 provider 凭据，Docker 网络固定为 internal。

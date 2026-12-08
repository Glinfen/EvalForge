# EvalForge 的 OpenJarvis 开发样题

`open-jarvis__OpenJarvis-465` 来自 SWE-rebench 2026 年 7 月题集。该题曾在旧实验中出现过，用于检查接入兼容性。目录保留上游包的七个文件。`manifest.json` 记录父题集的内容哈希、开发集分组及逐文件 SHA-256。

默认构建命令与整批导入都调用 Harbor 的题集解析器。准备阶段校验原题，将 agent 工具叠加到原题环境镜像。参考解答留在管理员的源目录。Harbor 在 agent 结束后上传原始 `tests/`，在共享工作区执行 `tests/test.sh`。脚本负责还原其目标测试、应用测试补丁、运行测试、解析结果并写入 reward。原题配置允许公共网络，verifier 时限为 3000 秒。

平台把 Harbor 返回的 rewards 保存为 `verifier_record`。本题的 `reward=1` 和 `reward=0` 分别计为通过和未通过。Harbor 未产出结果时记录验证错误。本题的 `artifacts` 为空，复现实验需要用相同题集和镜像重新运行。

旧的独立 verifier 曾检查改动文件名单和 JUnit 执行情况，历史成绩绑定其原始 revision。新构建会生成独立的题集版本和 verifier revision。[构建与登记步骤](../../README.md#题集准备与-agent-接入)

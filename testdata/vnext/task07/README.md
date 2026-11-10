# Registered adapter verification fixtures

所有响应、凭据值和价格均为合成测试常量。`providers.toml` 与 `bindings.json` 只指向容器内 `127.0.0.1:17891`，不可当作真实 provider 配置。

- `patches.json`：六个 MVP 题和一个 OpenJarvis 题的固定正确补丁；负例保留原缺陷，只添加注释。
- `transport_stub.py`：实际 Codex/PatchLoop CLI 的回环 HTTP 响应，覆盖模型名称、high effort、选中凭据、成功、服务端失败和 PatchLoop 审批退出。不会转发请求。
- Codex 直接使用固定 Harbor Codex 类。原适配器在外部容器沙箱下使用 autonomous bypass，不能把它描述为逐工具审批支持；其审批事件解析仍由 TASK-02 合成故障样例覆盖。
- PatchLoop 只预授权题目声明的代码编辑及 pytest 命令；未授权操作由原 CLI 返回审批状态，适配器不 approve、不 resume。
- 固定的上游兼容补丁见 `executor/patches/patchloop-policy-binding.patch`；`test_patchloop_policy_source.py` 验证 CLI 配置的 allow/deny 在 gateway 版本变化后仍生效，未匹配动作仍需审批，旧持久化 allow 不因修补重新生效。

`executor/tests/test_task_agents_docker.py` 需要显式 Linux/Docker 开关。固定补丁和回环响应证明接口、运行环境及验证器兼容性，不证明模型能解题。真实模型无人值守验收仍在 TASK-14。

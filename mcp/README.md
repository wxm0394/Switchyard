# Switchyard MCP Server（把 Switchyard 免费算力池变成 Gemini Web / AI Studio 的外脑子 Agent）

`mcp/switchyard_mcp.py` 是一个**零第三方依赖**（纯 Python 3 标准库）的 `stdio` MCP Server。
把它挂载到 **GemBridge** 或 **MCP-SuperAssistant-G** 后，你在 `gemini.google.com/app` 或 `aistudio.google.com` 对话时，Gemini Web 只需担任「总架构师」，把大量消耗 Token 的读码、总结、翻译、多模型交叉评审自动卸载到你本地或 RackNerd 上的 **Switchyard MAB 免费模型池**。

## 暴露的 4 个 MCP 工具

| 工具名 | 作用 |
| :--- | :--- |
| `switchyard_list_models` | 查询 Switchyard 当前在线的模型与轮转别名（`/v1/models`） |
| `switchyard_ask` | 把子任务委派给 Switchyard 免费/廉价模型，自动剥离 `<think>` 节省网页上下文 |
| `switchyard_scan_files` | 在 `SWITCHYARD_WORKSPACE_ROOT` 沙箱内读取最多 20 个本地文件，用 Switchyard 消耗 Token 完成分析，仅把精炼结论传回 Gemini Web |
| `switchyard_cross_check` | 把 Gemini Web 写好的代码/方案送给 Switchyard 里的另一个模型做独立 Peer Review |

## 接入方式 1：挂载到 GemBridge / MCP-SuperAssistant-G（标准 `mcpServers` JSON）

将以下配置添加到 **GemBridge** 的 MCP Hub 配置或 **MCP-SuperAssistant-G** 的本地 MCP 代理配置文件中：

```json
{
  "mcpServers": {
    "switchyard": {
      "command": "python3",
      "args": ["/path/to/Switchyard/mcp/switchyard_mcp.py"],
      "env": {
        "SWITCHYARD_BASE_URL": "http://127.0.0.1:3000/v1",
        "SWITCHYARD_API_KEY": "你的-switchyard-key-如有",
        "SWITCHYARD_DEFAULT_MODEL": "auto",
        "SWITCHYARD_WORKSPACE_ROOT": "/path/to/your/workspace"
      }
    }
  }
}
```

> 如果你的 Switchyard 部署在 RackNerd VPS 上，把 `SWITCHYARD_BASE_URL` 改成你的网关地址（例如 `https://railways.astana.qzz.io/v1` 或 Tailscale 地址 `http://100.107.4.47:3000/v1`）即可。

## 在 `gemini.google.com/app` 中的用法示例

- **卸载大仓库读码**：
  > 「调用 `switchyard_scan_files` 读取 `go/internal/gateway/gateway.go` 和 `go/internal/gateway/admin.go`，帮我总结 MAB 路由权重是怎么持久化的，只给我核心结论。」
- **多模型交叉复核**：
  > 「把你刚才写的这段 Go 代码发给 `switchyard_cross_check`（指定模型 `deepseek-v3` 或 `auto`），检查有没有并发竞态或安全隐患。」

## 本地自测

```bash
python3 -m unittest discover -s mcp -v
```

# Switchyard MCP Server (Turn Switchyard's Free Compute Pool into an External Sub-Agent for Gemini Web / AI Studio)

`mcp/switchyard_mcp.py` is a **zero-third-party-dependency** (pure Python 3 standard library) `stdio` MCP Server.
Once attached to **GemBridge** or **MCP-SuperAssistant-G**, Gemini Web can act as the "Chief Architect" while offloading token-heavy code reading, summarization, translation, and multi-model cross-review tasks to your local or RackNerd **Switchyard MAB free model pool**.

## 4 Exposed MCP Tools

| Tool Name | Purpose |
| :--- | :--- |
| `switchyard_list_models` | Query models and rotation aliases currently online in Switchyard (`/v1/models`) |
| `switchyard_ask` | Delegate subtasks to free/low-cost Switchyard models, automatically stripping `<think>` blocks to save web context |
| `switchyard_scan_files` | Read up to 20 local files inside the `SWITCHYARD_WORKSPACE_ROOT` sandbox, analyze them using Switchyard tokens, and return only concise findings to Gemini Web |
| `switchyard_cross_check` | Send code/designs written by Gemini Web to another model in Switchyard for independent peer review |

## Integration Option 1: Attach to GemBridge / MCP-SuperAssistant-G (Standard `mcpServers` JSON)

Add the following configuration to **GemBridge**'s MCP Hub config or **MCP-SuperAssistant-G**'s local MCP proxy configuration file:

```json
{
  "mcpServers": {
    "switchyard": {
      "command": "python3",
      "args": ["/path/to/Switchyard/mcp/switchyard_mcp.py"],
      "env": {
        "SWITCHYARD_BASE_URL": "http://127.0.0.1:3000/v1",
        "SWITCHYARD_API_KEY": "your-switchyard-key-if-any",
        "SWITCHYARD_DEFAULT_MODEL": "auto",
        "SWITCHYARD_WORKSPACE_ROOT": "/path/to/your/workspace"
      }
    }
  }
}
```

> If your Switchyard instance is deployed on a RackNerd VPS, point `SWITCHYARD_BASE_URL` to your gateway endpoint (e.g., `https://railways.astana.qzz.io/v1` or a Tailscale address like `http://100.107.4.47:3000/v1`).

## Usage Examples in `gemini.google.com/app`

- **Offload large-repo code reading**:
  > "Call `switchyard_scan_files` to read `go/internal/gateway/gateway.go` and `go/internal/gateway/admin.go`, summarize how MAB routing weights are persisted, and return only the key conclusions."
- **Multi-model cross-review**:
  > "Send the Go code you just wrote to `switchyard_cross_check` (using model `deepseek-v3` or `auto`) to check for concurrency races or security issues."

## Local Self-Test

```bash
python3 -m unittest discover -s mcp -v
```

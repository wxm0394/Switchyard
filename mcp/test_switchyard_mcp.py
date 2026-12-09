#!/usr/bin/env python3
"""Unit and end-to-end stdio JSON-RPC tests for mcp/switchyard_mcp.py."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import switchyard_mcp as sm  # noqa: E402


class _MockSwitchyardHandler(BaseHTTPRequestHandler):
    def log_message(self, format: str, *args) -> None:  # silence test HTTP logs
        pass

    def do_GET(self) -> None:
        if self.path == "/v1/models":
            body = json.dumps(
                {"object": "list", "data": [{"id": "auto"}, {"id": "deepseek-v3"}, {"id": "qwen-coder"}]}
            ).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self) -> None:
        if self.path == "/v1/chat/completions":
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length).decode("utf-8")
            req_json = json.loads(raw)
            user_text = req_json["messages"][-1]["content"]
            reply = f"<think>internal chain</think>Analyzed OK: {user_text[:60]}"
            body = json.dumps(
                {
                    "id": "chatcmpl-test",
                    "model": req_json.get("model", "auto"),
                    "choices": [{"index": 0, "message": {"role": "assistant", "content": reply}}],
                    "usage": {"prompt_tokens": 120, "completion_tokens": 30, "total_tokens": 150},
                }
            ).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_response(404)
        self.end_headers()


class SwitchyardMCPTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.httpd = HTTPServer(("127.0.0.1", 0), _MockSwitchyardHandler)
        cls.port = cls.httpd.server_address[1]
        cls.thread = threading.Thread(target=cls.httpd.serve_forever, daemon=True)
        cls.thread.start()
        cls.base_url = f"http://127.0.0.1:{cls.port}/v1"

    @classmethod
    def tearDownClass(cls) -> None:
        cls.httpd.shutdown()
        cls.httpd.server_close()

    def test_strip_think_blocks(self) -> None:
        self.assertEqual(sm.strip_think_blocks("<think>abc\ndef</think>\nFinal Answer"), "Final Answer")

    def test_workspace_path_sandboxing(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            (root / "ok.txt").write_text("hello", encoding="utf-8")
            self.assertEqual(sm.resolve_safe_workspace_path("ok.txt", root), root / "ok.txt")
            with self.assertRaises(PermissionError):
                sm.resolve_safe_workspace_path("../etc/passwd", root)

    def test_end_to_end_stdio_mcp_protocol(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            (root / "sample.py").write_text("def add(a, b):\n    return a + b\n", encoding="utf-8")

            env = os.environ.copy()
            env["SWITCHYARD_BASE_URL"] = self.base_url
            env["SWITCHYARD_API_KEY"] = "sk-test"
            env["SWITCHYARD_WORKSPACE_ROOT"] = str(root)

            requests = [
                {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}},
                {"jsonrpc": "2.0", "method": "notifications/initialized"},
                {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
                {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "switchyard_list_models", "arguments": {}}},
                {
                    "jsonrpc": "2.0",
                    "id": 4,
                    "method": "tools/call",
                    "params": {"name": "switchyard_ask", "arguments": {"prompt": "hello switchyard", "model": "deepseek-v3"}},
                },
                {
                    "jsonrpc": "2.0",
                    "id": 5,
                    "method": "tools/call",
                    "params": {
                        "name": "switchyard_scan_files",
                        "arguments": {"paths": ["sample.py"], "question": "What does add do?"},
                    },
                },
                {
                    "jsonrpc": "2.0",
                    "id": 6,
                    "method": "tools/call",
                    "params": {
                        "name": "switchyard_cross_check",
                        "arguments": {"content": "def add(a, b): return a + b"},
                    },
                },
            ]

            stdin_payload = "\n".join(json.dumps(r) for r in requests) + "\n"
            proc = subprocess.run(
                [sys.executable, str(Path(__file__).resolve().parent / "switchyard_mcp.py")],
                input=stdin_payload,
                text=True,
                capture_output=True,
                env=env,
                timeout=15,
                check=True,
            )

            lines = [json.loads(line) for line in proc.stdout.strip().splitlines() if line.strip()]
            self.assertEqual(len(lines), 6)  # notification produces no response

            # id=1 initialize
            self.assertEqual(lines[0]["result"]["serverInfo"]["name"], "switchyard-mcp")
            # id=2 tools/list
            tool_names = [t["name"] for t in lines[1]["result"]["tools"]]
            self.assertEqual(
                tool_names,
                ["switchyard_list_models", "switchyard_ask", "switchyard_scan_files", "switchyard_cross_check"],
            )
            # id=3 list_models
            models_out = json.loads(lines[2]["result"]["content"][0]["text"])
            self.assertIn("deepseek-v3", models_out["models"])
            # id=4 ask (verifies <think> stripped & token usage shown)
            ask_text = lines[3]["result"]["content"][0]["text"]
            self.assertNotIn("<think>", ask_text)
            self.assertIn("total=150", ask_text)
            # id=5 scan_files
            scan_text = lines[4]["result"]["content"][0]["text"]
            self.assertIn("files_scanned=1", scan_text)
            # id=6 cross_check
            cc_text = lines[5]["result"]["content"][0]["text"]
            self.assertIn("Analyzed OK:", cc_text)


if __name__ == "__main__":
    unittest.main()

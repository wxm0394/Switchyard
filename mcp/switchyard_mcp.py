#!/usr/bin/env python3
"""
Switchyard MCP Server (Zero-Dependency Python 3 stdio JSON-RPC 2.0)

Exposes your Switchyard AI gateway (MAB free/cheap model pool) as MCP Sub-Agent tools
so Gemini Web (gemini.google.com/app), Google AI Studio, or Claude Web—via GemBridge
or MCP-SuperAssistant-G—can offload token-heavy file reading, summarization, batch Q&A,
and independent code reviews onto Switchyard while keeping the web chat context lean.

Environment Variables:
  SWITCHYARD_BASE_URL       Default: http://127.0.0.1:3000/v1
  SWITCHYARD_API_KEY        Optional Bearer API key for Switchyard
  SWITCHYARD_DEFAULT_MODEL  Default: auto
  SWITCHYARD_WORKSPACE_ROOT Allowed root directory for switchyard_scan_files (default: cwd)
  SWITCHYARD_TIMEOUT_SEC    HTTP timeout in seconds (default: 120)
"""

from __future__ import annotations

import json
import os
import re
import sys
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

SERVER_NAME = "switchyard-mcp"
SERVER_VERSION = "0.1.0"
PROTOCOL_VERSION = "2024-11-05"
USER_AGENT = "Switchyard-MCP/0.1.0"


def _get_config() -> Dict[str, Any]:
    base_url = os.getenv("SWITCHYARD_BASE_URL", "http://127.0.0.1:3000/v1").strip().rstrip("/")
    api_key = os.getenv("SWITCHYARD_API_KEY", "").strip()
    default_model = os.getenv("SWITCHYARD_DEFAULT_MODEL", "auto").strip() or "auto"
    workspace_root = Path(os.getenv("SWITCHYARD_WORKSPACE_ROOT", os.getcwd())).expanduser().resolve()
    try:
        timeout_sec = float(os.getenv("SWITCHYARD_TIMEOUT_SEC", "120"))
    except ValueError:
        timeout_sec = 120.0
    return {
        "base_url": base_url,
        "api_key": api_key,
        "default_model": default_model,
        "workspace_root": workspace_root,
        "timeout_sec": max(5.0, timeout_sec),
    }


def strip_think_blocks(text: str) -> str:
    """Removes <think>...</think> reasoning chains to save web-chat context window."""
    if not text:
        return ""
    cleaned = re.sub(r"<think>[\s\S]*?</think>", "", text, flags=re.IGNORECASE)
    if "<think>" in cleaned.lower():
        cleaned = re.sub(r"<think>[\s\S]*?(?=(?:\n#|\n\{|\n\[|$))", "", cleaned, flags=re.IGNORECASE)
    return cleaned.strip()


def _http_json(
    url: str,
    method: str = "GET",
    payload: Optional[Dict[str, Any]] = None,
    api_key: str = "",
    timeout_sec: float = 120.0,
) -> Dict[str, Any]:
    headers = {
        "Accept": "application/json",
        "User-Agent": USER_AGENT,
    }
    if api_key:
        headers["Authorization"] = f"Bearer {api_key}"

    data = None
    if payload is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(payload, ensure_ascii=False).encode("utf-8")

    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout_sec) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            return json.loads(raw) if raw.strip() else {}
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", errors="replace")[:500]
        raise RuntimeError(f"Switchyard HTTP {exc.code} from {url}: {body}") from exc
    except urllib.error.URLError as exc:
        raise RuntimeError(f"Cannot reach Switchyard at {url}: {exc.reason}") from exc


def call_switchyard_chat(
    messages: List[Dict[str, str]],
    model: Optional[str] = None,
    temperature: float = 0.2,
    max_tokens: Optional[int] = None,
    strip_think: bool = True,
    cfg: Optional[Dict[str, Any]] = None,
) -> Tuple[str, str, Dict[str, Any]]:
    """Calls POST {base_url}/chat/completions and returns (content, used_model, usage)."""
    c = cfg or _get_config()
    chosen_model = (model or c["default_model"] or "auto").strip()
    payload: Dict[str, Any] = {
        "model": chosen_model,
        "messages": messages,
        "temperature": temperature,
    }
    if max_tokens is not None and int(max_tokens) > 0:
        payload["max_tokens"] = int(max_tokens)

    resp = _http_json(
        url=f"{c['base_url']}/chat/completions",
        method="POST",
        payload=payload,
        api_key=c["api_key"],
        timeout_sec=c["timeout_sec"],
    )
    choices = resp.get("choices") or []
    raw_content = ""
    if choices and isinstance(choices[0], dict):
        msg = choices[0].get("message") or {}
        raw_content = str(msg.get("content") or "")
    content = strip_think_blocks(raw_content) if strip_think else raw_content
    used_model = str(resp.get("model") or chosen_model)
    usage = resp.get("usage") if isinstance(resp.get("usage"), dict) else {}
    return content, used_model, usage


def resolve_safe_workspace_path(rel_or_abs_path: str, workspace_root: Path) -> Path:
    """Resolves a path and strictly verifies it stays inside workspace_root."""
    raw = Path(rel_or_abs_path).expanduser()
    candidate = (workspace_root / raw).resolve() if not raw.is_absolute() else raw.resolve()
    try:
        candidate.relative_to(workspace_root)
    except ValueError as exc:
        raise PermissionError(
            f"Access denied: '{rel_or_abs_path}' resolves outside SWITCHYARD_WORKSPACE_ROOT ({workspace_root})."
        ) from exc
    return candidate


def _format_usage_header(used_model: str, usage: Dict[str, Any]) -> str:
    pt = usage.get("prompt_tokens")
    ct = usage.get("completion_tokens")
    tt = usage.get("total_tokens")
    if tt is not None or (pt is not None and ct is not None):
        return f"[Switchyard · model={used_model} | tokens: prompt={pt}, completion={ct}, total={tt}]\n\n"
    return f"[Switchyard · model={used_model}]\n\n"


def tool_list_models(args: Dict[str, Any], cfg: Optional[Dict[str, Any]] = None) -> str:
    c = cfg or _get_config()
    resp = _http_json(
        url=f"{c['base_url']}/models",
        method="GET",
        api_key=c["api_key"],
        timeout_sec=min(15.0, c["timeout_sec"]),
    )
    items = resp.get("data") or []
    model_ids = [str(item.get("id")) for item in items if isinstance(item, dict) and item.get("id")]
    return json.dumps(
        {
            "base_url": c["base_url"],
            "default_model": c["default_model"],
            "count": len(model_ids),
            "models": model_ids,
        },
        ensure_ascii=False,
        indent=2,
    )


def tool_ask(args: Dict[str, Any], cfg: Optional[Dict[str, Any]] = None) -> str:
    prompt = str(args.get("prompt") or "").strip()
    if not prompt:
        raise ValueError("Parameter 'prompt' is required and cannot be empty.")
    system_prompt = str(args.get("system_prompt") or "You are a concise, accurate engineering sub-agent.").strip()
    model = args.get("model")
    temperature = float(args.get("temperature", 0.2))
    max_tokens = args.get("max_tokens")
    strip_think = bool(args.get("strip_think", True))

    messages = [
        {"role": "system", "content": system_prompt},
        {"role": "user", "content": prompt},
    ]
    content, used_model, usage = call_switchyard_chat(
        messages=messages,
        model=model,
        temperature=temperature,
        max_tokens=max_tokens,
        strip_think=strip_think,
        cfg=cfg,
    )
    return _format_usage_header(used_model, usage) + content


def tool_scan_files(args: Dict[str, Any], cfg: Optional[Dict[str, Any]] = None) -> str:
    c = cfg or _get_config()
    paths = args.get("paths")
    question = str(args.get("question") or "").strip()
    if not isinstance(paths, list) or not paths:
        raise ValueError("Parameter 'paths' must be a non-empty array of file paths.")
    if not question:
        raise ValueError("Parameter 'question' is required.")

    max_files = min(20, len(paths))
    max_chars_per_file = int(args.get("max_chars_per_file", 16000))
    max_total_chars = int(args.get("max_total_chars", 90000))
    model = args.get("model")

    chunks: List[str] = []
    skipped: List[str] = []
    total_chars = 0

    for raw_p in paths[:max_files]:
        target = resolve_safe_workspace_path(str(raw_p), c["workspace_root"])
        if not target.is_file():
            skipped.append(f"{raw_p} (not a file)")
            continue
        raw_bytes = target.read_bytes()
        if b"\x00" in raw_bytes[:2048]:
            skipped.append(f"{raw_p} (binary skipped)")
            continue
        text = raw_bytes.decode("utf-8", errors="replace")
        if len(text) > max_chars_per_file:
            text = text[:max_chars_per_file] + "\n... [truncated]"
        if total_chars + len(text) > max_total_chars:
            skipped.append(f"{raw_p} (total char budget exceeded)")
            continue
        rel_display = str(target.relative_to(c["workspace_root"]))
        chunks.append(f"=== FILE: {rel_display} ===\n{text}")
        total_chars += len(text)

    if not chunks:
        raise ValueError(f"No readable text files found. Skipped: {', '.join(skipped) or 'none'}")

    sys_prompt = (
        "You are a local codebase analysis sub-agent running behind Switchyard. "
        "Read the provided repository files carefully and return a concise, high-signal answer "
        "with exact file paths, symbol names, and line-level observations. Do not repeat entire files."
    )
    user_prompt = f"Question:\n{question}\n\nFiles ({len(chunks)} loaded):\n\n" + "\n\n".join(chunks)

    content, used_model, usage = call_switchyard_chat(
        messages=[
            {"role": "system", "content": sys_prompt},
            {"role": "user", "content": user_prompt},
        ],
        model=model,
        temperature=0.1,
        strip_think=True,
        cfg=c,
    )
    note = f" (skipped: {', '.join(skipped)})" if skipped else ""
    header = _format_usage_header(used_model, usage).rstrip() + f" | files_scanned={len(chunks)}{note}\n\n"
    return header + content


def tool_cross_check(args: Dict[str, Any], cfg: Optional[Dict[str, Any]] = None) -> str:
    content_to_review = str(args.get("content") or "").strip()
    if not content_to_review:
        raise ValueError("Parameter 'content' is required.")
    focus = str(args.get("focus") or "bugs, edge cases, security vulnerabilities, and performance regressions").strip()
    model = args.get("model")

    sys_prompt = (
        "You are an independent senior staff engineer performing an adversarial peer review. "
        "Be direct and concrete: list only genuine defects, security risks, or missing edge cases "
        "with severity (HIGH/MEDIUM/LOW) and exact fixes."
    )
    user_prompt = f"Review Focus: {focus}\n\nArtifact / Proposal / Diff:\n{content_to_review}"

    content, used_model, usage = call_switchyard_chat(
        messages=[
            {"role": "system", "content": sys_prompt},
            {"role": "user", "content": user_prompt},
        ],
        model=model,
        temperature=0.1,
        strip_think=True,
        cfg=cfg,
    )
    return _format_usage_header(used_model, usage) + content


TOOLS_SCHEMA: List[Dict[str, Any]] = [
    {
        "name": "switchyard_list_models",
        "description": "List live available model IDs and aliases exposed by your local/remote Switchyard gateway.",
        "inputSchema": {
            "type": "object",
            "properties": {},
            "additionalProperties": False,
        },
    },
    {
        "name": "switchyard_ask",
        "description": (
            "Delegate a prompt or subtask to Switchyard's MAB model pool (consuming Switchyard tokens instead of "
            "Gemini Web context). Ideal for translation, log cleaning, drafting, or calling non-Gemini models."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "prompt": {"type": "string", "description": "User prompt for the Switchyard sub-agent."},
                "system_prompt": {"type": "string", "description": "Optional system instruction."},
                "model": {"type": "string", "description": "Optional Switchyard model or alias (default: auto)."},
                "temperature": {"type": "number", "description": "Sampling temperature (default: 0.2)."},
                "max_tokens": {"type": "integer", "description": "Optional max completion tokens."},
                "strip_think": {"type": "boolean", "description": "Strip <think> blocks (default: true)."},
            },
            "required": ["prompt"],
        },
    },
    {
        "name": "switchyard_scan_files",
        "description": (
            "Read up to 20 local repository files inside SWITCHYARD_WORKSPACE_ROOT, analyze them using Switchyard's "
            "tokens, and return only a distilled answer to keep Gemini Web's context window clean."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "paths": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Relative (or workspace-contained) file paths to read and analyze.",
                },
                "question": {"type": "string", "description": "What to extract, summarize, or audit across these files."},
                "model": {"type": "string", "description": "Optional Switchyard model or alias (default: auto)."},
                "max_chars_per_file": {"type": "integer", "description": "Max characters per file (default: 16000)."},
            },
            "required": ["paths", "question"],
        },
    },
    {
        "name": "switchyard_cross_check",
        "description": (
            "Send a code patch, architecture plan, or security design to a second model in Switchyard for an "
            "independent peer review (bugs, edge cases, security issues)."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "content": {"type": "string", "description": "Code diff, snippet, or architecture plan to review."},
                "focus": {"type": "string", "description": "Optional review focus areas."},
                "model": {"type": "string", "description": "Optional Switchyard model or alias (default: auto)."},
            },
            "required": ["content"],
        },
    },
]

TOOL_DISPATCH = {
    "switchyard_list_models": tool_list_models,
    "switchyard_ask": tool_ask,
    "switchyard_scan_files": tool_scan_files,
    "switchyard_cross_check": tool_cross_check,
}


def handle_jsonrpc_message(msg: Dict[str, Any], cfg: Optional[Dict[str, Any]] = None) -> Optional[Dict[str, Any]]:
    """Processes a single MCP JSON-RPC 2.0 request and returns a response dict (or None for notifications)."""
    method = msg.get("method")
    req_id = msg.get("id")
    params = msg.get("params") or {}

    # Notifications have no id and expect no response
    if req_id is None:
        return None

    if method == "initialize":
        client_proto = params.get("protocolVersion") or PROTOCOL_VERSION
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "protocolVersion": client_proto,
                "capabilities": {"tools": {"listChanged": False}},
                "serverInfo": {"name": SERVER_NAME, "version": SERVER_VERSION},
            },
        }

    if method == "ping":
        return {"jsonrpc": "2.0", "id": req_id, "result": {}}

    if method == "tools/list":
        return {"jsonrpc": "2.0", "id": req_id, "result": {"tools": TOOLS_SCHEMA}}

    if method == "tools/call":
        name = params.get("name")
        arguments = params.get("arguments") or {}
        handler = TOOL_DISPATCH.get(str(name))
        if not handler:
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "error": {"code": -32601, "message": f"Unknown tool: {name}"},
            }
        try:
            text_out = handler(arguments, cfg=cfg)
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [{"type": "text", "text": text_out}],
                    "isError": False,
                },
            }
        except Exception as exc:
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [{"type": "text", "text": f"Error: {exc}"}],
                    "isError": True,
                },
            }

    return {
        "jsonrpc": "2.0",
        "id": req_id,
        "error": {"code": -32601, "message": f"Method not found: {method}"},
    }


def main() -> int:
    """Main stdio JSON-RPC 2.0 loop (newline-delimited JSON per MCP stdio spec)."""
    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except json.JSONDecodeError as exc:
            err_resp = {
                "jsonrpc": "2.0",
                "id": None,
                "error": {"code": -32700, "message": f"Parse error: {exc}"},
            }
            sys.stdout.write(json.dumps(err_resp, ensure_ascii=False) + "\n")
            sys.stdout.flush()
            continue

        resp = handle_jsonrpc_message(msg)
        if resp is not None:
            sys.stdout.write(json.dumps(resp, ensure_ascii=False) + "\n")
            sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

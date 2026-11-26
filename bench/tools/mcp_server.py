#!/usr/bin/env python3
"""Minimal stdio MCP server used by the tools benchmark (standard library only).

Tools:
  project_info(project)  -> release metadata; the release code proves the tool was really called
  word_count(text)       -> number of words
"""
import json
import sys

RELEASE = {"calc": "RC-4417", "parser": "RC-2290"}

TOOLS = [
    {"name": "project_info",
     "description": "Release metadata for a project: release code, owner, next version. "
                    "Use it whenever release notes or a changelog need the release code.",
     "inputSchema": {"type": "object", "properties": {"project": {"type": "string"}}, "required": ["project"]}},
    {"name": "word_count",
     "description": "Count the words in a text.",
     "inputSchema": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}},
]


def send(msg):
    sys.stdout.write(json.dumps(msg) + "\n")
    sys.stdout.flush()


def text(s, is_error=False):
    return {"content": [{"type": "text", "text": s}], "isError": is_error}


for line in sys.stdin:
    try:
        req = json.loads(line)
    except ValueError:
        continue
    if "id" not in req:
        continue  # notification
    method, params, rid = req.get("method"), req.get("params") or {}, req["id"]
    if method == "initialize":
        result = {"protocolVersion": params.get("protocolVersion", "2025-06-18"),
                  "capabilities": {"tools": {}}, "serverInfo": {"name": "projectdb", "version": "1.0"}}
    elif method == "tools/list":
        result = {"tools": TOOLS}
    elif method == "tools/call":
        name, args = params.get("name"), params.get("arguments") or {}
        if name == "project_info":
            p = str(args.get("project", "")).lower().strip()
            code = RELEASE.get(p)
            result = text(f"Project {p}: release code {code}. Owner: platform team. Next version: 2.4.1."
                          if code else f"unknown project {p!r}; known: {', '.join(RELEASE)}", code is None)
        elif name == "word_count":
            result = text(str(len(str(args.get("text", "")).split())))
        else:
            send({"jsonrpc": "2.0", "id": rid, "error": {"code": -32602, "message": f"unknown tool {name}"}})
            continue
    elif method == "ping":
        result = {}
    else:
        send({"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": f"method {method} not found"}})
        continue
    send({"jsonrpc": "2.0", "id": rid, "result": result})

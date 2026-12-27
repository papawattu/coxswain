#!/usr/bin/env python3
"""T-119 kind e2e: a scripted model that can only pass by reading the feedback.

The check wants answer.txt to hold a number that is in neither the goal nor the
check command. The check prints it when it fails. This model writes the number it
finds after the PREVIOUS ATTEMPT header, or 0 when there is none. So the Loop
succeeds only if the check's output reached the Implementing prompt.

Every request's user messages are printed as one JSON line for the evidence.
"""
import json
import re
from http.server import BaseHTTPRequestHandler, HTTPServer

HEADER = "PREVIOUS ATTEMPT: VERIFY FAILED"


def reply_for(messages):
    user = "\n".join(m.get("content") or "" for m in messages if m.get("role") == "user")
    if "IMPLEMENTING phase" not in user or any(m.get("role") == "tool" for m in messages):
        return {"role": "assistant", "content": "Done."}
    found = re.search(r"want (\d+)", user.partition(HEADER)[2])
    command = "echo %s > /workspace/answer.txt" % (found.group(1) if found else "0")
    return {"role": "assistant", "content": None, "tool_calls": [{
        "id": "call_1", "type": "function",
        "function": {"name": "shell", "arguments": json.dumps({"command": command})}}]}


class Handler(BaseHTTPRequestHandler):
    def send(self, obj):
        data = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass

    def do_GET(self):
        self.send({"ok": True})

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        messages = body.get("messages") or []
        reply = reply_for(messages)
        print(json.dumps({"user": [m.get("content") for m in messages if m.get("role") == "user"],
                          "reply": reply}), flush=True)
        self.send({"id": "t119", "object": "chat.completion", "model": body.get("model") or "t119",
                   "choices": [{"index": 0, "message": reply, "finish_reason": "stop"}]})


if __name__ == "__main__":
    HTTPServer(("0.0.0.0", 8080), Handler).serve_forever()

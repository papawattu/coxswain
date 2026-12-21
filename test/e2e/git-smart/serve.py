#!/usr/bin/env python3
"""T-118 e2e stand-in: a minimal smart-HTTP git server.

Serves the bare repos under GIT_ROOT (default /srv) by running
`git http-backend` as a CGI per request (RFC 3875, the interface git's
http-backend speaks). A dumb file server (`python3 -m http.server`) can
serve clones of small repos but cannot serve the smart-HTTP services
(upload-pack / receive-pack), so the verify job's shallow fetch
(`git fetch --depth=1`, loop_verify_job.go) and the agent's push fail on
it with "fatal: dumb http transport does not support shallow capabilities".
"""
import http.server
import os
import subprocess
import sys

ROOT = os.environ.get("GIT_ROOT", "/srv")
PORT = int(os.environ.get("GIT_PORT", "8000"))


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _handle(self):
        path, _, query = self.path.partition("?")
        length = int(self.headers.get("Content-Length", 0) or 0)
        body = self.rfile.read(length) if length else None
        env = dict(os.environ)
        env.update({
            "GIT_PROJECT_ROOT": ROOT,
            "GIT_HTTP_EXPORT_ALL": "1",
            "REQUEST_METHOD": self.command,
            "PATH_INFO": path,
            "QUERY_STRING": query,
            "REMOTE_ADDR": self.client_address[0],
            "REMOTE_HOST": self.client_address[0],
            "CONTENT_TYPE": self.headers.get("Content-Type", ""),
            "CONTENT_LENGTH": str(length),
            "GATEWAY_INTERFACE": "CGI/1.1",
            "SERVER_PROTOCOL": self.protocol_version,
        })
        proc = subprocess.run(["git", "http-backend"], env=env, input=body,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if proc.stderr:
            # surface backend failures in the container log (docker logs)
            sys.stderr.buffer.write(proc.stderr)
            sys.stderr.buffer.flush()
        raw = proc.stdout
        header_end = raw.find(b"\r\n\r\n")
        if header_end < 0:
            # http-backend produced no CGI response at all (hard failure):
            # answer 500, never an empty 200 (git would read it as an
            # empty repository and hide the fault)
            self.send_error(500, "git http-backend produced no response")
            return
        raw_headers, payload = raw[:header_end], raw[header_end + 4:]
        status = 200
        headers = []
        content_length = None
        for line in raw_headers.decode("latin1").splitlines():
            if not line or ":" not in line:
                continue
            key, value = line.split(":", 1)
            key, value = key.strip(), value.strip()
            if key.lower() == "status":
                try:
                    status = int(value.split(None, 1)[0])
                except ValueError:
                    status = 200
            elif key.lower() == "content-length":
                content_length = int(value)
            else:
                headers.append((key, value))
        self.send_response(status)
        if content_length is None:
            content_length = len(payload)
        headers.append(("Content-Length", str(content_length)))
        for key, value in headers:
            self.send_header(key, value)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(payload)

    do_GET = do_HEAD = do_POST = _handle

    def log_message(self, fmt, *args):
        pass


def main():
    http.server.ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()


if __name__ == "__main__":
    main()

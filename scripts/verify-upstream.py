#!/usr/bin/env python3
"""Minimal upstream mocks for scripts/verify-image.sh.

Serves the startup dependencies the watcher checks before exposing /metrics:
JavDB's signed App API over HTTPS (device registration + anonymous list probe
+ bearer-authenticated tags probe) and qBittorrent's login endpoint over HTTP.
Loop intervals are set to 0 by the verification config, so no other endpoint is
needed.
"""

import argparse
import json
import ssl
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse


class JavDBHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        pass

    def _send_json(self, status, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _ok(self, data):
        self._send_json(200, {
            "success": 1,
            "action": None,
            "message": None,
            "data": data,
        })

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0") or "0")
        if length:
            self.rfile.read(length)
        if urlparse(self.path).path == "/api/v2/devices":
            self._ok({"device_id": "verifydevice", "device_secret": "verifysecret"})
            return
        self._send_json(404, {"success": 0, "action": "NotFound", "message": "unknown path", "data": None})

    def do_GET(self):
        parsed = urlparse(self.path)
        if parsed.path == "/api/v1/lists/simple":
            page = parse_qs(parsed.query).get("page", ["1"])[0]
            lists = [{"id": "k4EVE4", "name": "verify", "privacy": "", "is_default": True, "movies_count": 0}]
            self._ok({"lists": lists if page == "1" else []})
            return
        if parsed.path == "/api/v2/tags":
            auth = self.headers.get("Authorization", "")
            if not auth.startswith("Bearer ") or not auth[len("Bearer "):].strip():
                self._send_json(200, {
                    "success": 0,
                    "action": "JWTVerificationError",
                    "message": "token invalid",
                    "data": None,
                })
                return
            self._ok({"tags": []})
            return
        self._send_json(404, {"success": 0, "action": "NotFound", "message": "unknown path", "data": None})


class QBTLoginHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        pass

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0") or "0")
        if length:
            self.rfile.read(length)
        if urlparse(self.path).path != "/api/v2/auth/login":
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        body = b"Ok."
        self.send_response(200)
        self.send_header("Set-Cookie", "SID=verify-session")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def serve(server):
    server.serve_forever()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--cert", required=True)
    parser.add_argument("--key", required=True)
    parser.add_argument("--https-port", type=int, default=443)
    parser.add_argument("--http-port", type=int, default=8082)
    args = parser.parse_args()

    https = ThreadingHTTPServer(("0.0.0.0", args.https_port), JavDBHandler)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(args.cert, args.key)
    https.socket = ctx.wrap_socket(https.socket, server_side=True)

    http = ThreadingHTTPServer(("0.0.0.0", args.http_port), QBTLoginHandler)

    threading.Thread(target=serve, args=(https,), daemon=True).start()
    serve(http)


if __name__ == "__main__":
    main()

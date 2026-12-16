"""Run with python3 deploy/billing/test_edge.py and Caddy 2 on PATH or in CADDY."""

import http.client
import json
import os
import shutil
import socket
import ssl
import subprocess
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from queue import Queue


READ = (
    "/organization/", "/organization/portal.js", "/organization/portal.css",
    "/organization/api/overview", "/organization/api/history?kind=charge&keyID=first",
    "/organization/api/export.csv?kind=credit&from=2026-01-01", "/v1/models",
)
WRITE = (
    "/organization/api/key", "/organization/api/key-state",
    "/v1/chat/completions", "/v1/messages", "/v1/responses",
)


class Gateway(BaseHTTPRequestHandler):
    """Accept even forbidden paths so only the actual edge can reject one."""

    def log_message(self, *args):
        pass

    def answer(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        self.server.requests.put((self.command, self.path, self.headers, body))
        if self.headers.get("X-Fixture-Disconnect"):
            self.close_connection = True
            return
        self.send_response(200)
        self.send_header("Set-Cookie", "example=backend")
        self.send_header("X-Magpie-Billing-ID", "tx_fixture")
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(b"gateway")

    do_GET = do_HEAD = do_POST = do_DELETE = do_OPTIONS = answer


def local_config(port, upstream):
    # Keep the deployed handlers intact. Both listeners and certificate
    # issuance must stay local, even on a machine with Caddy already running.
    source = Path(__file__).with_name("Caddyfile").read_text()
    issuer = next((line for line in source.splitlines() if line.strip().startswith("acme_ca ")), "")
    if not issuer or source.count("{$DOMAIN} {") != 1 or source.count("app:3425") != 1:
        raise ValueError("check the Caddyfile site and upstream before running locally")
    source = source.replace(issuer, (
        "\tadmin off\n\tauto_https disable_redirects\n\tlocal_certs\n\tskip_install_trust"
    ))
    source = source.replace("app:3425", f"127.0.0.1:{upstream}")
    return source.replace("{$DOMAIN} {", f"https://127.0.0.1:{port} {{\n\tbind 127.0.0.1")


class Edge(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        binary = shutil.which(os.environ.get("CADDY", "caddy"))
        if not binary:
            raise RuntimeError("install Caddy or set CADDY to its executable")
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        home = Path(tmp.name)
        gateway = HTTPServer(("127.0.0.1", 0), Gateway)
        cls.addClassCleanup(gateway.server_close)
        gateway.requests = cls.requests = Queue()
        worker = threading.Thread(target=gateway.serve_forever, args=(0.05,))
        worker.start()
        cls.addClassCleanup(worker.join)
        cls.addClassCleanup(gateway.shutdown)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            cls.port = sock.getsockname()[1]
        (home / "Caddyfile").write_text(local_config(cls.port, gateway.server_port))
        env = dict.fromkeys(("HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME"), tmp.name)
        cls.log = home / "log"
        with cls.log.open("wb") as log:
            edge = subprocess.Popen(
                [str(Path(binary).resolve()), "run", "--config", "Caddyfile"],
                cwd=home, env=env, stdout=log, stderr=subprocess.STDOUT,
            )
        cls.addClassCleanup(edge.wait)
        cls.addClassCleanup(edge.terminate)
        deadline = time.monotonic() + 10
        while edge.poll() is None and time.monotonic() < deadline:
            try:
                ca = next(home.rglob("authorities/local/root.crt"))
                cls.tls = ssl.create_default_context(cafile=str(ca))
                cls.request("GET", "/")
                return
            except (StopIteration, OSError, http.client.HTTPException):
                time.sleep(0.05)
        raise RuntimeError("local Caddy did not start\n" + (home / "log").read_text())

    @classmethod
    def request(cls, method, path, body=None, headers=None):
        c = http.client.HTTPSConnection("127.0.0.1", cls.port, context=cls.tls, timeout=5)
        try:
            c.request(method, path, body, headers or {})
            response = c.getresponse()
            return response.status, response.headers, response.read()
        finally:
            c.close()

    def test_proxy(self):
        for method, paths in (("GET", READ), ("HEAD", READ), ("POST", WRITE)):
            for path in paths:
                with self.subTest(method=method, path=path):
                    body = b'{"name":"project"}' if method == "POST" else b""
                    auth = {"Authorization": "Bearer fixture"}
                    if path == "/v1/messages":
                        auth = {"X-Api-Key": "fixture"}
                    status, headers, data = self.request(method, path, body, {
                        **auth, "Cookie": "example=browser", "Forwarded": "proto=http",
                        "X-Magpie-Session": "fixture", "X-Magpie-Page-Port": "1",
                        "X-Forwarded-For": "192.0.2.1", "Content-Type": "application/json",
                    })
                    self.assertEqual(status, 200)
                    self.assertEqual(data, b"" if method == "HEAD" else b"gateway")
                    verb, uri, upstream, content = self.requests.get_nowait()
                    self.assertEqual((verb, uri, content), (method, path, body))
                    for key, value in auth.items():
                        self.assertEqual(upstream.get(key), value)
                    for name in ("Cookie", "Forwarded", "X-Magpie-Session", "X-Magpie-Page-Port"):
                        self.assertNotIn(name, upstream)
                    self.assertEqual(upstream.get("X-Forwarded-For"), "127.0.0.1")
                    self.assertEqual(upstream.get("X-Forwarded-Proto"), "https")
                    self.assertNotIn("Set-Cookie", headers)
                    self.assertNotIn("Server", headers)
                    self.assertEqual(headers.get("X-Magpie-Billing-ID"), "tx_fixture")
                    self.assertEqual(headers.get("X-Content-Type-Options"), "nosniff")
                    self.assertEqual(headers.get("Referrer-Policy"), "no-referrer")
                    self.assertRegex(headers.get("Strict-Transport-Security", ""), r"max-age=[1-9]")

    def test_proxy_error_log(self):
        # Disconnect before sending response headers so Caddy generates a
        # real 502. Assert the error was logged before checking redaction.
        headers = {
            "Authorization": "Bearer fixture-auth",
            "X-API-Key": "fixture-api",
            "x-goog-api-key": "fixture-goog",
            "X-Fixture-Disconnect": "fixture-other",
        }
        path = "/v1/models?key=fixture-key&extra=fixture-query"
        status, _, _ = self.request("GET", path, headers=headers)
        self.assertEqual(status, 502)
        _, uri, upstream, _ = self.requests.get_nowait()
        self.assertEqual(uri, path)
        for name, value in headers.items():
            self.assertEqual(upstream.get(name), value)
        log = self.log.read_text()
        entries = [json.loads(line) for line in log.splitlines() if line.startswith("{")]
        errors = [e for e in entries if e.get("status") == 502]
        self.assertTrue(errors, "expected a logged 502")
        self.assertNotIn("fixture-", log)
        for error in errors:
            self.assertNotIn("headers", error["request"])
            self.assertEqual(error["request"]["uri"], "/v1/models")

    def test_oversized_request(self):
        # Expect lets the edge reject the declared length before any upload.
        headers = {"Content-Length": str(17 * 1024 * 1024), "Expect": "100-continue"}
        status, _, _ = self.request("POST", "/v1/messages", headers=headers)
        self.assertEqual(status, 413)
        self.assertTrue(self.requests.empty())

    def test_redirects(self):
        for method in ("GET", "HEAD"):
            for path in ("/", "/organization"):
                status, headers, _ = self.request(method, path)
                self.assertEqual((status, headers.get("Location")), (302, "/organization/"))
        self.assertTrue(self.requests.empty())

    def test_denied(self):
        private = (
            "/api/billing", "/api/billing/credit", "/api/settings", "/mcp",
            "/organization/api/credit", "/organization/api/admin-rotate",
            "/organization/api/key/other", "/v1/embeddings", "/v1/responses/other",
            "/v1/magpie/heap", "/models", "/chat/completions", "/unknown",
        )
        for method, paths in (
            ("GET", private + WRITE), ("POST", private + READ + ("/", "/organization")),
            ("DELETE", READ + WRITE), ("OPTIONS", READ + WRITE),
        ):
            for path in paths:
                with self.subTest(method=method, path=path):
                    self.assertEqual(self.request(method, path)[0], 404)
                    self.assertTrue(self.requests.empty())


if __name__ == "__main__":
    unittest.main()

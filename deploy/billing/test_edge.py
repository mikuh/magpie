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
    "/organization/trend.js", "/organization/trend.css",
    "/organization/api/overview", "/organization/api/history?kind=charge&keyID=first",
    "/organization/api/export.csv?kind=credit&from=2026-01-01", "/v1/models",
)
WRITE = (
    "/organization/api/key", "/organization/api/key-state", "/organization/api/key-reveal",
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
            self.wfile.write(self.server.label)

    do_GET = do_HEAD = do_POST = do_DELETE = do_OPTIONS = answer


def local_config(port, upstream, admin):
    # Keep the deployed handlers intact. Both listeners and certificate
    # issuance must stay local, even on a machine with Caddy already running.
    source = Path(__file__).with_name("Caddyfile").read_text()
    issuer = next((line for line in source.splitlines() if line.strip().startswith("acme_ca ")), "")
    targets = ("{$DOMAIN} {", "app:3425", "app:3430")
    if not issuer or any(source.count(item) != 1 for item in targets):
        raise ValueError("check the Caddyfile site and upstream before running locally")
    source = source.replace(issuer, (
        "\tadmin off\n\tauto_https disable_redirects\n\tlocal_certs\n\tskip_install_trust"
    ))
    source = source.replace("app:3425", f"127.0.0.1:{upstream}")
    source = source.replace("app:3430", f"127.0.0.1:{admin}")
    return source.replace("{$DOMAIN} {", f"https://127.0.0.1:{port} {{\n\tbind 127.0.0.1")


class Edge(unittest.TestCase):
    @classmethod
    def start_backend(cls, label):
        backend = HTTPServer(("127.0.0.1", 0), Gateway)
        cls.addClassCleanup(backend.server_close)
        backend.label = label
        backend.requests = cls.requests
        worker = threading.Thread(target=backend.serve_forever, args=(0.05,))
        worker.start()
        cls.addClassCleanup(worker.join)
        cls.addClassCleanup(backend.shutdown)
        return backend.server_port

    @classmethod
    def setUpClass(cls):
        binary = shutil.which(os.environ.get("CADDY", "caddy"))
        if not binary:
            raise RuntimeError("install Caddy or set CADDY to its executable")
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        home = Path(tmp.name)
        cls.requests = Queue()
        upstream = cls.start_backend(b"gateway")
        admin = cls.start_backend(b"admin")
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            cls.port = sock.getsockname()[1]
        (home / "Caddyfile").write_text(local_config(cls.port, upstream, admin))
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
                        **auth, "Cookie": "__Host-magpie-admin=example",
                        "Forwarded": "proto=http", "X-Admin-Proxy": "1",
                        "X-Magpie-Session": "fixture", "X-Magpie-Page-Port": "1",
                        "X-Forwarded-For": "192.0.2.1", "Content-Type": "application/json",
                    })
                    self.assertEqual(status, 200)
                    self.assertEqual(data, b"" if method == "HEAD" else b"gateway")
                    verb, uri, upstream, content = self.requests.get_nowait()
                    self.assertEqual((verb, uri, content), (method, path, body))
                    for key, value in auth.items():
                        self.assertEqual(upstream.get(key), value)
                    for name in ("Cookie", "Forwarded", "X-Admin-Proxy", "X-Magpie-Session", "X-Magpie-Page-Port"):
                        self.assertNotIn(name, upstream)
                    self.assertEqual(upstream.get("X-Forwarded-For"), "127.0.0.1")
                    self.assertEqual(upstream.get("X-Forwarded-Proto"), "https")
                    self.assertNotIn("Set-Cookie", headers)
                    self.assertNotIn("Server", headers)
                    self.assertEqual(headers.get("X-Magpie-Billing-ID"), "tx_fixture")
                    self.assertEqual(headers.get("X-Content-Type-Options"), "nosniff")
                    self.assertEqual(headers.get("Referrer-Policy"), "no-referrer")
                    self.assertRegex(headers.get("Strict-Transport-Security", ""), r"max-age=[1-9]")

    def test_admin(self):
        host = f"127.0.0.1:{self.port}"
        cookies = "theme=dark; __Host-magpie-admin=example; lang=zh"
        forged = {
            "Authorization": "Bearer browser", "Proxy-Authorization": "Bearer browser",
            "Forwarded": "proto=http", "X-Real-IP": "192.0.2.1",
            "CF-Connecting-IP": "192.0.2.1", "True-Client-IP": "192.0.2.1",
            "Tailscale-User-Login": "browser", "X-Authenticated-User": "browser",
            "X-Magpie-Page-Port": "1", "X-HC-User-Role": "ADMIN",
            "X-Api-Key": "browser", "X-Goog-Api-Key": "browser",
        }
        headers = {
            **forged, "Origin": "https://" + host, "Sec-Fetch-Site": "same-origin",
            "X-Admin-Proxy": "0", "X-Forwarded-For": "192.0.2.1, 192.0.2.2",
            "X-Forwarded-Proto": "http", "X-Forwarded-Host": "bad.invalid",
            "X-Magpie-Had": "known-tag", "Content-Type": "application/json",
        }
        for method, path in (
            ("GET", "/admin/"), ("HEAD", "/admin/app.js?v=123"),
            ("POST", "/admin/login"), ("GET", "/admin/api/state"),
            ("GET", "/api/settings?filter=a%2Fb&n=2"),
            ("HEAD", "/api/state"), ("POST", "/api/billing/org"),
            ("POST", "/api/billing/key-reveal"),
        ):
            with self.subTest(method=method, path=path):
                h = headers.copy()
                if path.startswith("/api/") or path.startswith("/admin/api/"):
                    h["Cookie"] = cookies
                body = b'{"name":"example"}' if method == "POST" else b""
                if path == "/admin/login":
                    h["Content-Type"] = "application/x-www-form-urlencoded"
                    body = b"password=example"
                status, response, data = self.request(method, path, body, h)
                self.assertEqual(status, 200)
                self.assertEqual(response.get("Set-Cookie"), "example=backend")
                self.assertEqual(response.get("Referrer-Policy"), "same-origin")
                self.assertEqual(data, b"" if method == "HEAD" else b"admin")
                verb, uri, upstream, content = self.requests.get_nowait()
                target = "/admin" + path if path.startswith("/api/") else path
                self.assertEqual((verb, uri, content), (method, target, body))
                for name in forged:
                    self.assertNotIn(name, upstream)
                for name in ("Origin", "Cookie", "Sec-Fetch-Site", "X-Magpie-Had", "Content-Type"):
                    self.assertEqual(upstream.get(name), h.get(name))
                self.assertEqual(upstream.get("Host"), host)
                self.assertEqual(upstream.get_all("X-Admin-Proxy"), ["1"])
                self.assertEqual(upstream.get_all("X-Forwarded-For"), ["127.0.0.1"])
                self.assertEqual(upstream.get_all("X-Forwarded-Proto"), ["https"])
                self.assertEqual(upstream.get_all("X-Forwarded-Host"), [host])

    def test_admin_boundaries(self):
        for cookie in (
            "", "magpie_web_3430=example", "__Host-magpie-admin=",
            "lang=__Host-magpie-admin=example", "x__Host-magpie-admin=example",
            "__Host-magpie-admin-extra=example", "__host-magpie-admin=example",
        ):
            for method in ("GET", "HEAD", "POST"):
                with self.subTest(cookie=cookie, method=method):
                    status, _, _ = self.request(method, "/api/state", headers={"Cookie": cookie})
                    self.assertEqual(status, 404)
        session = {"Cookie": "__Host-magpie-admin=example"}
        for path in (
            "/api", "/app.js", "/_magpie/sign-in", "/admin-extra/", "/ADMIN/",
            "/admin/../api/state", "/admin/./login", "/admin//api/state",
            "/api/../admin/login", "/api/%2e%2e/admin/", "/admin%2Fapi/state",
            "/private/../admin/", "/admin/%5capi/state", "/%61dmin/api/state",
            "/admin/../", "/api/%252e%252e/settings", "/admin/%2Fapi/billing",
        ):
            with self.subTest(path=path):
                self.assertEqual(self.request("GET", path, headers=session)[0], 404)
        for method in ("DELETE", "OPTIONS", "PUT", "PATCH"):
            for path in ("/admin/", "/admin/login", "/api/billing"):
                self.assertEqual(self.request(method, path, headers=session)[0], 404)
        self.assertEqual(self.request("POST", "/admin")[0], 404)
        self.assertTrue(self.requests.empty())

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
        headers["Cookie"] = "__Host-magpie-admin=example"
        for path in ("/v1/messages", "/admin/login", "/api/billing/org"):
            self.assertEqual(self.request("POST", path, headers=headers)[0], 413)
        self.assertTrue(self.requests.empty())

    def test_redirects(self):
        for method in ("GET", "HEAD"):
            status, headers, _ = self.request(method, "/admin")
            self.assertEqual((status, headers.get("Location")), (308, "/admin/"))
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

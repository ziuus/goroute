"""Check the compiled GoRoute CLI in isolated homes, using loopback only."""
import contextlib
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.request import ProxyHandler, build_opener


BINARY = Path(sys.argv[1]).resolve()
HTTP = build_opener(ProxyHandler({}))


def run_doctor(home, port, config_path=None):
    args = [str(BINARY), "doctor", "--port", str(port)]
    if config_path is not None:
        args += ["--config", str(config_path)]
    return subprocess.run(
        args, cwd=home, env=isolated_env(home), capture_output=True,
        encoding="utf-8", timeout=25,
    )


def isolated_env(home):
    # No inherited provider credentials, proxy configuration or real HOME.
    return {"HOME": str(home), "PATH": os.defpath, "LANG": "C.UTF-8"}


def require_doctor(result, expected_code, *markers):
    output = result.stdout + result.stderr
    assert (result.returncode == 0) == (expected_code == 0), output
    for marker in markers:
        assert marker in output, output
    if expected_code:
        assert "Gateway diagnostic checks passed" not in output, output


class FixtureHandler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def do_GET(self):
        self.server.requests.append(("GET", self.path))
        if self.server.mode == "error":
            status, payload = 503, b"not a gateway"
        elif self.server.mode == "invalid":
            status, payload = 200, b"invalid fixture JSON"
        elif self.path == "/v1/models":
            status = 200
            payload = json.dumps({
                "object": "list",
                "data": [{"id": "fixture-model", "object": "model"}],
            }).encode()
        else:
            status, payload = 404, b"unexpected fixture path"
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_POST(self):
        self.server.requests.append(("POST", self.path))
        self.send_error(405)


@contextlib.contextmanager
def local_fixture(mode):
    server = ThreadingHTTPServer(("127.0.0.1", 0), FixtureHandler)
    server.mode = mode
    server.requests = []
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=3)


def free_port():
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        return reservation.getsockname()[1]


@contextlib.contextmanager
def daemon(home, port, config_path=None):
    command = [str(BINARY), "serve", "--port", str(port), "--no-dashboard"]
    if config_path is not None:
        command += ["--config", str(config_path)]
    # Store logs only in a disposable temporary file, never in the user's home.
    with tempfile.TemporaryFile(mode="w+b") as log:
        process = subprocess.Popen(
            command, cwd=home, env=isolated_env(home),
            stdout=log, stderr=subprocess.STDOUT,
        )
        try:
            deadline = time.monotonic() + 12
            while True:
                if process.poll() is not None:
                    log.seek(0)
                    raise AssertionError("Gateway exited: " + log.read().decode("utf-8", "replace"))
                try:
                    with HTTP.open(f"http://127.0.0.1:{port}/health", timeout=1) as response:
                        health = json.load(response)
                    if health.get("status") == "ok":
                        break
                except OSError:
                    pass
                if time.monotonic() >= deadline:
                    log.seek(0)
                    raise AssertionError("Gateway did not start: " + log.read().decode("utf-8", "replace"))
                time.sleep(0.1)
            yield health
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=4)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=4)


def main():
    with tempfile.TemporaryDirectory(prefix="goroute-doctor-cli-") as directory:
        home = Path(directory)
        config_path = home / ".goroute" / "config.yaml"
        # Hold an unlistening port reservation to avoid contacting any server.
        with socket.socket() as reserved:
            reserved.bind(("127.0.0.1", 0))
            missing = run_doctor(home, reserved.getsockname()[1])
        require_doctor(missing, 1, "gateway unreachable", "MISSING")
        assert not config_path.exists(), "Doctor unexpectedly created a config"
        print("PASS compiled doctor: missing gateway/config returns failure without creating state")

        for mode, marker in (("error", "HTTP 503"), ("invalid", "invalid gateway JSON")):
            with local_fixture(mode) as fixture:
                require_doctor(run_doctor(home, fixture.server_port), 1, marker)
                assert fixture.requests == [("GET", "/health")], fixture.requests
            print(f"PASS compiled doctor: {mode} health response fails closed")

        port = free_port()
        with daemon(home, port) as health:
            assert health["providers_count"] == 0, health
            assert config_path.is_file(), "Fresh daemon failed to create default config"
            require_doctor(run_doctor(home, port), 1, "ACTIVE", "No providers registered")
        print("PASS compiled doctor: real first-run gateway is alive but not ready without providers")

        with local_fixture("models") as fixture:
            # The real gateway connects only to this local, credential-free model-list fixture.
            config_path.write_text(json.dumps({
                "server": {"host": "127.0.0.1", "storage_dir": str(config_path.parent)},
                "providers": [{
                    "id": "fixture-local", "type": "openai",
                    "base_url": f"http://127.0.0.1:{fixture.server_port}/v1",
                }],
                "combos": [],
            }), encoding="utf-8")
            port = free_port()
            with daemon(home, port, config_path) as health:
                assert health["providers_count"] == 1, health
                require_doctor(run_doctor(home, port, config_path), 0,
                               "Gateway diagnostic checks passed", "advertised models",
                               "No model generation was attempted")
            assert ("GET", "/v1/models") in fixture.requests, fixture.requests
            assert all(method == "GET" and path == "/v1/models"
                       for method, path in fixture.requests), fixture.requests
        print("PASS compiled doctor: real gateway with loopback model list is ready; no generation")


if __name__ == "__main__":
    main()

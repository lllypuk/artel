"""TLS peers for isolated process fixtures. Check the trusted record before writing HTTP."""
import hashlib
import http.client
import json
import os
import select
from pathlib import Path
import socket
import ssl
import subprocess


def owner_dir(scope_base=None):
    return Path(scope_base or os.environ["ARTEL_TEST_BIN_DIR"]) / f"artel-owner-{os.getuid()}"


def daemon_record(host, port, scope_base=None):
    endpoint = f"https://{host}:{port}"
    scope = owner_dir(scope_base)
    primary = scope / "instance.json"
    record = json.loads(primary.read_text()) if primary.exists() else {}
    if record.get("endpoint") != endpoint:
        fixture = scope / "fixtures" / str(port) / "instance.json"
        if not fixture.exists():
            raise OSError("fixture daemon discovery is unavailable for address")
        record = json.loads(fixture.read_text())
    if record["endpoint"] != endpoint or record["version"] != 1:
        raise OSError("fixture daemon identity does not match endpoint")
    return record


def verify_peer(sock, host, port, scope_base=None):
    record = daemon_record(host, port, scope_base)
    if hashlib.sha256(sock.getpeercert(binary_form=True)).hexdigest() != record["certificate_sha256"]:
        raise ssl.SSLError("fixture daemon certificate does not match discovery")


def client_context():
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_3
    # The privately published pin is verified explicitly before sending HTTP.
    context.check_hostname = False
    context.verify_mode = ssl.CERT_NONE
    return context


class VerifiedHTTPSConnection(http.client.HTTPSConnection):
    def __init__(self, host, port=None, *, timeout, scope_base=None):
        super().__init__(host, port, timeout=timeout, context=client_context())
        self.scope_base = scope_base

    def connect(self):
        super().connect()
        try:
            verify_peer(self.sock, self.host, self.port, self.scope_base)
        except BaseException:
            self.close()
            raise


def connect_tls(host, port, timeout=5):
    raw = socket.create_connection((host, port), timeout=timeout)
    try:
        sock = client_context().wrap_socket(raw, server_hostname=host)
    except BaseException:
        raw.close()
        raise
    try:
        verify_peer(sock, host, port)
        return sock
    except BaseException:
        sock.close()
        raise


def fixture_tls(listener, upstream=None):
    """Provision a separate trusted identity for a synthetic local listener."""
    scope = owner_dir()
    scope.mkdir(mode=0o700, exist_ok=True)
    host, port = listener.getsockname()
    database_id = daemon_record(*upstream)["database_instance_id"] if upstream else ""
    generator = Path(os.environ["ARTEL_TEST_BIN_DIR"]) / "tlsfixture"
    subprocess.run([generator, f"{host}:{port}", database_id], check=True, timeout=5)
    fixture = scope / "fixtures" / str(port)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.minimum_version = ssl.TLSVersion.TLSv1_3
    context.load_cert_chain(fixture / "server.pem", fixture / "key.pem")
    return context


def request_body(client, head, body):
    size = 0
    for line in head.split(b"\r\n"):
        if line.lower().startswith(b"content-length:"):
            size = int(line.partition(b":")[2])
            break
    while len(body) < size:
        chunk = client.recv(min(65536, size - len(body)))
        if not chunk:
            raise OSError("fixture received an incomplete request")
        body += chunk
    return body[:size]


def daemon_http(endpoint, method, path, headers, body=None, *, timeout=5, scope_base=None):
    if not endpoint.startswith("https://"):
        raise ValueError("fixture daemon must use HTTPS")
    conn = VerifiedHTTPSConnection(endpoint.removeprefix("https://"), timeout=timeout, scope_base=scope_base)
    try:
        conn.request(method, path, body=body, headers=headers)
        response = conn.getresponse()
        return response.status, json.loads(response.read())
    finally:
        conn.close()


def relay_response(client, upstream):
    """Relay one response and notice client disconnects even during idle SSE."""
    while True:
        ready = [upstream] if upstream.pending() else select.select([client, upstream], [], [])[0]
        if client in ready and not client.recv(1):
            return
        if upstream in ready:
            data = upstream.recv(65536)
            if not data:
                return
            client.sendall(data)

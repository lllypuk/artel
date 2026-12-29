#!/usr/bin/env python3
"""Real daemon/CLI + pinned Pi PTY + independent HTTP oracle.
All children, credentials and databases belong to this temporary fixture.
"""
import fcntl
import http.client
import http.server
import json
import os
from pathlib import Path
import pty
import select
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
import uuid

from verified_tls import VerifiedHTTPSConnection, daemon_http

ROOT = Path(__file__).resolve().parents[2]
PACKAGE = ROOT / 'integrations/pi-observer'
sys.path.insert(0, str(PACKAGE / 'tests'))
from pty_probe import Provider  # noqa: E402


def uid():
    return str(uuid.uuid4())


class UnixConnection(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__('artel-observer', timeout=2)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(2)
        self.sock.connect(self.path)


class UnixHTTP(http.server.ThreadingHTTPServer):
    address_family = socket.AF_UNIX

    def server_bind(self):
        self.socket.bind(self.server_address)
        self.server_name, self.server_port = 'artel-observer', 0


class Acceptance:
    def __init__(self, root):
        self.root = root
        self.children = []
        self.daemon = self.pi = None
        self.master = None
        self.output = bytearray()
        self.dropped = False
        self.duplicates = 0
        self.proxy_lock = threading.Lock()
        self.proxy_events = []
        self.swapping_db = False
        self.owner_conn = None
        self.owner_conn_at = 0.0
        self.observer_conn = None
        self.observer_conn_at = 0.0
        self.proxy = self.proxy_thread = None
        self.env = {'PATH': str(Path(shutil.which('node')).parent) + ':/usr/bin:/bin',
                    'HOME': str(root), 'XDG_RUNTIME_DIR': str(root / 'runtime'),
                    'XDG_CONFIG_HOME': str(root / 'config'), 'XDG_DATA_HOME': str(root / 'data'),
                    'XDG_CACHE_HOME': str(root / 'cache'), 'PI_CODING_AGENT_DIR': str(root / 'agent'),
                    'PI_OFFLINE': '1', 'TERM': 'xterm-256color', 'LANG': 'C.UTF-8',
                    'ARTEL_FIXTURE_DELAY': '1800', 'ARTEL_PROBE_TRACE': str(root / 'trace'),
                    'ARTEL_FIXTURE_SESSION': str(root / 'session')}
        for name in ['runtime', 'agent', 'private', 'work']:
            (root / name).mkdir(mode=0o700)
        self.socket = str(root / 'private/observer.sock')
        self.token_path = root / 'private/owner.token'
        self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Provider)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        Provider.calls = 0
        self.env['ARTEL_FIXTURE_URL'] = f'http://127.0.0.1:{self.server.server_port}/v1'

    def spawn(self, args, env=None, **kw):
        # The tiny exec wrapper arms Linux parent-death SIGKILL before exec.
        # Even a killed watchdog supervisor must not orphan Pi/daemon.
        child = subprocess.Popen([sys.executable, '-B', __file__, '--owned-child',
                                  str(os.getpid()), *args],
                                 env=self.env if env is None else env, start_new_session=True, **kw)
        self.children.append(child)
        if os.environ.get('ARTEL_E2E_OBSERVER_PIDS'):
            with open(os.environ['ARTEL_E2E_OBSERVER_PIDS'], 'a', encoding='ascii') as manifest:
                manifest.write(str(child.pid) + '\n')
        return child

    def run(self, args, **kw):
        child = self.spawn(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, **kw)
        try:
            out, err = child.communicate(timeout=20)
        except BaseException:
            self.stop(child, True)
            raise
        assert child.returncode == 0, (args[0], err.decode()[-2000:])
        if hasattr(self, 'secret'):
            assert self.secret.encode() not in out + err
        return out

    @staticmethod
    def stop(child, kill=False):
        if child is not None:
            if child.poll() is None:
                os.killpg(child.pid, signal.SIGKILL if kill else signal.SIGTERM)
            child.wait(timeout=5)
            if child.stdout:
                child.stdout.close()
            if child.stderr:
                child.stderr.close()

    def close_connections(self):
        if self.owner_conn is not None:
            self.owner_conn.close()
            self.owner_conn = None
            self.owner_conn_at = 0.0
        if self.observer_conn is not None:
            self.observer_conn.close()
            self.observer_conn = None
            self.observer_conn_at = 0.0

    def stop_daemon(self, kill=False):
        self.close_connections()
        self.stop(self.daemon, kill)

    def launch(self, address='127.0.0.1:0', data='db'):
        self.close_connections()
        self.daemon = self.spawn([str(Path(os.environ['ARTEL_TEST_BIN_DIR']) / 'arteld'), '--listen', address,
                                  '--data-dir', str(self.root / data), '--token-file', str(self.token_path),
                                  '--observer-socket', self.socket], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        assert select.select([self.daemon.stdout], [], [], 10)[0], 'daemon startup deadline'
        line = self.daemon.stdout.readline().decode().strip()
        assert line.startswith('arteld: listening '), line
        self.address = line.split()[-1]
        self.endpoint = 'https://' + self.address
        self.owner = self.token_path.read_text().strip()

    def owner_request(self, method, path, body=None, status=200):
        headers = {'Authorization': 'Bearer ' + self.owner}
        if body is not None:
            headers.update({'Content-Type': 'application/json', 'Idempotency-Key': uid()})
        raw_body = None if body is None else json.dumps(body)
        # Drop idle keep-alive sockets before sending; only safe GET reads may reconnect once.
        if self.owner_conn is not None and time.monotonic() - self.owner_conn_at > 1.5:
            self.owner_conn.close()
            self.owner_conn = None
        max_attempts = 2 if method == 'GET' else 1
        for attempt in range(max_attempts):
            reused = self.owner_conn is not None
            if not reused:
                self.owner_conn = VerifiedHTTPSConnection(self.address, timeout=2)
            try:
                self.owner_conn.request(method, path, body=raw_body, headers=headers)
                response = self.owner_conn.getresponse()
                payload = response.read()
                self.owner_conn_at = time.monotonic()
                break
            except (http.client.HTTPException, OSError):
                self.owner_conn.close()
                self.owner_conn = None
                if not reused or attempt + 1 >= max_attempts:
                    raise
        assert response.status == status, (path, response.status, payload)
        return json.loads(payload)

    def observer_request(self, method, path, body=None, status=200):
        raw_body = None if body is None else json.dumps(body)
        headers = {'Authorization': 'Bearer ' + self.secret, 'Content-Type': 'application/json'}
        # Drop idle keep-alive sockets before sending; only safe GET reads may reconnect once.
        if self.observer_conn is not None and time.monotonic() - self.observer_conn_at > 1.5:
            self.observer_conn.close()
            self.observer_conn = None
        max_attempts = 2 if method == 'GET' else 1
        for attempt in range(max_attempts):
            reused = self.observer_conn is not None
            if not reused:
                self.observer_conn = UnixConnection(self.socket)
            try:
                self.observer_conn.request(method, '/observer/v1/' + path, body=raw_body, headers=headers)
                response = self.observer_conn.getresponse()
                payload = response.read()
                self.observer_conn_at = time.monotonic()
                break
            except (http.client.HTTPException, OSError):
                self.observer_conn.close()
                self.observer_conn = None
                if not reused or attempt + 1 >= max_attempts:
                    raise
        assert response.status == status, (path, response.status, payload)
        return json.loads(payload)

    def projection(self):
        return self.owner_request('GET', '/v1/observers')

    def record(self):
        return next(o for o in self.projection()['observers'] if o['observer_id'] == self.observer_id)

    def runtime(self, runtime):
        return next((r for r in self.record()['runtimes'] if r['registration']['runtime_id'] == runtime), {})

    def pump(self):
        if self.master is not None and select.select([self.master], [], [], 0.03)[0]:
            try:
                data = os.read(self.master, 65536)
            except OSError:
                return
            self.output.extend(data)
            assert len(self.output) < 1024 * 1024, 'PTY output bound'
            if b'\x1b[6n' in data:
                os.write(self.master, b'\x1b[1;1R')

    def wait(self, predicate, label, timeout=16):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            self.pump()
            value = predicate()
            if value:
                return value
            time.sleep(.02)
        raise AssertionError('acceptance deadline: ' + label)

    def command(self, text):
        os.write(self.master, text.encode() + b'\r')

    def provision(self, name):
        config = self.root / 'private' / name
        result = self.run([str(Path(os.environ['ARTEL_TEST_BIN_DIR']) / 'artelctl'), 'observer', 'provision', '--name', name,
                           '--observer-socket', self.socket, '--output', str(config),
                           '--endpoint', self.endpoint, '--token-file', str(self.token_path)])
        value = json.loads(config.read_text())
        assert value['status'] == 'confirmed'
        self.observer_id = value['observer_id']
        self.secret = Path(value['token_file']).read_text().strip()
        Provider.forbidden = self.secret
        assert self.secret.encode() not in result
        self.env['ARTEL_OBSERVER_CONFIG'] = str(config)
        if self.proxy is None:
            fixture = self

            class Forward(http.server.BaseHTTPRequestHandler):
                def log_message(self, *_args):
                    pass

                def forward(self):
                    if fixture.swapping_db:
                        self.send_response(503)
                        self.end_headers()
                        self.wfile.write(b'{"error":"unavailable"}')
                        return
                    connection = UnixConnection(fixture.socket)
                    try:
                        body = self.rfile.read(int(self.headers.get('Content-Length', 0)))
                        connection.request(self.command, self.path, body,
                                           {'Authorization': self.headers['Authorization'],
                                            'Content-Type': 'application/json'})
                        response = connection.getresponse()
                        payload = response.read()
                        if self.command == 'PUT' and response.status == 200:
                            value = json.loads(payload)
                            if value['result'] == 'duplicate':
                                fixture.duplicates += 1
                            if not fixture.dropped:
                                fixture.dropped = True
                                self.close_connection = True
                                return  # Server committed; bridge never receives the ACK.
                        req_runtime_id = ''
                        if 'runtime_id=' in self.path:
                            req_runtime_id = self.path.split('runtime_id=', 1)[1].split('&', 1)[0]
                        elif body:
                            try:
                                parsed_req = json.loads(body)
                                if isinstance(parsed_req, dict) and isinstance(parsed_req.get('runtime_id'), str):
                                    req_runtime_id = parsed_req['runtime_id']
                            except (ValueError, UnicodeDecodeError):
                                pass
                        with fixture.proxy_lock:
                            fixture.proxy_events.append((self.command, self.path, response.status, payload, req_runtime_id))
                        self.send_response(response.status)
                        self.end_headers()
                        self.wfile.write(payload)
                    except OSError:
                        self.send_response(503)
                        self.end_headers()
                        self.wfile.write(b'{"error":"unavailable"}')
                    finally:
                        connection.close()

                do_GET = do_POST = do_PUT = forward

            self.proxy_path = str(self.root / 'private/fault.sock')
            self.proxy = UnixHTTP(self.proxy_path, Forward)
            Path(self.proxy_path).chmod(0o600)
            self.proxy_thread = threading.Thread(target=self.proxy.serve_forever, daemon=True)
            self.proxy_thread.start()
        value['observer_socket'] = self.proxy_path
        config.write_text(json.dumps(value))

    def bind(self, runtime):
        record = self.record()
        return self.owner_request('PATCH', '/v1/observers/' + self.observer_id + '/binding',
                                  {'expected_version': record['version'], 'runtime_id': runtime,
                                   'project_id': self.project})

    def action(self, action):
        record = self.record()
        body = {'expected_version': record['version']}
        if action == 'prune':
            ids = [r['registration']['runtime_id'] for r in record['runtimes'] if r['prune_eligible']]
            assert ids and record.get('binding', {}).get('runtime_id') not in ids
            body['expected_runtime_ids'] = ids
        return self.owner_request('POST', '/v1/observers/' + self.observer_id + '/' + action, body)

    def assert_runtime(self, runtime, **expected):
        row = self.runtime(runtime)
        for key, value in expected.items():
            assert row.get(key) == value, (key, row.get(key), value)

    def start_pi(self):
        previous = {r['registration']['runtime_id'] for r in self.record()['runtimes']}
        if self.master is not None:
            os.close(self.master)
        master, slave = pty.openpty()
        self.master = master
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', 40, 120, 0, 0))
        artifact = self.root / 'installed-observer'
        if not artifact.exists():
            shutil.copytree(PACKAGE / 'dist', artifact)
        args = [shutil.which('node'), str(PACKAGE / 'node_modules/@earendil-works/pi-coding-agent/dist/cli.js'),
                '--offline', '--no-approve', '--no-extensions', '--no-skills', '--no-prompt-templates',
                '--no-context-files', '--no-themes', '--no-mcp', '--no-builtin-tools',
                '-e', str(artifact / 'index.mjs'), '-e', str(PACKAGE / 'tests/probe.ts'),
                '-e', str(PACKAGE / 'tests/fixture.ts'), '--model', 'artel-fixture/local']
        self.pi = self.spawn(args, cwd=self.root / 'work', stdin=slave, stdout=slave, stderr=slave)
        os.close(slave)
        return self.wait(lambda: [r for r in self.record()['runtimes']
                                  if r['registration']['runtime_id'] not in previous],
                         'Pi registration')[-1]['registration']['runtime_id']

    def _bootstrap_manual_domain(self):
        self.launch()
        self.provision('fictional-one')
        project = self.owner_request('POST', '/v1/projects',
                                     {'name': 'Fictional project', 'root_path': str(self.root / 'work')}, 201)
        self.project = project['id']
        tasks = [self.owner_request('POST', '/v1/projects/' + self.project + '/tasks',
                                    {'title': 'Fictional task ' + str(n)}, 201)['id'] for n in range(2)]
        self.owner_request('PUT', '/v1/projects/' + self.project + '/queue',
                           {'task_ids': tasks, 'expected_queue_version': 1})
        baseline = self.owner_request('GET', '/v1/snapshot')
        assert baseline['event_seq'] >= 4 and baseline['tasks'] and baseline['queues']
        return baseline

    def scenario_lifecycle(self):
        baseline = self._bootstrap_manual_domain()
        runtime = self.start_pi()
        self.wait(lambda: self.runtime(runtime).get('freshness') == 'fresh', 'initial heartbeat')
        self.wait(lambda: self.dropped and self.duplicates > 0, 'lost ACK identical retry/dedup')
        self.assert_runtime(runtime, disposition='candidate', freshness='fresh')
        if os.environ.get('ARTEL_E2E_OBSERVER_NEGATIVE'):
            raise AssertionError('intentional full-stack observer assertion')
        assert Provider.calls == 0, 'observer must not start prompts'
        self.bind(runtime)
        self.wait(lambda: self.runtime(runtime).get('generation') == 1 and
                  self.runtime(runtime).get('freshness') == 'fresh', 'bound heartbeat')
        self.command('Fictional input')
        self.wait(lambda: self.runtime(runtime).get('activity') == 'working', 'working')
        self.assert_runtime(runtime, disposition='bound', activity='working', freshness='fresh')
        self.wait(lambda: self.runtime(runtime).get('activity') == 'idle', 'settled')
        self.command('/fixture-wait')
        self.wait(lambda: self.runtime(runtime).get('activity') == 'waiting_user', 'UI wait')
        self.assert_runtime(runtime, activity='waiting_user')
        self.wait(lambda: self.runtime(runtime).get('activity') == 'idle', 'UI finished')
        self.assert_runtime(runtime, activity='idle')
        calls = Provider.calls
        before = self.projection()
        self.stop_daemon(True)
        # Pi keeps running offline; only latest state is retained by the client.
        self.command('/fixture-wait')
        until = time.monotonic() + 3.5
        while time.monotonic() < until:
            self.pump()
        self.launch(self.address)
        assert self.projection()['database_instance_id'] == before['database_instance_id']
        assert self.runtime(runtime)['freshness'] in ['stale', 'unknown']
        self.wait(lambda: self.runtime(runtime).get('freshness') == 'fresh', 'same-runtime reconnect', 40)
        assert len(self.record()['runtimes']) == 1
        assert Provider.calls == calls, 'restart must not prompt'
        self.assert_runtime(runtime, disposition='bound', freshness='fresh')
        assert self.owner_request('GET', '/v1/snapshot') == baseline, 'manual domain changed'
        assert self.secret.encode() not in self.output

    def scenario_transitions(self):
        baseline = self._bootstrap_manual_domain()
        runtime = self.start_pi()
        self.wait(lambda: self.runtime(runtime).get('freshness') == 'fresh', 'initial heartbeat')
        self.bind(runtime)
        self.wait(lambda: self.runtime(runtime).get('generation') == 1 and
                  self.runtime(runtime).get('freshness') == 'fresh', 'bound heartbeat')
        # Ensure at least one user message exists in the Pi session so /fixture-fork can fork it.
        self.command('Fictional input')
        self.wait(lambda: self.runtime(runtime).get('activity') == 'working', 'working')
        self.wait(lambda: self.runtime(runtime).get('activity') == 'idle', 'settled')
        calls = Provider.calls
        for command in ['/fixture-fork', '/fixture-new', '/fixture-reload']:
            old_ids = {r['registration']['runtime_id'] for r in self.record()['runtimes']}
            self.command(command)
            rows = self.wait(lambda: [r for r in self.record()['runtimes']
                                     if r['registration']['runtime_id'] not in old_ids], command)
            new = rows[0]['registration']['runtime_id']
            assert rows[0]['disposition'] == 'candidate'
            assert self.record()['binding']['runtime_id'] == runtime
            self.assert_runtime(new, disposition='candidate')  # old binding still counts once
            self.bind(new)
            runtime = new
            self.wait(lambda: self.runtime(runtime).get('freshness') == 'fresh', 'explicit rebind')
        self.assert_runtime(runtime, disposition='bound')
        assert Provider.calls == calls, 'transitions must not prompt'
        assert self.owner_request('GET', '/v1/snapshot') == baseline, 'manual domain changed'
        assert self.secret.encode() not in self.output

    def _make_reg(self, runtime_id=None):
        return {
            'runtime_id': runtime_id or uid(),
            'pi_session_id': uid(),
            'reason': 'startup',
            'pi_version': '1.5.2',
            'bridge_version': '0.0.0',
            'cwd': str(self.root / 'work'),
        }

    def scenario_sigkill_stale(self):
        # Exercises the real unmodified 20-second production freshness TTL after Pi SIGKILL,
        # wire duplicate non-renewal, old generation rejection, and prune/restart retirement.
        baseline = self._bootstrap_manual_domain()
        runtime = self.start_pi()
        self.wait(lambda: self.runtime(runtime).get('freshness') == 'fresh', 'initial heartbeat')
        self.bind(runtime)
        self.wait(lambda: self.runtime(runtime).get('generation') == 1 and
                  self.runtime(runtime).get('freshness') == 'fresh', 'bound heartbeat')
        # Add one candidate runtime so prune has a retired candidate alongside the bound runtime.
        retired_reg = self._make_reg()
        self.observer_request('POST', 'register', retired_reg)
        self.assert_runtime(runtime, disposition='bound', freshness='fresh')
        self.stop(self.pi, True)
        self.wait(lambda: self.runtime(runtime).get('freshness') == 'stale', 'SIGKILL stale', 25)
        self.assert_runtime(runtime, freshness='stale')
        assert self.record()['binding']['runtime_id'] == runtime
        # Independent wire oracle: dedup does not extend freshness, old generations fail.
        report = {'runtime_id': runtime, 'generation': self.record()['generation'], 'report_seq': 100000,
                  'activity': 'idle', 'tool_count': 0, 'lifecycle': 'running'}
        assert self.observer_request('PUT', 'report', report)['result'] == 'accepted'
        seen = self.runtime(runtime)['last_seen']
        assert self.observer_request('PUT', 'report', report)['result'] == 'duplicate'
        assert self.runtime(runtime)['last_seen'] == seen
        self.observer_request('PUT', 'report', {**report, 'generation': 0}, 409)
        self.action('prune')
        self.stop_daemon()
        self.launch(self.address)
        assert self.observer_request('POST', 'register', retired_reg, 409)['error'] == 'runtime_retired'
        assert self.record()['binding']['runtime_id'] == runtime
        assert self.owner_request('GET', '/v1/snapshot') == baseline, 'manual domain changed'
        assert Provider.calls == 0

    def scenario_quota(self):
        # Exercises the real 8-payload and 1024-identity HTTP quotas while preserving the
        # active binding and report acceptance after overflow.
        baseline = self._bootstrap_manual_domain()
        bound_reg = self._make_reg()
        self.observer_request('POST', 'register', bound_reg)
        runtime = bound_reg['runtime_id']
        self.bind(runtime)
        report = {'runtime_id': runtime, 'generation': self.record()['generation'], 'report_seq': 1,
                  'activity': 'idle', 'tool_count': 0, 'lifecycle': 'running'}
        assert self.observer_request('PUT', 'report', report)['result'] == 'accepted'

        # Fill the real payload quota through the public surface, never SQL.
        batch_ids = []
        for _ in range(7):
            rid = uid()
            self.observer_request('POST', 'register', {**bound_reg, 'runtime_id': rid, 'pi_session_id': uid()})
            batch_ids.append(rid)
        blocked = {**bound_reg, 'runtime_id': uid(), 'pi_session_id': uid()}
        error = self.observer_request('POST', 'register', blocked, 409)
        assert error['error'] == 'capacity_exceeded' and error['capacity'] == 'runtime_payloads'

        # Prune releases payloads, never retired identity slots. Track confirmed version and
        # identity count locally between batches so we test real HTTP 1024 enforcement cleanly.
        rec = self.record()
        version = rec['version']
        identities = rec['identity_count']
        assert identities == 8, identities
        res = self.owner_request('POST', '/v1/observers/' + self.observer_id + '/prune',
                                 {'expected_version': version, 'expected_runtime_ids': batch_ids})
        version = res['version']
        while identities < 1024:
            batch_ids = []
            for _ in range(min(7, 1024 - identities)):
                rid = uid()
                self.observer_request('POST', 'register', {**bound_reg, 'runtime_id': rid, 'pi_session_id': uid()})
                batch_ids.append(rid)
                identities += 1
            res = self.owner_request('POST', '/v1/observers/' + self.observer_id + '/prune',
                                     {'expected_version': version, 'expected_runtime_ids': batch_ids})
            version = res['version']
        assert self.record()['identity_count'] == 1024
        error = self.observer_request('POST', 'register', blocked, 409)
        assert error['error'] == 'capacity_exceeded' and error['capacity'] == 'runtime_identities'
        assert self.record()['binding']['runtime_id'] == runtime
        assert self.observer_request('PUT', 'report', {**report, 'report_seq': 100001})['result'] == 'accepted'
        # Documented recovery from exhausted 1024 lifetime identities: provision replacement
        # while the exhausted credential is still active, bind explicitly, then revoke old.
        old_id, old_secret = self.observer_id, self.secret
        self.provision('fictional-exhausted-replacement')
        assert not self.record().get('binding'), 'no automatic binding transfer from exhausted observer'
        replacement_reg = self._make_reg()
        self.observer_request('POST', 'register', replacement_reg)
        replacement_id = replacement_reg['runtime_id']
        assert self.runtime(replacement_id)['disposition'] == 'candidate'
        self.bind(replacement_id)
        rep_report = {'runtime_id': replacement_id, 'generation': self.record()['generation'], 'report_seq': 1,
                      'activity': 'idle', 'tool_count': 0, 'lifecycle': 'running'}
        assert self.observer_request('PUT', 'report', rep_report)['result'] == 'accepted'
        self.assert_runtime(replacement_id, disposition='bound', freshness='fresh')
        new_id, new_secret = self.observer_id, self.secret
        self.observer_id, self.secret = old_id, old_secret
        self.close_connections()
        self.action('revoke')
        self.assert_runtime(runtime, disposition='revoked')
        self.observer_request('GET', 'context?runtime_id=' + runtime, status=401)
        self.observer_id, self.secret = new_id, new_secret
        self.close_connections()
        assert self.owner_request('GET', '/v1/snapshot') == baseline, 'manual domain changed'
        assert Provider.calls == 0

    def scenario_pin_revoke(self):
        # Exercises replacement observer provisioning (no auto-transfer), old revocation,
        # database UUID pin rejection across replacement DB with identical verifier, and
        # live revocation observed through the real forwarding proxy.
        baseline = self._bootstrap_manual_domain()
        runtime = self.start_pi()
        self.wait(lambda: self.runtime(runtime).get('freshness') == 'fresh', 'initial heartbeat')
        self.bind(runtime)
        self.wait(lambda: self.runtime(runtime).get('generation') == 1 and
                  self.runtime(runtime).get('freshness') == 'fresh', 'bound heartbeat')
        self.stop(self.pi, True)

        before = self.projection()
        old_id, old_secret = self.observer_id, self.secret
        self.provision('fictional-replacement')
        assert not self.record().get('binding'), 'no automatic binding transfer'
        replacement = self.start_pi()
        assert self.runtime(replacement)['disposition'] == 'candidate'
        self.bind(replacement)
        self.wait(lambda: self.runtime(replacement).get('freshness') == 'fresh', 'replacement')
        self.assert_runtime(replacement, disposition='bound', freshness='fresh')
        new_id, new_secret = self.observer_id, self.secret
        self.observer_id, self.secret = old_id, old_secret
        self.close_connections()
        self.action('revoke')
        self.assert_runtime(runtime, disposition='revoked')
        self.observer_request('GET', 'context?runtime_id=' + runtime, status=401)
        self.observer_id, self.secret = new_id, new_secret
        self.close_connections()
        assert self.owner_request('GET', '/v1/snapshot') == baseline, 'manual domain changed'
        assert self.secret.encode() not in self.output and old_secret.encode() not in self.output

        # Give the new DB the same verifier: this proves the UUID pin, rather
        # than merely testing 401 against an empty principal registry.
        self.swapping_db = True
        try:
            self.stop_daemon()
            self.launch(self.address, 'replacement-db')
            replacement_db_id = self.projection()['database_instance_id']
            assert replacement_db_id != before['database_instance_id']
            config = json.loads(Path(self.env['ARTEL_OBSERVER_CONFIG']).read_text())
            self.owner_request('PUT', '/v1/observers/' + self.observer_id, config['payload'])
            with self.proxy_lock:
                before_pin_events = len(self.proxy_events)
        finally:
            self.swapping_db = False
        self.command('/fixture-wait')
        # Wait until the live bridge reads GET /observer/v1/context from the replacement DB
        # (200 with the new database_instance_id) and enters terminal database_mismatch without
        # sending POST /register or PUT /report.
        replacement_id_bytes = replacement_db_id.encode('ascii')
        self.wait(
            lambda: any(
                ev[0] == 'GET' and '/observer/v1/context' in ev[1] and ev[2] == 200 and replacement_id_bytes in ev[3]
                for ev in self.proxy_events[before_pin_events:]
            ) and b'database_mismatch' in self.output,
            'bridge observed replacement-db database_mismatch through proxy',
            timeout=15,
        )
        # Allow any erroneous follow-up POST /register or PUT /report to show up if the pin were broken.
        settle = time.monotonic() + 0.5
        while time.monotonic() < settle:
            self.pump()
        with self.proxy_lock:
            post_swap = list(self.proxy_events[before_pin_events:])
        assert not any(ev[0] in ('POST', 'PUT') and ('/register' in ev[1] or '/report' in ev[1]) for ev in post_swap), post_swap
        assert self.record()['runtimes'] == [], 'database pin must prevent registration'
        self.stop(self.pi, True)
        self.stop_daemon()
        self.launch(self.address)

        # A newly started bridge can use the original DB again, but is still
        # a candidate, not an inherited binding. Revoke while it is live.
        live = self.start_pi()
        assert self.runtime(live)['disposition'] == 'candidate'
        # Capture proxy event cursor BEFORE revoke so an immediate heartbeat 401 is never missed.
        with self.proxy_lock:
            before_revoke_events = len(self.proxy_events)
        self.action('revoke')
        self.assert_runtime(live, disposition='revoked')
        self.observer_request('GET', 'context?runtime_id=' + live, status=401)
        count = len(self.record()['runtimes'])
        self.command('/fixture-wait')
        # Observe both the live bridge hitting the revoked observer endpoint (GET /context
        # or PUT /report) with 401 AND the live Pi runtime displaying terminal unauthorized status.
        self.wait(
            lambda: any(
                ev[2] == 401 and (ev[4] == live or live in ev[1])
                for ev in self.proxy_events[before_revoke_events:]
            ) and b'unauthorized' in self.output,
            'live bridge observed terminal 401 unauthorized through proxy',
            timeout=15,
        )
        assert len(self.record()['runtimes']) == count
        assert self.owner_request('GET', '/v1/snapshot') == baseline
        assert Provider.calls == 0

    def scenario(self, phase='all'):
        if phase == 'lifecycle':
            self.scenario_lifecycle()
        elif phase == 'transitions':
            self.scenario_transitions()
        elif phase == 'sigkill-stale':
            self.scenario_sigkill_stale()
        elif phase == 'quota':
            self.scenario_quota()
        elif phase == 'pin-revoke':
            self.scenario_pin_revoke()
        elif phase == 'all':
            self.scenario_lifecycle()
            self.stop(self.pi, True)
            self.stop_daemon()
            # Run remaining independent phases in clean subdirectories under self.root.
            for sub in ('transitions', 'sigkill-stale', 'quota', 'pin-revoke'):
                sub_dir = self.root / ('sub-' + sub)
                sub_dir.mkdir(mode=0o700)
                sub_fix = Acceptance(sub_dir)
                try:
                    sub_fix.scenario(sub)
                finally:
                    sub_fix.close()
        else:
            raise ValueError(f'unknown phase: {phase}')

    def close(self):
        self.close_connections()
        for child in reversed(self.children):
            self.stop(child, True)
            assert child.poll() is not None
        if self.master is not None:
            os.close(self.master)
        if self.proxy is not None:
            self.proxy.shutdown()
            self.proxy.server_close()
            self.proxy_thread.join(timeout=3)
            assert not self.proxy_thread.is_alive()
            Path(self.proxy_path).unlink()
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)
        assert not self.thread.is_alive()


def main():
    if len(sys.argv) > 1 and sys.argv[1] == '--owned-child':
        import ctypes
        libc = ctypes.CDLL(None, use_errno=True)
        if libc.prctl(1, signal.SIGKILL, 0, 0, 0) != 0 or os.getppid() != int(sys.argv[2]):
            raise SystemExit(125)
        os.execvpe(sys.argv[3], sys.argv[3:], os.environ)
    import argparse
    parser = argparse.ArgumentParser(description='Artel observer end-to-end acceptance suite.')
    parser.add_argument('--negative-probe', action='store_true')
    parser.add_argument(
        '--phase',
        choices=('all', 'lifecycle', 'transitions', 'sigkill-stale', 'quota', 'pin-revoke'),
        default='all',
    )
    cli_args = parser.parse_args()

    def interrupted(_signal, _frame):
        raise SystemExit('observer acceptance watchdog interrupted')
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGINT, interrupted)
    if cli_args.negative_probe:
        with tempfile.TemporaryDirectory(prefix='artel-observer-negative-') as tmp:
            resources = Path(tmp) / 'resources'
            resources.mkdir()
            manifest = Path(tmp) / 'owned-pids'
            env = {**os.environ, 'TMPDIR': str(resources), 'ARTEL_E2E_OBSERVER_NEGATIVE': '1',
                   'ARTEL_E2E_OBSERVER_PIDS': str(manifest)}
            result = subprocess.run([sys.executable, '-B', __file__, '--phase', 'lifecycle'], env=env,
                                    capture_output=True, timeout=60)
            assert result.returncode == 1, result.stderr.decode()
            assert b'intentional full-stack observer assertion' in result.stderr
            assert list(resources.iterdir()) == [], 'negative probe leaked private files'
            pids = manifest.read_text().splitlines()
            assert len(pids) >= 3, 'negative probe did not launch real processes'
            assert all(not Path('/proc', pid).exists() for pid in pids), 'negative probe leaked a process'
        print('Observer intentional-failure/owned-process cleanup: PASS')
        return
    phase = cli_args.phase
    with tempfile.TemporaryDirectory(prefix='ao-') as tmp:
        fixture = Acceptance(Path(tmp))
        try:
            fixture.scenario(phase)
        finally:
            fixture.close()
    assert not Path(tmp).exists()
    print(f'Full-stack observer Pi/daemon recovery ({phase}): PASS')


if __name__ == '__main__':
    main()

"""Isolated unit/integration tests for root install.sh helper."""
import functools
import hashlib
import http.server
import io
import json
import os
from pathlib import Path
import socketserver
import subprocess
import tarfile
import tempfile
import threading
import time
import unittest

ROOT = Path(__file__).resolve().parent.parent
INSTALL_SH = ROOT / "install.sh"
BINARIES = ("artel", "arteld", "artelctl", "arteltui")

FAKE_ARTELD_GO = r'''package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

var (
	ver        = "0.0.0"
	mode       = "ok"
	instanceID = "11111111-1111-4111-8111-111111111111"
	minSchema  = "48"
	bumpSchema = ""
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("arteld %s\n", ver)
		return
	}
	fs := flag.NewFlagSet("arteld", flag.ContinueOnError)
	listenAddr := fs.String("listen", "127.0.0.1:7331", "listen addr")
	dataDir := fs.String("data-dir", "", "data dir")
	tokenFile := fs.String("token-file", "", "token file")
	acpConfig := fs.String("acp-config", "", "acp config")
	observerSock := fs.String("observer-socket", "", "legacy observer socket")
	if err := fs.Parse(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_ = listenAddr
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional args: %v\n", fs.Args())
		os.Exit(2)
	}
	if ver >= "0.8.6" && *observerSock != "" {
		fmt.Fprintln(os.Stderr, "flag provided but not defined: -observer-socket")
		os.Exit(2)
	}
	_ = tokenFile
	_ = acpConfig

	effDataDir := *dataDir
	if effDataDir == "" {
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			effDataDir = filepath.Join(xdg, "artel", "v2")
		} else {
			effDataDir = filepath.Join(os.Getenv("HOME"), ".local", "share", "artel", "v2")
		}
	}
	dbPath := filepath.Join(effDataDir, "artel.sqlite")
	if raw, err := os.ReadFile(dbPath); err == nil {
		s := strings.TrimSpace(string(raw))
		if minSchema != "" && s != "" && s > minSchema && ver < "0.8.6" {
			fmt.Fprintf(os.Stderr, "unsupported schema %s for %s\n", s, ver)
			os.Exit(1)
		}
	}
	if bumpSchema != "" {
		_ = os.MkdirAll(effDataDir, 0o700)
		_ = os.WriteFile(dbPath, []byte(bumpSchema+"\n"), 0o600)
	}
	if mode == "fail_start" {
		os.Exit(1)
	}

	ownerDir := os.Getenv("ARTEL_OWNER_DIR")
	if ownerDir == "" {
		fmt.Fprintln(os.Stderr, "ARTEL_OWNER_DIR required")
		os.Exit(1)
	}
	if err := os.MkdirAll(ownerDir, 0o700); err != nil {
		os.Exit(1)
	}
	lockPath := filepath.Join(ownerDir, "owner.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		os.Exit(1)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Fprintf(os.Stderr, "flock failed: %v\n", err)
		os.Exit(1)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		_ = os.MkdirAll(effDataDir, 0o700)
		_ = os.WriteFile(dbPath, []byte("48\n"), 0o600)
	}
	_ = os.WriteFile(filepath.Join(ownerDir, "last_args.txt"), []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(ownerDir, "last_env.txt"), []byte(fmt.Sprintf("HOME=%s\nXDG_DATA_HOME=%s\n", os.Getenv("HOME"), os.Getenv("XDG_DATA_HOME"))), 0o600)
	_ = os.WriteFile(filepath.Join(ownerDir, "instance_id.txt"), []byte(instanceID+"\n"), 0o600)
	if strings.HasSuffix(*listenAddr, ":0") {
		_ = os.WriteFile(filepath.Join(ownerDir, "expected_endpoint.txt"), []byte(fmt.Sprintf("https://127.0.0.1:%d\n", 40000+(os.Getpid()%10000))), 0o600)
	}
	// Publish readiness last after signal handlers and state files are in place.
	_ = os.WriteFile(filepath.Join(ownerDir, "running_version.txt"), []byte(ver+"\n"), 0o600)

	<-sigCh
	_ = os.Remove(filepath.Join(ownerDir, "running_version.txt"))
}
'''


def make_fake_shell_binary(name: str, version: str) -> bytes:
    """Create a lightweight fake CLI binary matching --version / status / snapshot / init."""
    if name == "artelctl":
        body = f"""#!/usr/bin/env bash
case "${{1:-}}" in
  --version)
    printf 'artelctl {version}\\n'
    exit 0 ;;
  status)
    OWNER_DIR="${{ARTEL_OWNER_DIR:-}}"
    EP="${{ARTEL_ENDPOINT:-}}"
    shift
    while [[ $# -gt 0 ]]; do
      if [[ "$1" == "--endpoint" && $# -ge 2 ]]; then EP="$2"; shift 2; else shift; fi
    done
    if [[ -n "$OWNER_DIR" && -f "$OWNER_DIR/running_version.txt" ]]; then
      if [[ -n "$EP" && -f "$OWNER_DIR/expected_endpoint.txt" && "$EP" != "$(cat "$OWNER_DIR/expected_endpoint.txt")" ]]; then
        exit 1
      fi
      printf '{{"status":"ok"}}\\n'
      exit 0
    fi
    exit 1 ;;
  snapshot)
    OWNER_DIR="${{ARTEL_OWNER_DIR:-}}"
    if [[ -n "$OWNER_DIR" && -f "$OWNER_DIR/instance_id.txt" ]]; then
      iid="$(cat "$OWNER_DIR/instance_id.txt")"
      if [[ -n "$iid" ]]; then
        printf '{{"instance_id":"%s","event_seq":0,"projects":[]}}\\n' "$iid"
        exit 0
      fi
    fi
    exit 1 ;;
  init)
    shift
    printf '{{"status":"preview","forwarded_args":"%s"}}\\n' "$*"
    exit 0 ;;
esac
exit 0
"""
        return body.encode("utf-8")

    body = f"""#!/usr/bin/env bash
if [[ "${{1:-}}" == "--version" ]]; then
  printf '{name} {version}\\n'
  exit 0
fi
exit 0
"""
    return body.encode("utf-8")


class RedirectAndStaticHandler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, format, *args):
        pass

    def do_GET(self):
        if self.path.startswith("/redirect-out"):
            self.send_response(302)
            self.send_header("Location", "http://example.com/evil.tar.gz")
            self.end_headers()
            return
        super().do_GET()


class InstallScriptTests(unittest.TestCase):
    _bin_cache_dir: Path | None = None
    _compiled_artelds: dict[tuple[str, str, str, str], bytes] = {}

    @classmethod
    def setUpClass(cls):
        cls._bin_cache_dir = Path(tempfile.mkdtemp(prefix="artel-fake-elf-")).resolve()
        src_dir = cls._bin_cache_dir / "src"
        src_dir.mkdir(mode=0o700)
        (src_dir / "go.mod").write_text("module fakearteld\n\ngo 1.21\n", encoding="utf-8")
        (src_dir / "main.go").write_text(FAKE_ARTELD_GO, encoding="utf-8")
        cls._src_dir = src_dir

    @classmethod
    def tearDownClass(cls):
        if cls._bin_cache_dir and cls._bin_cache_dir.exists():
            subprocess.run(["rm", "-rf", str(cls._bin_cache_dir)], check=False)

    @classmethod
    def _get_fake_arteld_elf(
        cls,
        version: str,
        mode: str = "ok",
        instance_id: str = "11111111-1111-4111-8111-111111111111",
        bump_schema: str = "",
    ) -> bytes:
        key = (version, mode, instance_id, bump_schema)
        if key not in cls._compiled_artelds:
            assert cls._bin_cache_dir is not None
            out = cls._bin_cache_dir / f"arteld-{len(cls._compiled_artelds)}"
            ldflags = (
                f"-X main.ver={version} "
                f"-X main.mode={mode} "
                f"-X main.instanceID={instance_id} "
                f"-X main.bumpSchema={bump_schema}"
            )
            env = dict(os.environ)
            env["CGO_ENABLED"] = "0"
            subprocess.run(
                ["go", "build", "-ldflags", ldflags, "-o", str(out), "."],
                cwd=str(cls._src_dir),
                env=env,
                check=True,
                capture_output=True,
                text=True,
            )
            cls._compiled_artelds[key] = out.read_bytes()
        return cls._compiled_artelds[key]

    def _build_bundle(
        self,
        dest_dir: Path,
        version: str,
        *,
        arch: str = "amd64",
        arteld_mode: str = "ok",
        instance_id: str = "11111111-1111-4111-8111-111111111111",
        bump_schema: str = "",
        corrupt_checksum: bool = False,
        omit_checksum_entry: bool = False,
        inject_traversal: bool = False,
        inject_symlink: bool = False,
    ) -> tuple[Path, Path]:
        dest_dir.mkdir(parents=True, exist_ok=True)
        pkg = f"artel-{version}-linux-{arch}"
        tar_path = dest_dir / f"{pkg}.tar.gz"
        with tarfile.open(tar_path, "w:gz") as tf:
            for b in BINARIES:
                if b == "arteld":
                    data = self._get_fake_arteld_elf(version, arteld_mode, instance_id, bump_schema)
                else:
                    data = make_fake_shell_binary(b, version)
                ti = tarfile.TarInfo(name=f"{pkg}/{b}")
                ti.size = len(data)
                ti.mode = 0o755
                tf.addfile(ti, io.BytesIO(data))
            if inject_traversal:
                evil = b"evil\n"
                ti = tarfile.TarInfo(name="../evil.txt")
                ti.size = len(evil)
                ti.mode = 0o644
                tf.addfile(ti, io.BytesIO(evil))
            if inject_symlink:
                ti = tarfile.TarInfo(name=f"{pkg}/sneaky")
                ti.type = tarfile.SYMTYPE
                ti.linkname = "/etc/passwd"
                tf.addfile(ti)

        digest = hashlib.sha256(tar_path.read_bytes()).hexdigest()
        if corrupt_checksum:
            digest = ("0" if digest[0] != "0" else "1") + digest[1:]
        sums_path = dest_dir / "SHA256SUMS"
        if omit_checksum_entry:
            sums_path.write_text(f"{digest}  unrelated-file.tar.gz\n", encoding="utf-8")
        else:
            sums_path.write_text(f"{digest}  {tar_path.name}\n", encoding="utf-8")
        return tar_path, sums_path

    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="artel-inst-test-")).resolve()
        self.home = self.tmp / "home"
        self.home.mkdir(mode=0o700)
        self.bin_dir = self.home / ".local" / "bin"
        self.backup_dir = self.home / ".local" / "share" / "artel" / "backups"
        self.owner_dir = self.tmp / "owner-scope"
        self.owner_dir.mkdir(mode=0o700)
        self.lock_dir = self.tmp / "install-locks"
        self.lock_dir.mkdir(mode=0o700)
        self.http_root = self.tmp / "http"
        self.http_root.mkdir(mode=0o700)
        self.skill_src = self.tmp / "skill-source.md"
        self.skill_src.write_text((ROOT / "skills/artel/SKILL.md").read_text(encoding="utf-8"), encoding="utf-8")
        os.chmod(self.skill_src, 0o600)
        self.daemons: list[subprocess.Popen] = []

        handler = functools.partial(RedirectAndStaticHandler, directory=str(self.http_root))
        self.httpd = socketserver.TCPServer(("127.0.0.1", 0), handler)
        self.port = self.httpd.server_address[1]
        self.base_url = f"http://127.0.0.1:{self.port}"
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self):
        for proc in self.daemons:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
        lock_path = str(self.owner_dir / "owner.lock")
        for pid_dir in Path("/proc").iterdir():
            if not pid_dir.name.isdigit():
                continue
            try:
                for fd in (pid_dir / "fd").iterdir():
                    if os.readlink(fd) == lock_path:
                        os.kill(int(pid_dir.name), 15)
                        break
            except OSError:
                continue
        self.httpd.shutdown()
        self.httpd.server_close()
        subprocess.run(["rm", "-rf", str(self.tmp)], check=False)

    def _arch(self) -> str:
        m = os.uname().machine
        return "arm64" if m in ("aarch64", "arm64") else "amd64"

    def _env(self, extra: dict[str, str] | None = None) -> dict[str, str]:
        env = dict(os.environ)
        for key in (
            "ARTEL_RELEASE_BASE_URL",
            "ARTEL_GITHUB_REPO",
            "ARTEL_ENDPOINT",
            "ARTEL_TOKEN_FILE",
            "http_proxy",
            "https_proxy",
            "HTTP_PROXY",
            "HTTPS_PROXY",
            "ALL_PROXY",
            "all_proxy",
        ):
            env.pop(key, None)
        safe_path_entries = [str(self.bin_dir)]
        for entry in env.get("PATH", "/usr/bin:/bin").split(":"):
            if not entry:
                continue
            if (Path(entry) / "artelctl").exists() or (Path(entry) / "arteld").exists():
                continue
            safe_path_entries.append(entry)
        env.update(
            HOME=str(self.home),
            PATH=":".join(safe_path_entries),
            XDG_DATA_HOME=str(self.home / ".local" / "share"),
            XDG_CONFIG_HOME=str(self.home / ".config"),
            ARTEL_BIN_DIR=str(self.bin_dir),
            ARTEL_BACKUP_DIR=str(self.backup_dir),
            ARTEL_OWNER_DIR=str(self.owner_dir),
            ARTEL_LOCK_DIR=str(self.lock_dir),
        )
        if extra:
            env.update(extra)
        return env

    def _run(self, *args: str, env_extra: dict[str, str] | None = None, umask: int | None = None) -> subprocess.CompletedProcess:
        preexec = (lambda: os.umask(umask)) if umask is not None else None
        return subprocess.run(
            ["bash", str(INSTALL_SH), *args],
            env=self._env(env_extra),
            capture_output=True,
            text=True,
            timeout=30,
            preexec_fn=preexec,
        )

    def _assert_all_versions(self, bin_dir: Path, expected: str):
        for b in BINARIES:
            res = subprocess.run([str(bin_dir / b), "--version"], capture_output=True, text=True, check=True)
            self.assertEqual(res.stdout.strip(), f"{b} {expected}", f"binary {b} version mismatch")

    @staticmethod
    def _dir_allows_write(directory: Path) -> bool:
        probe = directory / ".perm-probe"
        try:
            probe.write_text("", encoding="utf-8")
            probe.unlink(missing_ok=True)
            return True
        except OSError:
            return False

    def test_status_install_upgrade_rollback_umask_and_multi_bindir(self):
        arch = self._arch()
        self._build_bundle(self.http_root / "v0.8.5", "0.8.5", arch=arch)
        self._build_bundle(self.http_root / "v0.8.6", "0.8.6", arch=arch)
        (self.http_root / "latest.json").write_text('{"tag_name":"v0.8.6"}\n', encoding="utf-8")

        # 1. Read-only status before installation
        res = self._run("status", "--check-latest", "--base-url", self.base_url, "--json")
        self.assertEqual(res.returncode, 0, res.stderr)
        st = json.loads(res.stdout)
        self.assertTrue(st["ok"])
        self.assertEqual(st["latest_release"], "v0.8.6")
        self.assertIsNone(st["installed"]["artelctl"])
        self.assertEqual(st["daemon"]["state"], "stopped")

        # 2. Install pinned v0.8.5 under ambient umask 0002 (must create non-group-writable dirs cleanly)
        res = self._run("install", "--version", "v0.8.5", "--base-url", self.base_url, "--json", umask=0o002)
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        inst = json.loads(res.stdout)
        self.assertTrue(inst["ok"] and inst["changed"])
        self.assertEqual(inst["version"], "0.8.5")
        self._assert_all_versions(self.bin_dir, "0.8.5")

        # 3. Idempotent re-install at same version reports changed=false; adding --skill-dir reports changed=true
        res = self._run("install", "--version", "v0.8.5", "--base-url", self.base_url, "--json")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertFalse(json.loads(res.stdout)["changed"])

        skill_dir = self.home / ".gemini" / "skills" / "artel"
        res = self._run(
            "install", "--version", "v0.8.5", "--base-url", self.base_url,
            "--skill-dir", str(skill_dir), "--skill-source", str(self.skill_src), "--json",
        )
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertTrue(json.loads(res.stdout)["changed"])
        res = self._run(
            "install", "--version", "v0.8.5", "--base-url", self.base_url,
            "--skill-dir", str(skill_dir), "--skill-source", str(self.skill_src), "--json",
        )
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertFalse(json.loads(res.stdout)["changed"])

        # 4. Upgrade to latest (v0.8.6) creates backup for self.bin_dir
        res = self._run("upgrade", "--base-url", self.base_url, "--json")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        up = json.loads(res.stdout)
        self.assertTrue(up["ok"] and up["changed"])
        self.assertEqual(up["previous_version"], "0.8.5")
        self.assertEqual(up["version"], "0.8.6")
        self._assert_all_versions(self.bin_dir, "0.8.6")

        # 5. Another installation into bin_dir_b sharing backup_dir must NOT shadow self.bin_dir's backup
        bin_dir_b = self.home / ".local" / "bin-other"
        self.assertEqual(self._run("install", "--bin-dir", str(bin_dir_b), "--version", "v0.8.6", "--base-url", self.base_url, "--json").returncode, 0)
        self.assertEqual(self._run("upgrade", "--bin-dir", str(bin_dir_b), "--force", "--version", "v0.8.6", "--base-url", self.base_url, "--json").returncode, 0)

        # 6. Setup delegates cleanly to artelctl init (including leading --json before setup)
        res = self._run("setup", "--", "--json", "--root", "/tmp/demo-repo")
        self.assertEqual(res.returncode, 0, res.stderr)
        setup_out = json.loads(res.stdout)
        self.assertEqual(setup_out["status"], "preview")
        self.assertIn("--root /tmp/demo-repo", setup_out["forwarded_args"])

        res = self._run("--json", "setup", "--root", "/tmp/demo-repo")
        self.assertEqual(res.returncode, 0, res.stderr)
        setup_lead = json.loads(res.stdout)
        self.assertIn("--json", setup_lead["forwarded_args"])
        self.assertIn("--root /tmp/demo-repo", setup_lead["forwarded_args"])

        # 7. Rollback for self.bin_dir restores ALL 4 binaries to v0.8.5 (ignoring bin_dir_b's newer 0.8.6 backup)
        res = self._run("rollback", "--json")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        rb = json.loads(res.stdout)
        self.assertTrue(rb["ok"])
        self.assertEqual(rb["version"], "0.8.5")
        self._assert_all_versions(self.bin_dir, "0.8.5")

    def test_security_fail_closed_checksum_symlink_trailing_slash_urls_perms_and_json_errors(self):
        arch = self._arch()

        # Bad SHA256SUMS digest
        tar_p, sum_p = self._build_bundle(self.tmp / "bad-sum", "0.8.6", arch=arch, corrupt_checksum=True)
        res = self._run("install", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "checksum_mismatch")
        self.assertFalse((self.bin_dir / "artelctl").exists())

        # Missing entry in SHA256SUMS
        tar_p, sum_p = self._build_bundle(self.tmp / "miss-sum", "0.8.6", arch=arch, omit_checksum_entry=True)
        res = self._run("install", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "checksum_missing_entry")

        # Path traversal & symlink inside tarball
        tar_p, sum_p = self._build_bundle(self.tmp / "trav", "0.8.6", arch=arch, inject_traversal=True)
        res = self._run("install", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_tarball")

        tar_p, sum_p = self._build_bundle(self.tmp / "sym", "0.8.6", arch=arch, inject_symlink=True)
        res = self._run("install", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_tarball")

        # Symlinked bin-dir WITH trailing slash rejected
        real_dir = self.tmp / "real-bin"
        real_dir.mkdir(mode=0o700)
        link_dir = self.tmp / "link-bin"
        link_dir.symlink_to(real_dir)
        tar_p, sum_p = self._build_bundle(self.tmp / "good", "0.8.6", arch=arch)
        res = self._run("install", "--bin-dir", f"{link_dir}/", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_path")

        # Symlinked backup-dir WITH trailing slash returns valid JSON error (not empty stdout!)
        link_bdir = self.tmp / "link-backup"
        link_bdir.symlink_to(real_dir)
        res = self._run("install", "--backup-dir", f"{link_bdir}/", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_path")

        # Invalid --version emits parseable JSON with code=2 (never empty stdout!)
        res = self._run("install", "--version", "bad!ver", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 2)
        self.assertEqual(json.loads(res.stdout)["code"], 2)

        # Group-writable target binary rejected
        gw_bin = self.tmp / "gw-bin"
        gw_bin.mkdir(mode=0o700)
        target_ctl = gw_bin / "artelctl"
        target_ctl.write_text("#!/usr/bin/env bash\nexit 0\n", encoding="utf-8")
        os.chmod(target_ctl, 0o775)
        res = self._run("install", "--bin-dir", str(gw_bin), "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_path")

        # Non-HTTPS URL, loopback userinfo spoofing, and loopback HTTP redirect all rejected
        for bad_url in (
            "http://example.com/releases",
            "http://127.0.0.1:80@example.com/releases",
        ):
            res = self._run("install", "--version", "v0.8.6", "--base-url", bad_url, "--json")
            self.assertEqual(res.returncode, 1)
            self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_url")

        res = self._run("install", "--version", "v0.8.6", "--base-url", f"{self.base_url}/redirect-out", "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "download_failed")

        # Explicit empty selectors must fail with usage code 2 instead of falling back to defaults
        for empty_args in (
            ("install", "--from-tarball", "", "--sha256sums", str(sum_p), "--json"),
            ("install", "--from-source", "", "--json"),
            ("rollback", "--backup", "", "--json"),
        ):
            res = self._run(*empty_args)
            self.assertEqual(res.returncode, 2, res.stdout + res.stderr)
            self.assertEqual(json.loads(res.stdout)["code"], 2)

        # Unwritable --bin-dir parent, unwritable TMPDIR, and unreadable SHA256SUMS emit valid JSON
        # (skip only when running with effective write/read override such as root CAP_DAC_OVERRIDE)
        ro_parent = self.tmp / "ro-parent"
        ro_parent.mkdir(mode=0o500)
        try:
            if not self._dir_allows_write(ro_parent):
                res = self._run("install", "--bin-dir", str(ro_parent / "bin"), "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json")
                self.assertEqual(res.returncode, 1)
                self.assertEqual(json.loads(res.stdout)["reason"], "filesystem_error")

                res = self._run(
                    "install", "--from-tarball", str(tar_p), "--sha256sums", str(sum_p), "--json",
                    env_extra={"TMPDIR": str(ro_parent)},
                )
                self.assertEqual(res.returncode, 1)
                self.assertEqual(json.loads(res.stdout)["reason"], "filesystem_error")
        finally:
            os.chmod(ro_parent, 0o700)

        unreadable_sums = self.tmp / "unreadable.sums"
        unreadable_sums.write_text("0" * 64 + "  artel.tar.gz\n", encoding="utf-8")
        os.chmod(unreadable_sums, 0o000)
        try:
            try:
                unreadable_sums.read_text(encoding="utf-8")
                can_read = True
            except OSError:
                can_read = False
            if not can_read:
                res = self._run("install", "--from-tarball", str(tar_p), "--sha256sums", str(unreadable_sums), "--json")
                self.assertEqual(res.returncode, 1)
                self.assertEqual(json.loads(res.stdout)["reason"], "filesystem_error")
        finally:
            os.chmod(unreadable_sums, 0o600)

    def test_running_daemon_flock_identity_restart_db_rollback_and_mismatch_recovery(self):
        arch = self._arch()
        tar_old, sum_old = self._build_bundle(self.tmp / "rel-085", "0.8.5", arch=arch)
        tar_new, sum_new = self._build_bundle(self.tmp / "rel-086", "0.8.6", arch=arch)
        tar_bad_db, sum_bad_db = self._build_bundle(
            self.tmp / "rel-087-bad", "0.8.7", arch=arch, arteld_mode="fail_start", bump_schema="49"
        )
        tar_wrong_id, sum_wrong_id = self._build_bundle(
            self.tmp / "rel-088-wrong-id", "0.8.8", arch=arch, arteld_mode="ok",
            instance_id="22222222-2222-4222-8222-222222222222", bump_schema="49",
        )

        res = self._run("install", "--from-tarball", str(tar_old), "--sha256sums", str(sum_old), "--json")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)

        # Unrelated process merely holding an open FD on owner.lock WITHOUT flock must NOT be detected as running arteld
        lock_file = self.owner_dir / "owner.lock"
        lock_file.touch(mode=0o600)
        with lock_file.open("r+") as _unrelated_fd:
            st = json.loads(self._run("status", "--json").stdout)
            self.assertEqual(st["daemon"]["state"], "stopped")

        # Start real ELF fake arteld holding exclusive flock on owner.lock with custom XDG_DATA_HOME,
        # repeated --data-dir (last wins), --listen 127.0.0.1:0 (ephemeral), --token-file, --acp-config,
        # and both --observer-socket + -observer-socket= legacy flags
        daemon_xdg = self.tmp / "daemon-xdg"
        stale_data_dir = self.tmp / "stale-data-dir"
        stale_data_dir.mkdir(parents=True, mode=0o700)
        (stale_data_dir / "artel.sqlite").write_text("stale\n", encoding="utf-8")
        data_dir = daemon_xdg / "artel" / "v2"
        data_dir.mkdir(parents=True, mode=0o700)
        db_file = data_dir / "artel.sqlite"
        db_file.write_text("48\n", encoding="utf-8")
        os.chmod(db_file, 0o600)

        daemon_env = self._env({"XDG_DATA_HOME": str(daemon_xdg)})
        proc = subprocess.Popen(
            [
                str(self.bin_dir / "arteld"),
                "--listen", "127.0.0.1:0",
                "--data-dir", str(stale_data_dir),
                "--data-dir=",
                "--token-file", str(self.tmp / "owner.token"),
                "--observer-socket", str(self.tmp / "old.sock"),
                "-observer-socket=" + str(self.tmp / "old2.sock"),
                "--acp-config", str(self.tmp / "acp.json"),
            ],
            env=daemon_env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        self.daemons.append(proc)
        for _ in range(50):
            if (self.owner_dir / "running_version.txt").exists():
                break
            time.sleep(0.05)
        self.assertTrue((self.owner_dir / "running_version.txt").exists())

        # Refuses --restart when --bin-dir is empty/does not match running arteld executable (without stopping daemon)
        other_empty_bin = self.tmp / "other-empty-bin"
        res = self._run(
            "install", "--bin-dir", str(other_empty_bin), "--restart", "--yes",
            "--from-tarball", str(tar_new), "--sha256sums", str(sum_new), "--json",
        )
        self.assertEqual(res.returncode, 3, res.stdout + res.stderr)
        self.assertEqual(json.loads(res.stdout)["reason"], "restart_source_mismatch")
        self.assertIsNone(proc.poll())

        # Without --restart: exit 3 (daemon_running), binaries untouched
        res = self._run("upgrade", "--from-tarball", str(tar_new), "--sha256sums", str(sum_new), "--json")
        self.assertEqual(res.returncode, 3, res.stdout + res.stderr)
        self.assertEqual(json.loads(res.stdout)["reason"], "daemon_running")
        self.assertIsNone(proc.poll())

        # With --restart without --yes: exit 3 (restart_confirmation_required)
        res = self._run("upgrade", "--restart", "--from-tarball", str(tar_new), "--sha256sums", str(sum_new), "--json")
        self.assertEqual(res.returncode, 3, res.stdout + res.stderr)
        self.assertEqual(json.loads(res.stdout)["reason"], "restart_confirmation_required")

        # With --restart --yes + ephemeral port + pre-restart ARTEL_ENDPOINT + different caller XDG_DATA_HOME:
        # old daemon binds one ephemeral endpoint, restarted daemon binds a NEW ephemeral endpoint;
        # install.sh must verify pre-restart endpoint, then clear stale ARTEL_ENDPOINT on post-restart probe.
        pre_ep = (self.owner_dir / "expected_endpoint.txt").read_text().strip()
        res = self._run(
            "upgrade", "--restart", "--yes", "--from-tarball", str(tar_new), "--sha256sums", str(sum_new), "--json",
            env_extra={
                "XDG_DATA_HOME": str(self.tmp / "caller-different-xdg"),
                "ARTEL_ENDPOINT": pre_ep,
            },
        )
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertNotEqual((self.owner_dir / "expected_endpoint.txt").read_text().strip(), pre_ep)
        up = json.loads(res.stdout)
        self.assertTrue(up["ok"] and up["daemon_restarted"])
        self.assertEqual(up["version"], "0.8.6")
        self.assertEqual(up["instance_id"], "11111111-1111-4111-8111-111111111111")
        self.assertEqual((self.owner_dir / "running_version.txt").read_text().strip(), "0.8.6")
        if Path("/usr/bin/setsid").exists() or Path("/usr/sbin/setsid").exists():
            st_after = json.loads(self._run("status", "--json").stdout)
            new_pid = int(st_after["daemon"]["pid"])
            self.assertEqual(os.getsid(new_pid), new_pid, "restarted arteld should be detached in its own session")
            self.assertEqual(os.getpgid(new_pid), new_pid, "restarted arteld should be in its own process group")
        restarted_args = (self.owner_dir / "last_args.txt").read_text().splitlines()
        self.assertEqual(
            restarted_args,
            [
                "--listen", "127.0.0.1:0",
                "--data-dir", str(stale_data_dir),
                "--data-dir=",
                "--token-file", str(self.tmp / "owner.token"),
                "--acp-config", str(self.tmp / "acp.json"),
            ],
        )
        self.assertIn(f"XDG_DATA_HOME={daemon_xdg}", (self.owner_dir / "last_env.txt").read_text())

        # Auto-rollback restores ALL 4 binaries AND pre-migration artel.sqlite when upgraded arteld bumps schema 48->49 then fails startup
        res = self._run("upgrade", "--restart", "--yes", "--from-tarball", str(tar_bad_db), "--sha256sums", str(sum_bad_db), "--json")
        self.assertEqual(res.returncode, 1, res.stdout + res.stderr)
        bad_out = json.loads(res.stdout)
        self.assertEqual(bad_out["reason"], "daemon_restart_failed")
        self.assertTrue(bad_out["recovered"])
        self.assertEqual((self.owner_dir / "running_version.txt").read_text().strip(), "0.8.6")
        self.assertEqual(db_file.read_text().strip(), "48")
        self._assert_all_versions(self.bin_dir, "0.8.6")

        # Auto-rollback ALSO stops replacement and recovers cleanly when restarted daemon reports wrong instance_id
        res = self._run("upgrade", "--restart", "--yes", "--from-tarball", str(tar_wrong_id), "--sha256sums", str(sum_wrong_id), "--json")
        self.assertEqual(res.returncode, 1, res.stdout + res.stderr)
        mismatch_out = json.loads(res.stdout)
        self.assertEqual(mismatch_out["reason"], "instance_id_mismatch")
        self.assertTrue(mismatch_out["recovered"])
        self.assertEqual((self.owner_dir / "running_version.txt").read_text().strip(), "0.8.6")
        self.assertEqual((self.owner_dir / "instance_id.txt").read_text().strip(), "11111111-1111-4111-8111-111111111111")
        self.assertEqual(db_file.read_text().strip(), "48")
        self._assert_all_versions(self.bin_dir, "0.8.6")

        # Invalid relative --skill-dir fails BEFORE touching daemon or binaries
        res = self._run(
            "upgrade", "--restart", "--yes", "--skill-dir", "relative/skill/dir",
            "--from-tarball", str(tar_old), "--sha256sums", str(sum_old), "--json",
        )
        self.assertEqual(res.returncode, 2)
        self.assertEqual(json.loads(res.stdout)["code"], 2)
        self.assertEqual((self.owner_dir / "running_version.txt").read_text().strip(), "0.8.6")
        self._assert_all_versions(self.bin_dir, "0.8.6")

        # Read-only 0555 bin_dir fails at pre-stop staging, leaving running daemon untouched
        os.chmod(self.bin_dir, 0o555)
        try:
            if not self._dir_allows_write(self.bin_dir):
                res = self._run(
                    "upgrade", "--restart", "--yes",
                    "--from-tarball", str(tar_old), "--sha256sums", str(sum_old), "--json",
                )
                self.assertEqual(res.returncode, 1, res.stdout + res.stderr)
                self.assertEqual(json.loads(res.stdout)["reason"], "install_stage_failed")
                self.assertEqual((self.owner_dir / "running_version.txt").read_text().strip(), "0.8.6")
        finally:
            os.chmod(self.bin_dir, 0o755)

    def test_concurrent_install_lock_and_install_skill_and_piped_execution(self):
        # Concurrent install lock uses canonical bin_dir path independent of --backup-dir or /./ spelling
        self.bin_dir.mkdir(parents=True, mode=0o700)
        key_hash = hashlib.sha256(str(self.bin_dir.resolve()).encode("utf-8")).hexdigest()
        lock_file = self.lock_dir / f"bin-{key_hash}.lock"
        lock_file.touch(mode=0o600)
        import fcntl
        with lock_file.open("r+") as fh:
            fcntl.flock(fh.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            res = self._run(
                "rollback", "--bin-dir", f"{self.bin_dir}/./",
                "--backup-dir", str(self.tmp / "other-backups"), "--json",
            )
            self.assertEqual(res.returncode, 3, res.stdout + res.stderr)
            self.assertEqual(json.loads(res.stdout)["reason"], "install_locked")

        # Skill installation stores backup under backup_dir/skills, keeping skill_dir spotless
        skill_dir = self.home / ".gemini" / "skills" / "artel"
        skill_dir.mkdir(parents=True, mode=0o700)
        old_skill = skill_dir / "SKILL.md"
        old_skill.write_text("---\nname: artel\n---\nold\n", encoding="utf-8")
        os.chmod(old_skill, 0o600)

        res = self._run("install-skill", "--skill-dir", f"{skill_dir}/", "--skill-source", str(self.skill_src), "--json")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        out = json.loads(res.stdout)
        self.assertTrue(out["ok"] and out["changed"])
        self.assertEqual(out["skill_path"], str(old_skill))
        self.assertTrue(Path(out["skill_backup"]).is_relative_to(self.backup_dir / "skills"))
        self.assertEqual([p.name for p in skill_dir.iterdir()], ["SKILL.md"])

        # Re-running install-skill with identical file is idempotent (changed=false, no duplicate backup)
        res = self._run("install-skill", "--skill-dir", str(skill_dir), "--skill-source", str(self.skill_src), "--json")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertFalse(json.loads(res.stdout)["changed"])

        # Reject symlinked skill_dir (with trailing slash) and symlinked SKILL.md
        sym_parent = self.tmp / "sym-skill-dir"
        sym_parent.symlink_to(skill_dir)
        res = self._run("install-skill", "--skill-dir", f"{sym_parent}/", "--skill-source", str(self.skill_src), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_path")

        sym_dir = self.home / ".codex" / "skills" / "artel"
        sym_dir.mkdir(parents=True, mode=0o700)
        (sym_dir / "SKILL.md").symlink_to(old_skill)
        res = self._run("install-skill", "--skill-dir", str(sym_dir), "--skill-source", str(self.skill_src), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "unsafe_path")

        # Piped execution (`curl ... | bash -s -- ...`) works cleanly under set -u
        script_text = INSTALL_SH.read_text(encoding="utf-8")
        res = subprocess.run(
            ["bash", "-s", "--", "status", "--json"],
            input=script_text,
            env=self._env(),
            capture_output=True,
            text=True,
            timeout=30,
        )
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertTrue(json.loads(res.stdout)["ok"])

        (self.http_root / "SKILL.md").write_text((ROOT / "skills/artel/SKILL.md").read_text(encoding="utf-8"), encoding="utf-8")
        piped_skill_dir = self.home / ".agents" / "skills" / "artel"
        res = subprocess.run(
            ["bash", "-s", "--", "install-skill", "--skill-dir", str(piped_skill_dir), "--base-url", self.base_url, "--json"],
            input=script_text,
            env=self._env(),
            capture_output=True,
            text=True,
            timeout=30,
        )
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertTrue((piped_skill_dir / "SKILL.md").is_file())

        # Read-only skill directory emits structured JSON skill_install_failed (never empty stdout)
        ro_skill_dir = self.tmp / "ro-skill-dir"
        ro_skill_dir.mkdir(mode=0o500)
        try:
            if not self._dir_allows_write(ro_skill_dir):
                res = self._run("install-skill", "--skill-dir", str(ro_skill_dir), "--skill-source", str(self.skill_src), "--json")
                self.assertEqual(res.returncode, 1)
                self.assertEqual(json.loads(res.stdout)["reason"], "skill_install_failed")
        finally:
            os.chmod(ro_skill_dir, 0o700)

        # Invalid --from-source directory fails cleanly
        not_repo = self.tmp / "not-a-repo"
        not_repo.mkdir(mode=0o700)
        res = self._run("install", "--from-source", str(not_repo), "--json")
        self.assertEqual(res.returncode, 1)
        self.assertEqual(json.loads(res.stdout)["reason"], "invalid_source")


if __name__ == "__main__":
    unittest.main()

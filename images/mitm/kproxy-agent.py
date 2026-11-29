#!/usr/bin/env python3
"""kproxy-agent: arranca mitmweb y, en modo transparente, redirige el tráfico con iptables.

Se ejecuta de dos formas:

* transparent: como contenedor efímero dentro del pod observado. Comparte la red
  del pod, instala reglas iptables (necesita NET_ADMIN) que envían el tráfico
  entrante del puerto indicado y el saliente de los puertos indicados a mitmproxy.
* reverse: como pod independiente (modo Service). mitmproxy hace de reverse proxy
  hacia el Service "sombra" que apunta a los pods originales. No necesita permisos.

Además expone un pequeño puerto de control:
  GET  /healthz  -> 200 cuando mitmweb está escuchando
  POST /stop     -> quita las reglas, para mitmweb y termina (cabecera X-Kproxy-Token)
"""

import os
import signal
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MODE = os.environ.get("KPROXY_MODE", "transparent")
TOKEN = os.environ.get("KPROXY_TOKEN", "")
PROXY_PORT = int(os.environ.get("KPROXY_PROXY_PORT", "15080"))
WEB_PORT = int(os.environ.get("KPROXY_WEB_PORT", "15081"))
CONTROL_PORT = int(os.environ.get("KPROXY_CONTROL_PORT", "15082"))
MITM_UID = int(os.environ.get("KPROXY_MITM_UID", "2307"))
IPTABLES = os.environ.get("KPROXY_IPTABLES", "iptables")
CONFDIR = os.environ.get("KPROXY_CONFDIR", "/tmp/kproxy-mitm")


def ports(name):
    raw = os.environ.get(name, "")
    return [p.strip() for p in raw.split(",") if p.strip()]


INBOUND_PORTS = ports("KPROXY_INBOUND_PORTS")
OUTBOUND_PORTS = ports("KPROXY_OUTBOUND_PORTS")
REVERSE_MODES = [m for m in os.environ.get("KPROXY_REVERSE_MODES", "").split(",") if m]

CHAIN_IN = "KPROXY_IN"
CHAIN_OUT = "KPROXY_OUT"

lock = threading.Lock()
stopping = False
mitm = None


def log(msg):
    print(f"[kproxy-agent] {msg}", flush=True)


def termination_message(msg):
    try:
        with open("/dev/termination-log", "w") as f:
            f.write(msg[:4000])
    except OSError:
        pass


def ipt(*args, check=True):
    cmd = [IPTABLES, "-w", "-t", "nat", *args]
    res = subprocess.run(cmd, capture_output=True, text=True)
    if check and res.returncode != 0:
        raise RuntimeError(f"{' '.join(cmd)}: {res.stderr.strip()}")
    return res.returncode == 0


def cleanup_rules():
    if MODE != "transparent":
        return
    for parent, chain in (("PREROUTING", CHAIN_IN), ("OUTPUT", CHAIN_OUT)):
        while ipt("-D", parent, "-j", chain, check=False):
            pass
        ipt("-F", chain, check=False)
        ipt("-X", chain, check=False)


def setup_rules():
    cleanup_rules()
    ipt("-N", CHAIN_IN)
    ipt("-N", CHAIN_OUT)
    for p in INBOUND_PORTS:
        ipt("-A", CHAIN_IN, "-p", "tcp", "--dport", p, "-j", "REDIRECT", "--to-ports", str(PROXY_PORT))
    # Nunca redirigir el tráfico del propio mitmproxy ni el local.
    ipt("-A", CHAIN_OUT, "-m", "owner", "--uid-owner", str(MITM_UID), "-j", "RETURN")
    ipt("-A", CHAIN_OUT, "-o", "lo", "-j", "RETURN")
    ipt("-A", CHAIN_OUT, "-d", "127.0.0.0/8", "-j", "RETURN")
    for p in OUTBOUND_PORTS:
        ipt("-A", CHAIN_OUT, "-p", "tcp", "--dport", p, "-j", "REDIRECT", "--to-ports", str(PROXY_PORT))
    ipt("-I", "PREROUTING", "1", "-j", CHAIN_IN)
    ipt("-I", "OUTPUT", "1", "-j", CHAIN_OUT)
    log(f"iptables: entrante {INBOUND_PORTS or '-'} saliente {OUTBOUND_PORTS or '-'} -> :{PROXY_PORT}")


def mitm_command():
    if MODE == "transparent":
        modes = [f"transparent@{PROXY_PORT}"]
    else:
        modes = REVERSE_MODES
    cmd = ["mitmweb", "--no-web-open-browser", "--web-host", "0.0.0.0", "--web-port", str(WEB_PORT)]
    for m in modes:
        cmd += ["--mode", m]
    cmd += [
        "--set", f"confdir={CONFDIR}",
        "--set", "block_global=false",
        "--set", "keep_host_header=true",
        "--showhost",
    ]
    if any(m.startswith("reverse:tcp://") for m in modes):
        # Los puertos que no se capturan pasan como TCP; no los mostramos en mitmweb.
        cmd += ["--set", "view_filter=!~tcp"]
    return cmd


def drop_privileges():
    if os.getuid() == 0:
        os.setgroups([])
        os.setgid(MITM_UID)
        os.setuid(MITM_UID)


def web_ready():
    try:
        with socket.create_connection(("127.0.0.1", WEB_PORT), timeout=1):
            return True
    except OSError:
        return False


def shutdown(code=0, reason=""):
    global stopping
    with lock:
        if stopping:
            return
        stopping = True
    log(f"parando ({reason})")
    try:
        cleanup_rules()
    except Exception as e:  # noqa: BLE001
        log(f"error quitando reglas: {e}")
    if mitm and mitm.poll() is None:
        mitm.terminate()
        try:
            mitm.wait(10)
        except subprocess.TimeoutExpired:
            mitm.kill()
    if reason and code != 0:
        termination_message(reason)
    os._exit(code)


class Control(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, code, body):
        data = body.encode()
        self.send_response(code)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/healthz":
            if mitm and mitm.poll() is None and web_ready():
                self.reply(200, "ok")
            else:
                self.reply(503, "starting")
            return
        self.reply(404, "not found")

    def do_POST(self):
        if self.path != "/stop":
            self.reply(404, "not found")
            return
        if not TOKEN or self.headers.get("X-Kproxy-Token") != TOKEN:
            self.reply(403, "forbidden")
            return
        self.reply(200, "stopping")
        threading.Thread(target=shutdown, args=(0, "stop solicitado"), daemon=True).start()


def main():
    global mitm
    os.makedirs(CONFDIR, exist_ok=True)
    if os.getuid() == 0:
        os.chown(CONFDIR, MITM_UID, MITM_UID)

    if MODE == "transparent":
        try:
            setup_rules()
        except Exception as e:  # noqa: BLE001
            msg = f"no se pudieron instalar las reglas iptables (¿falta NET_ADMIN?): {e}"
            log(msg)
            termination_message(msg)
            cleanup_rules_quiet()
            sys.exit(2)
    elif not REVERSE_MODES:
        termination_message("KPROXY_REVERSE_MODES vacío")
        sys.exit(2)

    env = dict(os.environ, HOME=CONFDIR)
    cmd = mitm_command()
    log("ejecutando: " + " ".join(cmd))
    mitm = subprocess.Popen(cmd, env=env, preexec_fn=drop_privileges)

    signal.signal(signal.SIGTERM, lambda *_: shutdown(0, "SIGTERM"))
    signal.signal(signal.SIGINT, lambda *_: shutdown(0, "SIGINT"))

    server = ThreadingHTTPServer(("0.0.0.0", CONTROL_PORT), Control)
    threading.Thread(target=server.serve_forever, daemon=True).start()

    code = mitm.wait()
    if not stopping:
        # Si mitmproxy muere, quitamos las reglas para no cortar el tráfico del pod.
        shutdown(1, f"mitmweb terminó inesperadamente (código {code})")
    while True:
        time.sleep(1)


def cleanup_rules_quiet():
    try:
        cleanup_rules()
    except Exception:  # noqa: BLE001
        pass


if __name__ == "__main__":
    main()

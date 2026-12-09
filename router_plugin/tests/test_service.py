"""Local process/API lifecycle tests; never change router networking."""
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time


def request(path, body):
    raw = json.dumps(body).encode()
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as sock:
        sock.settimeout(3)
        sock.connect(str(path))
        sock.sendall(b"POST / HTTP/1.0\r\nContent-Length: " + str(len(raw)).encode() + b"\r\n\r\n" + raw)
        data = bytearray()
        while True:
            chunk = sock.recv(4096)
            if not chunk:
                break
            data.extend(chunk)
        return json.loads(data.split(b"\r\n\r\n", 1)[1])


def start(binary, config, sock):
    proc = subprocess.Popen([binary, "--config", str(config), "--socket", str(sock)], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    for _ in range(250):
        if sock.exists():
            return proc
        if proc.poll() is not None:
            raise AssertionError("service exited before socket readiness")
        time.sleep(.02)
    proc.terminate()
    raise AssertionError("management socket startup timeout")


def wait_for_gateway_worker(path):
    # The vendor NVRAM tool is absent on the test host. The worker reports
    # that error once address discovery has run.
    for _ in range(100):
        response = request(path, {"action": "status"})
        if response["status"].get("gateway_enabled") and response["status"].get("error"):
            return response
        time.sleep(.02)
    raise AssertionError("Gateway-only worker never started")


def main(binary):
    with tempfile.TemporaryDirectory(prefix="chvr-api-") as work:
        root = Path(work)
        config, sock = root / "config.json", root / "admin.sock"
        secret = "test-only-not-a-live-node-key"
        config.write_text(json.dumps({"exit_overrides":{"fixture-rule":"8"}}))
        proc = start(binary, config, sock)
        assert not request(sock,{"action":"measure_stop","csrf":"invalid"})["ok"]
        assert not request(sock,{"action":"measure","kind":"external","node":"direct","csrf":"invalid"})["ok"]
        try:
            response = request(sock, {"action": "status"})
            assert response['version']==subprocess.check_output([binary,'--version'],universal_newlines=True).split()[1]
            assert response["ok"] and not response["config"]["enabled"]
            stamp=config.stat().st_mtime_ns
            assert not request(sock,{"action":"observe","csrf":"invalid","duration_sec":10})["ok"]
            assert not request(sock,{"action":"observe","csrf":response["csrf"],"duration_sec":61})["ok"]
            assert request(sock,{"action":"observe","csrf":response["csrf"],"duration_sec":10})["ok"]
            assert request(sock,{"action":"observe","csrf":response["csrf"],"duration_sec":0})["ok"]
            assert config.stat().st_mtime_ns==stamp,"observations must not write JFFS"

            assert response["config"]["port"] == 12040
            assert not response["config"]["allow_wan"]
            assert not response["config"]["tls_sni_enabled"]
            assert response['config']['ip_blacklist']==[] and 'ip_blacklist' not in json.loads(config.read_text())
            files_before=set(root.iterdir())
            logs=request(sock,{"action":"logs"})
            assert logs["ok"] and logs["items"]==[] and set(root.iterdir())==files_before
            assert os.stat(sock).st_mode & 0o777 == 0o600
            assert not request(sock, {"action": "configure", "csrf": "invalid", "config": {"allow_wan": True}})["ok"]
            assert not request(sock, {"action": "upgrade", "csrf": "invalid", "check_only": True})["ok"]
            assert not request(sock, {"action": "blacklist_unblock", "csrf": "invalid", "ip": "192.0.2.7"})["ok"]
            assert response['config']['exit_overrides']=={'fixture-rule':'8'}
            stamp=config.stat().st_mtime_ns
            assert request(sock,{'action':'configure','csrf':response['csrf'],'config':{'exit_overrides':{'fixture-rule':'8'}}})['ok']
            assert config.stat().st_mtime_ns==stamp
            assert not request(sock,{'action':'configure','csrf':response['csrf'],'config':{'exit_overrides':{'unknown':'8'}}})['ok']
            before_status=response['status']
            response=request(sock,{'action':'configure','csrf':response['csrf'],'config':{'ip_blacklist':['::ffff:192.0.2.7','192.0.2.7','2001:db8::7']}})
            assert response['ok'] and response['status']==before_status, 'IP edits must not restart the worker'
            assert response['config']['ip_blacklist']==['192.0.2.7','2001:db8::7']
            stamp=config.stat().st_mtime_ns
            assert request(sock,{'action':'configure','csrf':response['csrf'],'config':{'ip_blacklist':response['config']['ip_blacklist']}})['ok']
            assert config.stat().st_mtime_ns==stamp, 'same list must not rewrite JFFS'
            assert not request(sock,{'action':'configure','csrf':response['csrf'],'config':{'ip_blacklist':['192.0.2.0/24']}})['ok']
            assert request(sock,{'action':'blacklist_unblock','csrf':response['csrf'],'ip':'192.0.2.7'})['ok']
            assert config.stat().st_mtime_ns==stamp, 'temporary unblock must not write JFFS'
            dns_filter = {'block_doh': True, 'block_dot': True, 'redirect_plain': True, 'blacklist': ['DNS.Example.COM.', '1.1.1.1']}
            before_status = response['status']
            response = request(sock, {'action': 'configure', 'csrf': response['csrf'], 'config': {'dns_filter': dns_filter}})
            assert response['ok'] and response['status'] == before_status, 'DNS controls must not restart the worker'
            assert response['config']['dns_filter']['blacklist'] == ['dns.example.com', '1.1.1.1']
            stamp = config.stat().st_mtime_ns
            assert request(sock, {'action': 'configure', 'csrf': response['csrf'], 'config': {'dns_filter': response['config']['dns_filter']}})['ok']
            assert config.stat().st_mtime_ns == stamp, 'same DNS controls must not rewrite JFFS'
            response = request(sock, {'action': 'configure', 'csrf': response['csrf'], 'config': {'dns_filter': {'block_doh': False, 'block_dot': False, 'redirect_plain': False, 'blacklist': []}}})
            assert response['ok'] and response['status'] == before_status
            updated = dict(response["config"], controller="https://controller.test", node_id="7", node_key=secret,tls_sni_enabled=True)
            response = request(sock, {"action": "configure", "csrf": response["csrf"], "config": updated})
            assert response["ok"] and response["key_set"] and secret not in json.dumps(response)
            assert os.stat(config).st_mode & 0o777 == 0o600
            assert json.loads(config.read_text())["node_key"] == secret
            assert response['config']['tls_sni_enabled'] and json.loads(config.read_text())['tls_sni_enabled']
            gateway={"enabled":True,"proxy_cidrs":["192.168.50.7/24","10.20.0.0/16"],"allowed_node_ids":["9","14"]}
            response=request(sock,{"action":"configure","csrf":response["csrf"],"config":{"gateway_proxy":gateway}})
            assert response["ok"] and response["config"]["gateway_proxy"]["proxy_cidrs"]==["192.168.50.0/24","10.20.0.0/16"]
            saved=response["config"]["gateway_proxy"]
            assert not response['config']['enabled']
            # Gateway-only mode must launch its worker with the router switch
            # off. This host has no vendor NVRAM, so discovery fails safely.
            wait_for_gateway_worker(sock)
            invalid=dict(gateway,proxy_cidrs=["172.16.0.0/8"])
            assert not request(sock,{"action":"configure","csrf":response["csrf"],"config":{"gateway_proxy":invalid}})["ok"]
            assert request(sock,{"action":"status"})["config"]["gateway_proxy"]==saved
            csrf = response["csrf"]
            assert not request(sock, {"action": "configure", "csrf": csrf, "config": {"port": 53}})["ok"]
            assert not request(sock, {"action": "measure", "csrf": csrf, "node": "2", "kind": "upload"})["ok"]
            second = subprocess.run([binary, "--config", str(config), "--socket", str(sock)], stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=5)
            assert second.returncode != 0, "duplicate service must not unlink active socket"
            assert request(sock, {"action": "status"})["ok"]
        finally:
            proc.send_signal(signal.SIGTERM)
            stdout, stderr = proc.communicate(timeout=10)
            assert proc.returncode == 0 and not sock.exists()
            assert secret.encode() not in stdout + stderr
        proc = start(binary, config, sock)
        try:
            response = wait_for_gateway_worker(sock)
            assert response["key_set"] and response["csrf"] != csrf
            assert response["config"]["node_id"] == "7"
            assert response["config"]["gateway_proxy"]==saved
            assert response['config']['tls_sni_enabled']
            assert response['config']['ip_blacklist']==['192.0.2.7','2001:db8::7']
            assert response['blacklist']['automatic']==[]
            assert response['config']['exit_overrides']=={'fixture-rule':'8'}
            state=response['status']
            reset=request(sock,{'action':'configure','csrf':response['csrf'],'config':{'exit_overrides':{}}})
            assert reset['ok'] and reset['config']['exit_overrides']=={} and reset['status']==state, 'exit reset must not restart worker'
            stamp=config.stat().st_mtime_ns
            assert request(sock,{'action':'configure','csrf':response['csrf'],'config':{'exit_overrides':{}}})['ok']
            assert config.stat().st_mtime_ns==stamp, 'same choices must not rewrite JFFS'

            assert not (root/'auth-replay.json').exists()
            assert not list(root.glob("*.log"))
        finally:
            proc.terminate()
            proc.communicate(timeout=10)
        print("PASS: native management API, CSRF, redaction, atomic config, restart, singleton, cleanup")


if __name__ == "__main__":
    main(sys.argv[1])

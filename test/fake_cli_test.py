"""中継プログラムの動作確認: Claude Code CLI と xyzzy の両方のふりをする。

使い方:  python test/fake_cli_test.py bin/xyzzy-claude-bridge.exe
"""
import base64, json, os, socket, subprocess, sys, tempfile, threading, queue, time

exe = sys.argv[1]
ws_dir = os.path.realpath(tempfile.mkdtemp(prefix="claude-ide-test-"))
target = os.path.join(ws_dir, "sample.txt")
with open(target, "w", encoding="utf-8", newline="\n") as f:
    f.write("一行目\n二行目\n三行目\n四行目\n五行目\n")

proc = subprocess.Popen([exe, "--workspace", ws_dir], stdin=subprocess.PIPE,
                        stdout=subprocess.PIPE, encoding="utf-8", bufsize=1)
out_q = queue.Queue()
threading.Thread(target=lambda: [out_q.put(l.rstrip("\n")) for l in proc.stdout], daemon=True).start()

def next_sexp(prefix, timeout=5):
    end = time.time() + timeout
    while time.time() < end:
        try:
            line = out_q.get(timeout=0.2)
        except queue.Empty:
            continue
        if line.startswith(";"):
            print("  log:", line[1:])
            continue
        if line.startswith(prefix):
            return line
        print("  (skip)", line)
    raise AssertionError("timeout waiting for " + prefix)

def to_xyzzy(obj):
    proc.stdin.write(json.dumps(obj, ensure_ascii=False) + "\n")
    proc.stdin.flush()

ok = 0
def check(cond, label):
    global ok
    if not cond:
        raise AssertionError(label)
    ok += 1
    print("OK:", label)

ready = next_sexp("(:ready")
port = int(ready.split()[1])
lock = os.path.join(os.path.expanduser("~"), ".claude", "ide", f"{port}.lock")
info = json.load(open(lock, encoding="utf-8"))
check(info["ideName"] == "xyzzy" and info["transport"] == "ws" and info["workspaceFolders"] == [ws_dir],
      "lock ファイルの内容")
token = info["authToken"]

def ws_connect(headers):
    s = socket.create_connection(("127.0.0.1", port))
    key = base64.b64encode(os.urandom(16)).decode()
    req = (f"GET / HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
           f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: mcp\r\n")
    for k, v in headers.items():
        req += f"{k}: {v}\r\n"
    s.sendall((req + "\r\n").encode())
    resp = b""
    while b"\r\n\r\n" not in resp:
        chunk = s.recv(4096)
        if not chunk:
            break
        resp += chunk
    return s, resp.split(b"\r\n")[0].decode()

_, status = ws_connect({})
check("401" in status, "トークンなしは 401")
_, status = ws_connect({"x-claude-code-ide-authorization": token, "Origin": "http://evil"})
check("403" in status, "Origin 付きは 403")
s, status = ws_connect({"x-claude-code-ide-authorization": token})
check("101" in status, "正しいトークンで 101")
next_sexp("(:connected")

def send(obj):
    data = json.dumps(obj).encode()
    mask = os.urandom(4)
    hdr = bytes([0x81])
    n = len(data)
    if n < 126: hdr += bytes([0x80 | n])
    elif n < 65536: hdr += bytes([0x80 | 126]) + n.to_bytes(2, "big")
    else: hdr += bytes([0x80 | 127]) + n.to_bytes(8, "big")
    s.sendall(hdr + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(data)))

buf = b""
def recv_exact(n):
    global buf
    while len(buf) < n:
        buf += s.recv(65536)
    d, buf = buf[:n], buf[n:]
    return d

def recv():
    h = recv_exact(2)
    n = h[1] & 0x7f
    if n == 126: n = int.from_bytes(recv_exact(2), "big")
    elif n == 127: n = int.from_bytes(recv_exact(8), "big")
    return json.loads(recv_exact(n))

send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-06-18"}})
r = recv()
check(r["id"] == 1 and r["result"]["protocolVersion"] == "2024-11-05", "initialize")
send({"jsonrpc": "2.0", "method": "notifications/initialized"})
send({"jsonrpc": "2.0", "method": "ide_connected", "params": {"pid": 1234}})
send({"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
r = recv()
names = [t["name"] for t in r["result"]["tools"]]
check("openDiff" in names and "openFile" in names, "tools/list: " + ",".join(names))

send({"jsonrpc": "2.0", "id": 3, "method": "tools/call",
      "params": {"name": "openFile", "arguments": {"filePath": target, "startLine": 3}}})
r = recv()
check(r["result"]["content"][0]["text"] == "FILE_OPENED", "openFile の応答")
line = next_sexp("(:open-file")
check(f'{target.replace(chr(92), chr(92)*2)}" 3 0)' in line, "xyzzy へ :open-file")

new = "一行目\n二行目 (変更)\n三行目\n四行目\n五行目\n\"引用\" と \\ を含む\n"
send({"jsonrpc": "2.0", "id": "diff-1", "method": "tools/call",
      "params": {"name": "openDiff", "arguments": {"old_file_path": target, "new_file_path": target,
                                                  "new_file_contents": new, "tab_name": "tab A"}}})
line = next_sexp("(:open-diff")
print("  ", line[:200])
check('-二行目\\n+二行目 (変更)' in line, "差分に変更行が含まれる")
check('\\"引用\\" と \\\\ を含む' in line, "S 式の文字列エスケープ")
diff_id = int(line.split()[1])
to_xyzzy({"op": "result", "id": diff_id, "content": ["FILE_SAVED", new + "ユーザー編集\n"]})
r = recv()
check(r["id"] == "diff-1" and r["result"]["content"][0]["text"] == "FILE_SAVED"
      and r["result"]["content"][1]["text"].endswith("ユーザー編集\n"), "openDiff 採用の応答")

send({"jsonrpc": "2.0", "id": 5, "method": "tools/call",
      "params": {"name": "openDiff", "arguments": {"old_file_path": target, "new_file_path": target,
                                                  "new_file_contents": "x\n", "tab_name": "tab B"}}})
next_sexp("(:open-diff")
send({"jsonrpc": "2.0", "id": 6, "method": "tools/call",
      "params": {"name": "close_tab", "arguments": {"tab_name": "tab B"}}})
got = {recv()["id"]: None for _ in range(2)}
check(set(got) == {5, 6}, "close_tab で保留中の差分は DIFF_REJECTED、close_tab は TAB_CLOSED")
next_sexp("(:close-tab")

to_xyzzy({"op": "selection", "filePath": target.replace("\\", "/"), "text": "二行目",
          "startLine": 1, "startChar": 0, "endLine": 1, "endChar": 3})
r = recv()
check(r["method"] == "selection_changed" and r["params"]["text"] == "二行目"
      and r["params"]["filePath"] == target and r["params"]["selection"]["end"]["character"] == 3,
      "selection_changed 通知")
to_xyzzy({"op": "at", "filePath": target, "lineStart": 1, "lineEnd": 2})
r = recv()
check(r["method"] == "at_mentioned" and r["params"]["lineEnd"] == 2, "at_mentioned 通知")

send({"jsonrpc": "2.0", "id": 7, "method": "tools/call",
      "params": {"name": "getCurrentSelection", "arguments": {}}})
r = recv()
check(json.loads(r["result"]["content"][0]["text"])["text"] == "二行目", "getCurrentSelection")

to_xyzzy({"op": "quit"})
proc.wait(timeout=5)
check(not os.path.exists(lock), "quit で lock ファイルが消える")
print(f"\n全 {ok} 項目 OK")

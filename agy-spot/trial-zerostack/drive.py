"""Drives zerostack over ACP, as our program would, and checks what comes back."""
import json, subprocess, sys, time

t0 = time.time()
p = subprocess.Popen(["zerostack", "--acp", "--accept-all"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
updates, n = [], 0
def call(method, params):
    global n; n += 1
    p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": n, "method": method, "params": params}) + "\n"); p.stdin.flush()
    for line in p.stdout:
        m = json.loads(line)
        if m.get("id") == n and "method" not in m:
            if "error" in m: sys.exit(f"{method}: {m['error']}")
            return m["result"]
        if m.get("method") == "session/request_permission":
            print("asked for", json.dumps(m["params"])[:300])
            o = next(o for o in m["params"]["options"] if o["kind"] == "allow_once")
            p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": {"outcome": {"outcome": "selected", "optionId": o["optionId"]}}}) + "\n"); p.stdin.flush()
        elif "params" in m: updates.append(m["params"].get("update", {}))
    sys.exit(f"{method}: zerostack ended")
print("initialize", json.dumps(call("initialize", {"protocolVersion": 1, "clientCapabilities": {}}))[:400])
s = call("session/new", {"cwd": "/workspace", "mcpServers": [{"type": "http", "name": "core", "url": "http://127.0.0.1:9001/mcp", "headers": []}]})
print(f"ready after {time.time() - t0:.2f} s")
rss = lambda: next(l.split()[1] for l in open(f"/proc/{p.pid}/status") if l.startswith("VmRSS"))
print("memory waiting, kB:", rss())
t1 = time.time()
r = call("session/prompt", {"sessionId": s["sessionId"], "prompt": [{"type": "text", "text": "Go."}]})
print(f"turn {time.time() - t1:.2f} s", r, "memory after, kB:", rss())
for u in updates: print("  ", json.dumps(u)[:260])
p.kill()
text = json.dumps(updates)
want = {"text": "FINISHED" in text, "shell ran": "42" in text, "core function answered": "CORE-ANSWER" in text, "file written": open("/workspace/note.txt").read() == "hello\n"}
print(want); sys.exit(0 if all(want.values()) else 1)

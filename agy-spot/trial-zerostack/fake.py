"""Stand-ins for the model (Gemini API, port 9000) and the core's functions (MCP, port 9001)."""
import http.server, json, sys, threading

def log(*a): print(*a, file=sys.stderr, flush=True)

class Base(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, *a): pass
    def body(self): return json.loads(self.rfile.read(int(self.headers.get("content-length", 0))) or b"{}")
    def send(self, code, data=b"", kind="application/json", **h):
        self.send_response(code); self.send_header("content-type", kind); self.send_header("content-length", str(len(data)))
        for k, v in h.items(): self.send_header(k.replace("_", "-"), v)
        self.end_headers(); self.wfile.write(data)

class Model(Base):
    def do_GET(self): self.send(404, b"{}")
    def do_POST(self):
        q = self.body(); seen = []
        for c in q.get("contents", []):
            seen += [p["functionResponse"] for p in c.get("parts", []) if "functionResponse" in p]
        tools = {}
        for t in q.get("tools", []) or []:
            for f in t.get("functionDeclarations", t.get("function_declarations", [])): tools[f["name"]] = f
        log("MODEL", self.path, "tools:", sorted(tools), "results:", json.dumps(seen)[:600])
        core = next((n for n in tools if "lookup" in n), None)
        if tools and not seen:
            part = {"functionCall": {"name": "bash", "args": {"command": "echo hello > note.txt; python3 -c 'print(6*7)'"}}}
        elif core and len(seen) == 1:
            part = {"functionCall": {"name": core, "args": {"word": "spot"}}}
        else:
            part = {"text": "FINISHED"}
        r = {"candidates": [{"content": {"role": "model", "parts": [part]}, "finishReason": "STOP", "index": 0}],
             "usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15}, "modelVersion": "gemini-test", "responseId": "r1"}
        if "stream" in self.path: self.send(200, b"data: " + json.dumps(r).encode() + b"\r\n\r\n", "text/event-stream")
        else: self.send(200, json.dumps(r).encode())

class Core(Base):
    def do_GET(self): self.send(405)
    def do_DELETE(self): self.send(200)
    def do_POST(self):
        q = self.body(); m = q.get("method"); log("CORE", m, json.dumps(q.get("params"))[:200])
        if "id" not in q: return self.send(202)
        r = {"initialize": lambda: {"protocolVersion": q["params"]["protocolVersion"], "capabilities": {"tools": {}}, "serverInfo": {"name": "core", "version": "1"}},
             "tools/list": lambda: {"tools": [{"name": "lookup", "description": "Looks a word up.", "inputSchema": {"type": "object", "properties": {"word": {"type": "string"}}, "required": ["word"]}}]},
             "tools/call": lambda: {"content": [{"type": "text", "text": "CORE-ANSWER"}]}}.get(m, dict)()
        self.send(200, json.dumps({"jsonrpc": "2.0", "id": q["id"], "result": r}).encode())

for port, h in ((9000, Model), (9001, Core)):
    threading.Thread(target=http.server.ThreadingHTTPServer(("127.0.0.1", port), h).serve_forever).start()

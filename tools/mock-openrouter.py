# Minimal OpenRouter stand-in for end-to-end tests of the daemon:
#   python3 tools/mock-openrouter.py 18777 /tmp/requests.log
# then point base_url at http://127.0.0.1:18777/api/v1 with api_key = "mock".
import json, sys, time, http.server, socketserver
log = open(sys.argv[2], 'a')
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    def log_message(self, *a): pass
    def do_GET(self):
        b = json.dumps({"data": {"label": "mock"}}).encode()
        self.send_response(200); self.send_header('Content-Type','application/json'); self.send_header('Content-Length', str(len(b))); self.end_headers(); self.wfile.write(b)
    def do_POST(self):
        n = int(self.headers['Content-Length']); req = json.loads(self.rfile.read(n))
        msgs = req['messages']
        last = msgs[-1]
        has_img = isinstance(last.get('content'), list) and any(p.get('type') == 'image_url' for p in last['content'])
        log.write(json.dumps({"t": time.time(), "model": req['model'], "reasoning": req.get('reasoning'), "max_tokens": req.get('max_tokens'), "n_msgs": len(msgs), "img": has_img, "sys_cache": msgs[0]['content'][0].get('cache_control')}) + "\n"); log.flush()
        self.send_response(200); self.send_header('Content-Type', 'text/event-stream'); self.send_header('Transfer-Encoding','chunked'); self.end_headers()
        def send(obj):
            d = ("data: " + json.dumps(obj) + "\n\n").encode()
            self.wfile.write(b"%x\r\n%s\r\n" % (len(d), d)); self.wfile.flush()
        if req.get('max_tokens') == 1:
            send({"choices": [{"delta": {"content": "ok"}, "finish_reason": "length"}]})
        elif len(msgs) <= 2:
            args = json.dumps({"actions": [{"op": "move", "x": 640, "y": 360}, {"op": "wait", "ms": 50}], "done": False})
            send({"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "c1", "type": "function", "function": {"name": "act", "arguments": ""}}]}}]})
            for i in range(0, len(args), 12):
                send({"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"arguments": args[i:i+12]}}]}}]}); time.sleep(0.01)
            send({"choices": [{"delta": {}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 9000, "completion_tokens": 30, "prompt_tokens_details": {"cached_tokens": 8600}}})
        else:
            args = json.dumps({"actions": [], "say": "All done.", "done": True})
            send({"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "c2", "type": "function", "function": {"name": "act", "arguments": args}}]}}]})
            send({"choices": [{"delta": {}, "finish_reason": "tool_calls"}]})
        self.wfile.write(b"data: [DONE]\n\n".join([b"", b""]) if False else b"")
        d = b"data: [DONE]\n\n"; self.wfile.write(b"%x\r\n%s\r\n0\r\n\r\n" % (len(d), d)); self.wfile.flush()
class TS(socketserver.ThreadingMixIn, http.server.HTTPServer): daemon_threads = True
TS(('127.0.0.1', int(sys.argv[1])), H).serve_forever()

"""The MCP client the demo drivers share."""

import json, os, signal, subprocess, sys

signal.alarm(180)  # hard backstop so a wedged demo never hangs the terminal

PLUMB = os.environ["PLUMB_BIN"]
WS = os.environ["DEMO_WS"]


class RPCError(Exception):
    """The server answered a request with a JSON-RPC error."""


class Agent:
    """One MCP session: a `plumb serve` subprocess driven over stdio
    (newline-delimited JSON-RPC 2.0, the MCP stdio transport)."""

    def __init__(self, name):
        self.name = name
        self.next_id = 0
        self.log = os.path.join(os.environ["DEMO_TMP"], f"agent-{name}.log")
        with open(self.log, "w") as log:
            self.proc = subprocess.Popen(
                [PLUMB, "serve"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                stderr=log, text=True, bufsize=1)
        self.request("initialize", {
            "protocolVersion": "2024-11-05",
            "capabilities": {"roots": {"listChanged": True}},
            "clientInfo": {"name": f"demo-agent-{name}", "version": "0.0.1"},
        })
        self.notify("notifications/initialized", {})

    def _write(self, msg):
        try:
            self.proc.stdin.write(json.dumps(msg) + "\n")
            self.proc.stdin.flush()
        except BrokenPipeError:
            self.lost()

    def lost(self):
        """The server closed the connection: show what it said, and give up."""
        try:
            ending = f"exit status {self.proc.wait(timeout=5)}"
        except subprocess.TimeoutExpired:
            ending = "still running"
        try:
            self.proc.stdin.close()  # now, or Python complains about it on exit
        except BrokenPipeError:
            pass
        with open(self.log) as log:
            said = "".join(log.readlines()[-20:]).strip()
        sys.exit(f"agent {self.name}: `plumb serve` closed the connection "
                 f"({ending}). Its error output:\n{indent(said or '(none)')}")

    def notify(self, method, params):
        self._write({"jsonrpc": "2.0", "method": method, "params": params})

    def request(self, method, params):
        """The result of one request; RPCError if the server answers with one."""
        self.next_id += 1
        rid = self.next_id
        self._write({"jsonrpc": "2.0", "id": rid, "method": method, "params": params})
        while True:
            line = self.proc.stdout.readline()
            if not line:
                self.lost()
            msg = json.loads(line)
            if "method" in msg and "id" in msg:  # server-initiated request
                result = {"roots": [{"uri": "file://" + WS, "name": "demo"}]} \
                    if msg["method"] == "roots/list" else {}
                self._write({"jsonrpc": "2.0", "id": msg["id"], "result": result})
                continue
            if "method" in msg:  # notification: ignore
                continue
            if msg.get("id") == rid:
                if "error" in msg:
                    raise RPCError(f"{method} failed: {msg['error']}")
                return msg["result"]

    def call(self, tool, args):
        """tools/call returning (text, is_error)."""
        result = self.request("tools/call", {"name": tool, "arguments": args})
        text = "".join(c.get("text", "") for c in result.get("content", []))
        return text, bool(result.get("isError"))

    def close(self):
        self.proc.stdin.close()
        self.proc.terminate()


def must(agent, tool, args):
    """The text of a call that has to succeed."""
    try:
        text, is_error = agent.call(tool, args)
    except RPCError as err:
        text, is_error = str(err), True
    if is_error:
        sys.exit(f"agent {agent.name}: {tool} unexpectedly failed:\n{text}")
    return text


def indent(text, prefix="   | "):
    return "\n".join(prefix + l for l in text.strip().splitlines())


def file_body(read_out):
    """A read_file result without its header and line-number gutter."""
    return "\n".join(l.split("\t", 1)[-1] for l in read_out.splitlines()
                     if not l.startswith("#") and l.strip())

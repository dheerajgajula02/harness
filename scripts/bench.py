#!/usr/bin/env python3
"""Resource benchmark: harness before (git HEAD) vs after (working tree), compared with jcode.

usage:
  scripts/bench.py "feature name"   build HEAD and the working tree, measure both, record the result
  scripts/bench.py --jcode          measure the jcode baseline (once; bench/jcode-baseline-<where>.json)
  options: --runs N                 real-model task runs per binary (default 3)
           --local                  measure on this machine instead of the sandbox

Measurements run on the sandbox selected by BENCH_HOST over SSH with
BENCH_SSH_KEY (default ~/.ssh/harness_sandbox), so model-written commands never run on this machine. Binaries are built
here and shipped; jcode must already be installed on the sandbox for --jcode.

Only the agent's own processes are measured (matched by executable path, including any
daemons it spawns); commands run by its tools are not counted.
"""
import json, os, pty, select, shutil, signal, statistics, subprocess, sys, tempfile, threading, time
from pathlib import Path
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BENCH = os.path.join(ROOT, "bench")
FIXTURE = os.path.join(BENCH, "fixture")
SANDBOX = os.environ.get("BENCH_HOST")
SSH_KEY = os.path.expanduser(os.environ.get("BENCH_SSH_KEY", "~/.ssh/harness_sandbox"))
REMOTE_DIR = "/root/bench"
RESULTS = os.path.join(BENCH, "results.jsonl")
REPORT = os.path.join(ROOT, "BENCHMARKS.md")
MODEL = os.environ.get("BENCH_MODEL", "gemini-3.1-flash-lite")
TASK = "Run python3 test_calc.py and fix the bugs in calc.py until it passes. Do not edit test_calc.py."
STRESS_STEPS = 60
TICK = os.sysconf("SC_CLK_TCK")


def creds():
    p = os.path.join(os.environ.get("XDG_DATA_HOME", os.path.expanduser("~/.local/share")), "harness/auth.json")
    a = json.load(open(p))
    prov = a["providers"][a["default"]]
    return prov["base_url"], prov["api_key"]


# ---------- process measurement ----------

def pids_with_exe(exe):
    out = set()
    for p in os.listdir("/proc"):
        if p.isdigit():
            try:
                if os.readlink(f"/proc/{p}/exe") == exe:
                    out.add(int(p))
            except OSError:
                pass
    return out


def pss_rss(pid):
    try:
        d = {}
        for line in open(f"/proc/{pid}/smaps_rollup"):
            parts = line.split()
            if len(parts) >= 2 and parts[1].isdigit():
                d[parts[0].rstrip(":")] = int(parts[1])
        return d.get("Pss", 0), d.get("Rss", 0)
    except OSError:
        return 0, 0


def parent_pid(pid):
    try:
        return int(open(f"/proc/{pid}/stat").read().rsplit(")", 1)[1].split()[1])
    except (OSError, IndexError, ValueError):
        return -1


def cpu_ticks(pid):
    try:
        f = open(f"/proc/{pid}/stat").read().rsplit(")", 1)[1].split()
        return int(f[11]) + int(f[12])
    except (OSError, IndexError):
        return 0


class Sampler:
    """Tracks every process running `exe` that did not exist before it was created."""

    def __init__(self, exe):
        self.exe, self.skip = exe, pids_with_exe(exe)
        self.peak_pss = self.peak_rss = 0
        self.cpu, self.pss_samples = {}, []

    def sample(self):
        pss = rss = 0
        seen = {pid: pss_rss(pid) for pid in pids_with_exe(self.exe) - self.skip}
        for pid, (a, b) in seen.items():
            # A child caught between fork and exec (e.g. starting a bash tool command) still shows
            # the parent's binary and shares its memory: identical figures. Don't count it twice.
            pp = parent_pid(pid)
            if pp in seen and seen[pp] == (a, b):
                continue
            pss += a; rss += b
            self.cpu[pid] = max(self.cpu.get(pid, 0), cpu_ticks(pid))
        self.peak_pss, self.peak_rss = max(self.peak_pss, pss), max(self.peak_rss, rss)
        self.pss_samples.append(pss)
        return pss

    def cpu_s(self):
        return sum(self.cpu.values()) / TICK

    def kill_new(self):
        for pid in pids_with_exe(self.exe) - self.skip:
            try:
                os.kill(pid, signal.SIGKILL)
            except OSError:
                pass


def mb(kb):
    return round(kb / 1024, 1)


# ---------- fake model server for the stress test ----------

class FakeModel(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        self.send_json({"object": "list", "data": [{"id": "fake", "object": "model"}]})

    def send_json(self, obj):
        b = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}") \
            if self.headers.get("Content-Length") else self.read_chunked()
        done = sum(1 for m in body.get("messages", []) if m.get("role") == "tool")
        self.server.max_steps = max(getattr(self.server, "max_steps", 0), done)
        call = bool(body.get("tools")) and done < STRESS_STEPS
        if call:
            delta = {"role": "assistant", "tool_calls": [{"index": 0, "id": f"call_{done}", "type": "function",
                     "function": {"name": "bash", "arguments": json.dumps({"command": "seq 1 100000"})}}]}
            finish = "tool_calls"
        else:
            delta, finish = {"role": "assistant", "content": "done"}, "stop"
        if not body.get("stream"):
            msg = {k: v for k, v in delta.items()}
            if call:
                for tc in msg["tool_calls"]:
                    tc.pop("index")
            self.send_json({"id": "x", "object": "chat.completion", "model": "fake",
                            "choices": [{"index": 0, "message": msg, "finish_reason": finish}],
                            "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for ch in ({"choices": [{"index": 0, "delta": delta, "finish_reason": None}]},
                   {"choices": [{"index": 0, "delta": {}, "finish_reason": finish}]},
                   {"choices": [], "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}}):
            ch.update({"id": "x", "object": "chat.completion.chunk", "model": "fake"})
            self.wfile.write(b"data: " + json.dumps(ch).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")

    def read_chunked(self):
        data = b""
        while True:
            size = int(self.rfile.readline().strip(), 16)
            if size == 0:
                self.rfile.readline()
                return json.loads(data or b"{}")
            data += self.rfile.read(size)
            self.rfile.readline()


def start_fake_server():
    srv = ThreadingHTTPServer(("127.0.0.1", 0), FakeModel)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv, f"http://localhost:{srv.server_address[1]}/v1"


# ---------- agents ----------

class Agent:
    """How to launch one agent binary for each test."""

    def __init__(self, name, exe, base_cmd, env_fn, task_args, idle_args, version_args):
        self.name, self.exe, self.base_cmd = name, exe, base_cmd
        self.env_fn, self.task_args, self.idle_args, self.version_args = env_fn, task_args, idle_args, version_args


def harness_agent(name, binary, data_dir):
    def env(base, key, model):
        e = dict(os.environ, HARNESS_BASE_URL=base, HARNESS_API_KEY=key, HARNESS_MODEL=model,
                 XDG_DATA_HOME=data_dir, XDG_CONFIG_HOME=os.path.join(data_dir, "config"), NO_COLOR="1")
        e.pop("HARNESS_PROVIDER", None)
        return e
    return Agent(name, os.path.realpath(binary), [binary], env,
                 lambda prompt: ["-p", prompt], [], ["-version"])


def jcode_agent():
    wrapper = shutil.which("jcode")
    exe = os.path.realpath(os.path.join(os.path.dirname(os.path.realpath(wrapper)), "jcode-linux-x86_64.bin"))
    if not os.path.exists(exe):
        exe = os.path.realpath(wrapper)

    def env(base, key, model):
        return dict(os.environ, JCODE_OPENAI_COMPAT_API_BASE=base, OPENAI_COMPAT_API_KEY=key,
                    JCODE_OPENAI_COMPAT_DEFAULT_MODEL=model)
    flags = lambda: ["-p", "openai-compatible", "-m", MODEL]
    return Agent("jcode", exe, [wrapper], env,
                 lambda prompt: flags() + ["run", prompt], flags(), ["version"])


# ---------- tests ----------

def run_until_exit(agent, args, env, cwd, timeout=300):
    s = Sampler(agent.exe)
    log = open(os.path.join(cwd, ".bench.log"), "w")
    t0 = time.time()
    p = subprocess.Popen(agent.base_cmd + args, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
                         stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
    while time.time() - t0 < timeout:
        s.sample()
        # WNOWAIT leaves the exited process as a zombie, so its final CPU time is still readable.
        if os.waitid(os.P_PID, p.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is not None:
            s.cpu[p.pid] = max(s.cpu.get(p.pid, 0), cpu_ticks(p.pid))
            break
        time.sleep(0.03)
    wall = time.time() - t0
    if p.poll() is None:
        os.killpg(p.pid, signal.SIGKILL)
        p.wait()
    s.kill_new()
    return s, wall, p.returncode


def test_task(agent, base, key, runs):
    peaks, walls, cpus, ok = [], [], [], 0
    for i in range(runs):
        work = tempfile.mkdtemp(prefix="bench-task-", dir="/tmp")
        shutil.copytree(FIXTURE, work, dirs_exist_ok=True)
        s, wall, _ = run_until_exit(agent, agent.task_args(TASK), agent.env_fn(base, key, MODEL), work)
        passed = subprocess.run(["python3", "test_calc.py"], cwd=work, capture_output=True).returncode == 0
        ok += passed
        peaks.append(s.peak_pss); walls.append(wall); cpus.append(s.cpu_s())
        print(f"    task run {i + 1}: peak {mb(s.peak_pss)} MB, {wall:.1f}s, cpu {s.cpu_s():.2f}s, "
              f"{'pass' if passed else 'FAIL'}", flush=True)
        shutil.rmtree(work, ignore_errors=True)
    return {"task_peak_pss_mb": mb(statistics.median(peaks)), "task_wall_s": round(statistics.median(walls), 1),
            "task_cpu_s": round(statistics.median(cpus), 2), "task_pass": f"{ok}/{runs}"}


def test_idle(agent, base, key):
    s = Sampler(agent.exe)
    work = tempfile.mkdtemp(prefix="bench-idle-", dir="/tmp")
    env = agent.env_fn(base, key, MODEL)
    env["TERM"] = "xterm-256color"
    pid, fd = pty.fork()
    if pid == 0:
        os.chdir(work)
        os.execvpe(agent.base_cmd[0], agent.base_cmd + agent.idle_args, env)

    def drain(sec):
        end = time.time() + sec
        while time.time() < end:
            if select.select([fd], [], [], 0.1)[0]:
                try:
                    os.read(fd, 65536)
                except OSError:
                    return
    drain(6)
    vals = []
    for _ in range(10):
        vals.append(s.sample())
        drain(0.2)
    try:
        os.killpg(pid, signal.SIGKILL)
    except OSError:
        pass
    s.kill_new()
    os.waitpid(pid, 0)
    shutil.rmtree(work, ignore_errors=True)
    return {"idle_pss_mb": mb(statistics.median(vals))}


def test_stress(agent, extra=(), key="stress"):
    srv, url = start_fake_server()
    work = tempfile.mkdtemp(prefix="bench-stress-", dir="/tmp")
    try:
        s, wall, code = run_until_exit(agent, list(extra) + agent.task_args("go"), agent.env_fn(url, "fake", "fake"),
                                       work, 180)
    finally:
        srv.shutdown()
        shutil.rmtree(work, ignore_errors=True)
    steps = getattr(srv, "max_steps", 0)
    if code != 0 or steps < STRESS_STEPS:
        return {f"{key}_peak_pss_mb": None, f"{key}_note": f"exit {code}, {steps}/{STRESS_STEPS} tool calls"}
    return {f"{key}_peak_pss_mb": mb(s.peak_pss), f"{key}_wall_s": round(wall, 1), f"{key}_cpu_s": round(s.cpu_s(), 2)}


CACHE_PROMPTS = ["Read calc.py and say in one sentence what it does. Don't change anything.",
                 "Now say in one sentence what test_calc.py checks. Don't change anything."]


def test_cache(agent, base, key):
    """Two turns of one session in two processes (as Bottie runs them): the share of turn 2's first
    request the provider served from its cache. Only for builds with the cache-stable feature."""
    try:
        v = json.loads(subprocess.run(agent.base_cmd + ["version", "--json"], capture_output=True, text=True).stdout)
    except (ValueError, OSError):
        return {"cache_hit_pct": None}
    if "cache-stable" not in v.get("features", []):
        return {"cache_hit_pct": None}
    work = tempfile.mkdtemp(prefix="bench-cache-", dir="/tmp")
    shutil.copytree(FIXTURE, work, dirs_exist_ok=True)
    env = agent.env_fn(base, key, MODEL)
    sid = f"bench-cache-{os.getpid()}-{int(time.time())}"
    turns = []
    try:
        for i, prompt in enumerate(CACHE_PROMPTS):
            args = ["--json", "--readonly", "--no-mcp", "--session-id" if i == 0 else "-s", sid, "-p", prompt]
            out = subprocess.run(agent.base_cmd + args, cwd=work, env=env, capture_output=True, text=True,
                                 timeout=180).stdout
            turns.append([json.loads(l) for l in out.splitlines() if l.startswith("{") and '"usage"' in l])
    except (subprocess.TimeoutExpired, ValueError):
        return {"cache_hit_pct": None}
    finally:
        shutil.rmtree(work, ignore_errors=True)
    if len(turns) < 2 or not turns[1]:
        return {"cache_hit_pct": None}
    pcts = [round(100 * sum(u["cached_tokens"] for u in t) / max(1, sum(u["prompt_tokens"] for u in t))) for t in turns]
    first = turns[1][0]
    return {"cache_hit_pct": round(100 * first["cached_tokens"] / max(1, first["prompt_tokens"])),
            "cache_turn_pcts": pcts}


def test_static(agent):
    times = []
    for _ in range(5):
        t0 = time.time()
        subprocess.run(agent.base_cmd + agent.version_args, capture_output=True)
        times.append(time.time() - t0)
    return {"binary_mb": round(os.path.getsize(agent.exe) / (1 << 20), 1),
            "startup_ms": round(statistics.median(times) * 1000)}


def go_loc(src):
    root = Path(src)
    files = [*root.glob("*.go"), *(root / "cmd").rglob("*.go"), *(root / "internal").rglob("*.go")]
    return sum(
        sum(bool(line.strip()) for line in path.read_text().splitlines())
        for path in files if not path.name.endswith("_test.go")
    )


def measure(agent, base, key, runs):
    print(f"  {agent.name}:", flush=True)
    r = {}
    r.update(test_static(agent))
    r.update(test_idle(agent, base, key)); print(f"    idle {r['idle_pss_mb']} MB", flush=True)
    r.update(test_stress(agent))
    print(f"    stress peak {r.get('stress_peak_pss_mb')} MB, cpu {r.get('stress_cpu_s')}s {r.get('stress_note', '')}",
          flush=True)
    if agent.name != "jcode":  # the same stress with --json event output (n/a for builds without it)
        r.update(test_stress(agent, ["--json"], "stress_json"))
        print(f"    stress --json peak {r.get('stress_json_peak_pss_mb')} MB, cpu {r.get('stress_json_cpu_s')}s "
              f"{r.get('stress_json_note', '')}", flush=True)
    r.update(test_task(agent, base, key, runs))
    if agent.name != "jcode":
        r.update(test_cache(agent, base, key))
        print(f"    cache hit, turn 2 in a new process: {r.get('cache_hit_pct')}% (per turn {r.get('cache_turn_pcts')})",
              flush=True)
    return r


# ---------- reporting ----------

ROWS = [("idle_pss_mb", "Idle memory (PSS, MB)"), ("task_peak_pss_mb", "Real task peak memory (MB)"),
        ("stress_peak_pss_mb", f"Stress peak memory, {STRESS_STEPS} big tool calls (MB)"),
        ("stress_json_peak_pss_mb", "Stress peak memory with --json (MB)"),
        ("task_wall_s", "Real task time (s)"), ("task_cpu_s", "Real task CPU (s)"),
        ("stress_cpu_s", "Stress CPU (s)"), ("task_pass", "Task passed"),
        ("cache_hit_pct", "Cache hit, turn 2 in a new process (%)"),
        ("startup_ms", "Startup (ms)"), ("binary_mb", "Binary size (MB)"), ("go_loc", "Lines of Go")]


def fmt(v):
    return "n/a" if v is None else str(v)


def delta(b, a):
    if isinstance(b, (int, float)) and isinstance(a, (int, float)):
        d = a - b
        return f"{d:+.1f}" if isinstance(d, float) else f"{d:+d}"
    return ""


def pct(a, j):
    if isinstance(a, (int, float)) and isinstance(j, (int, float)) and j:
        return f"{100 * a / j:.0f}%"
    return ""


def table(label, before, after, jc, machine):
    out = [f"## {label}", f"_{time.strftime('%Y-%m-%d %H:%M')} | model {MODEL} | {machine}_", "",
           "| Metric | jcode | Before | After | Change | After as % of jcode |", "|---|---|---|---|---|---|"]
    for k, name in ROWS:
        b, a, j = before.get(k), after.get(k), jc.get(k)
        out.append(f"| {name} | {fmt(j)} | {fmt(b)} | {fmt(a)} | {delta(b, a)} | {pct(a, j)} |")
    return "\n".join(out) + "\n"


def machine_info():
    mem = next(int(l.split()[1]) for l in open("/proc/meminfo") if l.startswith("MemTotal"))
    return f"{os.cpu_count()} CPU, {mem // 1024} MB RAM"


def worker():
    """Runs on the measuring machine: reads a job on stdin, prints progress, ends with BENCH_RESULT."""
    global MODEL
    job = json.load(sys.stdin)
    MODEL = job["model"]
    tmp = tempfile.mkdtemp(prefix="bench-", dir="/tmp")
    out = {"_machine": machine_info()}
    try:
        for a in job["agents"]:
            agent = jcode_agent() if a["kind"] == "jcode" else \
                harness_agent(a["name"], a["bin"], os.path.join(tmp, "data-" + a["name"]))
            out[a["name"]] = measure(agent, job["base"], job["key"], job["runs"])
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
    print("BENCH_RESULT " + json.dumps(out), flush=True)


def ssh(host):
    return ["ssh", "-i", SSH_KEY, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "ForwardX11=no", host]


def run_job(target, agents, runs):
    """Measure agents locally or on the sandbox. Harness binaries are shipped; jcode must be installed there."""
    base, key = creds()
    if target == "local":
        cmd = [sys.executable, os.path.abspath(__file__), "--worker"]
    else:
        stage = tempfile.mkdtemp(prefix="bench-stage-", dir="/tmp")
        try:
            os.makedirs(os.path.join(stage, "scripts"))
            os.makedirs(os.path.join(stage, "bin"))
            shutil.copy(os.path.abspath(__file__), os.path.join(stage, "scripts", "bench.py"))
            shutil.copytree(FIXTURE, os.path.join(stage, "bench", "fixture"))
            for a in agents:
                if a["kind"] == "harness":
                    shutil.copy(a["bin"], os.path.join(stage, "bin", a["name"]))
                    a["bin"] = f"{REMOTE_DIR}/bin/{a['name']}"
            tar = subprocess.Popen(["tar", "-C", stage, "-czf", "-", "."], stdout=subprocess.PIPE)
            subprocess.run(ssh(target) + [f"rm -rf {REMOTE_DIR} && mkdir -p {REMOTE_DIR} && tar -C {REMOTE_DIR} -xzf -"],
                           stdin=tar.stdout, check=True)
            tar.wait()
        finally:
            shutil.rmtree(stage, ignore_errors=True)
        cmd = ssh(target) + [f"PATH=$HOME/.local/bin:$PATH python3 {REMOTE_DIR}/scripts/bench.py --worker"]
    p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    # Credentials go over stdin so they never appear in a command line or on the sandbox's disk.
    p.stdin.write(json.dumps({"model": MODEL, "base": base, "key": key, "runs": runs, "agents": agents}))
    p.stdin.close()
    result = None
    for line in p.stdout:
        if line.startswith("BENCH_RESULT "):
            result = json.loads(line[len("BENCH_RESULT "):])
        else:
            print(line, end="", flush=True)
    p.wait()
    if result is None:
        sys.exit("benchmark failed")
    return result


def main():
    args = sys.argv[1:]
    if args == ["--worker"]:
        return worker()
    runs = 3
    if "--runs" in args:
        i = args.index("--runs"); runs = int(args[i + 1]); del args[i:i + 2]
    target = SANDBOX
    if "--local" in args:
        args.remove("--local"); target = "local"
    if not target:
        sys.exit("set BENCH_HOST to your SSH sandbox or pass --local")
    where = "local" if target == "local" else "sandbox"
    baseline = os.path.join(BENCH, f"jcode-baseline-{where}.json")

    if args == ["--jcode"]:
        print(f"measuring jcode baseline on {where}", flush=True)
        res = run_job(target, [{"kind": "jcode", "name": "jcode"}], runs)
        r = dict(res["jcode"], date=time.strftime("%Y-%m-%d %H:%M"), model=MODEL, machine=res["_machine"])
        json.dump(r, open(baseline, "w"), indent=2)
        print(json.dumps(r, indent=2))
        return
    if len(args) != 1:
        sys.exit(__doc__)
    label = args[0]
    if not os.path.exists(baseline):
        sys.exit(f"no jcode baseline for {where} yet; run: scripts/bench.py --jcode" + (" --local" if where == "local" else ""))
    jc = json.load(open(baseline))

    tmp = tempfile.mkdtemp(prefix="bench-", dir="/tmp")
    before_src = os.path.join(tmp, "before")
    try:
        subprocess.run(["git", "-C", ROOT, "worktree", "add", "--detach", before_src, "HEAD"], check=True,
                       capture_output=True)
        for src in (before_src, ROOT):
            subprocess.run([os.path.join(src, "build.sh")], cwd=src, check=True, capture_output=True)
        print(f"measuring before and after on {where}", flush=True)
        res = run_job(target, [{"kind": "harness", "name": "before", "bin": os.path.join(before_src, "harness")},
                               {"kind": "harness", "name": "after", "bin": os.path.join(ROOT, "harness")}], runs)
        results = {"before": res["before"], "after": res["after"]}
        results["before"]["go_loc"], results["after"]["go_loc"] = go_loc(before_src), go_loc(ROOT)
    finally:
        subprocess.run(["git", "-C", ROOT, "worktree", "remove", "--force", before_src], capture_output=True)
        shutil.rmtree(tmp, ignore_errors=True)

    commit = subprocess.run(["git", "-C", ROOT, "rev-parse", "--short", "HEAD"], capture_output=True,
                            text=True).stdout.strip()
    with open(RESULTS, "a") as f:
        f.write(json.dumps({"label": label, "date": time.strftime("%Y-%m-%d %H:%M"), "model": MODEL,
                            "machine": f"{where}: {res['_machine']}", "before_commit": commit, **results}) + "\n")
    t = table(label, results["before"], results["after"], jc, f"{where}: {res['_machine']}")
    if not os.path.exists(REPORT):
        open(REPORT, "w").write("# Benchmarks\n\nGenerated by `scripts/bench.py`. Newest first.\n"
                                "Before = last commit, After = working tree with the change.\n\n")
    head, _, rest = open(REPORT).read().partition("\n## ")
    open(REPORT, "w").write(head.rstrip("\n") + "\n\n" + t + ("\n## " + rest if rest else ""))
    print("\n" + t)


if __name__ == "__main__":
    main()

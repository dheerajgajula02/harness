#!/usr/bin/env python3
"""Tools + skills benchmark, harness vs jcode, with identical MCP servers and skills.

Runs ON the sandbox (python3, jcode, node at /opt/node, the filesystem MCP server at /opt/mcp):
  scripts/bench_tools.py <harness-binary> [--runs N]
Expects this repo's bench/ directory next to scripts/ (bench/tools, bench/fixture).

Footprint = the agent's own processes (matched by executable, including jcode's server) PLUS every
MCP server process (matched by command line). CPU from /proc/<pid>/task/*/schedstat (ns).
"""
import json, os, pty, select, shutil, signal, statistics, subprocess, sys, tempfile, time

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TOOLS = os.path.join(HERE, "bench", "tools")
FIXTURE = os.path.join(HERE, "bench", "fixture")
BT = "/root/bt-bench"
JCODE_HOME = "/root/.jcode"
NODE = "/opt/node/bin/node" if os.path.exists("/opt/node/bin/node") else shutil.which("node")
FS_SERVER = "/opt/mcp/node_modules/@modelcontextprotocol/server-filesystem/dist/index.js"
MCP_MARKERS = ("mcp_server.py", "server-filesystem")
TASK = "Fix calc.py so python3 test_calc.py passes (do not edit the test), then write release notes for the fix."
SERVERS = {"projectdb": {"command": "python3", "args": [os.path.join(TOOLS, "mcp_server.py")]},
           "filesystem": {"command": NODE, "args": [FS_SERVER, "/tmp"]}}


def skill_sources():
    out = [os.path.join(TOOLS, "skills", "release-notes")]
    extra = "/root/.jcode.user-copy/skills"  # the user's own jcode skills, for a realistic skill count
    if os.path.isdir(extra):
        out += [os.path.join(extra, d) for d in sorted(os.listdir(extra))]
    return out


def setup(harness):
    """Identical skills and MCP servers for both agents."""
    shutil.rmtree(BT, ignore_errors=True)
    for d in ("conf/harness/skills", "cache", "data/harness"):
        os.makedirs(os.path.join(BT, d))
    shutil.copy("/root/.local/share/harness/auth.json", f"{BT}/data/harness/auth.json")
    json.dump({"mcpServers": SERVERS}, open(f"{BT}/conf/harness/mcp.json", "w"), indent=2)
    os.makedirs(f"{JCODE_HOME}/skills", exist_ok=True)
    for src in skill_sources():
        shutil.copytree(src, f"{BT}/conf/harness/skills/{os.path.basename(src)}")
        shutil.rmtree(f"{JCODE_HOME}/skills/{os.path.basename(src)}", ignore_errors=True)
        shutil.copytree(src, f"{JCODE_HOME}/skills/{os.path.basename(src)}")
    json.dump({"mcpServers": SERVERS}, open(f"{JCODE_HOME}/mcp.json", "w"), indent=2)


def harness_env(cache=f"{BT}/cache"):
    return dict(os.environ, XDG_CONFIG_HOME=f"{BT}/conf", XDG_CACHE_HOME=cache, XDG_DATA_HOME=f"{BT}/data",
                NO_COLOR="1", TERM="xterm")


def jcode_env():
    return dict(os.environ, PATH="/root/.local/bin:" + os.environ["PATH"], TERM="xterm-256color")


# ---------- measurement ----------

def all_procs():
    out = {}
    for p in os.listdir("/proc"):
        if p.isdigit():
            try:
                out[int(p)] = (os.readlink(f"/proc/{p}/exe"), open(f"/proc/{p}/cmdline").read().replace("\0", " "))
            except OSError:
                pass
    return out


class Footprint:
    def __init__(self, exe):
        self.exe = exe
        self.skip = set(self.pids())
        self.peak_total = self.peak_agent = 0
        self.cpu = {}

    def pids(self):
        agent, mcp = [], []
        for pid, (exe, cmd) in all_procs().items():
            if exe == self.exe:
                agent.append(pid)
            elif any(m in cmd for m in MCP_MARKERS) and "bench_tools" not in cmd:
                mcp.append(pid)
        return agent + mcp if not hasattr(self, "skip") else \
            ([p for p in agent if p not in self.skip], [p for p in mcp if p not in self.skip])

    def sample(self):
        agent, mcp = self.pids()
        a = sum(pss(p) for p in agent)
        m = sum(pss(p) for p in mcp)
        for p in agent + mcp:
            self.cpu[p] = max(self.cpu.get(p, 0), cpu_ns(p))
        self.peak_total, self.peak_agent = max(self.peak_total, a + m), max(self.peak_agent, a)
        return a, m, len(mcp)

    def cpu_s(self):
        return sum(self.cpu.values()) / 1e9

    def kill_new(self):
        agent, mcp = self.pids()
        for p in agent + mcp:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass


def pss(pid):
    try:
        return next(int(l.split()[1]) for l in open(f"/proc/{pid}/smaps_rollup") if l.startswith("Pss:"))
    except (OSError, StopIteration):
        return 0


def cpu_ns(pid):
    try:
        return sum(int(open(f"/proc/{pid}/task/{t}/schedstat").read().split()[0]) for t in os.listdir(f"/proc/{pid}/task"))
    except OSError:
        return 0


def mb(kb):
    return round(kb / 1024, 1)


def check_result(work):
    tests = subprocess.run(["python3", "test_calc.py"], cwd=work, capture_output=True).returncode == 0
    try:
        notes = open(os.path.join(work, "RELEASE.md")).read()
    except OSError:
        notes = ""
    return tests and "RC-4417" in notes, notes.strip().splitlines()[:1] == ["RELEASE NOTES RC-4417"]


# ---------- scenarios ----------

def idle(name, argv, exe, env):
    fp = Footprint(exe)
    pid, fd = pty.fork()
    if pid == 0:
        os.chdir("/tmp")
        os.execvpe(argv[0], argv, env)
    drain(fd, 8)
    a, m, n = fp.sample()
    os.kill(pid, signal.SIGKILL); os.waitpid(pid, 0)
    fp.kill_new()
    return {"idle_agent_mb": mb(a), "idle_mcp_mb": mb(m), "idle_mcp_procs": n, "idle_total_mb": mb(a + m)}


def drain(fd, sec):
    end = time.time() + sec
    while time.time() < end:
        if select.select([fd], [], [], 0.05)[0]:
            try:
                os.read(fd, 1 << 20)
            except OSError:
                return


def task(name, argv_fn, exe, env, runs):
    rows = []
    for i in range(runs):
        work = tempfile.mkdtemp(prefix="bt-task-", dir="/tmp")
        shutil.copytree(FIXTURE, work, dirs_exist_ok=True)
        fp = Footprint(exe)
        # A file (not a pipe, so verbose output can't block) outside the work dir, where the agent's
        # model won't see or "clean up" it.
        log = tempfile.TemporaryFile("w+", dir="/root")
        t0 = time.time()
        p = subprocess.Popen(argv_fn(TASK), cwd=work, env=env, stdin=subprocess.DEVNULL, stdout=log,
                             stderr=subprocess.STDOUT, start_new_session=True)
        while time.time() - t0 < 300:
            fp.sample()
            if os.waitid(os.P_PID, p.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is not None:
                fp.cpu[p.pid] = max(fp.cpu.get(p.pid, 0), cpu_ns(p.pid))
                break
            time.sleep(0.03)
        wall = time.time() - t0
        if p.poll() is None:
            os.killpg(p.pid, signal.SIGKILL)
        p.wait()
        log.seek(0)
        out = log.read()
        time.sleep(1)
        left = fp.sample()[2]
        fp.kill_new()
        ok, fmt = check_result(work)
        rows.append((fp.peak_total, fp.peak_agent, wall, fp.cpu_s(), ok, fmt, left))
        print(f"    {name} task {i + 1}: peak {mb(fp.peak_total)} MB (agent {mb(fp.peak_agent)}), {wall:.1f}s, "
              f"cpu {fp.cpu_s():.2f}s, {'pass' if ok else 'FAIL'}, skill format {'yes' if fmt else 'no'}, "
              f"mcp procs left {left}", flush=True)
        if not ok:
            print("      output tail:", out[-300:].replace("\n", " | "))
        shutil.rmtree(work, ignore_errors=True)
    med = lambda k: statistics.median(r[k] for r in rows)
    return {"task_peak_total_mb": mb(med(0)), "task_peak_agent_mb": mb(med(1)), "task_wall_s": round(med(2), 1),
            "task_cpu_s": round(med(3), 2), "task_pass": f"{sum(r[4] for r in rows)}/{runs}",
            "skill_format": f"{sum(r[5] for r in rows)}/{runs}", "mcp_left_after_exit": max(r[6] for r in rows)}


def interactive(name, argv, exe, env, wait_after=70):
    """Run the task in the interactive UI, then measure what stays resident."""
    work = tempfile.mkdtemp(prefix="bt-ui-", dir="/tmp")
    shutil.copytree(FIXTURE, work, dirs_exist_ok=True)
    fp = Footprint(exe)
    pid, fd = pty.fork()
    if pid == 0:
        os.chdir(work)
        os.execvpe(argv[0], argv, env)
    drain(fd, 8)
    for ch in TASK:
        os.write(fd, ch.encode())
    drain(fd, 0.5)
    os.write(fd, b"\r")
    t0 = time.time()
    while time.time() - t0 < 240:
        fp.sample()
        drain(fd, 1)
        if check_result(work)[0]:
            break
    drain(fd, 5)
    done = time.time() - t0
    a1, m1, n1 = fp.sample()
    end = time.time() + wait_after
    while time.time() < end:
        drain(fd, 2)
    a2, m2, n2 = fp.sample()
    os.kill(pid, signal.SIGKILL); os.waitpid(pid, 0)
    fp.kill_new()
    ok = check_result(work)[0]
    shutil.rmtree(work, ignore_errors=True)
    return {"ui_task_s": round(done, 1), "ui_pass": ok,
            "ui_after_task_total_mb": mb(a1 + m1), "ui_after_task_mcp_procs": n1,
            f"ui_after_{wait_after}s_total_mb": mb(a2 + m2), f"ui_after_{wait_after}s_mcp_procs": n2,
            f"ui_after_{wait_after}s_mcp_mb": mb(m2)}


def discovery(harness):
    """Harness startup with an empty tool cache (discovers both servers) vs a warm cache."""
    out = {}
    for label, cache in (("cold", tempfile.mkdtemp(dir="/tmp")), ("warm", f"{BT}/cache")):
        fp = Footprint(os.path.realpath(harness))
        t0 = time.time()
        p = subprocess.Popen([harness, "mcp", "list"], env=harness_env(cache),
                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        while p.poll() is None:
            fp.sample()
            time.sleep(0.01)
        out[f"startup_{label}_ms"] = round((time.time() - t0) * 1000)
        out[f"startup_{label}_peak_total_mb"] = mb(fp.peak_total)
    return out


def survive(sig, frame):
    print(f"!! benchmark received signal {sig}; ignoring it (something tried to stop the benchmark)", flush=True)


def main():
    for sig in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
        signal.signal(sig, survive)
    args = sys.argv[1:]
    runs = 3
    if "--runs" in args:
        i = args.index("--runs"); runs = int(args[i + 1]); del args[i:i + 2]
    harness = os.path.realpath(args[0])
    jbin = os.path.realpath(os.path.join(os.path.dirname(os.path.realpath(shutil.which("jcode", path=jcode_env()["PATH"]))),
                                         "jcode-linux-x86_64.bin"))
    setup(harness)
    subprocess.run([harness, "mcp", "list"], env=harness_env(), capture_output=True)  # warm the tool cache
    results = {"harness": {}, "jcode": {}}
    print("discovery (harness only)", flush=True)
    results["harness"].update(discovery(harness))
    print("idle with tools configured", flush=True)
    results["harness"].update(idle("harness", [harness], harness, harness_env()))
    results["jcode"].update(idle("jcode", ["jcode"], jbin, jcode_env()))
    print("real task using a skill and an MCP tool", flush=True)
    results["harness"].update(task("harness", lambda t: [harness, "-p", t], harness, harness_env(), runs))
    results["jcode"].update(task("jcode", lambda t: ["jcode", "run", t], jbin, jcode_env(), runs))
    print("interactive: resident cost after a task that used MCP", flush=True)
    results["harness"].update(interactive("harness", [harness], harness, harness_env()))
    results["jcode"].update(interactive("jcode", ["jcode"], jbin, jcode_env()))
    print("BENCH_TOOLS_RESULT " + json.dumps(results), flush=True)


if __name__ == "__main__":
    main()

"""Run a TUI program in a pseudo-terminal and report total PSS of its process tree over time.

usage: measure_pty.py [--match REGEX] [--times 5,15,30] cmd [args...]
--match also counts processes whose command line matches REGEX (for daemons that detach,
e.g. jcode's background server). Prints a final line: RESULT pss_mb=<n> rss_mb=<n>
"""
import os, pty, re, select, signal, sys, time

args = sys.argv[1:]
match, times = None, [5, 15, 30]
while args and args[0].startswith("--"):
    if args[0] == "--match":
        match = re.compile(args[1]); args = args[2:]
    elif args[0] == "--times":
        times = [int(x) for x in args[1].split(",")]; args = args[2:]
    else:
        sys.exit(f"unknown flag {args[0]}")
if not args:
    sys.exit(__doc__)

child, fd = pty.fork()
if child == 0:
    os.environ["TERM"] = "xterm-256color"
    os.execvp(args[0], args)


def procs():
    """Return {pid: (ppid, cmdline)} for all processes."""
    out = {}
    for p in os.listdir("/proc"):
        if not p.isdigit():
            continue
        try:
            stat = open(f"/proc/{p}/stat").read()
            ppid = int(stat.rsplit(")", 1)[1].split()[1])
            cmd = open(f"/proc/{p}/cmdline").read().replace("\0", " ").strip()
            out[int(p)] = (ppid, cmd)
        except Exception:
            pass
    return out


def targets():
    ps = procs()
    tree, changed = {child}, True
    while changed:
        changed = False
        for pid, (ppid, _) in ps.items():
            if ppid in tree and pid not in tree:
                tree.add(pid); changed = True
    if match:
        tree |= {pid for pid, (_, cmd) in ps.items() if match.search(cmd) and pid != os.getpid()}
    return {pid: ps[pid][1] for pid in tree if pid in ps}


def drain(sec):
    end = time.time() + sec
    while time.time() < end:
        r, _, _ = select.select([fd], [], [], 0.2)
        if r:
            try:
                os.read(fd, 65536)
            except OSError:
                return


elapsed, pss_t, rss_t = 0, 0, 0
for t in times:
    drain(t - elapsed); elapsed = t
    pss_t = rss_t = 0
    rows = []
    for pid, cmd in targets().items():
        try:
            d = {l.split(":")[0]: int(l.split()[1]) for l in open(f"/proc/{pid}/smaps_rollup") if l.split()[1].isdigit()}
        except Exception:
            continue
        pss_t += d.get("Pss", 0); rss_t += d.get("Rss", 0)
        rows.append(f"    pid={pid} pss={d.get('Pss', 0)/1024:.1f}MB rss={d.get('Rss', 0)/1024:.1f}MB {cmd[:70]}")
    print(f"t={t}s TOTAL PSS={pss_t/1024:.1f}MB RSS={rss_t/1024:.1f}MB")
    print("\n".join(rows))

for pid in targets():
    try:
        os.kill(pid, signal.SIGTERM)
    except Exception:
        pass
print(f"RESULT pss_mb={pss_t/1024:.1f} rss_mb={rss_t/1024:.1f}")

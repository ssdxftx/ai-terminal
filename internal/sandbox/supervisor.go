package sandbox

// pythonSupervisorHardening separates the supervisor (which remains able to
// signal its children) from the untrusted command tree (which cannot signal
// the supervisor even though both run in the same container namespace).
const pythonSupervisorHardening = `
libc = ctypes.CDLL(None, use_errno=True)
class _CapHeader(ctypes.Structure):
    _fields_ = [("version", ctypes.c_uint32), ("pid", ctypes.c_int)]
class _CapData(ctypes.Structure):
    _fields_ = [("effective", ctypes.c_uint32), ("permitted", ctypes.c_uint32), ("inheritable", ctypes.c_uint32)]
def _cap_get():
    h = _CapHeader(0x20080522, 0)
    d = (_CapData * 2)()
    if libc.capget(ctypes.byref(h), d) != 0:
        return None
    return [[int(d[0].effective), int(d[0].permitted), int(d[0].inheritable)],
            [int(d[1].effective), int(d[1].permitted), int(d[1].inheritable)]]
def _cap_set(caps):
    h = _CapHeader(0x20080522, 0)
    d = (_CapData * 2)()
    for i in range(2):
        d[i].effective, d[i].permitted, d[i].inheritable = [int(x) & 0xffffffff for x in caps[i]]
    return libc.capset(ctypes.byref(h), d) == 0
_CAP_KILL = 5
_CAP_SETUID = 7
_hardening_required = os.environ.get('AT_SUPERVISOR_REQUIRE_HARDENING') == '1'
def _hardening_prepare():
    if os.geteuid() != 0:
        return False
    caps = _cap_get()
    if caps is None:
        return False
    if not (caps[0][1] & (1 << _CAP_KILL)) or not (caps[0][1] & (1 << _CAP_SETUID)):
        return False
    if libc.prctl(8, 1, 0, 0, 0) != 0:
        return False
    try:
        os.setuid(65534)
    except Exception:
        return False
    eff = (1 << _CAP_KILL) | (1 << _CAP_SETUID)
    want = [[eff, caps[0][1], caps[0][2]], [0, caps[1][1], caps[1][2]]]
    return _cap_set(want)
def _require_hardening(hardened):
    if _hardening_required and not hardened:
        try:
            sys.stderr.write('sandbox supervisor hardening unavailable\n')
            sys.stderr.flush()
        except Exception:
            pass
        os._exit(111)
def _make_preexec(restore_root):
    def _preexec():
        if restore_root:
            try:
                os.setuid(0)
            except Exception:
                _require_hardening(False)
                return
        if os.geteuid() == 0:
            try:
                libc.prctl(38, 1, 0, 0, 0)
            except Exception:
                pass
        caps = _cap_get()
        if caps is None:
            _require_hardening(False)
            return
        mask0 = ~((1 << _CAP_KILL) | (1 << _CAP_SETUID)) & 0xffffffff
        caps[0][0] &= mask0
        caps[0][1] &= mask0
        caps[0][2] = 0
        caps[1][2] = 0
        caps[0][0] = caps[0][1]
        caps[1][0] = caps[1][1]
        if not _cap_set(caps):
            _require_hardening(False)
    return _preexec
`

// supervisorLoopScript is a long-lived child subreaper for jobs and persistent
// session shells. It waits for its child shell and kills the complete process
// tree when the child exits or when the supervisor receives SIGTERM/SIGINT.
// Descendants that clear their environment and call setsid are reparented to
// this process because it is marked as a child subreaper.
const supervisorLoopScript = `import ctypes, os, signal, subprocess, sys, time
` + pythonSupervisorHardening + `
try:
    libc.prctl(36, 1, 0, 0, 0)
except Exception:
    pass
stop = False
def on_signal(signum, frame):
    global stop
    stop = True
for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
    try:
        signal.signal(sig, on_signal)
    except Exception:
        pass
def descendants(root):
    ppid = {}
    try:
        names = os.listdir('/proc')
    except Exception:
        return []
    for name in names:
        if not name.isdigit():
            continue
        pid = int(name)
        try:
            with open('/proc/%d/stat' % pid, 'rb') as f:
                data = f.read()
        except Exception:
            continue
        r = data.rfind(b')')
        if r < 0:
            continue
        fields = data[r+2:].split()
        if len(fields) < 2 or fields[0] == b'Z':
            continue
        try:
            ppid[pid] = int(fields[1])
        except Exception:
            continue
    roots = {root}
    out = []
    changed = True
    while changed:
        changed = False
        for pid, parent in list(ppid.items()):
            if pid in roots:
                continue
            if parent in roots:
                roots.add(pid)
                out.append(pid)
                changed = True
    return out
def kill_tree(root):
    for pid in descendants(root):
        try:
            os.kill(pid, signal.SIGTERM)
        except Exception:
            pass
    deadline = time.time() + 0.5
    while time.time() < deadline:
        if not descendants(root):
            return
        time.sleep(0.02)
    for pid in descendants(root):
        try:
            os.kill(pid, signal.SIGKILL)
        except Exception:
            pass
cmd = sys.argv[1]
hardened = _hardening_prepare()
if _hardening_required and not hardened:
    sys.stderr.write('sandbox supervisor hardening unavailable\n')
    sys.exit(111)
p = subprocess.Popen(['sh', '-c', cmd], start_new_session=True, preexec_fn=_make_preexec(hardened))
code = 0
while True:
    if stop:
        kill_tree(os.getpid())
        try:
            p.kill()
        except Exception:
            pass
        try:
            p.wait(timeout=1)
        except Exception:
            pass
        code = 143
        break
    try:
        rc = p.wait(timeout=0.1)
        code = rc if rc >= 0 else 128 - rc
        break
    except subprocess.TimeoutExpired:
        continue
kill_tree(os.getpid())
sys.exit(code)`

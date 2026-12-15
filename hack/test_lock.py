"""Verify the crawler lock refuses a concurrent second writer."""
import os
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import build_edges as be  # noqa: E402

CHILD = (
    "import sys; sys.path.insert(0, %r)\n"
    "import build_edges as be\n"
    "try:\n"
    "    be.acquire_lock()\n"
    "    print('BUG: second crawler acquired the lock')\n"
    "except SystemExit as e:\n"
    "    print('refused: %%s' %% e)\n" % os.path.dirname(os.path.abspath(__file__))
)

be.acquire_lock()
print("lock held by pid", os.getpid())

r = subprocess.run([sys.executable, "-c", CHILD], capture_output=True, text=True)
out = (r.stdout + r.stderr).strip()
print(out.splitlines()[-1] if out else "(no output)")

be.release_lock()
print("lock file exists after release:", os.path.exists(be.LOCK))

# stale lock (pid that does not exist) must be taken over, not block forever
with open(be.LOCK, "w") as f:
    f.write("999999")
be.acquire_lock()
print("stale lock taken over by live pid: True")
be.release_lock()
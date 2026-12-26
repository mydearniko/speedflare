import json, subprocess, sys, unittest
from pathlib import Path

SCRIPT = str(Path(__file__).resolve().with_name("labstats.py"))
PAIRS = [(n, u) for n in ("single-0.1", "single-1", "single-10", "single-50", "multi3-5", "multi3-25")
         for u in (True, False)] + [("hold-2", True), ("hold-17", False), ("hold-100", False)]
ERRS = [-1.0, -1.0, 1.0, 1.0, -2.0, -2.0, 2.0, 2.0, -5.0, -5.0, 5.0, 5.0, 1.0, -1.0, 3.0]  # med 2%, P95 5%
BAD_Q = ("invalid", "interrupted", "error", "partial", "insufficient", "fallback", "no-window", "failed")

def rows():
    out = []
    for i, ((name, up), ep) in enumerate(zip(PAIRS, ERRS)):
        dur = round(1.0 + 0.037 * i, 3)
        rb = int(round((10.0 + i) * 1e6 * dur / 8))
        ref = rb * 8 / (dur * 1e6)
        out.append({"name": name, "up": up, "mbps": ref * (1 + ep / 100), "reference": ref, "received_bytes": rb,
                    "used_mb": rb / 1e6, "duration_s": dur, "wall_s": dur + 0.37, "quality": "ok", "error": ""})
    return out

def run_gate(rs):
    log = "".join(f"LAB {json.dumps(r)}\n" for r in rs)
    return subprocess.run([sys.executable, SCRIPT, "--check"], input=log, text=True, capture_output=True)

class GateTest(unittest.TestCase):
    def test_worst_case_and_unstable_pass(self):
        rs = rows(); rs[0]["quality"] = "unstable"
        for k in ("reference", "mbps"): rs[1][k] *= 1 + 5e-9  # within 1e-8 reference tolerance
        p = run_gate(rs)
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertIn("GATE PASS", p.stdout)
        self.assertIn("quality 'unstable' != 'ok': 1 row(s) counted as warning", p.stderr)
        agg = next(l for l in p.stdout.splitlines() if l.startswith("aggregate ")).split()
        self.assertEqual(agg[1:5], ["15", "15", "1", "0"])
        rs[10]["mbps"] = rs[10]["reference"] * 1.051  # P95 APE 5.1% > 5% fails
        self.assertEqual(run_gate(rs).returncode, 1)

    def test_forged_rows_fail_but_stay_reported(self):
        muts = [
            lambda r: r.update(mbps=-abs(r["mbps"]), reference=-abs(r["reference"])),
            lambda r: r.update(wall_s=0.0), lambda r: r.update(wall_s=-0.5), lambda r: r.pop("wall_s"),
            lambda r: r.update(duration_s=0.0), lambda r: r.update(duration_s=-1.0), lambda r: r.pop("duration_s"),
            lambda r: r.update(received_bytes=0), lambda r: r.update(received_bytes=-1),
            lambda r: r.update(received_bytes=10.5), lambda r: r.update(received_bytes=True),
            lambda r: r.update(received_bytes="99"), lambda r: r.pop("received_bytes"),
            lambda r: r.pop("quality"), lambda r: r.update(quality=None), lambda r: r.update(quality=""),
            lambda r: r.update(quality=7), lambda r: r.update(error="explicit failure"),
            lambda r: (r.update(reference=r["reference"] * 1.001), r.update(mbps=r["mbps"] * 1.001)),
        ] + [lambda r, q=q: r.update(quality=q) for q in BAD_Q]
        for i, m in enumerate(muts):
            rs = rows(); m(rs[0]); p = run_gate(rs)
            self.assertEqual(p.returncode, 1, f"case {i}: {p.stdout}")
            self.assertTrue("GATE FAIL" in p.stdout and "Rows=15 " in p.stdout, f"case {i}: {p.stdout}")

if __name__ == "__main__":
    unittest.main()

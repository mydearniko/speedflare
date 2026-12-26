#!/usr/bin/env python3
"""Summarize 'LAB {json}' lines from speedflare `go test -v` logs (stdlib, Python 3.9+).
Usage: labstats.py [--check] [--per-case] [LOG ...] ('-' or omitted reads stdin).
Exit: 0 ok/gate pass, 1 gate fail (--check), 2 input error."""
import argparse, contextlib, json, math, re, statistics, sys
from collections import Counter

STABLE_NAMES = ("single-0.1", "single-1", "single-10", "single-50", "multi3-5", "multi3-25")
PAIRS = tuple((n, u) for n in STABLE_NAMES for u in (True, False)) + (("hold-2", True), ("hold-17", False), ("hold-100", False))
PAIR_SET = frozenset(PAIRS)
BAD_QUALITY = frozenset(("invalid", "interrupted", "error", "partial", "insufficient",
                         "fallback", "no-window", "failed"))
LAB_RE = re.compile(r"(?:^|[\s:])LAB[ \t]+(?=\{)")
HEADERS = ["group", "rows", "succ", "warn", "fail", "nod", "ref", "client", "errMb", "|errMb|",
           "s%mean", "s%med", "var(s%)", "APEmed", "APEp95", "APEp99", "APEmax", "wall_s", "MB"]


def num(v):
    if isinstance(v, bool) or not isinstance(v, (int, float)): return None
    try: f = float(v)
    except OverflowError: return None
    return f if math.isfinite(f) else None
def avg(xs): return math.fsum(xs) / len(xs) if xs else None
def fnum(v, d=3):
    if v is None or not math.isfinite(v): return "n/a"
    return f"{0.0 if abs(v) < 0.5 * 10 ** -d else v:.{d}f}"
def record(obj):
    name, up, e, q = obj.get("name"), obj.get("up"), obj.get("error", ""), obj.get("quality")
    nk = name if isinstance(name, str) and name else None
    uk = up if isinstance(up, bool) else None
    mb, ref = num(obj.get("mbps")), num(obj.get("reference"))
    err = "" if e is None else (e if isinstance(e, str) else str(e))
    u = num(obj.get("used_mb"))
    used = u if u is not None else (num(obj.get("received_bytes")) or 0.0) / 1e6
    bad = nk is None or uk is None or mb is None or ref is None
    return {"disp": nk or ("<empty>" if name == "" else repr(name)), "nkey": nk, "ukey": uk, "mb": mb, "ref": ref,
            "hold": bool(nk and nk.startswith("hold-")), "succ": not bad and err == "", "warn": q != "ok",
            "err": err, "bad": bad, "wall": num(obj.get("wall_s")) or 0.0, "used": used,
            "q": q if isinstance(q, str) else repr(q), "qual": q,
            "dur": num(obj.get("duration_s")), "rb": obj.get("received_bytes")}
def summarize(rows):
    vn = [(r["mb"], r["ref"]) for r in rows if r["mb"] is not None and r["ref"] is not None]
    se = [m - f for m, f in vn]
    sp = [100.0 * (m - f) / abs(f) for m, f in vn if f != 0.0]; sa = sorted(abs(x) for x in sp)
    n, succ = len(sa), sum(1 for r in rows if r["succ"])
    return [len(rows), succ, sum(1 for r in rows if r["warn"]), len(rows) - succ,
            sum(1 for _, f in vn if f == 0.0), avg([f for _, f in vn]), avg([m for m, _ in vn]),
            avg(se), avg([abs(e) for e in se]), avg(sp), statistics.median(sp) if sp else None,
            statistics.pvariance(sp) if sp else None, statistics.median(sa) if n else None,
            sa[(95 * n + 99) // 100 - 1] if n else None, sa[(99 * n + 99) // 100 - 1] if n else None,
            sa[-1] if n else None, math.fsum(r["wall"] for r in rows), math.fsum(r["used"] for r in rows)]
def fmt_row(label, v):
    return [label] + [str(x) for x in v[:5]] + [fnum(x, 4) for x in v[5:9]] + [fnum(x, 3) for x in v[9:16]] + [fnum(v[16], 2), fnum(v[17], 3)]
def table(rows):
    allr = [HEADERS] + rows
    w = [max(len(r[i]) for r in allr) for i in range(len(HEADERS))]
    out = ["  ".join(c.ljust(w[i]) if i == 0 else c.rjust(w[i]) for i, c in enumerate(r)).rstrip() for r in allr]
    out.insert(1, "  ".join("-" * x for x in w))
    return "\n".join(out)
def read_logs(paths):
    recs, mal = [], []
    for p in (paths or ["-"]):
        src, cm = ("<stdin>", contextlib.nullcontext(sys.stdin)) if p == "-" else (p, open(p, "rb"))
        with cm as f:
            for ln, raw in enumerate(f, 1):
                line = raw.decode("utf-8", "replace") if isinstance(raw, (bytes, bytearray)) else raw
                m = LAB_RE.search(line)
                if not m: continue
                try: obj = json.loads(line[m.end():].strip())
                except ValueError: obj = None
                if isinstance(obj, dict): recs.append(record(obj))
                else: mal.append(f"{src}:{ln}")
    return recs, mal
def build_groups(recs):
    nh = [r for r in recs if not r["hold"]]
    hd = [r for r in recs if r["hold"]]
    nh_name = "stable" if nh and all(r["nkey"] in STABLE_NAMES and r["ukey"] is not None for r in nh) else "non-hold"
    out = [("aggregate", recs), ("up", [r for r in recs if r["ukey"] is True]),
           ("down", [r for r in recs if r["ukey"] is False])]
    for name, sub in ((nh_name, nh), ("hold", hd)):
        for suf, u in (("", None), ("/up", True), ("/down", False)):
            out.append((name + suf, [r for r in sub if u is None or r["ukey"] is u]))
    return out  # indices: 4,5 = non-hold up/down; 7,8 = hold up/down
def check_gate(recs, mal, summaries):
    bad = ([f"{len(mal)} malformed LAB JSON line(s)"] if mal else []) + (["no LAB rows"] if not recs else [])
    keys = [(r["nkey"], r["ukey"]) for r in recs]
    cnt = {p: keys.count(p) for p in PAIRS}
    miss = [f"{n}/{'up' if u else 'down'}" for (n, u), c in cnt.items() if c == 0]
    extra = sum(k not in PAIR_SET for k in keys)
    if miss:
        bad.append(f"missing {len(miss)}/15 default pairs: {', '.join(miss)}")
    if len(set(cnt.values())) != 1 or not cnt[PAIRS[0]]:
        bad.append("missing/unbalanced repeats across 15 pairs")
    if extra:
        bad.append(f"{extra} unexpected row(s) outside exact 15 default pairs")

    def pos(v):
        return not isinstance(v, bool) and isinstance(v, (int, float)) and math.isfinite(v) and v > 0

    def integral_pos(v):
        if isinstance(v, bool) or not isinstance(v, (int, float)):
            return False
        return v > 0 and (isinstance(v, int) or (math.isfinite(v) and v.is_integer()))

    def ref_consistent(r):
        ref, dur, rb = r.get("ref"), r.get("dur"), r.get("rb")
        if not (pos(ref) and pos(dur) and integral_pos(rb)):
            return True  # already reported by the positive/integral checks above
        try:
            expected = rb * 8 / (dur * 1e6)
        except OverflowError:
            return False
        return math.isclose(ref, expected, rel_tol=1e-8, abs_tol=1e-8)

    preds = (("failed (error)", lambda r: r["err"] != ""), ("invalid/undefined", lambda r: r["bad"]),
             ("zero-speed", lambda r: r["mb"] == 0.0), ("zero-reference", lambda r: r["ref"] == 0.0),
             ("negative mbps", lambda r: r["mb"] is not None and r["mb"] < 0),
             ("negative reference", lambda r: r["ref"] is not None and r["ref"] < 0),
             ("non-positive/invalid wall_s", lambda r: not pos(r.get("wall"))),
             ("non-positive/invalid duration_s", lambda r: not pos(r.get("dur"))),
             ("invalid received_bytes (need integral >0)", lambda r: not integral_pos(r.get("rb"))),
             ("inconsistent reference (ref != received_bytes*8/duration_s/1e6)", lambda r: not ref_consistent(r)),
             ("missing/non-string/empty quality", lambda r: not (isinstance(r.get("qual"), str) and r.get("qual"))),
             ("rejected quality status", lambda r: isinstance(r.get("qual"), str) and r["qual"] in BAD_QUALITY))
    bad += [f"{c} {lbl} row(s)" for lbl, pr in preds for c in [sum(pr(r) for r in recs)] if c]
    for i, title in ((4, "non-hold up"), (5, "non-hold down"), (7, "hold up"), (8, "hold down")):
        med, p95 = summaries[i][12], summaries[i][13]
        if med is None or p95 is None:
            bad.append(f"{title}: undefined APE (no % samples)")
        if med is not None and med > 2.0 + 1e-9:
            bad.append(f"{title} median APE {med:.3f}% > 2%")
        if p95 is not None and p95 > 5.0 + 1e-9:
            bad.append(f"{title} P95 APE {p95:.3f}% > 5%")
    return bad
def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("logs", nargs="*", help="log files ('-' or omitted reads stdin)")
    ap.add_argument("--per-case", "--cases", dest="per_case", action="store_true", help="also print per-(name, up) rows")
    ap.add_argument("--check", action="store_true", help="gate exact default 15 pairs; exit 1 on failure")
    args = ap.parse_args(argv)
    try: recs, mal = read_logs(args.logs)
    except (OSError, ValueError) as e:
        print(f"labstats: error: {e}", file=sys.stderr); return 2
    def warn(m): print(f"labstats: warning: {m}", file=sys.stderr)
    if mal: warn(f"{len(mal)} malformed LAB line(s): {', '.join(mal[:5])}" + (f" (+{len(mal)-5} more)" if len(mal) > 5 else ""))
    for q, c in sorted(Counter(r["q"] for r in recs if r["warn"]).items()): warn(f"quality {q!r} != 'ok': {c} row(s) counted as warning")
    errs = [r for r in recs if r["err"]]
    nbad, nnod = sum(r["bad"] for r in recs), sum(r["ref"] == 0.0 for r in recs)
    if errs: warn(f"{len(errs)} row(s) with error, e.g. " + "; ".join(f"{r['disp']}: {r['err']}" for r in errs[:4]))
    if nbad: warn(f"{nbad} invalid/incomplete row(s) (bad/missing name, up, mbps, reference)")
    if nnod: warn(f"{nnod} reference==0 row(s): kept in Mbps/counts, out of % stats (nod)")
    if not recs: warn("no LAB rows found")
    groups = build_groups(recs)
    summaries = [summarize(rows) for _, rows in groups]
    print(f"Rows={len(recs)} malformed_lines={len(mal)} error_rows={len(errs)} invalid_rows={nbad} unknown_denom(nod)={nnod}")
    print("Legend: ref/client=mean Mbps; errMb=mean(mbps-ref); |errMb|=mean|mbps-ref|; s%=100*(mbps-ref)/|ref| (ref!=0); APE=|s%| (nearest-rank P95/P99, max);")
    print("  var(s%)=pop.var; nod=ref==0 count; warn=quality!='ok' (overlaps succ); fail=error/invalid (succ+fail=rows, incl. nod); wall_s, MB=sums.")
    print(table([fmt_row(label, s) for (label, _), s in zip(groups, summaries)]))
    if args.per_case:
        b = {}
        for r in recs: b.setdefault((r["nkey"], r["ukey"], r["disp"], r["hold"]), []).append(r)
        items = sorted(b.items(), key=lambda kv: (kv[0][3], kv[0][2], 0 if kv[0][1] is True else 1 if kv[0][1] is False else 2))
        print("\nPer-case rows (one per (name, up); duplicates retained in 'rows'):")
        print(table([fmt_row(f"{k[2]}/{'up' if k[1] is True else ('down' if k[1] is False else '?')}", summarize(v)) for k, v in items]) if items else "  (no LAB rows)")
    if args.check:
        bad = check_gate(recs, mal, summaries)
        print("\n--check gate (exact balanced default 15 pairs; median APE<=2%, P95 APE<=5% per direction incl. holdouts):")
        for i, title in ((4, "non-hold up"), (5, "non-hold down"), (7, "hold up"), (8, "hold down")):
            s = summaries[i]
            print(f"  {title:<14} median APE={fnum(s[12])}%  P95 APE={fnum(s[13])}%  rows={s[0]} nod={s[4]}")
        if bad:
            print("GATE FAIL:" + "".join(f"\n  - {x}" for x in bad)); return 1
        print("GATE PASS")
    return 0
if __name__ == "__main__":
    try: sys.exit(main())
    except BrokenPipeError: sys.exit(0)

#!/usr/bin/env python3
"""SIMULATION ONLY: deterministic synthetic throughput-estimator model (stdlib, no network).

All 10 estimators are read once at window end T1 on the identical window [T0, T1] from irregular
sample times with endpoints aligned exactly to the window (t_0 = T0, t_n = T1). Counters hold
Mbit and times s -> all rates are Mbps (= Mbit/s). True low rates (30 Mbps ramp start, >=10 Mbps
Wi-Fi dips, 0 Mbps stalls, 0 Mbps post-stop generation) are kept in samples: no clipping/filtering.
Reference exact-D = (D(T1) - D(T0)) / (T1 - T0) is the exact delivered integral mean [Mbps].
"""
import math
import random
from bisect import bisect_right
from statistics import median

T0, T1, ROLL_W, TAU, TRIM = 1.0, 9.0, 1.0, 1.0, 0.10  # s, s, s (roll span), s (EWMA tau), fraction

def pulses_cum(base, pulses, t_max=10.0):
    """Exact cumulative Mbit(t) of constant base Mbps with (start, end, Mbps) rectangular pulses."""
    segs, cur = [], 0.0
    for s, e, r in sorted(pulses):
        if s > cur:
            segs.append((cur, s, base))
        segs.append((s, e, r))
        cur = e
    if cur < t_max:
        segs.append((cur, t_max, base))
    bounds = [s[0] for s in segs] + [segs[-1][1]]
    pref = [0.0]
    for t0, t1, r in segs:
        pref.append(pref[-1] + r * (t1 - t0))

    def cum(t):
        i = min(len(segs) - 1, bisect_right(bounds, t) - 1)
        return pref[i] + segs[i][2] * (t - bounds[i])
    return cum

def estimates(t, y):
    """Read [(name, Mbps)] at window end T1 from causal counter samples (t in s, y in Mbit)."""
    n = len(t) - 1  # interval count; interval i spans (t[i], t[i+1]]
    dt = [t[i + 1] - t[i] for i in range(n)]
    r = [(y[i + 1] - y[i]) / dt[i] for i in range(n)]  # interval mean rates [Mbps]
    s, k, pos = sorted(r), int(TRIM * n), 0.90 * (n - 1)
    lo = int(pos)

    def counter_at(x):  # linear interpolation of counter between bracketing samples [Mbit]
        i = min(n - 1, max(0, bisect_right(t, x) - 1))
        return y[i] + (y[i + 1] - y[i]) * (x - t[i]) / dt[i]

    ew = r[0]
    for d, ri in zip(dt[1:], r[1:]):
        alpha = 1.0 - math.exp(-d / TAU)
        ew += alpha * (ri - ew)
    bw = (T1 - T0) / 5  # median of means over 5 equal-time blocks [s]
    mom = median([(counter_at(T0 + (j + 1) * bw) - counter_at(T0 + j * bw)) / bw for j in range(5)])
    jr = max(0, bisect_right(t, T1 - ROLL_W) - 1)  # last sample index with t[j] <= T1-ROLL_W
    ts = median([(y[j] - y[i]) / (t[j] - t[i]) for i in range(n) for j in range(i + 1, n + 1)])
    ps, pq = [0.0], [0.0]  # prefix sums of r and r^2 for O(n) two-segment least squares
    for ri in r:
        ps.append(ps[-1] + ri)
        pq.append(pq[-1] + ri * ri)
    ssr = lambda i, j: (pq[j] - pq[i]) - (ps[j] - ps[i]) ** 2 / (j - i)
    cut = min(range(2, n - 1), key=lambda c: ssr(0, c) + ssr(c, n))
    return [
        ("time-wt", sum(ri * d for ri, d in zip(r, dt)) / sum(dt)), ("unweight", sum(r) / n),
        ("roll~1s", (y[-1] - y[jr]) / (t[-1] - t[jr])), ("trim10", sum(s[k:n - k]) / (n - 2 * k)),
        ("median", median(r)), ("MoM5", mom),
        ("p90", s[lo] + (s[min(n - 1, lo + 1)] - s[lo]) * (pos - lo)), ("EWMA", ew),
        ("TheilS", ts), ("chg-last", (ps[n] - ps[cut]) / (n - cut)),
    ]

def main():
    print("SIMULATION ONLY - synthetic virtual-time model (Python stdlib, no sockets, no real traffic).")
    rng, t, x = random.Random(7), [T0], T0
    while x < T1:  # irregular intervals (15-50 ms mostly, 80-250 ms sometimes), endpoints aligned
        x += rng.uniform(0.015, 0.05) if rng.random() < 0.70 else rng.uniform(0.08, 0.25)
        if x < T1:
            t.append(x)
    t.append(T1)  # t[0] == T0 and t[-1] == T1 exactly

    waves = [(45.0, 0.6, 0.3), (30.0, 1.7, 1.9), (15.0, 4.3, 0.8)]  # Wi-Fi rate >= 100-90 = 10 Mbps
    wifi = lambda u: 100.0 * u + sum(a / (2 * math.pi * f) * (math.cos(p) - math.cos(2 * math.pi * f * u + p))
                                     for a, f, p in waves)
    ramp = lambda u: 10.0 * u + 10.0 * u * u  # r(u) = 10 + 20u Mbps: 30 at T0=1 s, 190 at T1=9 s
    gen = pulses_cum(200.0, [(4.0, 10.0, 0.0)])  # generated G: 200 Mbps on [0,4), 0 Mbps after stop
    dlv = pulses_cum(100.0, [(8.0, 10.0, 0.0)])  # delivered D: link c=100 Mbps until queue empty at 8 s
    traces = [  # (scenario, delivered=generated counter); low/zero rates included as pulses of 0 Mbps
        ("constant", pulses_cum(100.0, [])), ("slow start", ramp),
        ("burst", pulses_cum(80.0, [(1.9, 2.1, 600), (3.5, 3.7, 600), (5.1, 5.3, 600), (8.7, 8.9, 600)])),
        ("stalls", pulses_cum(140.0, [(1.8, 2.3, 0), (4.0, 4.8, 0), (6.2, 6.6, 0), (8.3, 8.9, 0)])),
        ("lasting step", pulses_cum(60.0, [(5.0, 10.0, 180)])), ("wifi", wifi),
    ]
    scenarios = [(n, c, c) for n, c in traces] + [("end-buffer", gen, dlv)]  # end-buffer reads G, ref D
    est = [estimates(t, [cnt(u) for u in t]) for _, cnt, _ in scenarios]
    heads = ["scenario", "exact-D"] + [h for h, _ in est[0]]
    rows = [[scenarios[i][0], f"{(dl(T1) - dl(T0)) / (T1 - T0):.2f}"] + [f"{v:.2f}" for _, v in est[i]]
            for i, (_, _, dl) in enumerate(scenarios)]
    line = lambda r: f"{r[0]:<12}" + "".join(f"{c:>9}" for c in r[1:])

    print(f"Window [{T0:.1f}, {T1:.1f}] s (duration {T1 - T0:.1f} s), {len(t) - 1} irregular intervals, t_0=T0 and t_n=T1 aligned.")
    print("Units: rates Mbps (Mbit/s), volume Mbit, time s. exact-D = (D(T1)-D(T0))/(T1-T0) = exact delivered integral / duration.")
    print(line(heads))
    print("-" * len(line(heads)))
    for r in rows:
        print(line(r))
    print("\nFormulas (read once at T1; r_i = dB_i/dt_i [Mbps] on the irregular intervals of [T0,T1]):")
    print("  time-wt=sum(r_i*dt_i)/sum(dt_i); unweight=mean(r_i); roll~1s=(B(T1)-B(t_j))/(T1-t_j) with last t_j<=T1-1 s; trim10 drops")
    print("  lowest/highest 10% count of r_i; MoM5=median of 5 equal-time block means; p90=90th percentile of r_i; EWMA uses alpha=1-exp(-dt_i/1 s);")
    print("  TheilS=median((B_j-B_i)/(t_j-t_i)) on cumulative Mbit [Mbps]; chg-last=min-SSR 2-segment least squares on r_i, last segment mean.")
    print("  end-buffer row: estimators read generated counter G (queued source), exact-D is wire-delivered D.")

    print("\nQueue identity G(t)-D(t)=Q(t) and end drain (numerical examples; G,D,Q in Mbit, t in s, rates in Mbps):")
    print(f"  At t_stop=4.0 s (generation stops): G=200*4={gen(4):.0f}, D=100*4={dlv(4):.0f} -> Q = G-D = {gen(4):.0f}-{dlv(4):.0f} = {gen(4)-dlv(4):.0f} Mbit.")
    print(f"  Mid-drain at t=6.0 s: G={gen(6):.0f}, D={dlv(6):.0f} -> Q = G-D = {gen(6)-dlv(6):.0f} Mbit (dropped {gen(4)-dlv(4) - (gen(6)-dlv(6)):.0f} Mbit in 2.0 s at 100 Mbps).")
    print(f"  At t=8.0 s (drain complete): G={gen(8):.0f}, D={dlv(8):.0f} -> Q = G-D = 0 Mbit; drain duration = Q_stop/c = 400/100 = 4.0 s after t_stop.")
    print("  End drain duration: total time to deliver all 800 Mbit = 4.0 s generation + 4.0 s drain = 8.0 s (not 4.0 s); mean delivered = 800/8 = 100 Mbps.")
    print(f"  Over window [{T0:.1f},{T1:.1f}]: dG-dD = {gen(T1)-gen(T0):.0f}-{dlv(T1)-dlv(T0):.0f} = {(gen(T1)-gen(T0))-(dlv(T1)-dlv(T0)):.0f} Mbit = dQ = 0-100 Mbit (backlog fell by 100 Mbit).")


if __name__ == "__main__":
    main()
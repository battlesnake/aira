#!/usr/bin/env python3
"""Episodes where logged MemAvailable was below thresholds (input ceiling_series.json).
At VM 72 GiB MemTotal is ~7.88 GiB lower; with unchanged slice and non-slice use MemAvailable is lower by the same amount,
so 'below 15.88 GiB at VM 80' corresponds to 'below the 8 GiB watchdog trip at VM 72' (ignores extra swap-out and admission reacting)."""
import json,sys,datetime
G=2**30
S=json.load(open(sys.argv[1]))
for s in S: s['T']=datetime.datetime.fromisoformat(s['t'])
for thr in (8.0,12.0,15.88,23.88):
    ep=[];cur=None
    for s in S:
        if s['avail']<thr*G:
            if cur and (s['T']-cur[1]).total_seconds()<900: cur[1]=s['T']; cur[2]=min(cur[2],s['avail']); cur[3]=max(cur[3],s['out']); cur[4]=max(cur[4],s['anon'])
            else: cur=[s['T'],s['T'],s['avail'],s['out'],s['anon']]; ep.append(cur)
    print('MemAvailable < %.2f GiB: %d episodes (merged within 15 min), samples %d'%(thr,len(ep),sum(1 for s in S if s['avail']<thr*G)))
    if len(ep)<=12:
        for a,b,m,o,n in ep: print('   %s..%s min MemAvailable %.1f, max outside %.1f, max sliceAnon %.1f GiB'%(a.strftime('%m-%d %H:%M'),b.strftime('%H:%M'),m/G,o/G,n/G))

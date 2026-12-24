#!/usr/bin/env python3
"""Supplement to ceiling_series.py (input: ceiling_series.json). Time-weighted (hold cap 600 s):
 1. MemAvailable and outside while the ceiling was cut by >= 8 GiB.
 2. Two eras: before / after 2026-12-23 06:00 (the oomd kill storm ended 05:55; memory.max went 64->50 GiB at 11:56).
 3. Episodes with outside >= 40 GiB.
 4. Counterfactual mean effective ceiling for candidate (MemTotal, memory.max, freeMin) triples, per era."""
import json,sys,datetime
G=2**30
S=json.load(open(sys.argv[1]))
for s in S: s['T']=datetime.datetime.fromisoformat(s['t'])
w=[min((S[i+1]['T']-s['T']).total_seconds(),600) if i+1<len(S) else 60 for i,s in enumerate(S)]
def q(pairs,ps):
    z=sorted(pairs); tw=sum(x[1] for x in z); out=[]
    for p in ps:
        acc=0
        for v,wi in z:
            acc+=wi
            if acc>=p*tw: out.append(v); break
    return out
PS=[0.05,0.25,0.5,0.75,0.95,1.0]
cut=[(s,wi) for s,wi in zip(S,w) if s['conf']-s['eff']>=8*G]
print('1. while cut >= 8 GiB: %.1f h'%(sum(x[1] for x in cut)/3600))
print('   MemAvailable GiB p5/p25/p50/p75/p95/max: '+' '.join('%.1f'%v for v in q([(s['avail']/G,wi) for s,wi in cut],PS)))
print('   outside GiB      p5/p25/p50/p75/p95/max: '+' '.join('%.1f'%v for v in q([(s['out']/G,wi) for s,wi in cut],PS)))
print('   sliceAnon GiB    p5/p25/p50/p75/p95/max: '+' '.join('%.1f'%v for v in q([(s['anon']/G,wi) for s,wi in cut],PS)))
split=datetime.datetime.fromisoformat('2026-12-23T06:00:00+02:00')
eras={'A: 12-16 17:08 .. 12-23 06:00':[(s,wi) for s,wi in zip(S,w) if s['T']<split],'B: 12-23 06:00 .. 12-24 13:40':[(s,wi) for s,wi in zip(S,w) if s['T']>=split]}
tot=84338860032/G  # memTotal printed on every daemon ceiling line
print('\n2/4. eras (MemTotal now %.2f GiB)'%tot)
for name,L in eras.items():
    h=sum(x[1] for x in L)/3600
    print('era %s: %.1f h'%(name,h))
    print('   outside GiB p5/p25/p50/p75/p95/max: '+' '.join('%.1f'%v for v in q([(s['out']/G,wi) for s,wi in L],PS)))
    print('   sliceAnon   p5/p25/p50/p75/p95/max: '+' '.join('%.1f'%v for v in q([(s['anon']/G,wi) for s,wi in L],PS)))
    print('   MemAvail    p5/p25/p50/p75/p95/max: '+' '.join('%.1f'%v for v in q([(s['avail']/G,wi) for s,wi in L],PS)))
    tw=sum(x[1] for x in L)
    for mt,label in ((tot,'VM 80 (MemTotal %.2f)'%tot),(70.67,'VM 72 (MemTotal ~70.67 est.)')):
        for smax,free in ((64,8),(50,8),(50,0.10*mt),(44,0.10*mt),(42,0.10*mt),(40,0.10*mt),(36,0.10*mt)):
            eff=[(min(smax,max(0.0,mt-s['out']/G-free)),wi) for s,wi in L]
            mean=sum(v*wi for v,wi in eff)/tw
            thr=sum(wi for v,wi in eff if v<smax)/tw
            # share of time the slice's actual anon use would not have fit under this ceiling
            nofit=sum(wi for (s,wi),(v,_) in zip(L,eff) if s['anon']/G>v)/tw
            print('   %-30s max=%2d freeMin=%4.1f -> mean effective %.1f GiB, p5 %.1f, throttled %3.0f%% of time, actual sliceAnon above it %4.1f%% of time'%(label,smax,free,mean,q(eff,[0.05])[0],100*thr,100*nofit))
print('\n3. episodes with outside >= 40 GiB (merged when gap < 10 min)')
ep=[];cur=None
for s in S:
    if s['out']>=40*G:
        if cur and (s['T']-cur[1]).total_seconds()<600: cur[1]=s['T']; cur[2]=max(cur[2],s['out']); cur[3]=min(cur[3],s['avail'])
        else:
            cur=[s['T'],s['T'],s['out'],s['avail']]; ep.append(cur)
for a,b,o,m in ep:
    print('   %s .. %s  (%.0f min) max outside %.1f GiB, min MemAvailable %.1f GiB'%(a.strftime('%m-%d %H:%M'),b.strftime('%H:%M'),(b-a).total_seconds()/60,o/G,m/G))

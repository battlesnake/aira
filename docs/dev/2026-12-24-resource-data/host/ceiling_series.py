#!/usr/bin/env python3
"""Parse the aira daemon's 'slice ceiling' journal lines (input: daemon-journal-ceiling.log, an extract of
journalctl --user -u aira-daemon.service) into a time series and summarise it.
Derived per sample:  outside = memTotal - MemAvailable - sliceAnon
  (memory that is neither available nor the slice's own non-reclaimable use: non-slice anon,
   kernel unreclaimable, and whatever cache MemAvailable does not credit).
  cut = configured - effective.
Sampling caveat: the daemon logs on a state change, or at most once a minute when the ceiling or the
margin moved >= 1 GiB. Between lines the value is within ~1 GiB of the last line. Time weighting holds each
sample until the next line, capped at HOLD_CAP seconds (also reported uncapped)."""
import re,sys,datetime,collections,json
src=sys.argv[1]
G=2**30
rx=re.compile(r'^(\S+) \S+ aira\[(\d+)\]: .*slice ceiling (\w+) \((\w+)\): (\d+) effective / (\d+) configured, sliceAnon=(\d+) MemAvailable=(\d+) bound-by=(\S+) reserveMax=(\d+) freeMin=(\d+) memTotal=(\d+)')
S=[]
for line in open(src,errors='replace'):
    m=rx.match(line)
    if not m: continue
    t=datetime.datetime.fromisoformat(m.group(1))
    eff,conf,anon,avail=int(m.group(5)),int(m.group(6)),int(m.group(7)),int(m.group(8))
    tot=int(m.group(12))
    S.append(dict(t=t,pid=m.group(2),state=m.group(3),eff=eff,conf=conf,anon=anon,avail=avail,basis=m.group(9),tot=tot,out=tot-avail-anon,cut=conf-eff))
print('samples',len(S),'first',S[0]['t'],'last',S[-1]['t'])
span=(S[-1]['t']-S[0]['t']).total_seconds()
print('span_hours %.1f'%(span/3600))
# configured max changes
prev=None
for s in S:
    if s['conf']!=prev:
        print('configured memory.max seen = %.2f GiB from %s'%(s['conf']/G,s['t'])); prev=s['conf']
def q(vals,ws,ps):
    z=sorted(zip(vals,ws)); tw=sum(ws); out=[]
    for p in ps:
        acc=0
        for v,w in z:
            acc+=w
            if acc>=p*tw: out.append(v); break
    return out
PS=[0.05,0.25,0.5,0.75,0.9,0.95,0.99,1.0]
for cap in (600,None):
    w=[]
    for i,s in enumerate(S):
        d=(S[i+1]['t']-s['t']).total_seconds() if i+1<len(S) else 60
        if cap: d=min(d,cap)
        w.append(max(d,0))
    tw=sum(w)
    print('\n== time weighting: hold cap %s s; covered %.1f h of %.1f h (%.0f%%)'%(cap,tw/3600,span/3600,100*tw/span))
    for key,label in (('out','outside (memTotal-MemAvailable-sliceAnon)'),('avail','MemAvailable'),('anon','sliceAnon'),('eff','effective ceiling'),('cut','cut = configured - effective')):
        qs=q([s[key]/G for s in S],w,PS)
        print('%-44s '%label+' '.join('p%g=%.1f'%(100*p,v) for p,v in zip(PS,qs))+' min=%.1f'%min(s[key]/G for s in S))
    thr=sum(wi for s,wi in zip(S,w) if s['state']=='throttled')
    print('time throttled: %.1f h = %.0f%% of covered'%(thr/3600,100*thr/tw))
    for lim in (1,2,4,8,16,24):
        x=sum(wi for s,wi in zip(S,w) if s['cut']>=lim*G)
        print('  time with cut >= %2d GiB: %6.1f h (%.0f%%)'%(lim,x/3600,100*x/tw))
    for lim in (16,20,24,28,32,36,40,48):
        x=sum(wi for s,wi in zip(S,w) if s['out']>=lim*G)
        print('  time with outside >= %2d GiB: %6.1f h (%.0f%%)'%(lim,x/3600,100*x/tw))
    for lim in (8,12,16,24,32):
        x=sum(wi for s,wi in zip(S,w) if s['avail']<lim*G)
        print('  time with MemAvailable < %2d GiB: %6.1f h (%.1f%%)'%(lim,x/3600,100*x/tw))
    if cap:
        print('\n-- per day (hold cap %s): hours covered, throttled h, outside p50/p90/max, MemAvailable min/p10, sliceAnon p50/max, mean cut'%cap)
        days=collections.defaultdict(list)
        for s,wi in zip(S,w): days[s['t'].date()].append((s,wi))
        for d in sorted(days):
            L=days[d]; ws=[x[1] for x in L]
            o=q([x[0]['out']/G for x in L],ws,[0.5,0.9,1.0]); a=q([x[0]['avail']/G for x in L],ws,[0.0001,0.1]); n=q([x[0]['anon']/G for x in L],ws,[0.5,1.0])
            th=sum(wi for s,wi in L if s['state']=='throttled')
            mc=sum(s['cut']*wi for s,wi in L)/sum(ws)/G
            print('%s cov=%5.1fh thr=%5.1fh  outside p50=%5.1f p90=%5.1f max=%5.1f  avail min=%5.1f p10=%5.1f  sliceAnon p50=%5.1f max=%5.1f  mean_cut=%5.1f  conf=%s'%(d,sum(ws)/3600,th/3600,o[0],o[1],o[2],a[0],a[1],n[0],n[1],mc,sorted(set('%.0f'%(x[0]['conf']/G) for x in L))))
        print('\n-- per hour-of-day (local), outside p50/p90 and throttled share')
        hrs=collections.defaultdict(list)
        for s,wi in zip(S,w): hrs[s['t'].hour].append((s,wi))
        for h in sorted(hrs):
            L=hrs[h]; ws=[x[1] for x in L]
            o=q([x[0]['out']/G for x in L],ws,[0.5,0.9])
            th=sum(wi for s,wi in L if s['state']=='throttled')
            print('h%02d cov=%5.1fh outside p50=%5.1f p90=%5.1f throttled=%3.0f%%'%(h,sum(ws)/3600,o[0],o[1],100*th/sum(ws)))
# what the pressure-bound ceiling would be for alternative static caps and freeMin, given this outside series
print('\n== counterfactual: share of covered time (cap 600) in which the pressure term would bind below a given static max')
w=[min((S[i+1]['t']-s['t']).total_seconds(),600) if i+1<len(S) else 60 for i,s in enumerate(S)]
tw=sum(w)
for tot_g,label in ((S[0]['tot']/G,'VM as now (MemTotal %.2f GiB)'%(S[0]['tot']/G)),(S[0]['tot']/G-8*10**9/G,'VM -8 GB (MemTotal %.2f GiB)'%(S[0]['tot']/G-8*10**9/G))):
    for free in (8,6,4):
        row=[]
        for smax in (64,50,48,44,40,36,32):
            # desired = tot - out - free ; throttled if < smax
            x=sum(wi for s,wi in zip(S,w) if (tot_g - s['out']/G - free) < smax)
            # mean usable ceiling
            mu=sum(min(smax,max(0,tot_g - s['out']/G - free))*wi for s,wi in zip(S,w))/tw
            row.append('max%d:%3.0f%%/%.1f'%(smax,100*x/tw,mu))
        print('%-34s freeMin=%d  '%(label,free)+'  '.join(row)+'   (throttled share / mean effective ceiling GiB)')
json.dump([dict(t=s['t'].isoformat(),state=s['state'],eff=s['eff'],conf=s['conf'],anon=s['anon'],avail=s['avail'],out=s['out']) for s in S],open(sys.argv[2],'w'))

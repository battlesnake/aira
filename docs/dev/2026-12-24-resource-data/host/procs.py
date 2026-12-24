#!/usr/bin/env python3
"""Read-only process and session census. Prints command NAMES and totals only (no command lines).
Part 1: per comm: process count, sum RSS, sum swap (VmSwap), split inside/outside aira.slice.
Part 2: per app-tmux.slice scope (one agent session each): anon, file, swap, kernel, procs, harness comm found.
Part 3: per-harness session count and anon footprint distribution."""
import os,re,sys,collections,statistics,time
B='/sys/fs/cgroup'
U=B+'/user.slice/user-1000.slice/user@1000.service'
def rd(p):
    try: return open(p).read()
    except Exception: return None
def status(pid):
    s=rd('/proc/%s/status'%pid)
    if not s: return None
    d={}
    for l in s.splitlines():
        k,_,v=l.partition(':'); d[k]=v.strip()
    return d
def kb(v):
    try: return int(v.split()[0])
    except Exception: return 0
print('# taken', time.strftime('%Y-%m-%dT%H:%M:%S%z'))
per=collections.defaultdict(lambda:[0,0,0,0,0,0])  # n,rss,swap, n_in_slice,rss_in_slice, anon_rss
pidinfo={}
for pid in os.listdir('/proc'):
    if not pid.isdigit(): continue
    st=status(pid)
    if not st or 'VmRSS' not in st: continue
    cg=(rd('/proc/%s/cgroup'%pid) or '').strip().split('::')[-1]
    comm=st.get('Name','?')
    rss=kb(st.get('VmRSS','0')); sw=kb(st.get('VmSwap','0')); anon=kb(st.get('RssAnon','0'))
    inslice='/aira.slice/' in cg
    p=per[comm]; p[0]+=1; p[1]+=rss; p[2]+=sw; p[5]+=anon
    if inslice: p[3]+=1; p[4]+=rss
    pidinfo[pid]=(comm,rss,sw,cg,anon)
tot=[sum(v[i] for v in per.values()) for i in range(6)]
print('\n## Part 1: by command name (top 45 by RSS+swap). kB -> GiB')
print('%-22s %6s %9s %9s %9s %8s %10s'%('comm','procs','rss_GiB','anon_GiB','swap_GiB','in_slice','slice_rss'))
for comm,v in sorted(per.items(), key=lambda kv:-(kv[1][1]+kv[1][2]))[:45]:
    print('%-22s %6d %9.2f %9.2f %9.2f %8d %10.2f'%(comm,v[0],v[1]/2**20,v[5]/2**20,v[2]/2**20,v[3],v[4]/2**20))
print('%-22s %6d %9.2f %9.2f %9.2f %8d %10.2f'%('TOTAL',tot[0],tot[1]/2**20,tot[5]/2**20,tot[2]/2**20,tot[3],tot[4]/2**20))
# top-level cgroup split
print('\n## Part 1b: RSS-anon + swap by top-level cgroup area (process view)')
area=collections.defaultdict(lambda:[0,0,0])
for pid,(comm,rss,sw,cg,anon) in pidinfo.items():
    if '/aira.slice' in cg: a='user/aira.slice'
    elif '/app.slice/app-tmux.slice' in cg: a='user/app-tmux.slice (agent sessions)'
    elif '/app.slice/' in cg: a='user/app.slice other: '+cg.split('/app.slice/')[1].split('/')[0]
    elif cg.startswith('/user.slice'): a='user other'
    elif cg.startswith('/system.slice'): a='system.slice'
    else: a='other: '+cg[:40]
    x=area[a]; x[0]+=1; x[1]+=anon; x[2]+=sw
for a,x in sorted(area.items(), key=lambda kv:-(kv[1][1]+kv[1][2])):
    print('%-60s procs=%5d anon=%6.2f GiB swap=%6.2f GiB'%(a,x[0],x[1]/2**20,x[2]/2**20))
# Part 2
print('\n## Part 2: agent session scopes under app-tmux.slice')
T=U+'/app.slice/app-tmux.slice'
HARN=['claude','codex','opencode','gemini','agy','antigravity','aider','cursor','amp','goose','qwen','crush']
rows=[]
def stat(p):
    d={}
    s=rd(p+'/memory.stat') or ''
    for l in s.splitlines():
        k,v=l.split(); d[k]=int(v)
    return d
if os.path.isdir(T):
    for name in sorted(os.listdir(T)):
        p=T+'/'+name
        if not os.path.isdir(p): continue
        d=stat(p)
        pids=[]
        for root,dirs,files in os.walk(p):
            s=rd(root+'/cgroup.procs') or ''
            pids+=s.split()
        comms=collections.Counter()
        for pid in pids:
            c=(rd('/proc/%s/comm'%pid) or '?').strip()
            comms[c]+=1
        harn=[h for h in HARN if any(c==h or c.startswith(h) for c in comms)]
        nh={h:sum(n for c,n in comms.items() if c==h or c.startswith(h)) for h in harn}
        sw=int((rd(p+'/memory.swap.current') or '0').strip() or 0)
        pk=int((rd(p+'/memory.peak') or '0').strip() or 0)
        rows.append((name[:24],d.get('anon',0),d.get('file',0),sw,d.get('kernel',0),pk,len(pids),'+'.join('%s:%d'%(h,nh[h]) for h in harn) or 'none', ','.join('%s:%d'%(c,n) for c,n in comms.most_common(6))))
print('%-26s %8s %8s %8s %8s %8s %6s %-22s %s'%('scope','anon_G','file_G','swap_G','kern_G','peak_G','procs','harness(comm:count)','top comms'))
for r in sorted(rows,key=lambda r:-(r[1]+r[3])):
    print('%-26s %8.2f %8.2f %8.2f %8.2f %8.2f %6d %-22s %s'%(r[0],r[1]/2**30,r[2]/2**30,r[3]/2**30,r[4]/2**30,r[5]/2**30,r[6],r[7],r[8]))
print('scopes',len(rows),'sum anon %.2f G'%(sum(r[1] for r in rows)/2**30),'sum swap %.2f G'%(sum(r[3] for r in rows)/2**30),'sum file %.2f G'%(sum(r[2] for r in rows)/2**30))
print('\n## Part 3: per-harness sessions (scope classified by harness comm set); footprint = anon + swap of the scope, GiB')
groups=collections.defaultdict(list)
for r in rows:
    groups[r[7].split(':')[0] if '+' not in r[7] else 'mixed:'+'+'.join(x.split(':')[0] for x in r[7].split('+'))].append((r[1]+r[3])/2**30)
print('%-34s %6s %8s %8s %8s %8s %8s'%('harness','scopes','sum','median','mean','p90','max'))
for h,v in sorted(groups.items(), key=lambda kv:-sum(kv[1])):
    v=sorted(v)
    p90=v[min(len(v)-1,int(0.9*len(v)))]
    print('%-34s %6d %8.2f %8.2f %8.2f %8.2f %8.2f'%(h,len(v),sum(v),statistics.median(v),sum(v)/len(v),p90,v[-1]))
# per harness main-process count and per-process footprint
print('\n## Part 3b: harness main processes anywhere (comm exact), RSS-anon + swap per process, GiB')
for h in HARN:
    v=sorted(((a+s)/2**20) for pid,(c,r,s,cg,a) in pidinfo.items() if c==h)
    if v:
        print('%-12s n=%3d sum=%6.2f median=%5.2f p90=%5.2f max=%5.2f'%(h,len(v),sum(v),statistics.median(v),v[min(len(v)-1,int(0.9*len(v)))],v[-1]))

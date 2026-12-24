#!/usr/bin/env python3
"""Walk the user-manager cgroup tree (read-only) and print, per cgroup that has
a memory limit set or non-zero limit events: current, peak, max, high, swap, events.local, pressure total.
Names only; no process command lines."""
import os,sys
B='/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service'
def rd(p):
    try: return open(p).read().strip()
    except Exception: return None
def kv(p):
    d={}
    s=rd(p)
    if s is None: return d
    for l in s.splitlines():
        a=l.split()
        if len(a)==2:
            try:d[a[0]]=int(a[1])
            except: pass
    return d
def g(x):
    if x is None: return '-'
    if x=='max': return 'max'
    return '%.2fG'%(int(x)/2**30)
def psi(p):
    s=rd(p)
    if not s: return (None,None,None,None)
    out={}
    for l in s.splitlines():
        a=l.split()
        out[a[0]]={k:v for k,v in (x.split('=') for x in a[1:])}
    return (out['some']['avg60'],out['some']['total'],out['full']['avg60'],out['full']['total'])
depthmax=int(sys.argv[1]) if len(sys.argv)>1 else 3
print('%-70s %8s %8s %8s %8s %8s %9s %9s %9s %9s %12s %12s %5s'%('cgroup','cur','peak','max','high','swap','ev.high','ev.max','ev.oom','ev.oomk','psi_some_s','psi_full_s','procs'))
n=0
for root,dirs,files in os.walk(B):
    rel=os.path.relpath(root,B)
    depth=0 if rel=='.' else rel.count('/')+1
    if depth>depthmax:
        dirs[:]=[]; continue
    dirs.sort()
    mx=rd(root+'/memory.max'); hi=rd(root+'/memory.high')
    ev=kv(root+'/memory.events.local') or kv(root+'/memory.events')
    ps=psi(root+'/memory.pressure')
    procs=rd(root+'/cgroup.procs'); np=len(procs.split()) if procs else 0
    show = depth<=1 or (mx not in (None,'max')) or (hi not in (None,'max')) or ev.get('high',0) or ev.get('max',0) or ev.get('oom_kill',0)
    if depth==2 and rel.startswith('app.slice'): show=True
    if show:
        n+=1
        name=rel if len(rel)<=70 else rel[:30]+'..'+rel[-38:]
        print('%-70s %8s %8s %8s %8s %8s %9d %9d %9d %9d %12.1f %12.1f %5d'%(name,g(rd(root+'/memory.current')),g(rd(root+'/memory.peak')),g(mx),g(hi),g(rd(root+'/memory.swap.current')),ev.get('high',0),ev.get('max',0),ev.get('oom',0),ev.get('oom_kill',0),(int(ps[1])/1e6 if ps[1] else 0),(int(ps[3])/1e6 if ps[3] else 0),np))
print('rows',n)

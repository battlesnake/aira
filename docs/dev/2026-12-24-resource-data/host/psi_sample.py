#!/usr/bin/env python3
"""Live differential sample (read-only): for every cgroup under the user manager (depth<=4) read memory.pressure
totals and memory.stat counters at t0 and t0+W seconds, and attribute memory stall time to leaf cgroups.
Shows whether each stalled cgroup was at its own memory.max / memory.high, and what kind of work stalled it
(reclaim scanning, file refaults, swap-ins). Also host /proc/pressure and /proc/vmstat deltas."""
import os,sys,time,re
W=int(sys.argv[1]) if len(sys.argv)>1 else 120
B='/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service'
G=2**30
def rd(p):
    try: return open(p).read()
    except Exception: return None
def psi(s):
    out={}
    for l in (s or '').splitlines():
        a=l.split(); out[a[0]]=int(a[-1].split('=')[1])
    return out
def kv(s):
    d={}
    for l in (s or '').splitlines():
        a=l.split()
        if len(a)==2 and a[1].isdigit(): d[a[0]]=int(a[1])
    return d
def snap():
    S={}
    for root,dirs,files in os.walk(B):
        rel=os.path.relpath(root,B)
        if rel!='.' and rel.count('/')>=4: dirs[:]=[]; continue
        p=psi(rd(root+'/memory.pressure')); st=kv(rd(root+'/memory.stat'))
        if not p: continue
        S[rel]=dict(some=p.get('some',0),full=p.get('full',0),st=st,cur=(rd(root+'/memory.current') or '0').strip(),mx=(rd(root+'/memory.max') or '').strip(),hi=(rd(root+'/memory.high') or '').strip(),ev=kv(rd(root+'/memory.events.local')),leaf=not dirs,io=psi(rd(root+'/io.pressure')))
    host={k:psi(rd('/proc/pressure/'+k)) for k in ('memory','io','cpu')}
    vm=kv(rd('/proc/vmstat')); mi=kv('\n'.join(' '.join(l.replace(':','').split()[:2]) for l in open('/proc/meminfo')))
    return time.time(),S,host,vm,mi
t0,A,hA,vA,mA=snap(); time.sleep(W); t1,Bn,hB,vB,mB=snap(); dt=t1-t0
print('# window %.1f s ending %s'%(dt,time.strftime('%Y-%m-%dT%H:%M:%S%z')))
print('MemAvailable start/end GiB: %.1f / %.1f ; MemFree %.1f / %.1f ; SwapFree %.1f / %.1f'%(mA['MemAvailable']/2**20,mB['MemAvailable']/2**20,mA['MemFree']/2**20,mB['MemFree']/2**20,mA['SwapFree']/2**20,mB['SwapFree']/2**20))
for k in ('memory','io','cpu'):
    print('host %s pressure: some %.2f%% full %.2f%% of the window'%(k,100*(hB[k]['some']-hA[k]['some'])/1e6/dt,100*(hB[k].get('full',0)-hA[k].get('full',0))/1e6/dt))
keys=['pgscan_kswapd','pgscan_direct','pgsteal_kswapd','pgsteal_direct','pswpin','pswpout','workingset_refault_file','workingset_refault_anon','pgmajfault','allocstall_normal','allocstall_movable','compact_stall','oom_kill','pgscan_khugepaged','thp_fault_alloc']
print('host vmstat deltas per second: '+' '.join('%s=%.0f'%(k,(vB.get(k,0)-vA.get(k,0))/dt) for k in keys if k in vB))
rows=[]
for rel,b in Bn.items():
    a=A.get(rel)
    if not a: continue
    ds=(b['some']-a['some'])/1e6; df=(b['full']-a['full'])/1e6
    st=lambda k:(b['st'].get(k,0)-a['st'].get(k,0))
    rows.append((ds,df,rel,b,a,st))
for name in ('.','aira.slice','app.slice','app.slice/app-tmux.slice'):
    for ds,df,rel,b,a,st in rows:
        if rel==name: print('cgroup %-28s memory some=%.2f%% full=%.2f%% | refault_file=%.0f/s refault_anon=%.0f/s pgscan=%.0f/s pswpin=%.0f/s pswpout=%.0f/s | io some=%.1f%%'%(rel,100*ds/dt,100*df/dt,st('workingset_refault_file')/dt,st('workingset_refault_anon')/dt,st('pgscan')/dt,st('pswpin')/dt,st('pswpout')/dt,100*(b['io'].get('some',0)-a['io'].get('some',0))/1e6/dt))
print('\nleaf cgroups by memory stall (some) in the window; only those with >=0.2 s')
print('%-58s %7s %7s %8s %8s %8s %9s %9s %8s %8s %7s %7s'%('cgroup','some_s','full_s','cur_G','max_G','high_G','refl_f/s','pgscan/s','swpin/s','d_ev.max','d_ev.hi','atcap'))
def g(x): return 'max' if x=='max' else ('%.2f'%(int(x)/G) if x else '-')
tot=0;totcap=0
for ds,df,rel,b,a,st in sorted(rows,key=lambda r:-r[0]):
    if not b['leaf'] or ds<0.2: continue
    cur=int(b['cur'] or 0); lim=None
    for x in (b['mx'],b['hi']):
        if x and x!='max': lim=min(lim,int(x)) if lim else int(x)
    at=bool(lim and cur>=0.95*lim) or (b['ev'].get('max',0)-a['ev'].get('max',0))>0 or (b['ev'].get('high',0)-a['ev'].get('high',0))>0
    tot+=ds; totcap+=ds if at else 0
    name=re.sub(r'@cc-[0-9a-f-]+','@cc',rel); name=re.sub(r'@@cwd-.*','@@cwd',name)
    print('%-58s %7.1f %7.1f %8.2f %8s %8s %9.0f %9.0f %8.0f %8d %7d %7s'%(name[-58:],ds,df,cur/G,g(b['mx']),g(b['hi']),st('workingset_refault_file')/dt,st('pgscan')/dt,st('pswpin')/dt,b['ev'].get('max',0)-a['ev'].get('max',0),b['ev'].get('high',0)-a['ev'].get('high',0),'yes' if at else 'no'))
print('sum leaf stall(some) listed = %.1f s, of which in cgroups at/over their own limit during the window = %.1f s (%.0f%%)'%(tot,totcap,100*totcap/tot if tot else 0))
print('cgroups present at both ends: %d ; started-and-ended inside the window are not seen'%len(rows))

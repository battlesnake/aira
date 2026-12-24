#!/usr/bin/env python3
"""Read-only: memory by top-level cgroup (anon, file, kernel, swap, peak) plus /proc/meminfo reconciliation."""
import os,time
G=2**30
def rd(p):
    try: return open(p).read()
    except Exception: return None
def st(p):
    d={}
    for l in (rd(p+'/memory.stat') or '').splitlines():
        k,v=l.split(); d[k]=int(v)
    return d
def row(label,p):
    d=st(p)
    if not d: return
    cur=int((rd(p+'/memory.current') or '0').strip() or 0); pk=(rd(p+'/memory.peak') or '').strip(); sw=(rd(p+'/memory.swap.current') or '0').strip(); swp=(rd(p+'/memory.swap.peak') or '').strip()
    print('%-52s cur=%6.2f anon=%6.2f file=%6.2f slab_recl=%5.2f kernel_other=%5.2f swap=%5.2f peak=%6s swap_peak=%6s max=%s high=%s'%(label,cur/G,d.get('anon',0)/G,d.get('file',0)/G,d.get('slab_reclaimable',0)/G,(d.get('kernel',0)-d.get('slab_reclaimable',0))/G,int(sw or 0)/G,('%.2f'%(int(pk)/G)) if pk.isdigit() else '-',('%.2f'%(int(swp)/G)) if swp.isdigit() else '-',(rd(p+'/memory.max') or '-').strip(),(rd(p+'/memory.high') or '-').strip()))
print('# taken',time.strftime('%Y-%m-%dT%H:%M:%S%z'),'(GiB)')
R='/sys/fs/cgroup'
row('/ (root, memory.stat)',R)
for n in sorted(os.listdir(R)):
    if os.path.isdir(R+'/'+n): row('/'+n,R+'/'+n)
S=R+'/system.slice'
rows=[]
for n in sorted(os.listdir(S)):
    p=S+'/'+n
    if os.path.isdir(p):
        d=st(p); sw=int((rd(p+'/memory.swap.current') or '0').strip() or 0)
        rows.append((d.get('anon',0)+sw,n,p))
print('-- system.slice units by anon+swap (top 10)')
for a,n,p in sorted(rows,reverse=True)[:10]: row('  '+n[:48],p)
U=R+'/user.slice/user-1000.slice'
row('/user.slice/user-1000.slice',U)
for n in sorted(os.listdir(U)):
    if os.path.isdir(U+'/'+n): row('  '+n,U+'/'+n)
UM=U+'/user@1000.service'
for n in ('aira.slice','app.slice','app.slice/app-tmux.slice','app.slice/agentmux.service','app.slice/prune_tmp.service','session.slice','init.scope'):
    row('    '+n,UM+'/'+n)
mi={}
for l in open('/proc/meminfo'):
    a=l.replace(':','').split(); mi[a[0]]=int(a[1])
print('-- meminfo GiB: MemTotal=%.2f MemFree=%.2f MemAvailable=%.2f AnonPages=%.2f file(Cached+Buffers)=%.2f [Buffers=%.2f] SReclaimable=%.2f SUnreclaim=%.2f KernelStack=%.2f PageTables=%.2f Percpu=%.2f Shmem=%.2f SwapUsed=%.2f SwapCached=%.2f'%tuple(x/2**20 for x in (mi['MemTotal'],mi['MemFree'],mi['MemAvailable'],mi['AnonPages'],mi['Cached']+mi['Buffers'],mi['Buffers'],mi['SReclaimable'],mi['SUnreclaim'],mi['KernelStack'],mi['PageTables'],mi['Percpu'],mi['Shmem'],mi['SwapTotal']-mi['SwapFree'],mi['SwapCached'])))
acc=mi['MemFree']+mi['AnonPages']+mi['Cached']+mi['Buffers']+mi['SReclaimable']+mi['SUnreclaim']+mi['KernelStack']+mi['PageTables']+mi['Percpu']+mi['SwapCached']
print('   accounted=%.2f GiB ; unaccounted (kernel/driver pages, vmalloc, struct overhead inside MemTotal)=%.2f GiB'%(acc/2**20,(mi['MemTotal']-acc)/2**20))
print('   non-reclaimable now = MemTotal-MemAvailable = %.2f GiB'%((mi['MemTotal']-mi['MemAvailable'])/2**20))

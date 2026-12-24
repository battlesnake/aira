#!/usr/bin/env python3
"""Stream confine_runs read-only (one pass, constant memory) and report:
 A. wait hours tagged ceiling-cut, by day and by hour of day (local time), by enqueue time.
 B. runs that reached their own scope cap (cgroup_peak >= 98% of cap_bytes) without being OOM-killed,
    split by how far their ANON peak was below the cap (i.e. the cap was filled by page cache).
 C. slice-level demand: concurrent booked bytes is not reconstructed here (replay key does that)."""
import sqlite3,os,collections,time,sys
G=2**30
db='file:%s?mode=ro'%os.path.expanduser('~/.local/state/aira/confine.db')
con=sqlite3.connect(db,uri=True)
cur=con.cursor()
cur.execute('select enqueued_at_ms,started_at_ms,ended_at_ms,wait_ms,wall_ms,wait_reason,oom_killed,terminated_by,cap_bytes,booked_bytes,anon_peak_bytes,cgroup_peak_bytes,admit_outcome,parent_scope_id from confine_runs')
day=collections.defaultdict(lambda:[0,0.0,0.0,0.0])   # runs, wait_h all, wait_h ceiling, wall_h
hod=collections.defaultdict(lambda:[0.0,0.0])
n=0; tw=0.0; tc=0.0
capstat=collections.Counter(); caphours=collections.Counter()
bucket=collections.Counter(); bucket_h=collections.Counter()
oomn=0
ratio_hist=collections.Counter()
big=[]
first=None; last=None
while True:
    rows=cur.fetchmany(5000)
    if not rows: break
    for enq,st,en,wait,wall,reason,oom,term,cap,booked,anon,cgp,outcome,parent in rows:
        n+=1
        lt=time.localtime(enq/1000)
        d=time.strftime('%Y-%m-%d',lt)
        first=d if first is None or d<first else first; last=d if last is None or d>last else last
        w=wait/3600000.0; tw+=w
        r=day[d]; r[0]+=1; r[1]+=w; r[3]+=wall/3600000.0
        if 'ceiling-cut' in (reason or ''):
            tc+=w; r[2]+=w; hod[lt.tm_hour][1]+=w
        hod[lt.tm_hour][0]+=w
        if oom: oomn+=1
        if cap and cgp:
            x=cgp/cap
            b='<50%' if x<0.5 else '50-80%' if x<0.8 else '80-98%' if x<0.98 else '>=98% (at cap)'
            capstat[b]+=1; caphours[b]+=wall/3600000.0
            if x>=0.98 and not oom:
                if anon is None: k='at cap, anon unknown'
                else:
                    y=anon/cap
                    k='at cap, anon <50% of cap' if y<0.5 else 'at cap, anon 50-80% of cap' if y<0.8 else 'at cap, anon >=80% of cap'
                bucket[k]+=1; bucket_h[k]+=wall/3600000.0
            elif x>=0.98 and oom:
                bucket['at cap, OOM-killed']+=1; bucket_h['at cap, OOM-killed']+=wall/3600000.0
print('rows',n,'days',first,'..',last)
print('total wait hours %.1f ; tagged ceiling-cut %.1f (%.0f%%)'%(tw,tc,100*tc/tw))
print('oom_killed rows',oomn)
print('\n== A1. per day (by enqueue, local): runs, wall h, wait h, ceiling-cut wait h, share')
for d in sorted(day):
    r=day[d]; print('%s runs=%6d wall_h=%7.1f wait_h=%7.1f ceiling_h=%7.1f share=%3.0f%%'%(d,r[0],r[3],r[1],r[2],100*r[2]/r[1] if r[1] else 0))
print('\n== A2. per hour of day (local): wait h all, ceiling-cut wait h')
for h in range(24):
    print('h%02d wait_h=%7.1f ceiling_h=%7.1f'%(h,hod[h][0],hod[h][1]))
print('\n== B1. peak cgroup memory as a share of the job own cap (runs with both recorded): runs, wall hours')
tot=sum(capstat.values())
for b in ('<50%','50-80%','80-98%','>=98% (at cap)'):
    print('%-18s runs=%6d (%4.1f%%) wall_h=%8.1f'%(b,capstat[b],100*capstat[b]/tot,caphours[b]))
print('\n== B2. runs whose cgroup peak reached the cap: what filled it')
for k,v in sorted(bucket.items(), key=lambda kv:-kv[1]):
    print('%-32s runs=%6d wall_h=%8.1f'%(k,v,bucket_h[k]))

#!/usr/bin/env python3
"""Parse the systemd-oomd journal extract (~/tmp/aira-review/oomd-system.log): one block per kill.
For each kill: time, monitored cgroup and its pressure, victim, and every candidate whose own
memory-pressure Avg10 >= 5 (name shortened, usage). Join each kill with the nearest earlier
'slice ceiling' sample (ceiling_series.json) for MemAvailable / sliceAnon / outside, and with
confine_runs (read-only) for the cap of each pressured confine scope."""
import re,sys,json,datetime,os,sqlite3,bisect
G=2**30
src,series=sys.argv[1],sys.argv[2]
S=json.load(open(series)); ST=[datetime.datetime.fromisoformat(s['t']) for s in S]
def usage(s):
    m=re.match(r'([\d.]+)([KMGT]?)',s); v=float(m.group(1)); return v*{'':1,'K':2**10,'M':2**20,'G':2**30,'T':2**40}[m.group(2)]
kills=[]; cands=[]; cur=None
for line in open(src,errors='replace'):
    m=re.match(r'^(\S+) \S+ systemd-oomd\[\d+\]: (.*)$',line.rstrip('\n'))
    if not m: continue
    ts,msg=m.group(1),m.group(2).strip()
    if msg.startswith('Path: '):
        cur={'path':msg[6:]}; cands.append(cur)
    elif msg.startswith('Pressure: ') and cur is not None:
        a=re.search(r'Avg10: ([\d.]+) Avg60: ([\d.]+) Avg300: ([\d.]+)',msg); cur['avg10'],cur['avg60'],cur['avg300']=map(float,a.groups())
    elif msg.startswith('Current Memory Usage: ') and cur is not None:
        cur['usage']=usage(msg.split(': ')[1])
    elif msg.startswith('Pgscan: ') and cur is not None: cur['pgscan']=int(msg.split(': ')[1])
    elif msg.startswith('Last Pgscan: ') and cur is not None: cur['last']=int(msg.split(': ')[1])
    elif msg.startswith('Killed '):
        k=re.match(r'Killed (\S+) due to memory pressure for (\S+) being ([\d.]+)% > ([\d.]+)% for > (\S+)',msg)
        kills.append(dict(t=datetime.datetime.fromisoformat(ts),victim=k.group(1),mon=k.group(2),pct=float(k.group(3)),lim=float(k.group(4)),dur=k.group(5),cands=cands)); cands=[]; cur=None
def short(p):
    p=p.split('/user@1000.service/')[-1]
    p=re.sub(r'@cc-.*$','',p); p=re.sub(r'@@cwd-.*$','',p)
    return p
con=sqlite3.connect('file:%s?mode=ro'%os.path.expanduser('~/.local/state/aira/confine.db'),uri=True)
def runinfo(path):
    m=re.search(r'\.aira-(CONFINE-[^/@]+)',path)
    if not m: return None
    tok=m.group(1)
    r=con.execute("select cap_bytes,booked_bytes,anon_peak_bytes,cgroup_peak_bytes,terminated_by,wall_ms,oom_killed from confine_runs where scope_id like ? limit 1",(tok+'%',)).fetchone()
    return r
print('kills',len(kills))
allp=[]
for k in kills:
    i=bisect.bisect_right(ST,k['t'])-1
    s=S[i] if i>=0 else None
    age=(k['t']-ST[i]).total_seconds() if s else None
    print('\n%s  monitored=%s pressure=%.2f%% (limit %.0f%%, > %s)  victim=%s'%(k['t'].strftime('%m-%d %H:%M:%S'),k['mon'].split('/')[-1],k['pct'],k['lim'],k['dur'],short(k['victim'])))
    if s: print('   nearest ceiling sample %.0fs earlier: MemAvailable=%.1f GiB sliceAnon=%.1f GiB outside=%.1f GiB effective=%.1f/%.0f GiB state=%s'%(age,s['avail']/G,s['anon']/G,s['out']/G,s['eff']/G,s['conf']/G,s['state']))
    tot_use=sum(c.get('usage',0) for c in k['cands'])
    hot=[c for c in k['cands'] if c.get('avg10',0)>=5]
    print('   candidates=%d sum(usage)=%.1f GiB ; with own Avg10>=5: %d'%(len(k['cands']),tot_use/G,len(hot)))
    for c in sorted(hot,key=lambda c:-c['avg10']):
        ri=runinfo(c['path'])
        extra=''
        if ri:
            cap,booked,anon,cgp,term,wall,oom=ri
            extra=' | run row: cap=%.2fG anon_peak=%s cgroup_peak=%s terminated_by=%s wall=%.0fs'%(cap/G,'%.2fG'%(anon/G) if anon else '-', '%.2fG'%(cgp/G) if cgp else '-',term,wall/1000)
        elif '.aira-CONFINE' in c['path']: extra=' | run row: not found'
        allp.append((c['avg10'],c.get('usage',0),'aira.slice' in c['path']))
        print('     Avg10=%5.1f Avg60=%5.1f usage=%6.2fG pgscan_delta=%d  %s%s'%(c['avg10'],c['avg60'],c.get('usage',0)/G,c.get('pgscan',0)-c.get('last',0),short(c['path'])[:60],extra))
print('\nsummary: kills=%d ; kills with >=1 confine scope at own Avg10>=40: %d ; kills with >=1 non-slice cgroup at Avg10>=40: %d'%(len(kills),
  sum(1 for k in kills if any(c.get('avg10',0)>=40 and 'aira.slice' in c['path'] for c in k['cands'])),
  sum(1 for k in kills if any(c.get('avg10',0)>=40 and 'aira.slice' not in c['path'] for c in k['cands']))))

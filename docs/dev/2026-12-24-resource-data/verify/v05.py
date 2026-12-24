"""Own checks: queued job-hours vs real slice anon; eras; cap rule with clean history; pins below 4 GiB."""
import bisect,sqlite3,os,heapq,collections
G=1<<30
C=[tuple(map(float,l.split())) for l in open("ceil.tsv")]
t=[c[0] for c in C]; MT=84338860032/G
def q(v,p): v=sorted(v); return round(v[int(p*(len(v)-1))],1)
cut=1798005600000 # 2026-12-23 06:00 +02:00
for nm,S in (("before 12-23 06:00 local",[c for c in C if c[0]<cut]),("after",[c for c in C if c[0]>=cut])):
    print(nm,len(S),"outside p50/p90/p95/max",[q([MT-c[4]-c[3] for c in S],p) for p in (.5,.9,.95,1)],"eff ceiling p50",q([c[1] for c in S],.5))
con=sqlite3.connect("file:%s?mode=ro"%os.path.expanduser("~/.local/state/aira/confine.db"),uri=True)
tot=lo=l20=0.0
for enq,w in con.execute("select enqueued_at_ms,wait_ms from confine_runs where wait_ms>=1000 and parent_scope_id=''"):
    i=bisect.bisect_right(t,enq)-1
    a=enq;b=enq+w
    if b<=t[0] or a>=t[-1]: continue
    a=max(a,t[0]);b=min(b,t[-1]);i=max(0,bisect.bisect_right(t,a)-1)
    while a<b:
        e=min(b,t[i+1] if i+1<len(t) else b); d=e-a
        tot+=d; lo+=d*(C[i][3]<C[i][2]/2); l20+=d*(C[i][3]<20); a=e;i+=1
print("queued job-h in journal window %.0f ; while real anon < half configured %.1f%% ; <20GiB %.1f%%"%(tot/3.6e6,100*lo/tot,100*l20/tot))
fin=[];h1=collections.defaultdict(lambda:collections.deque(maxlen=20));h2=collections.defaultdict(lambda:collections.deque(maxlen=20))
c=collections.Counter();n=0
for enq,en,ap,cap,oom,repo,argv,ck,basis,wall in con.execute("select enqueued_at_ms,ended_at_ms,anon_peak_bytes,cap_bytes,oom_killed,repo,argv_preview,command_key,reserve_basis,wall_ms from confine_runs where started_at_ms>0 and parent_scope_id='' order by enqueued_at_ms,scope_id"):
    n+=1
    while fin and fin[0][0]<=enq:
        _,_,a,b,p=heapq.heappop(fin);h1[a].append(p);h2[b].append(p)
    a=hash((repo,argv));b=hash((repo,ck));hm=max(h1[a]) if h1[a] else max(h2[b]) if h2[b] else 0
    pin=basis.startswith("pinned"); new=max(4*G,2*hm,cap if pin else 0)
    if pin: c["pins"]+=1; c["pins<4G"]+=cap<4*G
    if oom: c["oom"]+=1; c["still" if new<1.5*cap else "uncertain" if new<3*cap else "likely"]+=1
    elif ap>new: c["newkills"]+=1
    c["capGiBms"]+=new*wall/G
    if not oom: heapq.heappush(fin,(en,n,a,b,ap))
print("cap rule max(pin,4G,2x clean hist):",{k:v for k,v in c.items() if k!="capGiBms"},"mean sum of caps over 13.01 d: %.0f GiB"%(c["capGiBms"]/3.6e6/312.3))

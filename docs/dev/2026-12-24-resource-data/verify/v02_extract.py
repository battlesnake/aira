"""Own extract: streams confine_runs read-only, own no-peek prediction (clean runs only, >=1 sample, as the recommendation is WORDED),
writes numeric job table. Also reports prediction exceedance and dropped rows."""
import sqlite3,os,heapq,collections
G=1<<30
con=sqlite3.connect("file:%s?mode=ro"%os.path.expanduser("~/.local/state/aira/confine.db"),uri=True)
cur=con.execute("""select enqueued_at_ms,started_at_ms,ended_at_ms,wall_ms,wait_ms,anon_peak_bytes,cap_bytes,booked_bytes,cpu_reserved,
 cpu_user_us,cpu_sys_us,oom_killed,repo,argv_preview,command_key,parent_scope_id<>'',owner,reserve_basis from confine_runs where started_at_ms>0 order by enqueued_at_ms,scope_id""")
fin=[];h1=collections.defaultdict(lambda:collections.deque(maxlen=20));h2=collections.defaultdict(lambda:collections.deque(maxlen=20))
out=open("jobs.tsv","w");n=nn=0;ex=collections.Counter();tot=collections.Counter();owners={};nullcpu=[0,0.0,0.0]
big=[]
for enq,st,en,wall,wait,ap,cap,bk,cpu,cu,cs,oom,repo,argv,ck,nested,owner,basis in cur:
    if nested: nn+=1; continue
    while fin and fin[0][0]<=enq:
        _,_,a,b,p=heapq.heappop(fin); h1[a].append(p); h2[b].append(p)
    a=hash((repo,argv)); b=hash((repo,ck))
    if h1[a]: pr=max(h1[a]);t="own"
    elif h2[b]: pr=max(h2[b]);t="family"
    else: pr=G;t="unseen"
    raw=pr; pr=max(1<<27,min(pr,cap))
    tot[t]+=1
    if ap>pr: ex[t]+=1; big.append((ap-pr)/G)
    if cu is None: nullcpu[0]+=1; nullcpu[1]+=wall/3.6e6; nullcpu[2]+=wall*cpu/3.6e6
    cores=((cu or 0)+(cs or 0))/1000.0/max(wall,1)
    if owner not in owners: owners[owner]=len(owners)
    peak=1.5*cap if oom else ap
    out.write("%d\t%d\t%d\t%.0f\t%d\t%d\t%d\t%.4f\t%d\t%d\t%d\t%d\n"%(enq,st,wall,peak,cap,bk,cpu,cores,int(pr),owners[owner],wait,en))
    n+=1
    if not oom: heapq.heappush(fin,(en,n,a,b,ap))
out.close()
big.sort()
print("jobs",n,"nested dropped",nn,"tiers",dict(tot),"exceed prediction",{k:"%.2f%%"%(100*ex[k]/tot[k]) for k in tot},"all %.2f%%"%(100*sum(ex.values())/n))
print("excess GiB p50 %.2f p90 %.2f p99 %.2f max %.2f"%tuple(big[int(q*(len(big)-1))] for q in (.5,.9,.99,1)))
print("rows with NULL cpu: n=%d run_h=%.0f slot_h=%.0f"%tuple(nullcpu))

from lib import *
rs=runs(); S=[r for r in rs if r.en>T0 and r.book<=G and r.cpu is not None]
rc=[r for r in rs if r.cpu is not None]; HE,HK=Hist(rc,'ex'),Hist(rc,'key')
wall=lambda r:r.wall/1e3; cpu=lambda r:r.cpu
def rep(name,sel,f,T):
    miss=[f(r) for r in sel if f(r)>T]; n=len(sel)
    print(f'  {name:34s} covered={n:6d} ({n/len(S):.1%}) stay={1-len(miss)/max(1,n):.2%} miss: {pct(miss,(50,90,99,100))} | over-T seconds={sum(m-T for m in miss):.0f}')
for fn,f in (('wall',wall),('cpu',cpu)):
    print('base rate',fn,[(T,round(sum(f(r)<=T for r in S)/len(S),4)) for T in (10,30,60,120)])
    for T in (10,30,60,120):
        print(fn,'T =',T)
        for hn,H,a in (('exact',HE,'ex'),('key',HK,'key')):
            rep(f'{hn}: >=3 runs, all under',[r for r in S if len(b:=H.before(getattr(r,a),r.enq))>=3 and all(f(x)<=T for x in b)],f,T)
            rep(f'{hn}: >=1 run, p80 under',[r for r in S if (b:=H.before(getattr(r,a),r.enq)) and p80([f(x) for x in b])<=T],f,T)
        def daemon(r):
            b=HE.before(r.ex,r.enq) or HK.before(r.key,r.enq); b=[x for x in b if not x.oom]
            return b and p80([f(x) for x in b])<=T
        rep('daemon rule: exact else key, p80',[r for r in S if daemon(r)],f,T)

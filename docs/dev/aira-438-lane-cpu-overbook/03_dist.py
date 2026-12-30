from lib import *
rs=runs(); W=[r for r in rs if r.en>T0]; S=[r for r in W if r.book<=G]
print('runs 7d',len(W),'small',len(S),'small with cpu',sum(r.cpu is not None for r in S))
HE,HK=Hist(rs,'ex'),Hist(rs,'key')
def show(n,L):
    C=[r for r in L if r.cpu is not None]
    print(f'\n[{n}]'); print(' wall_s ',pct([r.wall/1e3 for r in L])); print(' cpu_s  ',pct([r.cpu for r in C])); print(' cores  ',pct([r.cpu/(r.wall/1e3) for r in C if r.wall>=200]))
    print(' share wall<=10/30/60/120s',[round(sum(r.wall<=t*1e3 for r in L)/max(1,len(L)),3) for t in (10,30,60,120)],' cpu_s total',round(sum(r.cpu for r in C)),' slot-s',round(sum(r.wall*r.ncpu for r in L)/1e3))
show('all small',S); show('large >1G',[r for r in W if r.book>G])
e={id(r):len(HE.before(r.ex,r.enq)) for r in S}; k={id(r):len(HK.before(r.key,r.enq)) for r in S}
show('exact command ran before',[r for r in S if e[id(r)]]); show('exact new, key seen',[r for r in S if not e[id(r)] and k[id(r)]]); show('key never seen',[r for r in S if not k[id(r)]])
show('exit 0',[r for r in S if r.exit==0 and r.term=='normal']); show('exit nonzero, normal end',[r for r in S if r.exit and r.term=='normal']); show('killed (oom/signal/deadline)',[r for r in S if r.term!='normal'])
print('\nslots per small job',collections.Counter(r.ncpu for r in S).most_common(8))
print('multi-core small jobs (avg cores>1.5):',sum(1 for r in S if r.cpu and r.wall>=200 and r.cpu/(r.wall/1e3)>1.5),' >4:',sum(1 for r in S if r.cpu and r.wall>=200 and r.cpu/(r.wall/1e3)>4))

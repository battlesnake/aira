"""Own parse of the daemon journal: ceiling samples. stdin = journalctl -o short-unix"""
import sys,re
rx=re.compile(r"slice ceiling \w+ \(\w+\): (\d+) effective / (\d+) configured, sliceAnon=(\d+) MemAvailable=(\d+)")
G=1<<30;MT=84338860032
S=[]
f=open("ceil.tsv","w")
for l in sys.stdin:
    m=rx.search(l)
    if m:
        t=float(l.split()[0]);e,c,a,v=map(int,m.groups());S.append((t,e/G,c/G,a/G,v/G));f.write("%.0f\t%.4f\t%.4f\t%.4f\t%.4f\n"%(t*1000,e/G,c/G,a/G,v/G))
w=[min(S[i+1][0]-S[i][0],180) for i in range(len(S)-1)]+[60];T=sum(w)
def q(f,ps):
    z=sorted((f(s),x) for s,x in zip(S,w));o=[];acc=0;i=0
    for v,x in z:
        acc+=x
        while i<len(ps) and acc>=ps[i]*T:o.append(round(v,1));i+=1
    return o+[round(z[-1][0],1)]
P=[.01,.5,.9,.99,.999]
M=MT/G
print(len(S),"samples span_h %.1f"%((S[-1][0]-S[0][0])/3600),"weighted_h %.1f"%(T/3600))
print("p1 p50 p90 p99 p99.9 max")
print("sliceAnon",q(lambda s:s[3],P));print("outside",q(lambda s:M-s[4]-s[3],P));print("MemAvail (min=)",q(lambda s:s[4],P),min(s[4] for s in S));print("used=MT-avail",q(lambda s:M-s[4],P))
print("throttled %.1f%% ; cut>=16GiB %.1f%% ; median cut in 64 era"%(100*sum(x for s,x in zip(S,w) if s[1]<s[2])/T,100*sum(x for s,x in zip(S,w) if s[2]-s[1]>=16)/T))
for M2 in (M,72-1.45*0+0-1.33,69-1.29):
    for L in (36,40,42,44,50):
        r=[(s[3]+0,M2-(M-s[4]-s[3])) for s in S]
        print("MemTotal %.2f slice max %d: static room outside %.2f ; share of time outside load alone exceeds it %.1f%% ; time L+outside+8 > MemTotal %.1f%%"%(M2,L,M2-L,100*sum(x for s,x in zip(S,w) if M-s[4]-s[3]>M2-L)/T,100*sum(x for s,x in zip(S,w) if M-s[4]-s[3]+L+8>M2)/T))
    print("  MemAvail on this VM, same load: <16 %.2f%% <8 %.3f%% <4 %.3f%% min %.1f"%(100*sum(x for s,x in zip(S,w) if s[4]-(M-M2)<16)/T,100*sum(x for s,x in zip(S,w) if s[4]-(M-M2)<8)/T,100*sum(x for s,x in zip(S,w) if s[4]-(M-M2)<4)/T,min(s[4] for s in S)-(M-M2)))
eras=1798000000-0
